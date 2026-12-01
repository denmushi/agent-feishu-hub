package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const (
	DriverAGYDesktop    = "agy_desktop"
	defaultManagerTitle = "[飞书管理者]"
)

// AGYDesktopOptions configures the async Antigravity Desktop App manager session adapter.
type AGYDesktopOptions struct {
	ProjectID     string `yaml:"project_id"`
	EnvironmentID string `yaml:"environment_id"`
	Model         string `yaml:"model"`
	ManagerTitle  string `yaml:"manager_title"`
	AgentAPIBin   string `yaml:"agentapi_bin"`
	LSAddress     string `yaml:"ls_address"`
	CSRFToken     string `yaml:"csrf_token"`
	PinManager    *bool  `yaml:"pin_manager"`
}

// AGYDesktopDriver asynchronously dispatches incoming Feishu requests into a single persistent
// manager conversation inside the local Antigravity Desktop App via ConversationService & agentapi.
type AGYDesktopDriver struct {
	opts       AGYDesktopOptions
	pinManager bool
	httpClient *http.Client
}

func init() {
	Register(DriverAGYDesktop, buildAGYDesktopDriver)
}

func buildAGYDesktopDriver(ctx BuildContext) (Driver, error) {
	var opts AGYDesktopOptions
	if err := DecodeOptions(ctx.Config.Options, &opts); err != nil {
		return nil, fmt.Errorf("agent %q: %w", ctx.AgentID, err)
	}
	if opts.EnvironmentID != "" && opts.ProjectID == "" {
		return nil, fmt.Errorf("agent %q: agy_desktop environment_id requires project_id", ctx.AgentID)
	}
	if strings.TrimSpace(opts.ManagerTitle) == "" {
		opts.ManagerTitle = defaultManagerTitle
	}
	if strings.TrimSpace(opts.AgentAPIBin) == "" {
		opts.AgentAPIBin = "agentapi"
	} else if strings.ContainsRune(opts.AgentAPIBin, filepath.Separator) || strings.HasPrefix(opts.AgentAPIBin, "~/") {
		opts.AgentAPIBin = config.ResolvePath(ctx.BaseDir, opts.AgentAPIBin)
	}

	pinManager := true
	if opts.PinManager != nil {
		pinManager = *opts.PinManager
	}

	return &AGYDesktopDriver{
		opts:       opts,
		pinManager: pinManager,
		httpClient: &http.Client{Timeout: 20 * time.Second},
	}, nil
}

func (d *AGYDesktopDriver) Name() string {
	return DriverAGYDesktop
}

func (d *AGYDesktopDriver) Capabilities() Capabilities {
	return Capabilities{SupportsLiveInject: true}
}

// Check verifies local Antigravity Desktop readiness (agentapi and Sidecar LS env).
func (d *AGYDesktopDriver) Check(_ context.Context) CheckResult {
	bin, err := d.resolveAgentAPI()
	if err != nil {
		return CheckResult{
			OK:      false,
			Summary: fmt.Sprintf("未检测到 agentapi (%v)", err),
			Hint:    "请确认本机已安装并运行过 Antigravity 桌面版（默认位于 ~/.gemini/antigravity/bin/agentapi）",
		}
	}
	addr, token, lerr := d.resolveLS()
	if lerr != nil {
		return CheckResult{
			OK:      true,
			Summary: fmt.Sprintf("agentapi=%s project=%q (等待 Sidecar 运行环境)", bin, d.opts.ProjectID),
			Hint:    "提示: 当前终端未检测到 ANTIGRAVITY_LS_ADDRESS / ANTIGRAVITY_CSRF_TOKEN；作为桌面版 Sidecar 启动时将自动注入。",
		}
	}
	return CheckResult{
		OK:      true,
		Summary: fmt.Sprintf("agentapi=%s ls=%s project=%q", bin, addr, d.opts.ProjectID),
		Hint:    fmt.Sprintf("已检测到桌面版 Language Server（token len=%d）", len(token)),
	}
}

