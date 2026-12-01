package localapi

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/model"
)

func TestLocalAPIServerAuthRuntimeDiscoveryAndAction(t *testing.T) {
	tmp := t.TempDir()
	tokenFile := filepath.Join(tmp, "local_api.token")
	runtimeFile := filepath.Join(tmp, "runtime.json")

	srv, err := NewServer(ServerConfig{
		Listen:      "127.0.0.1:0",
		TokenFile:   tokenFile,
		RuntimeFile: runtimeFile,
		Mode:        "standalone",
		Handler: func(_ context.Context, req model.BotActionRequest) model.BotActionResult {
			if req.Action == model.BotActionSendUser && req.Text == "fail-me" {
				return model.BotActionResult{OK: false, Error: "simulated error"}
			}
			return model.BotActionResult{
				ActionID:  req.ActionID,
				OK:        true,
				BotID:     "default",
				MessageID: "om_local_123",
			}
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- srv.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	select {
	case <-srv.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for localapi server ready")
	}

	// Verify unauthorized & forbidden rejections.
	resp401, err := http.Post(srv.APIURL()+"/v1/bot/action", "application/json", bytes.NewBufferString(`{"action":"react"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp401.Body.Close()
	if resp401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", resp401.StatusCode)
	}

	badReq, _ := http.NewRequest(http.MethodPost, srv.APIURL()+"/v1/bot/action", bytes.NewBufferString(`{"action":"react"}`))
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	resp403, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp403.Body.Close()
	if resp403.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong token, got %d", resp403.StatusCode)
	}

	// Verify token file & runtime.json permissions and auto-discovery client.
	if info, err := os.Stat(tokenFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 token file, err=%v mode=%v", err, info.Mode())
	}
	t.Setenv("AGENT_FEISHU_HUB_RUNTIME", runtimeFile)
	client, err := NewClient(ClientOptions{})
	if err != nil {
		t.Fatalf("NewClient auto-discovery failed: %v", err)
	}

	res, err := client.Execute(context.Background(), model.BotActionRequest{
		ActionID: "act-1",
		Action:   model.BotActionSendUser,
		Target:   "owner",
		TraceID:  "FS-000001",
		WorkerID: "w-1",
		Text:     "hello owner",
	})
	if err != nil || !res.OK || res.MessageID != "om_local_123" {
		t.Fatalf("unexpected Execute success result: %+v err=%v", res, err)
	}

	if _, err := client.Execute(context.Background(), model.BotActionRequest{
		Action: model.BotActionSendUser,
		Text:   "fail-me",
	}); err == nil || !strings.Contains(err.Error(), "simulated error") {
		t.Fatalf("expected propagated action error, got %v", err)
	}
}
