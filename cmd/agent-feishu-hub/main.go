package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/desk"
	"github.com/denmushi/agent-feishu-hub/internal/driver"
	"github.com/denmushi/agent-feishu-hub/internal/executor"
	"github.com/denmushi/agent-feishu-hub/internal/feishu"
	"github.com/denmushi/agent-feishu-hub/internal/hub"
	"github.com/denmushi/agent-feishu-hub/internal/localapi"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/denmushi/agent-feishu-hub/internal/store"
	"github.com/denmushi/agent-feishu-hub/internal/transport/ws"
)

const maxCLIInputBytes = 2 * 1024 * 1024

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "up":
		err = cmdRun(args, "")
	case "hub":
		err = cmdRun(args, config.ModeHub)
	case "agent":
		err = cmdRun(args, config.ModeAgent)
	case "check":
		err = cmdCheck(args)
	case "verify":
		err = cmdVerify(args)
	case "status":
		err = cmdStatus(args)
	case "trace":
		err = cmdTrace(args)
	case "init-desk":
		err = cmdInitDesk(args)
	case "init-secrets":
		err = cmdInitSecrets(args)
	case "send-user":
		err = cmdSendUser(args)
	case "reply-message":
		err = cmdReplyMessage(args)
	case "send-chat":
		err = cmdSendChat(args)
	case "reply-comment":
		err = cmdReplyComment(args)
	case "send-file":
		err = cmdSendFile(args)
	case "react":
		err = cmdReact(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}

	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`agent-feishu-hub - 纯异步飞书 Agent 路由服务与原子 Bot 工具（支持 standalone / hub / agent 三模式）

用法:
  服务运行与诊断:
    agent-feishu-hub up         -c <config.yaml>             按配置 mode 启动 (默认 standalone)
    agent-feishu-hub hub        -c <config.yaml>             以云端/中心 Hub 模式启动
    agent-feishu-hub agent      -c <config.yaml>             以本地 Agent 节点模式连向 Hub
    agent-feishu-hub check      -c <config.yaml>             校验配置并检查本地驱动及 local_api 设置
    agent-feishu-hub verify     -c <config.yaml>             调用飞书 bot/v3/info 验证凭据并获取 bot_open_id
    agent-feishu-hub status     -c <config.yaml>             查看本地 SQLite 请求统计与近期记录
    agent-feishu-hub trace        -c <config.yaml> <trace_id>  按 FS-xxxxxx 或 request_id 查询单条追踪 JSON
    agent-feishu-hub init-desk    [--dir ~/feishu-desk]        初始化飞书需求专属目录与 Manager/Worker 规则模板
    agent-feishu-hub init-secrets [--file ~/.config/agent-feishu-hub/secrets.env] 生成 0600 本地凭据模板（不覆盖已有密钥）

  原子 Bot 发信工具（由本地/桌面版 Agent 调用，自动发现运行中的 local_api）:
    agent-feishu-hub send-user     [--to owner|sender|ou_xxx] [--card] [--title 标题] [--template blue] [--trace FS-xxx] [--worker w1] (--text | --file | --stdin)
    agent-feishu-hub reply-message [--message-id om_xxx] [--in-thread] [--card] [--title 标题] [--trace FS-xxx] [--worker w1] (--text | --file | --stdin)
    agent-feishu-hub send-chat     --chat-id oc_xxx [--card] [--title 标题] [--trace FS-xxx] [--worker w1] (--text | --file | --stdin)
    agent-feishu-hub reply-comment [--file-type docx --file-token tok --comment-id id] [--trace FS-xxx] (--text | --file | --stdin)
    agent-feishu-hub send-file     [--to owner|sender|ou_xxx | --chat-id oc_xxx] --path <file> [--name 文件名] [--trace FS-xxx] [--worker w1]
    agent-feishu-hub react         [--message-id om_xxx | --file-type docx --file-token tok --comment-id id --reply-id rep] [--emoji OK] [--trace FS-xxx]
`)
}

