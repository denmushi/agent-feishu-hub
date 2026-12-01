package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const (
	agyInstallHint     = "curl -fsSL https://antigravity.google/cli/install.sh | bash"
	maxStderrBytes     = 16 * 1024
	interruptGrace     = 5 * time.Second
	defaultInitTimeout = 5 * time.Second
)

// AGYDriver asynchronously spawns Antigravity CLI (`agy`) in stream-json mode and returns as soon
// as the session is initialized or startup grace passes, while continuing to drain child output.
type AGYDriver struct {
	cfg         config.AGYConfig
	initTimeout time.Duration
}

func init() {
	Register(config.DriverAGY, buildAGYDriver)
}

func buildAGYDriver(ctx BuildContext) (Driver, error) {
	var cfg config.AGYConfig
	if !ctx.Config.Options.IsZero() {
		if err := DecodeOptions(ctx.Config.Options, &cfg); err != nil {
			return nil, fmt.Errorf("agent %q: %w", ctx.AgentID, err)
		}
	} else {
		cfg = ctx.Config.AGY
	}
	if cfg.Binary == "" {
		cfg.Binary = "agy"
	}
	switch cfg.Mode {
	case "", "auto", "accept-edits", "plan":
	default:
		return nil, fmt.Errorf("agent %q has invalid agy mode %q", ctx.AgentID, cfg.Mode)
	}
	if cfg.Workdir != "" {
		cfg.Workdir = config.ResolvePath(ctx.BaseDir, cfg.Workdir)
	}
	if len(cfg.AddDirs) > 0 {
		dirs := make([]string, 0, len(cfg.AddDirs))
		for _, d := range cfg.AddDirs {
			d = strings.TrimSpace(d)
			if d != "" {
				dirs = append(dirs, config.ResolvePath(ctx.BaseDir, d))
			}
		}
		cfg.AddDirs = dirs
	}
	if cfg.ResumeSessions == nil {
		v := ctx.Config.EffectiveResumeSessions()
		cfg.ResumeSessions = &v
	}
	return NewAGYDriver(cfg), nil
}

// NewAGYDriver constructs an async driver bound to an agent's AGY configuration.
func NewAGYDriver(cfg config.AGYConfig) *AGYDriver {
	return &AGYDriver{
		cfg:         cfg,
		initTimeout: defaultInitTimeout,
	}
}

func (d *AGYDriver) Name() string {
	return config.DriverAGY
}

func (d *AGYDriver) Capabilities() Capabilities {
	return Capabilities{SupportsLiveInject: false}
}

// Check verifies whether the configured agy CLI binary is available on this machine.
func (d *AGYDriver) Check(_ context.Context) CheckResult {
	binPath, err := ResolveBinary(d.cfg.Binary)
	if err != nil {
		return CheckResult{
			OK:      false,
			Summary: fmt.Sprintf("未检测到可用 %q (%v)", d.cfg.Binary, err),
			Hint:    "安装引导: " + agyInstallHint,
		}
	}
	return CheckResult{
		OK:      true,
		Summary: fmt.Sprintf("binary=%s workdir=%q", binPath, d.cfg.Workdir),
	}
}

// ResolveBinary finds the agy CLI executable, checking common installation paths such as ~/.local/bin/agy.
func ResolveBinary(binary string) (string, error) {
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "agy"))
	}
	candidates = append(candidates, "/opt/homebrew/bin/agy", "/usr/local/bin/agy")
	found, err := resolveExecutable(binary, "agy", candidates)
	if err != nil {
		return "", fmt.Errorf("%w (install via: %s)", err, agyInstallHint)
	}
	return found, nil
}

