package ws

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/gorilla/websocket"
)

// LocalRunner abstracts the local agent executor used by a remote node client.
type LocalRunner interface {
	Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error)
	Cancel(taskID string) bool
	ListAgents() []model.AgentStatus
}

// Client connects outbound from a local machine to a remote Hub, executes dispatched tasks locally,
// and relays local bot_action calls back to the Hub over the established WebSocket tunnel.
type Client struct {
	cfg    *config.Config
	local  LocalRunner
	logger *slog.Logger

	activeMu       sync.Mutex
	activeGen      int64
	activeSend     func(Envelope) error
	pendingActions map[string]chan model.BotActionResult
	actionSeq      atomic.Int64
}

// NewClient builds a remote agent node WebSocket client.
func NewClient(cfg *config.Config, local LocalRunner, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:            cfg,
		local:          local,
		logger:         logger,
		pendingActions: make(map[string]chan model.BotActionResult),
	}
}

// Run maintains a persistent WebSocket connection to the Hub with exponential backoff until ctx is canceled.
func (c *Client) Run(ctx context.Context) error {
	backoff := c.cfg.RemoteHub.ReconnectInitial
	if backoff <= 0 {
		backoff = 2 * time.Second
	}
	maxBackoff := c.cfg.RemoteHub.ReconnectMax
	if maxBackoff < backoff {
		maxBackoff = 30 * time.Second
	}

	for {
		err := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			c.logger.WarnContext(ctx, "ws_client_disconnected", "error", err, "retry_in", backoff)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// ExecuteBotAction forwards a local Feishu bot action request over the active WebSocket connection to the Hub.
func (c *Client) ExecuteBotAction(ctx context.Context, req model.BotActionRequest) model.BotActionResult {
	if strings.TrimSpace(req.ActionID) == "" {
		req.ActionID = fmt.Sprintf("ws-%d-%d", time.Now().UnixNano(), c.actionSeq.Add(1))
	}

	ch := make(chan model.BotActionResult, 1)
	c.activeMu.Lock()
	sendFn := c.activeSend
	if sendFn == nil {
		c.activeMu.Unlock()
		return model.BotActionResult{
			ActionID: req.ActionID,
			OK:       false,
			Error:    "remote hub websocket is not connected",
		}
	}
	c.pendingActions[req.ActionID] = ch
	c.activeMu.Unlock()

	defer func() {
		c.activeMu.Lock()
		delete(c.pendingActions, req.ActionID)
		c.activeMu.Unlock()
	}()

	if err := sendFn(Envelope{
		Type:      TypeBotAction,
		BotAction: &req,
	}); err != nil {
		return model.BotActionResult{
			ActionID: req.ActionID,
			OK:       false,
			Error:    fmt.Sprintf("send bot_action over ws: %v", err),
		}
	}

	timer := time.NewTimer(35 * time.Second)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res
	case <-ctx.Done():
		return model.BotActionResult{
			ActionID: req.ActionID,
			OK:       false,
			Error:    ctx.Err().Error(),
		}
	case <-timer.C:
		return model.BotActionResult{
			ActionID: req.ActionID,
			OK:       false,
			Error:    "timed out waiting for hub bot_action response",
		}
	}
}

func (c *Client) connectOnce(ctx context.Context) error {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+c.cfg.ResolvedRemoteToken())
	header.Set("X-Node-ID", c.cfg.RemoteHub.NodeID)

	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, _, err := dialer.DialContext(ctx, c.cfg.RemoteHub.URL, header)
	if err != nil {
		return fmt.Errorf("dial hub: %w", err)
	}
	defer func() { _ = conn.Close() }()

	var writeMu sync.Mutex
	send := func(env Envelope) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
		return conn.WriteJSON(env)
	}

	var infos []AgentInfo
	for _, st := range c.local.ListAgents() {
		infos = append(infos, AgentInfo{
			AgentID:            st.AgentID,
			Driver:             st.Driver,
			SupportsLiveInject: st.SupportsLiveInject,
		})
	}
	if err := send(Envelope{
		Type:   TypeRegister,
		NodeID: c.cfg.RemoteHub.NodeID,
		Agents: infos,
	}); err != nil {
		return fmt.Errorf("send register: %w", err)
	}

	gen := c.setActiveSender(send)
	defer c.clearActiveSender(gen)

	hbInterval := c.cfg.RemoteHub.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = 25 * time.Second
	}
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if err := send(Envelope{
					Type:      TypeHeartbeat,
					NodeID:    c.cfg.RemoteHub.NodeID,
					Timestamp: time.Now().UnixMilli(),
				}); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	go func() {
		<-connCtx.Done()
		_ = conn.Close()
	}()

	for {
		var env Envelope
		if err := conn.ReadJSON(&env); err != nil {
			return err
		}
		switch env.Type {
		case TypeRegistered:
			c.logger.InfoContext(connCtx, "ws_node_registered", "node_id", env.NodeID, "accepted", env.Accepted, "rejected", env.Rejected)
		case TypeDispatch:
			if env.Task != nil {
				task := *env.Task
				go c.runTask(connCtx, task, send)
			}
		case TypeCancel:
			if env.TaskID != "" {
				c.local.Cancel(env.TaskID)
			}
		case TypeBotActionResult:
			if env.BotActionResult != nil {
				c.resolvePendingAction(*env.BotActionResult)
			}
		}
	}
}

func (c *Client) setActiveSender(send func(Envelope) error) int64 {
	c.activeMu.Lock()
	c.activeGen++
	gen := c.activeGen
	c.activeSend = send
	c.activeMu.Unlock()
	return gen
}

func (c *Client) clearActiveSender(gen int64) {
	c.activeMu.Lock()
	if c.activeGen == gen {
		c.activeSend = nil
		for id, ch := range c.pendingActions {
			select {
			case ch <- model.BotActionResult{
				ActionID: id,
				OK:       false,
				Error:    "hub websocket connection closed",
			}:
			default:
			}
		}
	}
	c.activeMu.Unlock()
}

func (c *Client) resolvePendingAction(res model.BotActionResult) {
	c.activeMu.Lock()
	ch := c.pendingActions[res.ActionID]
	c.activeMu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

func (c *Client) runTask(ctx context.Context, task model.DispatchTask, send func(Envelope) error) {
	ev, err := c.local.Dispatch(ctx, task, func(streamEv model.TaskEvent) {
		_ = send(Envelope{Type: TypeTaskEvent, Event: &streamEv})
	})
	if err != nil {
		if ev.Type == "" {
			ev = model.TaskEvent{
				Type:   model.TaskEventError,
				TaskID: task.TaskID,
				Status: "ERROR",
				Error:  err.Error(),
			}
		} else {
			ev.Type = model.TaskEventError
			if ev.Error == "" {
				ev.Error = err.Error()
			}
		}
		_ = send(Envelope{Type: TypeTaskEvent, Event: &ev})
		return
	}
	ev.Type = model.TaskEventResult
	_ = send(Envelope{Type: TypeTaskEvent, Event: &ev})
}