func parseConfigFlag(name string, args []string) (string, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	cfgPath := fs.String("c", "config.yaml", "path to YAML config file")
	fs.StringVar(cfgPath, "config", "config.yaml", "path to YAML config file")
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}
	return *cfgPath, fs.Args(), nil
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func cmdCheck(args []string) error {
	cfgPath, _, err := parseConfigFlag("check", args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	fmt.Printf("配置校验通过: mode=%s data_dir=%s agents=%d routes=%d\n",
		cfg.Mode, cfg.DataDir, len(cfg.Agents), len(cfg.Routes))
	if cfg.LocalAPI.Disabled {
		fmt.Println("  - local_api: disabled")
	} else {
		fmt.Printf("  - local_api: listen=%s runtime_file=%s\n", cfg.LocalAPI.Listen, cfg.LocalAPI.EffectiveRuntimeFile())
	}

	ids := make([]string, 0, len(cfg.Agents))
	for id := range cfg.Agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, id := range ids {
		ag := cfg.Agents[id]
		if ag.Transport != config.TransportLocal {
			fmt.Printf("  - agent %s: transport=%s driver=%s (远端节点执行)\n", id, ag.Transport, ag.Driver)
			continue
		}
		drv, berr := driver.Build(driver.BuildContext{
			AgentID: id,
			Config:  ag,
			BaseDir: cfg.BaseDir(),
		})
		if berr != nil {
			return berr
		}
		res := drv.Check(ctx)
		if !res.OK {
			fmt.Printf("  - agent %s: [提示] driver=%s %s\n", id, ag.Driver, res.Summary)
			if res.Hint != "" {
				fmt.Printf("    %s\n", res.Hint)
			}
		} else {
			fmt.Printf("  - agent %s: transport=local driver=%s %s\n", id, ag.Driver, res.Summary)
		}
	}
	return nil
}

func cmdVerify(args []string) error {
	cfgPath, _, err := parseConfigFlag("verify", args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if cfg.Mode == config.ModeAgent {
		return errors.New("verify is only applicable in standalone or hub mode")
	}
	botID, botCfg := cfg.PrimaryBot()
	fc, err := feishu.NewSDKClient(botCfg.AppID, botCfg.ResolvedAppSecret(), botCfg.BotOpenID, newLogger(cfg.LogLevel))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	openID, name, err := fc.BotInfo(ctx)
	if err != nil {
		return err
	}
	out := map[string]string{
		"bot_id":      botID,
		"app_id":      botCfg.AppID,
		"bot_open_id": openID,
		"bot_name":    name,
	}
	enc, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(enc))
	return nil
}

func cmdStatus(args []string) error {
	cfgPath, _, err := parseConfigFlag("status", args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()

	ctx := context.Background()
	summary, err := st.Summary(ctx)
	if err != nil {
		return err
	}
	recent, err := st.ListRecentRequests(ctx, 10)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"summary": summary,
		"recent":  recent,
	}
	enc, _ := json.MarshalIndent(payload, "", "  ")
	fmt.Println(string(enc))
	return nil
}

func cmdTrace(args []string) error {
	cfgPath, rest, err := parseConfigFlag("trace", args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return errors.New("usage: agent-feishu-hub trace -c <config.yaml> <FS-xxxxxx|request_id>")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()

	rec, err := st.GetRequest(context.Background(), rest[0])
	if err != nil {
		return err
	}
	enc, _ := json.MarshalIndent(rec, "", "  ")
	fmt.Println(string(enc))
	return nil
}

func cmdInitDesk(args []string) error {
	fs := flag.NewFlagSet("init-desk", flag.ContinueOnError)
	dir := fs.String("dir", "~/feishu-desk", "target dedicated Antigravity Feishu workspace directory")
	binPath := fs.String("bin", "", "binary path rendered into workspace rules/skills (defaults to current executable)")
	force := fs.Bool("force", false, "overwrite existing customized files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resolvedBin := strings.TrimSpace(*binPath)
	if resolvedBin == "" {
		if exe, err := os.Executable(); err == nil && exe != "" && !strings.Contains(exe, "go-build") {
			if abs, aerr := filepath.Abs(exe); aerr == nil {
				resolvedBin = abs
			}
		}
	}
	res, err := desk.InitDesk(desk.InitOptions{
		Dir:     *dir,
		BinPath: resolvedBin,
		Force:   *force,
	})
	if err != nil {
		return err
	}
	enc, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(enc))
	return nil
}

type secretFieldSpec struct {
	key          string
	defaultValue string
	comment      string
	required     bool
}

func secretSpecsForMode(mode, owner string) ([]secretFieldSpec, error) {
	ownerVal := "REPLACE_WITH_OWNER_OPEN_ID"
	if owner != "" {
		ownerVal = owner
	}
	switch mode {
	case config.ModeStandalone:
		return []secretFieldSpec{
			{key: "FEISHU_APP_ID", defaultValue: "REPLACE_WITH_FEISHU_APP_ID", comment: "飞书自建应用的 App ID（以 cli_ 开头）", required: true},
			{key: "FEISHU_APP_SECRET", defaultValue: "REPLACE_WITH_FEISHU_APP_SECRET", comment: "飞书自建应用的 App Secret（请保密，切勿发进聊天窗口）", required: true},
			{key: "FEISHU_OWNER_OPEN_ID", defaultValue: ownerVal, comment: "本人飞书 Open ID（以 ou_ 开头，Hub 入口仅放行此账号）", required: true},
		}, nil
	case config.ModeAgent:
		return []secretFieldSpec{
			{key: "HUB_NODE_TOKEN", defaultValue: "REPLACE_WITH_HUB_NODE_TOKEN", comment: "与中心 Hub server.agent_tokens 中对应的节点认证口令", required: true},
		}, nil
	case config.ModeHub:
		return []secretFieldSpec{
			{key: "FEISHU_APP_ID", defaultValue: "REPLACE_WITH_FEISHU_APP_ID", comment: "飞书自建应用的 App ID（以 cli_ 开头）", required: true},
			{key: "FEISHU_APP_SECRET", defaultValue: "REPLACE_WITH_FEISHU_APP_SECRET", comment: "飞书自建应用的 App Secret", required: true},
			{key: "FEISHU_OWNER_OPEN_ID", defaultValue: ownerVal, comment: "本人飞书 Open ID（以 ou_ 开头）", required: true},
			{key: "NODE_A_TOKEN", defaultValue: "REPLACE_WITH_NODE_A_TOKEN", comment: "远端节点 workstation-a 的访问口令", required: true},
		}, nil
	default:
		return nil, fmt.Errorf("invalid --mode %q (expected standalone, agent, or hub)", mode)
	}
}

func renderSecretsTemplate(mode string, specs []secretFieldSpec, values map[string]string) string {
	var sb strings.Builder
	sb.WriteString("# agent-feishu-hub 本地凭据文件（权限 0600，切勿提交到仓库或发进聊天窗口）\n")
	sb.WriteString(fmt.Sprintf("# 运行模式: %s | 也可直接运行仓库中的 scripts/setup-secrets.sh 无回显交互录入\n\n", mode))
	for _, spec := range specs {
		sb.WriteString(fmt.Sprintf("# %s\n", spec.comment))
		val := spec.defaultValue
		if existing, ok := values[spec.key]; ok && strings.TrimSpace(existing) != "" {
			val = strings.TrimSpace(existing)
		}
		sb.WriteString(fmt.Sprintf("%s=%s\n\n", spec.key, val))
	}
	return sb.String()
}

func isUnsetOrPlaceholder(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.HasPrefix(strings.ToUpper(v), "REPLACE_WITH_")
}

func cmdInitSecrets(args []string) error {
	fs := flag.NewFlagSet("init-secrets", flag.ContinueOnError)
	fileFlag := fs.String("file", "~/.config/agent-feishu-hub/secrets.env", "target secrets env file path")
	modeFlag := fs.String("mode", config.ModeStandalone, "config mode: standalone | agent | hub")
	ownerFlag := fs.String("owner", "", "optional pre-filled FEISHU_OWNER_OPEN_ID (ou_...)")
	force := fs.Bool("force", false, "overwrite existing secrets file with a clean template")
	if err := fs.Parse(args); err != nil {
		return err
	}

	owner := strings.TrimSpace(*ownerFlag)
	if owner != "" && !strings.HasPrefix(owner, "ou_") {
		return fmt.Errorf("invalid --owner %q: expected ou_ prefix", owner)
	}
	mode := strings.ToLower(strings.TrimSpace(*modeFlag))
	specs, err := secretSpecsForMode(mode, owner)
	if err != nil {
		return err
	}

	target := config.ResolvePath("", strings.TrimSpace(*fileFlag))
	if target == "" {
		return errors.New("--file path is required")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("create secrets parent dir: %w", err)
	}

	status := "created"
	existingVals := make(map[string]string)
	_, statErr := os.Stat(target)
	exists := statErr == nil

	if !exists || *force {
		if exists && *force {
			status = "reset"
		}
		for _, s := range specs {
			existingVals[s.key] = s.defaultValue
		}
		content := renderSecretsTemplate(mode, specs, existingVals)
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			return fmt.Errorf("write secrets file: %w", err)
		}
		_ = os.Chmod(target, 0o600)
	} else {
		status = "preserved"
		loaded, perr := config.ParseEnvFile(target)
		if perr != nil {
			return fmt.Errorf("read existing secrets file %q: %w", target, perr)
		}
		existingVals = loaded

		rawBytes, rerr := os.ReadFile(target)
		if rerr != nil {
			return fmt.Errorf("read existing secrets file: %w", rerr)
		}
		updatedText := string(rawBytes)
		changed := false

		// Pre-fill FEISHU_OWNER_OPEN_ID if user passed --owner and existing value is still unset/placeholder.
		if owner != "" && isUnsetOrPlaceholder(existingVals["FEISHU_OWNER_OPEN_ID"]) {
			if oldVal, ok := existingVals["FEISHU_OWNER_OPEN_ID"]; ok {
				lines := strings.Split(updatedText, "\n")
				for i, line := range lines {
					k, _, hasEq := strings.Cut(strings.TrimSpace(line), "=")
					if hasEq && strings.TrimSpace(k) == "FEISHU_OWNER_OPEN_ID" {
						lines[i] = "FEISHU_OWNER_OPEN_ID=" + owner
						changed = true
						break
					}
				}
				if changed {
					updatedText = strings.Join(lines, "\n")
				} else if oldVal == "" {
					existingVals["FEISHU_OWNER_OPEN_ID"] = owner
				}
			} else {
				if !strings.HasSuffix(updatedText, "\n") && updatedText != "" {
					updatedText += "\n"
				}
				updatedText += fmt.Sprintf("\n# 本人飞书 Open ID（以 ou_ 开头）\nFEISHU_OWNER_OPEN_ID=%s\n", owner)
				changed = true
			}
			existingVals["FEISHU_OWNER_OPEN_ID"] = owner
		}

		// Append any missing required keys without modifying existing values.
		for _, spec := range specs {
			if _, ok := existingVals[spec.key]; !ok {
				if !strings.HasSuffix(updatedText, "\n") && updatedText != "" {
					updatedText += "\n"
				}
				updatedText += fmt.Sprintf("\n# %s\n%s=%s\n", spec.comment, spec.key, spec.defaultValue)
				existingVals[spec.key] = spec.defaultValue
				changed = true
			}
		}

		if changed {
			status = "updated"
			if err := os.WriteFile(target, []byte(updatedText), 0o600); err != nil {
				return fmt.Errorf("update secrets file: %w", err)
			}
		}
		_ = os.Chmod(target, 0o600)
	}

	var missing []string
	for _, spec := range specs {
		if spec.required && isUnsetOrPlaceholder(existingVals[spec.key]) {
			missing = append(missing, spec.key)
		}
	}

	out := map[string]any{
		"file":         target,
		"mode":         mode,
		"status":       status,
		"missing_keys": missing,
	}
	enc, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(enc))
	return nil
}

