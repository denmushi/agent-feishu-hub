package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadStandaloneAndPathResolution(t *testing.T) {
	t.Setenv("TEST_FEISHU_SECRET", "sec_test_123456")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "standalone.yaml")
	content := `
mode: standalone
data_dir: ./var/data
feishu:
  app_id: cli_test123
  app_secret_env: TEST_FEISHU_SECRET
  owner_open_id: ou_owner_1
  enable_group_mentions: true
  enable_document_comments: true
agents:
  agy-main:
    driver: agy
    agy:
      workdir: ./workspace
      add_dirs:
        - ./extra_a
        - /tmp/abs_b
      mode: auto
routes:
  - name: p2p-default
    match:
      source_type: private_chat
    target: agy-main
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Mode != ModeStandalone {
		t.Fatalf("expected mode standalone, got %q", cfg.Mode)
	}
	if cfg.DataDir != filepath.Join(dir, "var", "data") {
		t.Fatalf("unexpected data_dir: %q", cfg.DataDir)
	}
	if !cfg.IsSenderAllowed("ou_owner_1") {
		t.Fatalf("expected owner_open_id to populate allowed_senders")
	}
	ag := cfg.Agents["agy-main"]
	if ag.Transport != TransportLocal {
		t.Fatalf("expected default local transport, got %q", ag.Transport)
	}
	if !ag.AGY.ShouldResumeSessions() {
		t.Fatalf("expected default resume_sessions true")
	}
	if ag.AGY.Workdir != filepath.Join(dir, "workspace") {
		t.Fatalf("unexpected workdir: %q", ag.AGY.Workdir)
	}
	if len(ag.AGY.AddDirs) != 2 || ag.AGY.AddDirs[0] != filepath.Join(dir, "extra_a") || ag.AGY.AddDirs[1] != "/tmp/abs_b" {
		t.Fatalf("unexpected add_dirs: %#v", ag.AGY.AddDirs)
	}
}

func TestHubModeValidation(t *testing.T) {
	t.Setenv("HUB_FEISHU_SECRET", "sec_hub")
	t.Setenv("NODE_A_TOKEN", "tok_node_a")

	dir := t.TempDir()
	badPath := filepath.Join(dir, "bad_hub.yaml")
	if err := os.WriteFile(badPath, []byte(`
mode: hub
feishu:
  app_id: cli_hub
  app_secret_env: HUB_FEISHU_SECRET
  owner_open_id: ou_owner
