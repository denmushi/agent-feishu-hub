package executor

import (
	"context"
	"errors"
	"sort"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

var (
	ErrAgentNotFound = errors.New("agent_not_found")
	ErrAgentOffline  = errors.New("agent_offline")
)

// Executor dispatches tasks to local or remote agent runtimes and tracks live status.
type Executor interface {
	Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error)
	Cancel(taskID string) bool
	Status(agentID string) (model.AgentStatus, bool)
	ListAgents() []model.AgentStatus
}

// CompositeExecutor routes tasks to local or remote executors according to agent configuration.
type CompositeExecutor struct {
	agents map[string]config.AgentConfig
	local  Executor
	remote Executor
}

// NewCompositeExecutor builds a unified executor over local and optional remote executors.
func NewCompositeExecutor(agents map[string]config.AgentConfig, local, remote Executor) *CompositeExecutor {
	copied := make(map[string]config.AgentConfig, len(agents))
	for k, v := range agents {
		copied[k] = v
	}
	return &CompositeExecutor{
		agents: copied,
		local:  local,
		remote: remote,
	}
}

func (c *CompositeExecutor) targetExecutor(agentID string) (Executor, error) {
	ag, ok := c.agents[agentID]
	if !ok {
		return nil, ErrAgentNotFound
	}
	if ag.Transport == config.TransportRemote {
		if c.remote == nil {
			return nil, ErrAgentOffline
		}
		return c.remote, nil
	}
	if c.local == nil {
		return nil, ErrAgentOffline
	}
	return c.local, nil
}

func (c *CompositeExecutor) Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	exec, err := c.targetExecutor(task.AgentID)
	if err != nil {
		return model.TaskEvent{}, err
	}
	return exec.Dispatch(ctx, task, onEvent)
}

func (c *CompositeExecutor) Cancel(taskID string) bool {
	if c.local != nil && c.local.Cancel(taskID) {
		return true
	}
	if c.remote != nil && c.remote.Cancel(taskID) {
		return true
	}
	return false
}

func (c *CompositeExecutor) Status(agentID string) (model.AgentStatus, bool) {
	ag, ok := c.agents[agentID]
	if !ok {
		return model.AgentStatus{}, false
	}
	if ag.Transport == config.TransportRemote {
		if c.remote != nil {
			if st, ok := c.remote.Status(agentID); ok {
				return st, true
			}
		}
		return model.AgentStatus{
			AgentID:   agentID,
			Driver:    ag.Driver,
			Transport: ag.Transport,
			Online:    false,
		}, true
	}
	if c.local != nil {
		if st, ok := c.local.Status(agentID); ok {
			return st, true
		}
	}
	return model.AgentStatus{
		AgentID:   agentID,
		Driver:    ag.Driver,
		Transport: ag.Transport,
		Online:    false,
	}, true
}

func (c *CompositeExecutor) ListAgents() []model.AgentStatus {
	ids := make([]string, 0, len(c.agents))
	for id := range c.agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]model.AgentStatus, 0, len(ids))
	for _, id := range ids {
		st, _ := c.Status(id)
		out = append(out, st)
	}
	return out
}
