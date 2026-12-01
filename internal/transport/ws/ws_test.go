package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/driver"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

type testLocalRunner struct {
	agentID            string
	supportsLiveInject bool
	drv                driver.Driver
	mu                 sync.Mutex
	cancels            map[string]context.CancelFunc
}

func (r *testLocalRunner) Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	cctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancels[task.TaskID] = cancel
	r.mu.Unlock()
	defer func() {
		cancel()
		r.mu.Lock()
		delete(r.cancels, task.TaskID)
		r.mu.Unlock()
	}()
	return r.drv.Run(cctx, task, onEvent)
}

func (r *testLocalRunner) Cancel(taskID string) bool {
	r.mu.Lock()
	c, ok := r.cancels[taskID]
	r.mu.Unlock()
	if ok {
		c()
	}
	return ok
}

func (r *testLocalRunner) ListAgents() []model.AgentStatus {
	return []model.AgentStatus{{
		AgentID:            r.agentID,
		Driver:             config.DriverAGY,
		Transport:          config.TransportLocal,
		SupportsLiveInject: r.supportsLiveInject,
		Online:             true,
	}}
}

func TestRemoteWSRegistrationDispatchBotActionAndCancel(t *testing.T) {
	tmpDir := t.TempDir()
	mockAGY := filepath.Join(tmpDir, "mock-agy.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
PROMPT=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -p) PROMPT="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [[ "$PROMPT" == *"SLEEP_PREINIT"* ]]; then
  trap 'exit 130' INT
  sleep 30
  exit 0
fi
echo '{"event":"init","conversation_id":"conv-remote-1"}'
echo '{"event":"result","result":{"conversation_id":"conv-remote-1","status":"SUCCESS","response":"REMOTE_OK:'"$PROMPT"'","duration_seconds":0.1,"num_turns":1}}'
`
	if err := os.WriteFile(mockAGY, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	hubCfg := &config.Config{
		Mode:     config.ModeHub,
		DataDir:  filepath.Join(tmpDir, "hub-data"),
		LocalAPI: config.LocalAPIConfig{Disabled: true},
		Feishu: config.FeishuConfig{
			AppID:       "cli_hub",
			AppSecret:   "sec_hub",
			OwnerOpenID: "ou_owner",
		},
		Server: config.ServerConfig{
			Listen: "127.0.0.1:0",
			AgentTokens: map[string]config.AgentTokenConfig{
				"node-mb": {
					Token:         "secret-node-token",
					AllowedAgents: []string{"mb-agy"},
				},
			},
		},
		Agents: map[string]config.AgentConfig{
			"mb-agy": {
				Transport: config.TransportRemote,
				Driver:    config.DriverAGY,
				Timeout:   30 * time.Second,
			},
		},
	}
	if err := hubCfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(hubCfg, nil)
	onlineCh := make(chan string, 2)
	srv.SetOnAgentOnline(func(agentID string) {
		onlineCh <- agentID
	})
	var receivedActions []model.BotActionRequest
	var actMu sync.Mutex
	srv.SetBotActionHandler(func(_ context.Context, req model.BotActionRequest) model.BotActionResult {
		actMu.Lock()
		receivedActions = append(receivedActions, req)
		actMu.Unlock()
		return model.BotActionResult{
			ActionID:  req.ActionID,
			OK:        true,
			BotID:     "default",
			MessageID: "om_tunnel_88",
		}
	})

	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/agent/ws"
	req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/agent/ws", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	req.Header.Set("X-Node-ID", "node-mb")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for bad token, got %d", resp.StatusCode)
	}

	agentCfg := &config.Config{
		Mode:     config.ModeAgent,
		DataDir:  filepath.Join(tmpDir, "agent-data"),
		LocalAPI: config.LocalAPIConfig{Disabled: true},
		RemoteHub: config.RemoteHubConfig{
			URL:               wsURL,
			NodeID:            "node-mb",
			Token:             "secret-node-token",
			ReconnectInitial:  100 * time.Millisecond,
			ReconnectMax:      500 * time.Millisecond,
			HeartbeatInterval: 2 * time.Second,
		},
		Agents: map[string]config.AgentConfig{
			"mb-agy": {
				Transport: config.TransportLocal,
				Driver:    config.DriverAGY,
				Timeout:   30 * time.Second,
				AGY:       config.AGYConfig{Binary: mockAGY},
			},
		},
	}
	if err := agentCfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	localExec := &testLocalRunner{
		agentID:            "mb-agy",
		supportsLiveInject: true,
		drv:                driver.NewAGYDriver(agentCfg.Agents["mb-agy"].AGY),
		cancels:            make(map[string]context.CancelFunc),
	}

	client := NewClient(agentCfg, localExec, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	select {
	case id := <-onlineCh:
		if id != "mb-agy" {
			t.Fatalf("unexpected online agent: %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agent online")
	}

	st, ok := srv.Status("mb-agy")
	if !ok || !st.Online || !st.SupportsLiveInject {
		t.Fatalf("expected online status with SupportsLiveInject=true, got %+v ok=%v", st, ok)
	}

	var streamed []model.TaskEvent
	res, err := srv.Dispatch(ctx, model.DispatchTask{
		TaskID:  "task-remote-1",
		TraceID: "FS-000001",
		BotID:   "default",
		AgentID: "mb-agy",
		Prompt:  "COORD_OK",
		Event: model.IncomingEvent{
			BotID:      "default",
			SourceType: model.SourcePrivateChat,
			MessageID:  "om_123",
			Resources:  []model.ResourceRef{{Key: "img_k1", Type: "image", MessageID: "om_123"}},
		},
	}, func(ev model.TaskEvent) {
		streamed = append(streamed, ev)
	})
	if err != nil {
		t.Fatalf("Dispatch failed: %v", err)
	}
	if res.Status != "DISPATCHED" || res.ConversationID != "conv-remote-1" {
		t.Fatalf("unexpected async remote result: %+v", res)
	}
	if len(streamed) != 1 || streamed[0].Type != model.TaskEventSession {
		t.Fatalf("expected session event, got %+v", streamed)
	}

	// Verify remote agent -> cloud Hub BotAction tunnel roundtrip.
	actRes := client.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:   model.BotActionSendUser,
		TraceID:  "FS-000001",
		WorkerID: "worker-remote-1",
		Target:   "owner",
		Text:     "hello from remote agent",
	})
	if !actRes.OK || actRes.MessageID != "om_tunnel_88" {
		t.Fatalf("ExecuteBotAction tunnel failed: %+v", actRes)
	}
	actMu.Lock()
	if len(receivedActions) != 1 || receivedActions[0].WorkerID != "worker-remote-1" {
		actMu.Unlock()
		t.Fatalf("unexpected relayed bot actions: %+v", receivedActions)
	}
	actMu.Unlock()

	// Verify Cancel works during pre-init dispatch window.
	doneSlow := make(chan error, 1)
	go func() {
		_, dErr := srv.Dispatch(ctx, model.DispatchTask{
			TaskID:  "task-slow",
			TraceID: "FS-000002",
			AgentID: "mb-agy",
			Prompt:  "SLEEP_PREINIT",
		}, nil)
		doneSlow <- dErr
	}()
	time.Sleep(250 * time.Millisecond)
	if !srv.Cancel("task-slow") {
		t.Fatal("expected Cancel to return true")
	}
	select {
	case err := <-doneSlow:
		if err == nil {
			t.Fatal("expected error for canceled task")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled remote task")
	}

	cancel()
	time.Sleep(200 * time.Millisecond)
	if _, err := srv.Dispatch(context.Background(), model.DispatchTask{
		TaskID:  "task-offline",
		AgentID: "mb-agy",
		Prompt:  "hi",
	}, nil); !errors.Is(err, ErrRemoteAgentOffline) {
		t.Fatalf("expected ErrRemoteAgentOffline, got %v", err)
	}
	offRes := client.ExecuteBotAction(context.Background(), model.BotActionRequest{
		Action: model.BotActionReact,
		Text:   "no",
	})
	if offRes.OK {
		t.Fatalf("expected ExecuteBotAction to fail when disconnected")
	}
}