func (d *AGYDesktopDriver) resolveLS() (string, string, error) {
	addr := strings.TrimSpace(d.opts.LSAddress)
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS"))
	}
	addr = strings.TrimPrefix(addr, "http://")
	addr = strings.TrimPrefix(addr, "https://")
	addr = strings.TrimRight(addr, "/")

	token := strings.TrimSpace(d.opts.CSRFToken)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("ANTIGRAVITY_CSRF_TOKEN"))
	}
	if addr == "" || token == "" {
		return "", "", errors.New("missing ANTIGRAVITY_LS_ADDRESS or ANTIGRAVITY_CSRF_TOKEN (run as an Antigravity Desktop sidecar or set options.ls_address / options.csrf_token)")
	}
	return addr, token, nil
}

func (d *AGYDesktopDriver) resolveAgentAPI() (string, error) {
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".gemini", "antigravity", "bin", "agentapi"))
	}
	return resolveExecutable(d.opts.AgentAPIBin, "agentapi", candidates)
}

// Run asynchronously injects the prompt into the persistent manager conversation (creating/pinning it
// if missing or archived) and returns immediately with Status="DISPATCHED".
func (d *AGYDesktopDriver) Run(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	lsAddr, csrfToken, err := d.resolveLS()
	if err != nil {
		return model.TaskEvent{}, err
	}

	started := time.Now()
	convID := strings.TrimSpace(task.ConversationID)
	recreated := false

	if convID != "" {
		usable, inspectErr := d.inspectConversation(ctx, lsAddr, csrfToken, convID)
		if inspectErr != nil {
			return model.TaskEvent{}, inspectErr
		}
		if !usable {
			convID = ""
			recreated = true
		}
	}

	if convID != "" {
		if onEvent != nil {
			onEvent(model.TaskEvent{
				Type:           model.TaskEventSession,
				TaskID:         task.TaskID,
				ConversationID: convID,
			})
		}
		if err := d.sendViaAgentAPI(ctx, lsAddr, csrfToken, convID, task); err != nil {
			return model.TaskEvent{
				Type:           model.TaskEventError,
				TaskID:         task.TaskID,
				ConversationID: convID,
				Status:         "ERROR",
				Error:          err.Error(),
			}, err
		}
		return model.TaskEvent{
			Type:           model.TaskEventResult,
			TaskID:         task.TaskID,
			ConversationID: convID,
			Status:         "DISPATCHED",
			DurationSec:    time.Since(started).Seconds(),
		}, nil
	}

	bootstrapPrompt := task.Prompt
	if recreated {
		bootstrapPrompt = "[系统提示] 原管理者会话已删除、失效或被归档，当前为自动重建的新管理者会话。请先读取 state/workers.json 并调用 ConversationService/ListConversations 核对现有 Worker 会话及状态。\n\n" + task.Prompt
	}
	convID, err = d.createManagerConversation(ctx, lsAddr, csrfToken, task, bootstrapPrompt)
	if err != nil {
		return model.TaskEvent{}, err
	}
	if d.pinManager {
		_ = d.pinConversation(ctx, lsAddr, csrfToken, convID)
	}
	if onEvent != nil {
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
	}, nil
}

type lsAPIError struct {
	statusCode int
	message    string
}

func (e *lsAPIError) Error() string {
	return e.message
}

func (d *AGYDesktopDriver) callConversationService(ctx context.Context, lsAddr, csrfToken, method string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("http://%s/product.v1.ConversationService/%s", lsAddr, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-antigravity-csrf-token", csrfToken)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("ConversationService/%s: %w", method, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return fmt.Errorf("read ConversationService/%s response: %w", method, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &lsAPIError{
			statusCode: resp.StatusCode,
			message:    fmt.Sprintf("ConversationService/%s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(raw))),
		}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode ConversationService/%s response: %w", method, err)
		}
	}
	return nil
}