type actionCommonFlags struct {
	traceID      string
	workerID     string
	botID        string
	text         string
	filePath     string
	useStdin     bool
	formatCard   bool
	cardTitle    string
	cardTemplate string
	apiURL       string
	token        string
	tokenFile    string
	runtimeFile  string
}

func bindActionCommonFlags(fs *flag.FlagSet, c *actionCommonFlags, withText bool) {
	fs.StringVar(&c.traceID, "trace", "", "optional source trace_id (e.g. FS-000012)")
	fs.StringVar(&c.workerID, "worker", "", "optional worker_id recorded in message_links for quote follow-ups")
	fs.StringVar(&c.botID, "bot", "", "optional bot_id override")
	if withText {
		fs.StringVar(&c.text, "text", "", "message text content")
		fs.StringVar(&c.filePath, "file", "", "read message content from UTF-8 file")
		fs.BoolVar(&c.useStdin, "stdin", false, "read message content from stdin")
		fs.BoolVar(&c.formatCard, "card", false, "send as Feishu Markdown interactive card")
		fs.StringVar(&c.cardTitle, "title", "", "optional card header title (implies --card)")
		fs.StringVar(&c.cardTemplate, "template", "blue", "optional card header theme color (blue|green|orange|red|purple|grey)")
	}
	fs.StringVar(&c.apiURL, "api-url", "", "override local_api URL (default from runtime.json)")
	fs.StringVar(&c.token, "token", "", "override local_api Bearer token")
	fs.StringVar(&c.tokenFile, "token-file", "", "override local_api token file path")
	fs.StringVar(&c.runtimeFile, "runtime-file", "", "override runtime.json path")
}

