package driver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"gopkg.in/yaml.v3"
)

type fakeDesktopLS struct {
	mu           sync.Mutex
	nextSeq      int
	archivedIDs  map[string]bool
	missingIDs   map[string]bool
	createCalls  int
	getCalls     int
	updateCalls  int
	lastHeaders  http.Header
	lastCreate   map[string]any
	lastUpdate   map[string]any
}

func (f *fakeDesktopLS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastHeaders = r.Header.Clone()

	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/product.v1.ConversationService/CreateConversation":
		f.createCalls++
		f.nextSeq++
		id := "conv-mgr-" + string(rune('0'+f.nextSeq))
		f.lastCreate = body
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversation": map[string]any{"id": id},
		})
	case "/product.v1.ConversationService/GetConversation":
		f.getCalls++
		cid, _ := body["conversationId"].(string)
		if f.missingIDs[cid] {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": cid,
			"annotations": map[string]any{
				"archived": f.archivedIDs[cid],
			},
			"state": map[string]any{
				"runState": "RUN_STATE_RUNNING",
			},
		})
	case "/product.v1.ConversationService/UpdateConversation":
		f.updateCalls++
		f.lastUpdate = body
		_ = json.NewEncoder(w).Encode(map[string]any{"id": body["conversationId"]})
	default:
		http.NotFound(w, r)
	}
}