type conversationRecord struct {
	ID          string `json:"id"`
	Annotations struct {
		Archived bool `json:"archived"`
	} `json:"annotations"`
	Conversation *struct {
		ID          string `json:"id"`
		Annotations struct {
			Archived bool `json:"archived"`
		} `json:"annotations"`
	} `json:"conversation"`
}

// inspectConversation returns usable=false if the conversation no longer exists or has been archived.
func (d *AGYDesktopDriver) inspectConversation(ctx context.Context, lsAddr, csrfToken, convID string) (bool, error) {
	var resp conversationRecord
	err := d.callConversationService(ctx, lsAddr, csrfToken, "GetConversation", map[string]string{
		"conversationId": convID,
	}, &resp)
	if err != nil {
		var apiErr *lsAPIError
		if errors.As(err, &apiErr) {
			return false, nil
		}
		return false, err
	}
	if resp.Conversation != nil {
		if resp.Conversation.ID == "" || resp.Conversation.Annotations.Archived {
			return false, nil
		}
		return true, nil
	}
	if resp.ID == "" || resp.Annotations.Archived {
		return false, nil
	}
	return true, nil
}

func (d *AGYDesktopDriver) createManagerConversation(ctx context.Context, lsAddr, csrfToken string, task model.DispatchTask, promptText string) (string, error) {
	reqBody := map[string]any{
		"title":  d.opts.ManagerTitle,
		"tags":   buildManagerTags(task),
		"prompt": []map[string]string{{"text": promptText}},
	}
	if d.opts.ProjectID != "" {
		reqBody["projectId"] = d.opts.ProjectID
		if d.opts.EnvironmentID != "" {
			reqBody["environmentId"] = d.opts.EnvironmentID
		}
	}
	if d.opts.Model != "" {
		reqBody["model"] = d.opts.Model
	}

	var resp struct {
		Conversation struct {
			ID string `json:"id"`
		} `json:"conversation"`
	}
	if err := d.callConversationService(ctx, lsAddr, csrfToken, "CreateConversation", reqBody, &resp); err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.Conversation.ID) == "" {
		return "", errors.New("ConversationService/CreateConversation returned empty conversation.id")
	}
	return resp.Conversation.ID, nil
}

func (d *AGYDesktopDriver) pinConversation(ctx context.Context, lsAddr, csrfToken, convID string) error {
	return d.callConversationService(ctx, lsAddr, csrfToken, "UpdateConversation", map[string]any{
		"conversationId": convID,
		"annotations": map[string]any{
			"pinned": true,
		},
	}, nil)
}

func (d *AGYDesktopDriver) sendViaAgentAPI(ctx context.Context, lsAddr, csrfToken, convID string, task model.DispatchTask) error {
	bin, err := d.resolveAgentAPI()
	if err != nil {
		return err
	}
	args := []string{"send-message"}
	if task.TraceID != "" {
		args = append(args, "--title", task.TraceID)
	}
	args = append(args, convID, task.Prompt)

	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, bin, args...)
	cmd.Env = mergeEnv(os.Environ(), map[string]string{
		"ANTIGRAVITY_LS_ADDRESS":  lsAddr,
		"ANTIGRAVITY_CSRF_TOKEN": csrfToken,
	})
	var stderr tailBuffer
	stderr.limit = maxStderrBytes
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("agentapi send-message: %w (%s)", err, msg)
		}
		return fmt.Errorf("agentapi send-message: %w", err)
	}
	return nil
}

func buildManagerTags(task model.DispatchTask) []string {
	tags := []string{"feishu", "feishu-manager"}
	if task.AgentID != "" {
		tags = append(tags, "agent:"+task.AgentID)
	}
	if task.BotID != "" {
		tags = append(tags, "bot:"+task.BotID)
	}
	return tags
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