func applyCardOptions(c actionCommonFlags, req *model.BotActionRequest) {
	title := strings.TrimSpace(c.cardTitle)
	if c.formatCard || title != "" {
		req.Format = "card"
		req.Title = title
		req.Template = strings.TrimSpace(c.cardTemplate)
	}
}

func readActionText(c actionCommonFlags) (string, error) {
	sources := 0
	if c.text != "" {
		sources++
	}
	if c.filePath != "" {
		sources++
	}
	if c.useStdin {
		sources++
	}
	if sources == 0 {
		return "", errors.New("must specify one of --text, --file, or --stdin")
	}
	if sources > 1 {
		return "", errors.New("specify only one of --text, --file, or --stdin")
	}
	if c.useStdin {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxCLIInputBytes+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		if len(raw) > maxCLIInputBytes {
			return "", errors.New("stdin input exceeds 2MB limit")
		}
		txt := strings.TrimSpace(string(raw))
		if txt == "" {
			return "", errors.New("stdin content is empty")
		}
		return txt, nil
	}
	if c.filePath != "" {
		raw, err := os.ReadFile(c.filePath)
		if err != nil {
			return "", fmt.Errorf("read --file %q: %w", c.filePath, err)
		}
		txt := strings.TrimSpace(string(raw))
		if txt == "" {
			return "", fmt.Errorf("file %q is empty", c.filePath)
		}
		return txt, nil
	}
	txt := strings.TrimSpace(c.text)
	if txt == "" {
		return "", errors.New("--text content is empty")
	}
	return txt, nil
}