agents:
  mb-agy:
    transport: remote
    driver: agy
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath); err == nil || !strings.Contains(err.Error(), "server.listen") {
		t.Fatalf("expected server.listen error, got %v", err)
	}

	goodPath := filepath.Join(dir, "good_hub.yaml")
	if err := os.WriteFile(goodPath, []byte(`
mode: hub
feishu:
  app_id: cli_hub
  app_secret_env: HUB_FEISHU_SECRET
  owner_open_id: ou_owner
server:
  listen: 127.0.0.1:8790
  agent_tokens:
    macbook:
      token_env: NODE_A_TOKEN
      allowed_agents: ["mb-agy"]
agents:
  mb-agy:
    transport: remote
    driver: agy
    offline_policy: notify_and_queue
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadForMode(goodPath, ModeHub)
	if err != nil {
		t.Fatalf("expected valid hub config, got %v", err)
	}
	if cfg.NodeToken("macbook") != "tok_node_a" {
		t.Fatalf("unexpected node token: %q", cfg.NodeToken("macbook"))
	}
}

func TestAgentModeValidation(t *testing.T) {
	t.Setenv("AGENT_NODE_TOKEN", "tok_agent")
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(path, []byte(`
mode: agent
remote_hub:
  url: wss://hub.example.com/agent/ws
  node_id: macbook-pro
  token_env: AGENT_NODE_TOKEN
agents:
  mb-agy:
    transport: local
    driver: agy
    agy:
      workdir: /tmp
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadForMode(path, ModeAgent)
	if err != nil {
		t.Fatalf("expected valid agent config, got %v", err)
	}
	if len(cfg.LocalAgents()) != 1 {
		t.Fatalf("expected 1 local agent")
	}
	if _, err := LoadForMode(path, ModeHub); err == nil {
		t.Fatalf("expected mode mismatch error")
	}
}

func TestRouteTargetValidationError(t *testing.T) {
	t.Setenv("S", "sec")
	dir := t.TempDir()
	path := filepath.Join(dir, "bad_route.yaml")
	if err := os.WriteFile(path, []byte(`
mode: standalone
feishu:
  app_id: cli_x
  app_secret_env: S
  owner_open_id: ou_owner
agents:
  a1:
    driver: agy
routes:
  - target: missing-agent
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Fatalf("expected unknown agent error, got %v", err)
	}
}

func TestGenericDriverAndOptionsParsing(t *testing.T) {
	t.Setenv("S", "sec")
	dir := t.TempDir()
	path := filepath.Join(dir, "generic.yaml")
	if err := os.WriteFile(path, []byte(`
mode: standalone
feishu:
  app_id: cli_x
  app_secret_env: S
  owner_open_id: ou_owner
agents:
  desktop-1:
    driver: agy_desktop
    system_prompt_prefix: "prefix-from-top"
    resume_sessions: false
    options:
      project_id: "proj-123"
      model: "flash"
routes:
  - match:
      source_type: private_chat
    target: desktop-1
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("expected generic driver & options to load cleanly, got %v", err)
	}
	ag := cfg.Agents["desktop-1"]
	if ag.Driver != "agy_desktop" {
		t.Fatalf("expected driver agy_desktop, got %q", ag.Driver)
	}
	if ag.EffectivePromptPrefix() != "prefix-from-top" {
		t.Fatalf("unexpected effective prompt prefix: %q", ag.EffectivePromptPrefix())
	}
	if ag.EffectiveResumeSessions() {
		t.Fatalf("expected effective resume_sessions false")
	}
	if ag.Options.IsZero() {
		t.Fatalf("expected non-empty yaml.Node options")
	}
}

func TestFeishuBotsSchemaAndMultiBotLimit(t *testing.T) {
	t.Setenv("S1", "sec1")
	t.Setenv("S2", "sec2")
	dir := t.TempDir()

	// Single entry in feishu_bots with bot_id route match succeeds.
	okPath := filepath.Join(dir, "one_bot.yaml")
	if err := os.WriteFile(okPath, []byte(`
mode: standalone
feishu_bots:
  personal:
    app_id: cli_personal
    app_secret_env: S1
    owner_open_id: ou_owner
agents:
  a1:
    driver: agy_desktop
routes:
  - match:
      bot_id: personal
      source_type: private_chat
    target: a1
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(okPath)
	if err != nil {
		t.Fatalf("expected single feishu_bots entry to pass, got %v", err)
	}
	botID, fc := cfg.PrimaryBot()
	if botID != "personal" || fc.AppID != "cli_personal" || fc.ResolvedAppSecret() != "sec1" {
		t.Fatalf("unexpected primary bot: %q %+v", botID, fc)
	}

	// Multiple entries in feishu_bots are rejected in current single-runtime build.
	multiPath := filepath.Join(dir, "multi_bot.yaml")
	if err := os.WriteFile(multiPath, []byte(`
mode: standalone
feishu_bots:
  personal:
    app_id: cli_personal
    app_secret_env: S1
    owner_open_id: ou_owner
  work:
    app_id: cli_work
    app_secret_env: S2
    owner_open_id: ou_owner
agents:
  a1:
    driver: agy_desktop
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(multiPath); err == nil || !strings.Contains(err.Error(), "multiple feishu_bots") {
		t.Fatalf("expected multiple feishu_bots error, got %v", err)
	}
}

func TestLocalAPIValidationAndDefaults(t *testing.T) {
	t.Setenv("S_LOCAL", "sec_local")
	dir := t.TempDir()

	okPath := filepath.Join(dir, "local_ok.yaml")
	if err := os.WriteFile(okPath, []byte(`
mode: standalone
data_dir: ./d
feishu:
  app_id: cli_local
  app_secret_env: S_LOCAL
  owner_open_id: ou_owner
  ack_reaction: false
local_api:
  listen: "localhost:18791"
  runtime_file: ./run/runtime.json
agents:
  mgr:
    driver: agy_desktop
routes:
  - match:
      source_type: private_chat
    target: mgr
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(okPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.LocalAPI.Listen != "localhost:18791" {
		t.Fatalf("unexpected local_api.listen: %q", cfg.LocalAPI.Listen)
	}
	if cfg.LocalAPI.TokenFile != filepath.Join(dir, "d", "local_api.token") {
		t.Fatalf("unexpected local_api.token_file: %q", cfg.LocalAPI.TokenFile)
	}
	if cfg.LocalAPI.EffectiveRuntimeFile() != filepath.Join(dir, "run", "runtime.json") {
		t.Fatalf("unexpected effective runtime file: %q", cfg.LocalAPI.EffectiveRuntimeFile())
	}
	if cfg.Feishu.EffectiveAckReaction() {
		t.Fatalf("expected ack_reaction=false to take effect")
	}
	if cfg.Agents["mgr"].Timeout != time.Minute {
		t.Fatalf("expected default async dispatch timeout 1m, got %s", cfg.Agents["mgr"].Timeout)
	}

	defaultPath := filepath.Join(dir, "local_default.yaml")
	if err := os.WriteFile(defaultPath, []byte(`
mode: standalone
data_dir: ./d2
feishu:
  app_id: cli_local2
  app_secret_env: S_LOCAL
  owner_open_id: ou_owner
agents:
  mgr:
    driver: agy_desktop
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load(defaultPath)
	if err != nil {
		t.Fatalf("Load default failed: %v", err)
	}
	if cfg2.LocalAPI.Listen != DefaultLocalAPIListen {
		t.Fatalf("expected default local_api.listen %q, got %q", DefaultLocalAPIListen, cfg2.LocalAPI.Listen)
	}
	if cfg2.Feishu.EffectiveAckReaction() {
		t.Fatalf("expected default ack_reaction false")
	}
	if !cfg2.IsSenderAllowed("ou_owner") || cfg2.IsSenderAllowed("ou_stranger") {
		t.Fatalf("expected owner-only allowed_senders default")
	}

	badPath := filepath.Join(dir, "local_non_loopback.yaml")
	if err := os.WriteFile(badPath, []byte(`
mode: standalone
feishu:
  app_id: cli_bad
  app_secret_env: S_LOCAL
  owner_open_id: ou_owner
local_api:
  listen: "0.0.0.0:18790"
agents:
  mgr:
    driver: agy_desktop
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected loopback error, got %v", err)
	}
}

func TestEnvFileResolutionPrecedenceAndPlaceholders(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(envPath, []byte(`
# comment line
FEISHU_APP_ID="cli_from_envfile"
FEISHU_APP_SECRET='sec_from_envfile_#keephash'
export FEISHU_OWNER_OPEN_ID=ou_owner_envfile
FEISHU_BOT_OPEN_ID=ou_bot_envfile
NODE_TOKEN=node_tok_envfile
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "desk.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
mode: standalone
env_file: ./secrets.env
feishu:
  app_id_env: FEISHU_APP_ID
  app_secret_env: FEISHU_APP_SECRET
  owner_open_id_env: FEISHU_OWNER_OPEN_ID
  bot_open_id_env: FEISHU_BOT_OPEN_ID
agents:
  mgr:
    driver: agy_desktop
routes:
  - target: mgr
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load with env_file failed: %v", err)
	}
	if cfg.Feishu.AppID != "cli_from_envfile" || cfg.ResolvedAppSecret() != "sec_from_envfile_#keephash" ||
		cfg.Feishu.OwnerOpenID != "ou_owner_envfile" || cfg.Feishu.BotOpenID != "ou_bot_envfile" {
		t.Fatalf("unexpected resolved feishu fields: %+v secret=%q", cfg.Feishu, cfg.ResolvedAppSecret())
	}
	if !cfg.IsSenderAllowed("ou_owner_envfile") {
		t.Fatalf("expected resolved owner_open_id to populate allowed_senders")
	}

	// Process environment variable takes precedence over env_file.
	t.Setenv("FEISHU_APP_SECRET", "sec_from_proc_env")
	cfgOverride, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load with process env override failed: %v", err)
	}
	if cfgOverride.ResolvedAppSecret() != "sec_from_proc_env" {
		t.Fatalf("expected process env override, got %q", cfgOverride.ResolvedAppSecret())
	}

	// Agent mode using env_file for remote_hub.token_env.
	agentPath := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(agentPath, []byte(`
mode: agent
env_file: ./secrets.env
remote_hub:
  url: wss://hub.example.com/agent/ws
  node_id: node-a
  token_env: NODE_TOKEN
agents:
  mgr:
    driver: agy_desktop
`), 0o600); err != nil {
		t.Fatal(err)
	}
	agCfg, err := Load(agentPath)
	if err != nil || agCfg.ResolvedRemoteToken() != "node_tok_envfile" {
		t.Fatalf("expected remote_hub token from env_file, got %q err=%v", agCfg.ResolvedRemoteToken(), err)
	}

	// Missing env_file must error explicitly.
	missingCfg := filepath.Join(dir, "missing_env.yaml")
	_ = os.WriteFile(missingCfg, []byte(`
mode: standalone
env_file: ./nope.env
feishu:
  app_id: cli_x
  app_secret: sec_x
  owner_open_id: ou_x
agents:
  mgr:
    driver: agy_desktop
`), 0o600)
	if _, err := Load(missingCfg); err == nil || !strings.Contains(err.Error(), "env_file") {
		t.Fatalf("expected missing env_file error, got %v", err)
	}

	// Placeholder REPLACE_WITH_ secret must be rejected with clear hint.
	placeholderEnv := filepath.Join(dir, "placeholder.env")
	_ = os.WriteFile(placeholderEnv, []byte("FEISHU_APP_ID=cli_ok\nFEISHU_APP_SECRET=REPLACE_WITH_FEISHU_APP_SECRET\nFEISHU_OWNER_OPEN_ID=ou_ok\n"), 0o600)
	t.Setenv("FEISHU_APP_SECRET", "")
	placeholderCfg := filepath.Join(dir, "placeholder.yaml")
	_ = os.WriteFile(placeholderCfg, []byte(`
mode: standalone
env_file: ./placeholder.env
feishu:
  app_id_env: FEISHU_APP_ID
  app_secret_env: FEISHU_APP_SECRET
  owner_open_id_env: FEISHU_OWNER_OPEN_ID
agents:
  mgr:
    driver: agy_desktop
`), 0o600)
	if _, err := Load(placeholderCfg); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("expected placeholder error, got %v", err)
	}
}
