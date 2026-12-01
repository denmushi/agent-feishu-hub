package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"gopkg.in/yaml.v3"
)

func writeFakeAGYScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-agy.sh")
	script := "#!/usr/bin/env bash\nset -euo pipefail\n" + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAGYDriverAsyncDispatchDoesNotBlockAndContinues(t *testing.T) {
	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "args.txt")
	markerFile := filepath.Join(tmp, "finished.txt")

	// Emits init immediately, then continues running in background for 800ms before writing markerFile.
	bin := writeFakeAGYScript(t, `
printf '%s\n' "$@" > `+argsFile+`
echo '{"event":"init","conversation_id":"conv-1001","init":{"cwd":"/tmp","tools":["run_command"]}}'
sleep 0.8
echo "done" > `+markerFile+`
echo '{"event":"result","result":{"conversation_id":"conv-1001","status":"SUCCESS","response":"Final AGY Answer"}}'
`)

	drv := NewAGYDriver(config.AGYConfig{
		Binary:  bin,
		Model:   "flash",
		Effort:  "high",
		Mode:    "auto",
		AddDirs: []string{"/tmp"},
		Sandbox: true,
	})

	dispatchCtx, cancelDispatch := context.WithCancel(context.Background())
	var events []model.TaskEvent
	start := time.Now()
	res, err := drv.Run(dispatchCtx, model.DispatchTask{
		TaskID:         "task-1",
		Prompt:         "check repo",
		ConversationID: "conv-prev",
		TimeoutSec:     120,
	}, func(ev model.TaskEvent) {
		events = append(events, ev)
	})
	cancelDispatch() // Simulate executor defer cancel() right after Dispatch returns.
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if time.Since(start) > 600*time.Millisecond {
		t.Fatalf("expected async handoff before child sleeps, took %s", time.Since(start))
	}
	if _, serr := os.Stat(markerFile); serr == nil {
		t.Fatalf("expected Run to return before detached child finished")
	}
	if res.Status != "DISPATCHED" || res.ConversationID != "conv-1001" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(events) != 1 || events[0].Type != model.TaskEventSession || events[0].ConversationID != "conv-1001" {
		t.Fatalf("expected TaskEventSession, got %+v", events)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	joined := string(rawArgs)
	for _, want := range []string{"-p", "check repo", "--output-format", "stream-json", "--conversation", "conv-prev", "--model", "flash", "--effort", "high", "--mode", "auto", "--sandbox", "--print-timeout", "120s", "--add-dir", "/tmp"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing arg %q in %q", want, joined)
		}
	}

	// Verify detached child completes naturally instead of being killed by cancelDispatch().
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(markerFile); err == nil && strings.TrimSpace(string(b)) == "done" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("detached agy subprocess did not finish after Run returned")
}

func TestAGYDriverErrorAndPreInitCancellation(t *testing.T) {
	errBin := writeFakeAGYScript(t, `
echo "invalid model xyz" >&2
echo '{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","error":"bad model"}}'
exit 1
`)
	drv := NewAGYDriver(config.AGYConfig{Binary: errBin})
	_, err := drv.Run(context.Background(), model.DispatchTask{TaskID: "t2", Prompt: "hi"}, nil)
	if err == nil || !strings.Contains(err.Error(), "bad model") {
		t.Fatalf("expected error containing bad model, got %v", err)
	}

	// Verify SIGINT cancellation works promptly if child hangs before emitting init.
	hangBin := writeFakeAGYScript(t, `
trap 'exit 130' INT
sleep 30
`)
	hangDrv := NewAGYDriver(config.AGYConfig{Binary: hangBin})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = hangDrv.Run(ctx, model.DispatchTask{TaskID: "t3", Prompt: "slow"}, nil)
	if err == nil {
		t.Fatalf("expected cancellation error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("cancellation took too long: %s", time.Since(start))
	}
}

func TestResolveBinaryFallbackHomeLocalBin(t *testing.T) {
	tmpHome := t.TempDir()
	localBin := filepath.Join(tmpHome, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	agyPath := filepath.Join(localBin, "agy")
	if err := os.WriteFile(agyPath, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)
	t.Setenv("PATH", "/nonexistent_dir_only")

	resolved, err := ResolveBinary("agy")
	if err != nil {
		t.Fatalf("expected fallback resolve to succeed: %v", err)
	}
	if resolved != agyPath {
		t.Fatalf("expected %q, got %q", agyPath, resolved)
	}
}

func TestRegistryBuildOptionsAndCheck(t *testing.T) {
	var opts yaml.Node
	if err := yaml.Unmarshal([]byte("workdir: ./sub\nmode: auto\n"), &opts); err != nil {
		t.Fatal(err)
	}
	drv, err := Build(BuildContext{
		AgentID: "a1",
		BaseDir: "/tmp/root",
		Config: config.AgentConfig{
			Driver:  "agy",
			Options: opts,
		},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if drv.Name() != "agy" {
		t.Fatalf("unexpected driver name: %q", drv.Name())
	}
	agyDrv := drv.(*AGYDriver)
	if agyDrv.cfg.Workdir != "/tmp/root/sub" {
		t.Fatalf("expected resolved workdir, got %q", agyDrv.cfg.Workdir)
	}

	var badOpts yaml.Node
	_ = yaml.Unmarshal([]byte("unknown_field: 123\n"), &badOpts)
	if _, err := Build(BuildContext{
		AgentID: "a2",
		Config:  config.AgentConfig{Driver: "agy", Options: badOpts},
	}); err == nil {
		t.Fatalf("expected unknown option field to be rejected")
	}

	if _, err := Build(BuildContext{
		AgentID: "a3",
		Config:  config.AgentConfig{Driver: "nonexistent_adapter"},
	}); err == nil {
		t.Fatalf("expected unknown driver error")
	}
}