func runBotActionCLI(c actionCommonFlags, requireText bool, build func(text string) (model.BotActionRequest, error)) error {
	var text string
	if requireText {
		var err error
		text, err = readActionText(c)
		if err != nil {
			return err
		}
	}
	req, err := build(text)
	if err != nil {
		return err
	}
	req.BotID = strings.TrimSpace(c.botID)
	req.TraceID = strings.TrimSpace(c.traceID)
	req.WorkerID = strings.TrimSpace(c.workerID)

	client, err := localapi.NewClient(localapi.ClientOptions{
		APIURL:      c.apiURL,
		Token:       c.token,
		TokenFile:   c.tokenFile,
		RuntimeFile: c.runtimeFile,
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	res, err := client.Execute(ctx, req)
	enc, _ := json.MarshalIndent(res, "", "  ")
	if len(enc) > 0 && res.ActionID != "" {
		fmt.Println(string(enc))
	}
	if err != nil {
		return err
	}
	if res.ActionID == "" {
		fmt.Println(string(enc))
	}
	return nil
}

func cmdSendUser(args []string) error {
	fs := flag.NewFlagSet("send-user", flag.ContinueOnError)
	target := fs.String("to", "owner", "recipient: owner | sender | ou_...")
	var c actionCommonFlags
	bindActionCommonFlags(fs, &c, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runBotActionCLI(c, true, func(text string) (model.BotActionRequest, error) {
		req := model.BotActionRequest{
			Action: model.BotActionSendUser,
			Target: strings.TrimSpace(*target),
			Text:   text,
		}
		applyCardOptions(c, &req)
		return req, nil
	})
}

func cmdReplyMessage(args []string) error {
	fs := flag.NewFlagSet("reply-message", flag.ContinueOnError)
	messageID := fs.String("message-id", "", "Feishu message_id to reply to (optional if --trace is set)")
	inThread := fs.Bool("in-thread", false, "reply inside the Feishu message thread")
	var c actionCommonFlags
	bindActionCommonFlags(fs, &c, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runBotActionCLI(c, true, func(text string) (model.BotActionRequest, error) {
		if strings.TrimSpace(*messageID) == "" && strings.TrimSpace(c.traceID) == "" {
			return model.BotActionRequest{}, errors.New("reply-message requires --message-id or --trace")
		}
		req := model.BotActionRequest{
			Action:    model.BotActionReplyMessage,
			MessageID: strings.TrimSpace(*messageID),
			InThread:  *inThread,
			Text:      text,
		}
		applyCardOptions(c, &req)
		return req, nil
	})
}

func cmdSendChat(args []string) error {
	fs := flag.NewFlagSet("send-chat", flag.ContinueOnError)
	chatID := fs.String("chat-id", "", "target Feishu chat_id (oc_..., or optional if --trace is set)")
	var c actionCommonFlags
	bindActionCommonFlags(fs, &c, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runBotActionCLI(c, true, func(text string) (model.BotActionRequest, error) {
		if strings.TrimSpace(*chatID) == "" && strings.TrimSpace(c.traceID) == "" {
			return model.BotActionRequest{}, errors.New("send-chat requires --chat-id or --trace")
		}
		req := model.BotActionRequest{
			Action: model.BotActionSendChat,
			ChatID: strings.TrimSpace(*chatID),
			Text:   text,
		}
		applyCardOptions(c, &req)
		return req, nil
	})
}

func cmdReplyComment(args []string) error {
	fs := flag.NewFlagSet("reply-comment", flag.ContinueOnError)
	fileType := fs.String("file-type", "", "Drive file type (docx, bitable, sheet, doc, slides, file, apps)")
	fileToken := fs.String("file-token", "", "Drive file token")
	commentID := fs.String("comment-id", "", "Drive comment ID")
	var c actionCommonFlags
	bindActionCommonFlags(fs, &c, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runBotActionCLI(c, true, func(text string) (model.BotActionRequest, error) {
		hasCoords := strings.TrimSpace(*fileType) != "" && strings.TrimSpace(*fileToken) != "" && strings.TrimSpace(*commentID) != ""
		if !hasCoords && strings.TrimSpace(c.traceID) == "" {
			return model.BotActionRequest{}, errors.New("reply-comment requires --file-type/--file-token/--comment-id or --trace")
		}
		return model.BotActionRequest{
			Action:    model.BotActionReplyComment,
			FileType:  strings.TrimSpace(*fileType),
			FileToken: strings.TrimSpace(*fileToken),
			CommentID: strings.TrimSpace(*commentID),
			Text:      text,
		}, nil
	})
}

func cmdSendFile(args []string) error {
	fs := flag.NewFlagSet("send-file", flag.ContinueOnError)
	target := fs.String("to", "", "user recipient: owner | sender | ou_... (defaults to owner unless --chat-id is set)")
	chatID := fs.String("chat-id", "", "target Feishu chat_id (oc_...)")
	filePath := fs.String("path", "", "path to local file to upload and send")
	displayName := fs.String("name", "", "optional display filename in Feishu (defaults to basename of --path)")
	var c actionCommonFlags
	bindActionCommonFlags(fs, &c, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runBotActionCLI(c, false, func(_ string) (model.BotActionRequest, error) {
		if strings.TrimSpace(*target) != "" && strings.TrimSpace(*chatID) != "" {
			return model.BotActionRequest{}, errors.New("specify only one of --to or --chat-id")
		}
		p := strings.TrimSpace(*filePath)
		if p == "" {
			return model.BotActionRequest{}, errors.New("send-file requires --path")
		}
		info, err := os.Stat(p)
		if err != nil {
			return model.BotActionRequest{}, fmt.Errorf("stat --path %q: %w", p, err)
		}
		if info.IsDir() {
			return model.BotActionRequest{}, fmt.Errorf("--path %q is a directory", p)
		}
		if info.Size() == 0 {
			return model.BotActionRequest{}, fmt.Errorf("file %q is empty", p)
		}
		if info.Size() > feishu.MaxUploadFileBytes {
			return model.BotActionRequest{}, fmt.Errorf("file %q exceeds %dMB upload limit", p, feishu.MaxUploadFileBytes/(1024*1024))
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return model.BotActionRequest{}, fmt.Errorf("read --path %q: %w", p, err)
		}
		name := strings.TrimSpace(*displayName)
		if name == "" {
			name = filepath.Base(p)
		}
		resolvedTarget := strings.TrimSpace(*target)
		if resolvedTarget == "" && strings.TrimSpace(*chatID) == "" {
			resolvedTarget = "owner"
		}
		return model.BotActionRequest{
			Action:         model.BotActionSendFile,
			Target:         resolvedTarget,
			ChatID:         strings.TrimSpace(*chatID),
			FileName:       name,
			FileDataBase64: base64.StdEncoding.EncodeToString(raw),
		}, nil
	})
}

func cmdReact(args []string) error {
	fs := flag.NewFlagSet("react", flag.ContinueOnError)
	messageID := fs.String("message-id", "", "target Feishu message_id (optional if --trace is set)")
	fileType := fs.String("file-type", "", "Drive comment file type (docx, bitable, sheet, doc, slides, file, apps)")
	fileToken := fs.String("file-token", "", "Drive comment file token")
	commentID := fs.String("comment-id", "", "Drive comment ID")
	replyID := fs.String("reply-id", "", "Drive comment reply ID")
	emoji := fs.String("emoji", "", "Feishu reaction emoji_type (default OK for messages, Get for comments)")
	var c actionCommonFlags
	bindActionCommonFlags(fs, &c, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runBotActionCLI(c, false, func(_ string) (model.BotActionRequest, error) {
		hasComment := strings.TrimSpace(*fileType) != "" &&
			strings.TrimSpace(*fileToken) != "" &&
			strings.TrimSpace(*commentID) != "" &&
			strings.TrimSpace(*replyID) != ""
		if strings.TrimSpace(*messageID) == "" && !hasComment && strings.TrimSpace(c.traceID) == "" {
			return model.BotActionRequest{}, errors.New("react requires --message-id, comment coordinates, or --trace")
		}
		return model.BotActionRequest{
			Action:    model.BotActionReact,
			MessageID: strings.TrimSpace(*messageID),
			FileType:  strings.TrimSpace(*fileType),
			FileToken: strings.TrimSpace(*fileToken),
			CommentID: strings.TrimSpace(*commentID),
			ReplyID:   strings.TrimSpace(*replyID),
			Emoji:     strings.TrimSpace(*emoji),
		}, nil
	})
}

func cmdRun(args []string, forcedMode string) error {
	cfgPath, _, err := parseConfigFlag("run", args)
	if err != nil {
		return err
	}
	cfg, err := config.LoadForMode(cfgPath, forcedMode)
	if err != nil {
		return err
	}
	logger := newLogger(cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.Mode == config.ModeAgent {
		return runAgentMode(ctx, cfg, logger)
	}
	return runHubMode(ctx, cfg, logger)
}

func startLocalAPIServer(
	ctx context.Context,
	cfg *config.Config,
	handler localapi.ActionHandler,
	logger *slog.Logger,
	errCh chan<- error,
) error {
	if cfg.LocalAPI.Disabled {
		return nil
	}
	srv, err := localapi.NewServer(localapi.ServerConfig{
		Listen:      cfg.LocalAPI.Listen,
		Token:       cfg.LocalAPI.Token,
		TokenFile:   cfg.LocalAPI.TokenFile,
		RuntimeFile: cfg.LocalAPI.EffectiveRuntimeFile(),
		Mode:        cfg.Mode,
		Handler:     handler,
		Logger:      logger,
	})
	if err != nil {
		return err
	}
	go func() {
		if rerr := srv.Run(ctx); rerr != nil && !errors.Is(rerr, context.Canceled) {
			errCh <- fmt.Errorf("local_api server: %w", rerr)
		}
	}()
	select {
	case <-srv.Ready():
		logger.Info("local_api_listening", "url", srv.APIURL(), "runtime_file", cfg.LocalAPI.EffectiveRuntimeFile())
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
	}
	return nil
}

func runAgentMode(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	localExec, err := executor.NewLocalExecutor(cfg.RemoteHub.NodeID, cfg.BaseDir(), cfg.Agents, nil)
	if err != nil {
		return err
	}
	logger.Info("agent_node_starting", "node_id", cfg.RemoteHub.NodeID, "hub_url", cfg.RemoteHub.URL, "local_agents", len(localExec.ListAgents()))
	client := ws.NewClient(cfg, localExec, logger)

	errCh := make(chan error, 2)
	if err := startLocalAPIServer(ctx, cfg, client.ExecuteBotAction, logger, errCh); err != nil {
		return err
	}
	go func() {
		if rerr := client.Run(ctx); rerr != nil && !errors.Is(rerr, context.Canceled) {
			errCh <- fmt.Errorf("ws client: %w", rerr)
		}
	}()

	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

func runHubMode(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()

	botID, botCfg := cfg.PrimaryBot()
	fc, err := feishu.NewSDKClient(botCfg.AppID, botCfg.ResolvedAppSecret(), botCfg.BotOpenID, logger)
	if err != nil {
		return err
	}
	if botCfg.BotOpenID == "" {
		infoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if openID, name, berr := fc.BotInfo(infoCtx); berr == nil {
			botCfg.BotOpenID = openID
			cfg.FeishuBots[botID] = botCfg
			cfg.Feishu = botCfg
			logger.Info("resolved_bot_identity", "bot_id", botID, "bot_open_id", openID, "bot_name", name)
		} else {
			logger.Warn("resolve_bot_identity_failed", "bot_id", botID, "error", berr)
		}
		cancel()
	}

	localExec, err := executor.NewLocalExecutor("hub-local", cfg.BaseDir(), cfg.Agents, nil)
	if err != nil {
		return err
	}

	var remoteExec executor.Executor
	var wsSrv *ws.Server
	var httpSrv *http.Server
	if cfg.Server.Listen != "" {
		wsSrv = ws.NewServer(cfg, logger)
		remoteExec = executor.NewRemoteWSExecutor(wsSrv)
		httpSrv = &http.Server{
			Addr:              cfg.Server.Listen,
			Handler:           wsSrv.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	compExec := executor.NewCompositeExecutor(cfg.Agents, localExec, remoteExec)
	feishuClients := map[string]feishu.Client{botID: fc}
	hubSvc := hub.New(cfg, feishuClients, st, compExec, logger)

	if wsSrv != nil {
		wsSrv.SetBotActionHandler(hubSvc.ExecuteBotAction)
		wsSrv.SetOnAgentOnline(func(agentID string) {
			hubSvc.DrainQueuedForAgent(ctx, agentID)
		})
	}

	errCh := make(chan error, 4)

	if err := startLocalAPIServer(ctx, cfg, hubSvc.ExecuteBotAction, logger, errCh); err != nil {
		return err
	}

	if httpSrv != nil {
		go func() {
			logger.Info("ws_hub_listening", "addr", cfg.Server.Listen)
			if serr := httpSrv.ListenAndServe(); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
				errCh <- fmt.Errorf("http server: %w", serr)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = httpSrv.Shutdown(shutCtx)
			cancel()
		}()
	}

	go func() {
		if rerr := hubSvc.Run(ctx); rerr != nil && !errors.Is(rerr, context.Canceled) {
			errCh <- fmt.Errorf("hub worker: %w", rerr)
		}
	}()

	receiver := feishu.NewReceiver(
		botCfg.AppID,
		botCfg.ResolvedAppSecret(),
		cfg.DataDir,
		botCfg.EnableDocumentComments,
		logger,
		func(evCtx context.Context, raw []byte) error {
			return hubSvc.AcceptRawEvent(evCtx, botID, raw)
		},
	)
	go func() {
		if rerr := receiver.Start(ctx); rerr != nil && !errors.Is(rerr, context.Canceled) {
			errCh <- fmt.Errorf("feishu receiver: %w", rerr)
		}
	}()

	logger.Info("agent_feishu_hub_started", "mode", cfg.Mode, "bot_id", botID, "app_id", botCfg.AppID)
	select {
	case <-ctx.Done():
		logger.Info("agent_feishu_hub_stopping")
		return nil
	case err := <-errCh:
		return err
	}
}
