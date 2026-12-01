package ws

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/gorilla/websocket"
)

var (
	ErrRemoteAgentOffline = errors.New("agent_offline")
	ErrRemoteAgentUnknown = errors.New("agent_not_found")
)

const (
	wsReadTimeout  = 90 * time.Second
	wsWriteTimeout = 10 * time.Second
)

type connSession struct {
	nodeID   string
	conn     *websocket.Conn
	writeMu  sync.Mutex
	agents   map[string]AgentInfo
	lastSeen time.Time
	closed   chan struct{}
}

func (c *connSession) send(env Envelope) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return c.conn.WriteJSON(env)
}

type inflightTask struct {
	agentID string
	session *connSession
	onEvent func(model.TaskEvent)
	done    chan taskOutcome
	once    sync.Once
}

type taskOutcome struct {
	ev  model.TaskEvent
	err error
}

// Server exposes the reverse-WebSocket hub endpoint for remote agent nodes.
type Server struct {
	cfg      *config.Config
	logger   *slog.Logger
	upgrader websocket.Upgrader

	mu               sync.RWMutex
	agentConns       map[string]*connSession
	busyCounts       map[string]int
	inflight         map[string]*inflightTask
	onAgentOnline    func(agentID string)
	botActionHandler func(context.Context, model.BotActionRequest) model.BotActionResult
}

// NewServer creates a Hub WebSocket server.
func NewServer(cfg *config.Config, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:        cfg,
		logger:     logger,
		upgrader:   websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
		agentConns: make(map[string]*connSession),
		busyCounts: make(map[string]int),
		inflight:   make(map[string]*inflightTask),
	}
}

// SetOnAgentOnline registers a callback invoked asynchronously whenever a remote agent registers.
func (s *Server) SetOnAgentOnline(fn func(agentID string)) {
	s.mu.Lock()
	s.onAgentOnline = fn
	s.mu.Unlock()
}

// SetBotActionHandler registers the callback executed when a connected agent node requests an outbound Feishu bot action.
func (s *Server) SetBotActionHandler(fn func(context.Context, model.BotActionRequest) model.BotActionResult) {
	s.mu.Lock()
	s.botActionHandler = fn
	s.mu.Unlock()
}

// Handler returns the HTTP mux exposing /agent/ws and /healthz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/agent/ws", s.handleWS)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.Header.Get("X-Node-ID"))
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	token := strings.TrimPrefix(auth, "Bearer ")
	if !strings.HasPrefix(auth, "Bearer ") || nodeID == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	expected := s.cfg.NodeToken(nodeID)
	if expected == "" || subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn("ws_upgrade_failed", "node_id", nodeID, "error", err)
		return
	}

	sess := &connSession{
		nodeID:   nodeID,
		conn:     conn,
		agents:   make(map[string]AgentInfo),
		lastSeen: time.Now(),
		closed:   make(chan struct{}),
	}
	defer func() {
		s.cleanupSession(sess)
		_ = conn.Close()
	}()

	_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		s.touchSession(sess)
		return nil
	})

	for {
		var env Envelope
		if err := conn.ReadJSON(&env); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		s.touchSession(sess)

		switch env.Type {
		case TypeRegister:
			s.handleRegister(sess, env.Agents)
		case TypeHeartbeat:
			// Timestamp updated above.
		case TypeTaskEvent:
			if env.Event != nil {
				s.handleTaskEvent(*env.Event)
			}
		case TypeBotAction:
			if env.BotAction != nil {
				req := *env.BotAction
				go s.handleBotAction(sess, req)
			}
		}
	}
}