func buildAGYArgs(task model.DispatchTask, cfg config.AGYConfig) []string {
	args := []string{
		"-p", task.Prompt,
		"--output-format", "stream-json",
	}
	if cfg.ShouldResumeSessions() && strings.TrimSpace(task.ConversationID) != "" {
		args = append(args, "--conversation", strings.TrimSpace(task.ConversationID))
	}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if cfg.Effort != "" {
		args = append(args, "--effort", cfg.Effort)
	}
	if cfg.Agent != "" {
		args = append(args, "--agent", cfg.Agent)
	}
	if cfg.Mode != "" {
		args = append(args, "--mode", cfg.Mode)
	}
	if cfg.Project != "" {
		args = append(args, "--project", cfg.Project)
	}
	if cfg.Sandbox {
		args = append(args, "--sandbox")
	}
	if cfg.DangerouslySkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if task.TimeoutSec > 0 {
		args = append(args, "--print-timeout", fmt.Sprintf("%ds", task.TimeoutSec))
	}
	for _, dir := range cfg.AddDirs {
		if dir != "" {
			args = append(args, "--add-dir", dir)
		}
	}
	args = append(args, cfg.ExtraArgs...)
	return args
}

type agyProcOutcome struct {
	sessionID string
	err       error
}

// Run spawns `agy` asynchronously: it waits only briefly for startup/init conversation_id
// (or an immediate failure), emits TaskEventSession, and returns Status="DISPATCHED" while
// continuing to drain the child's stdout/stderr until exit.
func (d *AGYDriver) Run(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	binPath, err := ResolveBinary(d.cfg.Binary)
	if err != nil {
		return model.TaskEvent{}, err
	}

	args := buildAGYArgs(task, d.cfg)
	cmd := exec.Command(binPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if d.cfg.Workdir != "" {
		cmd.Dir = d.cfg.Workdir
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return model.TaskEvent{}, fmt.Errorf("agy stdout pipe: %w", err)
	}
	var stderrBuf tailBuffer
	stderrBuf.limit = maxStderrBytes
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return model.TaskEvent{}, fmt.Errorf("start agy: %w", err)
	}

	started := time.Now()
	var handedOff atomic.Bool
	handoffDone := make(chan struct{})
	sessionCh := make(chan string, 1)
	earlyErrCh := make(chan error, 1)
	procExited := make(chan agyProcOutcome, 1)

	markHandedOff := func() {
		if handedOff.CompareAndSwap(false, true) {
			close(handoffDone)
		}
	}

	// Cancel only kills the process group if ctx expires BEFORE async handoff finishes.
	go func() {
		select {
		case <-ctx.Done():
			if handedOff.Load() {
				return
			}
			if cmd.Process != nil {
				pid := cmd.Process.Pid
				_ = syscall.Kill(-pid, syscall.SIGINT)
				timer := time.NewTimer(interruptGrace)
				defer timer.Stop()
				select {
				case <-procExited:
				case <-handoffDone:
				case <-timer.C:
					if !handedOff.Load() {
						_ = syscall.Kill(-pid, syscall.SIGKILL)
					}
				}
			}
		case <-handoffDone:
		case <-procExited:
		}
	}()

	// Background pump keeps draining stdout until EOF and reaps cmd via cmd.Wait().
	go func() {
		var (
			sessionID   string
			sentSession bool
			earlyErr    error
			parseErr    error
		)
		notifySession := func(id string) {
			if id == "" {
				return
			}
			if sessionID == "" {
				sessionID = id
			}
			if !sentSession {
				sentSession = true
				select {
				case sessionCh <- id:
				default:
				}
			}
		}

		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			lineBytes, readErr := reader.ReadBytes('\n')
			line := strings.TrimSpace(string(lineBytes))
			if line != "" {
				var ev agyStreamLine
				if json.Unmarshal([]byte(line), &ev) == nil {
					switch ev.Event {
					case "init":
						notifySession(ev.ConversationID)
					case "step_update":
						if ev.StepUpdate != nil {
							notifySession(ev.StepUpdate.ConversationID)
						}
					case "result":
						if ev.Result != nil {
							notifySession(ev.Result.ConversationID)
							if ev.Result.Status != "" && ev.Result.Status != "SUCCESS" {
								msg := ev.Result.Error
								if msg == "" {
									msg = fmt.Sprintf("agy finished with status %s", ev.Result.Status)
								}
								earlyErr = errors.New(msg)
								select {
								case earlyErrCh <- earlyErr:
								default:
								}
							}
						}
					}
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					parseErr = readErr
				}
				break
			}
		}

		waitErr := cmd.Wait()
		var outErr error
		if earlyErr != nil {
			outErr = earlyErr
			if stderrStr := strings.TrimSpace(stderrBuf.String()); stderrStr != "" && !strings.Contains(outErr.Error(), stderrStr) {
				outErr = errors.New(outErr.Error() + " | stderr: " + stderrStr)
			}
		} else if parseErr != nil {
			outErr = fmt.Errorf("read agy stream: %w", parseErr)
		} else if waitErr != nil {
			outErr = fmt.Errorf("agy exited with error: %v", waitErr)
			if stderrStr := strings.TrimSpace(stderrBuf.String()); stderrStr != "" {
				outErr = errors.New(outErr.Error() + " | stderr: " + stderrStr)
			}
		}
		procExited <- agyProcOutcome{sessionID: sessionID, err: outErr}
		close(procExited)
	}()

	initWait := d.initTimeout
	if initWait <= 0 {
		initWait = defaultInitTimeout
	}
	timer := time.NewTimer(initWait)
	defer timer.Stop()

	finishDispatched := func(convID string) model.TaskEvent {
		markHandedOff()
		if convID == "" {
			convID = strings.TrimSpace(task.ConversationID)
		}
		if convID != "" && onEvent != nil {
			onEvent(model.TaskEvent{
				Type:           model.TaskEventSession,
				TaskID:         task.TaskID,
				ConversationID: convID,
			})
		}
		return model.TaskEvent{
			Type:           model.TaskEventResult,
			TaskID:         task.TaskID,
			ConversationID: convID,
			Status:         "DISPATCHED",
			DurationSec:    time.Since(started).Seconds(),
		}
	}

	select {
	case id := <-sessionCh:
		return finishDispatched(id), nil
	case err := <-earlyErrCh:
		markHandedOff()
		return model.TaskEvent{
			Type:   model.TaskEventError,
			TaskID: task.TaskID,
			Status: "ERROR",
			Error:  err.Error(),
		}, err
	case out := <-procExited:
		if out.err != nil {
			markHandedOff()
			return model.TaskEvent{
				Type:           model.TaskEventError,
				TaskID:         task.TaskID,
				ConversationID: out.sessionID,
				Status:         "ERROR",
				Error:          out.err.Error(),
			}, out.err
		}
		return finishDispatched(out.sessionID), nil
	case <-timer.C:
		// Subprocess stayed healthy beyond startup init window; treat as asynchronously dispatched.
		return finishDispatched(""), nil
	case <-ctx.Done():
		return model.TaskEvent{
			Type:   model.TaskEventError,
			TaskID: task.TaskID,
			Status: "INTERRUPTED",
			Error:  ctx.Err().Error(),
		}, ctx.Err()
	}
}

type agyStreamLine struct {
	Event          string            `json:"event"`
	ConversationID string            `json:"conversation_id"`
	StepUpdate     *agyStepUpdate    `json:"step_update"`
	Result         *agyResultPayload `json:"result"`
}

type agyStepUpdate struct {
	ConversationID string `json:"conversation_id"`
	StepIndex      int    `json:"step_index"`
	State          string `json:"state"`
	StepType       string `json:"step_type"`
	ToolName       string `json:"tool_name"`
	TextDelta      string `json:"text_delta"`
}

type agyResultPayload struct {
	ConversationID  string            `json:"conversation_id"`
	Status          string            `json:"status"`
	Response        string            `json:"response"`
	Error           string            `json:"error"`
	DurationSeconds float64           `json:"duration_seconds"`
	NumTurns        int               `json:"num_turns"`
	Usage           *model.TokenUsage `json:"usage"`
}

type tailBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > 0 && len(p) >= b.limit {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.limit:])
		return len(p), nil
	}
	if b.limit > 0 && b.buf.Len()+len(p) > b.limit {
		excess := b.buf.Len() + len(p) - b.limit
		b.buf.Next(excess)
	}
	return b.buf.Write(p)
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
