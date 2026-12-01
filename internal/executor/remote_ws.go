package executor

import (
	"context"
	"errors"

	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/denmushi/agent-feishu-hub/internal/transport/ws"
)

// RemoteWSExecutor adapts a ws.Server into the common Executor interface.
type RemoteWSExecutor struct {
	server *ws.Server
}

// NewRemoteWSExecutor wraps a ws.Server.
func NewRemoteWSExecutor(server *ws.Server) *RemoteWSExecutor {
	return &RemoteWSExecutor{server: server}
}

func (r *RemoteWSExecutor) Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	ev, err := r.server.Dispatch(ctx, task, onEvent)
	if err != nil {
		switch {
		case errors.Is(err, ws.ErrRemoteAgentOffline):
			return ev, ErrAgentOffline
		case errors.Is(err, ws.ErrRemoteAgentUnknown):
			return ev, ErrAgentNotFound
		default:
			return ev, err
		}
	}
	return ev, nil
}

func (r *RemoteWSExecutor) Cancel(taskID string) bool {
	return r.server.Cancel(taskID)
}

func (r *RemoteWSExecutor) Status(agentID string) (model.AgentStatus, bool) {
	return r.server.Status(agentID)
}

func (r *RemoteWSExecutor) ListAgents() []model.AgentStatus {
	return r.server.ListAgents()
}
