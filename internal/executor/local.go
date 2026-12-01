package executor

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/driver"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

type localEntry struct {
	cfg config.AgentConfig
	drv driver.Driver
}

// LocalExecutor runs tasks directly inside the current process using configured Drivers.
type LocalExecutor struct {
	nodeID  string
	entries map[string]localEntry

	mu      sync.Mutex
	busy    map[string]int
	running map[string]context.CancelFunc
}

// NewLocalExecutor creates an in-process executor for all agents with transport: local.
func NewLocalExecutor(nodeID, baseDir string, agents map[string]config.AgentConfig, factory driver.Factory) (*LocalExecutor, error) {
	if factory == nil {
		factory = driver.Build
	}
	entries := make(map[string]localEntry)
	for id, ag := range agents {
		if ag.Transport != config.TransportLocal {
			continue
		}
		drv, err := factory(driver.BuildContext{
			AgentID: id,
			Config:  ag,
			BaseDir: baseDir,
		})
		if err != nil {
			return nil, err
		}
		entries[id] = localEntry{cfg: ag, drv: drv}
	}
	return &LocalExecutor{
		nodeID:  nodeID,
		entries: entries,
		busy:    make(map[string]int),
		running: make(map[string]context.CancelFunc),
	}, nil
}

// CheckAgents runs Check() for every local agent registered in this executor.
func (l *LocalExecutor) CheckAgents(ctx context.Context) map[string]driver.CheckResult {
	out := make(map[string]driver.CheckResult, len(l.entries))
	for id, entry := range l.entries {
		out[id] = entry.drv.Check(ctx)
	}
	return out
}

func (l *LocalExecutor) Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	entry, ok := l.entries[task.AgentID]
	if !ok {
		return model.TaskEvent{}, ErrAgentNotFound
	}

	timeout := entry.cfg.Timeout
	if task.TimeoutSec > 0 {
		timeout = time.Duration(task.TimeoutSec) * time.Second
	}
	if timeout > 0 && task.TimeoutSec == 0 {
		task.TimeoutSec = int(timeout.Seconds())
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}

	l.mu.Lock()
	l.busy[task.AgentID]++
	l.running[task.TaskID] = cancel
	l.mu.Unlock()

	defer func() {
		cancel()
		l.mu.Lock()
		delete(l.running, task.TaskID)
		l.busy[task.AgentID]--
		if l.busy[task.AgentID] <= 0 {
			delete(l.busy, task.AgentID)
		}
		l.mu.Unlock()
	}()

	return entry.drv.Run(runCtx, task, onEvent)
}

func (l *LocalExecutor) Cancel(taskID string) bool {
	l.mu.Lock()
	cancel, ok := l.running[taskID]
	l.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

func (l *LocalExecutor) Status(agentID string) (model.AgentStatus, bool) {
	entry, ok := l.entries[agentID]
	if !ok {
		return model.AgentStatus{}, false
	}
	l.mu.Lock()
	busy := l.busy[agentID]
	l.mu.Unlock()
	return model.AgentStatus{
		AgentID:            agentID,
		Driver:             entry.cfg.Driver,
		Transport:          config.TransportLocal,
		NodeID:             l.nodeID,
		SupportsLiveInject: entry.drv.Capabilities().SupportsLiveInject,
		Online:             true,
		BusyCount:          busy,
		LastSeen:           time.Now(),
	}, true
}

func (l *LocalExecutor) ListAgents() []model.AgentStatus {
	ids := make([]string, 0, len(l.entries))
	for id := range l.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]model.AgentStatus, 0, len(ids))
	for _, id := range ids {
		if st, ok := l.Status(id); ok {
			out = append(out, st)
		}
	}
	return out
}