func (s *Server) handleBotAction(sess *connSession, req model.BotActionRequest) {
	s.mu.RLock()
	fn := s.botActionHandler
	s.mu.RUnlock()

	var res model.BotActionResult
	if fn == nil {
		res = model.BotActionResult{
			ActionID: req.ActionID,
			OK:       false,
			Error:    "bot_action handler not configured on hub",
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		res = fn(ctx, req)
		cancel()
		if res.ActionID == "" {
			res.ActionID = req.ActionID
		}
	}
	_ = sess.send(Envelope{
		Type:            TypeBotActionResult,
		BotActionResult: &res,
	})
}

func (s *Server) touchSession(sess *connSession) {
	s.mu.Lock()
	sess.lastSeen = time.Now()
	s.mu.Unlock()
}

func (s *Server) handleRegister(sess *connSession, agents []AgentInfo) {
	nodeCfg := s.cfg.Server.AgentTokens[sess.nodeID]
	var accepted []string
	rejected := make(map[string]string)
	var oldConns []*connSession

	s.mu.Lock()
	for _, info := range agents {
		agCfg, exists := s.cfg.Agents[info.AgentID]
		if !exists {
			rejected[info.AgentID] = "unknown_agent"
			continue
		}
		if agCfg.Transport != config.TransportRemote {
			rejected[info.AgentID] = "agent_not_remote"
			continue
		}
		if len(nodeCfg.AllowedAgents) > 0 && !slices.Contains(nodeCfg.AllowedAgents, info.AgentID) {
			rejected[info.AgentID] = "agent_not_allowed_for_node"
			continue
		}
		if prev, ok := s.agentConns[info.AgentID]; ok && prev != sess {
			oldConns = append(oldConns, prev)
		}
		sess.agents[info.AgentID] = info
		s.agentConns[info.AgentID] = sess
		accepted = append(accepted, info.AgentID)
	}
	cb := s.onAgentOnline
	s.mu.Unlock()

	for _, prev := range oldConns {
		s.mu.RLock()
		stillOwned := false
		for id := range prev.agents {
			if s.agentConns[id] == prev {
				stillOwned = true
				break
			}
		}
		s.mu.RUnlock()
		if !stillOwned {
			_ = prev.conn.Close()
		}
	}

	_ = sess.send(Envelope{
		Type:     TypeRegistered,
		NodeID:   sess.nodeID,
		Accepted: accepted,
		Rejected: rejected,
	})
	s.logger.Info("ws_agent_registered", "node_id", sess.nodeID, "accepted", accepted, "rejected", rejected)

	if cb != nil {
		for _, id := range accepted {
			agentID := id
			go cb(agentID)
		}
	}
}

func (s *Server) cleanupSession(sess *connSession) {
	close(sess.closed)
	var orphaned []*inflightTask

	s.mu.Lock()
	for agentID := range sess.agents {
		if s.agentConns[agentID] == sess {
			delete(s.agentConns, agentID)
		}
	}
	for taskID, task := range s.inflight {
		if task.session == sess {
			orphaned = append(orphaned, task)
			delete(s.inflight, taskID)
			s.decrementBusyLocked(task.agentID)
		}
	}
	s.mu.Unlock()

	for _, t := range orphaned {
		t.finish(taskOutcome{err: fmt.Errorf("%w: connection lost", ErrRemoteAgentOffline)})
	}
}

func (s *Server) handleTaskEvent(ev model.TaskEvent) {
	s.mu.Lock()
	task, ok := s.inflight[ev.TaskID]
	if ok && (ev.Type == model.TaskEventResult || ev.Type == model.TaskEventError) {
		delete(s.inflight, ev.TaskID)
		s.decrementBusyLocked(task.agentID)
	}
	s.mu.Unlock()

	if !ok {
		return
	}
	if task.onEvent != nil && (ev.Type == model.TaskEventSession || ev.Type == model.TaskEventProgress) {
		task.onEvent(ev)
	}
	switch ev.Type {
	case model.TaskEventResult:
		task.finish(taskOutcome{ev: ev})
	case model.TaskEventError:
		msg := ev.Error
		if msg == "" {
			msg = "remote agent task error"
		}
		task.finish(taskOutcome{ev: ev, err: errors.New(msg)})
	}
}

func (t *inflightTask) finish(out taskOutcome) {
	t.once.Do(func() {
		t.done <- out
	})
}

func (s *Server) decrementBusyLocked(agentID string) {
	s.busyCounts[agentID]--
	if s.busyCounts[agentID] <= 0 {
		delete(s.busyCounts, agentID)
	}
}

// Dispatch forwards a task to an online remote agent node and streams back TaskEvents until completion.
func (s *Server) Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	agCfg, ok := s.cfg.Agents[task.AgentID]
	if !ok {
		return model.TaskEvent{}, ErrRemoteAgentUnknown
	}
	if task.TimeoutSec == 0 && agCfg.Timeout > 0 {
		task.TimeoutSec = int(agCfg.Timeout.Seconds())
	}

	s.mu.Lock()
	sess := s.agentConns[task.AgentID]
	if sess == nil {
		s.mu.Unlock()
		return model.TaskEvent{}, ErrRemoteAgentOffline
	}
	s.mu.Unlock()

	inflight := &inflightTask{
		agentID: task.AgentID,
		session: sess,
		onEvent: onEvent,
		done:    make(chan taskOutcome, 1),
	}

	s.mu.Lock()
	if s.agentConns[task.AgentID] != sess {
		s.mu.Unlock()
		return model.TaskEvent{}, ErrRemoteAgentOffline
	}
	s.inflight[task.TaskID] = inflight
	s.busyCounts[task.AgentID]++
	s.mu.Unlock()

	if err := sess.send(Envelope{Type: TypeDispatch, Task: &task}); err != nil {
		s.mu.Lock()
		if s.inflight[task.TaskID] == inflight {
			delete(s.inflight, task.TaskID)
			s.decrementBusyLocked(task.AgentID)
		}
		s.mu.Unlock()
		return model.TaskEvent{}, fmt.Errorf("%w: send dispatch failed: %v", ErrRemoteAgentOffline, err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if agCfg.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, agCfg.Timeout+30*time.Second)
		defer cancel()
	}

	select {
	case out := <-inflight.done:
		return out.ev, out.err
	case <-runCtx.Done():
		_ = sess.send(Envelope{Type: TypeCancel, TaskID: task.TaskID})
		s.mu.Lock()
		if s.inflight[task.TaskID] == inflight {
			delete(s.inflight, task.TaskID)
			s.decrementBusyLocked(task.AgentID)
		}
		s.mu.Unlock()
		return model.TaskEvent{}, runCtx.Err()
	}
}