func TestAGYDesktopAsyncCreateInjectAndRecreate(t *testing.T) {
	tmp := t.TempDir()
	agentAPICallFile := filepath.Join(tmp, "agentapi_calls.txt")
	mockAgentAPI := filepath.Join(tmp, "mock-agentapi.sh")
	if err := os.WriteFile(mockAgentAPI, []byte(`#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> `+agentAPICallFile+`
`), 0o755); err != nil {
		t.Fatal(err)
	}

	ls := &fakeDesktopLS{
		archivedIDs: make(map[string]bool),
		missingIDs:  make(map[string]bool),
	}
	srv := httptest.NewServer(ls)
	defer srv.Close()

	lsAddr := strings.TrimPrefix(srv.URL, "http://")
	var optsNode yaml.Node
	optsYAML := `
project_id: proj-apple-1
model: flash
manager_title: "[飞书管理者]"
agentapi_bin: ` + mockAgentAPI + `
ls_address: ` + lsAddr + `
csrf_token: csrf-secret-xyz
pin_manager: true
`
	if err := yaml.Unmarshal([]byte(optsYAML), &optsNode); err != nil {
		t.Fatal(err)
	}

	drv, err := Build(BuildContext{
		AgentID: "agy-desktop",
		Config: config.AgentConfig{
			Driver:  DriverAGYDesktop,
			Options: optsNode,
		},
	})
	if err != nil {
		t.Fatalf("Build agy_desktop failed: %v", err)
	}
	if !drv.Capabilities().SupportsLiveInject {
		t.Fatalf("expected agy_desktop SupportsLiveInject=true")
	}
	if chk := drv.Check(context.Background()); !chk.OK {
		t.Fatalf("expected Check OK, got %+v", chk)
	}

	// Turn 1: No prior manager conversation -> CreateConversation + UpdateConversation(pinned=true), immediate DISPATCHED.
	start := time.Now()
	var streamed []model.TaskEvent
	res1, err := drv.Run(context.Background(), model.DispatchTask{
		TaskID:  "t1",
		TraceID: "FS-000001",
		BotID:   "default",
		AgentID: "agy-desktop",
		Prompt:  "first incoming task",
	}, func(ev model.TaskEvent) {
		streamed = append(streamed, ev)
	})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("expected async Turn 1 to return immediately without polling, took %s", time.Since(start))
	}
	if res1.ConversationID != "conv-mgr-1" || res1.Status != "DISPATCHED" {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}
	if len(streamed) != 1 || streamed[0].Type != model.TaskEventSession || streamed[0].ConversationID != "conv-mgr-1" {
		t.Fatalf("expected immediate TaskEventSession, got %+v", streamed)
	}
	if ls.createCalls != 1 || ls.updateCalls != 1 {
		t.Fatalf("expected 1 create & 1 pin update, got create=%d update=%d", ls.createCalls, ls.updateCalls)
	}
	if ls.lastHeaders.Get("Connect-Protocol-Version") != "1" || ls.lastHeaders.Get("x-antigravity-csrf-token") != "csrf-secret-xyz" {
		t.Fatalf("missing Connect headers: %+v", ls.lastHeaders)
	}
	if ls.lastCreate["title"] != "[飞书管理者]" || ls.lastCreate["projectId"] != "proj-apple-1" {
		t.Fatalf("unexpected CreateConversation payload: %+v", ls.lastCreate)
	}

	// Turn 2: Active manager conversation -> agentapi send-message directly even though LS reports RUNNING.
	res2, err := drv.Run(context.Background(), model.DispatchTask{
		TaskID:         "t2",
		TraceID:        "FS-000002",
		AgentID:        "agy-desktop",
		ConversationID: "conv-mgr-1",
		Prompt:         "second task while running",
	}, nil)
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if res2.ConversationID != "conv-mgr-1" || res2.Status != "DISPATCHED" {
		t.Fatalf("unexpected Turn 2 result: %+v", res2)
	}
	rawCalls, err := os.ReadFile(agentAPICallFile)
	if err != nil || !strings.Contains(string(rawCalls), "send-message --title FS-000002 conv-mgr-1") {
		t.Fatalf("expected agentapi send-message call, got %q err=%v", string(rawCalls), err)
	}

	// Turn 3: Prior manager conversation archived -> auto-recreate new manager conversation with recovery notice.
	ls.mu.Lock()
	ls.archivedIDs["conv-mgr-1"] = true
	ls.mu.Unlock()

	res3, err := drv.Run(context.Background(), model.DispatchTask{
		TaskID:         "t3",
		TraceID:        "FS-000003",
		AgentID:        "agy-desktop",
		ConversationID: "conv-mgr-1",
		Prompt:         "third task after archive",
	}, nil)
	if err != nil {
		t.Fatalf("Turn 3 failed: %v", err)
	}
	if res3.ConversationID != "conv-mgr-2" || ls.createCalls != 2 {
		t.Fatalf("expected recreation conv-mgr-2, got %+v createCalls=%d", res3, ls.createCalls)
	}
	promptArr, _ := ls.lastCreate["prompt"].([]any)
	promptText, _ := promptArr[0].(map[string]any)["text"].(string)
	if !strings.Contains(promptText, "state/workers.json") {
		t.Fatalf("expected recovery hint in recreated manager prompt, got %q", promptText)
	}

	// Turn 4: Prior manager conversation returns 404 -> auto-recreate new manager conversation.
	ls.mu.Lock()
	ls.missingIDs["conv-mgr-2"] = true
	ls.mu.Unlock()

	res4, err := drv.Run(context.Background(), model.DispatchTask{
		TaskID:         "t4",
		TraceID:        "FS-000004",
		AgentID:        "agy-desktop",
		ConversationID: "conv-mgr-2",
		Prompt:         "fourth task after 404",
	}, nil)
	if err != nil {
		t.Fatalf("Turn 4 failed: %v", err)
	}
	if res4.ConversationID != "conv-mgr-3" || ls.createCalls != 3 {
		t.Fatalf("expected recreation conv-mgr-3, got %+v createCalls=%d", res4, ls.createCalls)
	}
}

func TestAGYDesktopValidationError(t *testing.T) {
	var badNode yaml.Node
	_ = yaml.Unmarshal([]byte("environment_id: env-1\n"), &badNode)
	if _, err := Build(BuildContext{
		AgentID: "bad-desk",
		Config:  config.AgentConfig{Driver: DriverAGYDesktop, Options: badNode},
	}); err == nil {
		t.Fatalf("expected error when environment_id is set without project_id")
	}
}