// Cancel sends a cancellation signal to the remote agent running taskID.
func (s *Server) Cancel(taskID string) bool {
	s.mu.RLock()
	task, ok := s.inflight[taskID]
	s.mu.RUnlock()
	if !ok || task.session == nil {
		return false
	}
	_ = task.session.send(Envelope{Type: TypeCancel, TaskID: taskID})
	return true
}

// Status reports whether a remote agent is currently connected and its capabilities and active task count.
func (s *Server) Status(agentID string) (model.AgentStatus, bool) {
	ag, ok := s.cfg.Agents[agentID]
	if !ok {
		return model.AgentStatus{}, false
	}
	s.mu.RLock()
	sess := s.agentConns[agentID]
	busy := s.busyCounts[agentID]
	var info AgentInfo
	if sess != nil {
		info = sess.agents[agentID]
	}
	s.mu.RUnlock()

	st := model.AgentStatus{
		AgentID:   agentID,
		Driver:    ag.Driver,
		Transport: ag.Transport,
		BusyCount: busy,
	}
	if sess != nil {
		st.Online = true
		st.NodeID = sess.nodeID
		st.LastSeen = sess.lastSeen
		st.SupportsLiveInject = info.SupportsLiveInject
	}
	return st, true
}

// ListAgents returns status for all remote agents defined in the configuration.
func (s *Server) ListAgents() []model.AgentStatus {
	var ids []string
	for id, ag := range s.cfg.Agents {
		if ag.Transport == config.TransportRemote {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]model.AgentStatus, 0, len(ids))
	for _, id := range ids {
		if st, ok := s.Status(id); ok {
			out = append(out, st)
		}
	}
	return out
}
