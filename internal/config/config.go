package config

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/model"
	"gopkg.in/yaml.v3"
)

const (
	ModeStandalone = "standalone"
	ModeHub        = "hub"
	ModeAgent      = "agent"

	TransportLocal  = "local"
	TransportRemote = "remote"

	DriverAGY = "agy"

	OfflineNotifyOnly     = "notify_only"
	OfflineNotifyAndQueue = "notify_and_queue"

	DefaultLocalAPIListen = "127.0.0.1:18790"
)

var validLogLevels = map[string]bool{
	"debug": true,
	"info":  true,
	"warn":  true,
	"error": true,
}

var validAGYModes = map[string]bool{
	"":             true,
	"auto":         true,
	"accept-edits": true,
	"plan":         true,
}

var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Config holds the unified configuration for standalone, hub, and agent modes.
type Config struct {
	Mode          string                  `yaml:"mode"`
	DataDir       string                  `yaml:"data_dir"`
	LogLevel      string                  `yaml:"log_level"`
	MaxConcurrent int                     `yaml:"max_concurrent"`
	EnvFile       string                  `yaml:"env_file"`
	Feishu        FeishuConfig            `yaml:"feishu"`
	FeishuBots    map[string]FeishuConfig `yaml:"feishu_bots"`
	Server        ServerConfig            `yaml:"server"`
	RemoteHub     RemoteHubConfig         `yaml:"remote_hub"`
	LocalAPI      LocalAPIConfig          `yaml:"local_api"`
	Agents        map[string]AgentConfig  `yaml:"agents"`
	Routes        []RouteRule             `yaml:"routes"`

	baseDir                string
	normalizedSingleFeishu bool
	envValues              map[string]string
}

// LocalAPIConfig configures the loopback-only HTTP endpoint used by local CLI tools and agents.
type LocalAPIConfig struct {
	Listen      string `yaml:"listen"`
	Token       string `yaml:"token"`
	TokenFile   string `yaml:"token_file"`
	RuntimeFile string `yaml:"runtime_file"`
	Disabled    bool   `yaml:"disabled"`
}

// EffectiveRuntimeFile returns the path where runtime discovery metadata should be written.
func (l LocalAPIConfig) EffectiveRuntimeFile() string {
	if strings.TrimSpace(l.RuntimeFile) != "" {
		return strings.TrimSpace(l.RuntimeFile)
	}
	if envPath := strings.TrimSpace(os.Getenv("AGENT_FEISHU_HUB_RUNTIME")); envPath != "" {
		return ResolvePath("", envPath)
	}
	return ResolvePath("", "~/.config/agent-feishu-hub/runtime.json")
}

// FeishuConfig defines Feishu bot credentials, access control, and enabled sources.
type FeishuConfig struct {
	AppID                  string          `yaml:"app_id"`
	AppIDEnv               string          `yaml:"app_id_env"`
	AppSecret              string          `yaml:"app_secret"`
	AppSecretEnv           string          `yaml:"app_secret_env"`
	TenantKey              string          `yaml:"tenant_key"`
	TenantKeyEnv           string          `yaml:"tenant_key_env"`
	BotOpenID              string          `yaml:"bot_open_id"`
	BotOpenIDEnv           string          `yaml:"bot_open_id_env"`
	OwnerOpenID            string          `yaml:"owner_open_id"`
	OwnerOpenIDEnv         string          `yaml:"owner_open_id_env"`
	OwnerPrivateChatID     string          `yaml:"owner_private_chat_id"`
	AllowedSenders         []string        `yaml:"allowed_senders"`
	ActivatedAt            string          `yaml:"activated_at"`
	AckReaction            *bool           `yaml:"ack_reaction"`
	EnableGroupMentions    bool            `yaml:"enable_group_mentions"`
	EnableDocumentComments bool            `yaml:"enable_document_comments"`
	AllowedDocuments       []DocumentScope `yaml:"allowed_documents"`

	resolvedAppSecret string
}

// EffectiveAckReaction reports whether legacy automatic ack reactions are enabled (defaults to false; reactions are triggered explicitly by agents).
func (f FeishuConfig) EffectiveAckReaction() bool {
	if f.AckReaction == nil {
		return false
	}
	return *f.AckReaction
}

// ResolvedAppSecret returns the Feishu app secret for this bot config.
func (f FeishuConfig) ResolvedAppSecret() string {
	if strings.TrimSpace(f.resolvedAppSecret) != "" {
		return strings.TrimSpace(f.resolvedAppSecret)
	}
	return ResolveSecret(f.AppSecret, f.AppSecretEnv)
}

// IsSenderAllowed checks whether an open_id is permitted to trigger this bot.
func (f FeishuConfig) IsSenderAllowed(openID string) bool {
	return openID != "" && slices.Contains(f.AllowedSenders, openID)
}

// ActivatedMS returns this bot's cutoff timestamp in Unix milliseconds, or fallbackMS if unset.
func (f FeishuConfig) ActivatedMS(fallbackMS int64) int64 {
	if f.ActivatedAt == "" {
		return fallbackMS
	}
	t, err := time.Parse(time.RFC3339Nano, f.ActivatedAt)
	if err != nil {
		return fallbackMS
	}
	return t.UnixMilli()
}

// DocumentScope restricts document comment handling to a specific Feishu file.
type DocumentScope struct {
	FileType  string `yaml:"file_type" json:"file_type"`
	FileToken string `yaml:"file_token" json:"file_token"`
}

// ServerConfig configures the WebSocket hub endpoint.
type ServerConfig struct {
	Listen      string                      `yaml:"listen"`
	AgentTokens map[string]AgentTokenConfig `yaml:"agent_tokens"`
}

// AgentTokenConfig authenticates a remote agent node and restricts which agents it may host.
type AgentTokenConfig struct {
	Token         string   `yaml:"token"`
	TokenEnv      string   `yaml:"token_env"`
	AllowedAgents []string `yaml:"allowed_agents"`

	resolvedToken string
}

// RemoteHubConfig configures an agent node connecting outbound to a hub.
type RemoteHubConfig struct {
	URL               string        `yaml:"url"`
	NodeID            string        `yaml:"node_id"`
	Token             string        `yaml:"token"`
	TokenEnv          string        `yaml:"token_env"`
	ReconnectInitial  time.Duration `yaml:"reconnect_initial"`
	ReconnectMax      time.Duration `yaml:"reconnect_max"`
	HeartbeatInterval time.Duration `yaml:"heartbeat_interval"`

	resolvedToken string
}

// AgentConfig defines an agent target and how it is reached and executed.
type AgentConfig struct {
	Transport          string        `yaml:"transport"`
	Driver             string        `yaml:"driver"`
	OfflinePolicy      string        `yaml:"offline_policy"`
	Timeout            time.Duration `yaml:"timeout"`
	SystemPromptPrefix string        `yaml:"system_prompt_prefix"`
	ResumeSessions     *bool         `yaml:"resume_sessions"`
	Options            yaml.Node     `yaml:"options"`
	AGY                AGYConfig     `yaml:"agy"` // Legacy compatibility; prefer options.
}

// EffectivePromptPrefix returns the configured system prompt prefix, falling back to legacy agy config.
func (a AgentConfig) EffectivePromptPrefix() string {
	if a.SystemPromptPrefix != "" {
		return a.SystemPromptPrefix
	}
	return a.AGY.SystemPromptPrefix
}

// EffectiveResumeSessions reports whether conversation IDs should be reused across turns.
func (a AgentConfig) EffectiveResumeSessions() bool {
	if a.ResumeSessions != nil {
		return *a.ResumeSessions
	}
	if a.AGY.ResumeSessions != nil {
		return *a.AGY.ResumeSessions
	}
	return true
}

// AGYConfig configures Antigravity CLI (`agy`) headless execution.
type AGYConfig struct {
	Binary                     string   `yaml:"binary"`
	Workdir                    string   `yaml:"workdir"`
	AddDirs                    []string `yaml:"add_dirs"`
	Model                      string   `yaml:"model"`
	Effort                     string   `yaml:"effort"`
	Agent                      string   `yaml:"agent"`
	Mode                       string   `yaml:"mode"`
	Project                    string   `yaml:"project"`
	Sandbox                    bool     `yaml:"sandbox"`
	DangerouslySkipPermissions bool     `yaml:"dangerously_skip_permissions"`
	ExtraArgs                  []string `yaml:"extra_args"`
	ResumeSessions             *bool    `yaml:"resume_sessions"`
	SystemPromptPrefix         string   `yaml:"system_prompt_prefix"`
}

// ShouldResumeSessions reports whether conversation IDs should be reused across turns.
func (a AGYConfig) ShouldResumeSessions() bool {
	if a.ResumeSessions == nil {
		return true
	}
	return *a.ResumeSessions
}

// RouteRule maps matching Feishu events to a configured agent target.
type RouteRule struct {
	Name        string          `yaml:"name"`
	Match       RouteMatch      `yaml:"match"`
	Target      string          `yaml:"target"`
	StripPrefix bool            `yaml:"strip_prefix"`
	ReplyMode   model.ReplyMode `yaml:"reply_mode"`
}

// RouteMatch specifies optional matching criteria for a RouteRule.
type RouteMatch struct {
	BotID        string           `yaml:"bot_id"`
	Prefix       string           `yaml:"prefix"`
	SourceType   model.SourceType `yaml:"source_type"`
	ChatID       string           `yaml:"chat_id"`
	SenderOpenID string           `yaml:"sender_open_id"`
}

// Load reads, normalizes, and validates a YAML configuration file.
func Load(path string) (*Config, error) {
	return LoadForMode(path, "")
}

// LoadForMode reads a configuration file and optionally enforces a specific runtime mode.
func LoadForMode(path, expectedMode string) (*Config, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve config path: %w", err)
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config yaml: %w", err)
	}
	cfg.baseDir = filepath.Dir(absPath)
	if expectedMode != "" {
		if cfg.Mode != "" && cfg.Mode != expectedMode {
			return nil, fmt.Errorf("config mode %q does not match expected mode %q", cfg.Mode, expectedMode)
		}
		cfg.Mode = expectedMode
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaultsAndValidate fills defaults, resolves relative paths, and validates fields.
func (c *Config) ApplyDefaultsAndValidate() error {
	if c.baseDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			wd = "."
		}
		c.baseDir = wd
	}
	if c.Mode == "" {
		c.Mode = ModeStandalone
	}
	switch c.Mode {
	case ModeStandalone, ModeHub, ModeAgent:
	default:
		return fmt.Errorf("invalid mode %q: expected standalone, hub, or agent", c.Mode)
	}

	if c.DataDir == "" {
		c.DataDir = "./data"
	}
	c.DataDir = ResolvePath(c.baseDir, c.DataDir)

	if strings.TrimSpace(c.EnvFile) != "" {
		c.EnvFile = ResolvePath(c.baseDir, strings.TrimSpace(c.EnvFile))
		vals, err := ParseEnvFile(c.EnvFile)
		if err != nil {
			return fmt.Errorf("load env_file %q: %w", c.EnvFile, err)
		}
		c.envValues = vals
	} else {
		c.envValues = nil
	}
	c.resolveAllCredentials()

	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	c.LogLevel = strings.ToLower(strings.TrimSpace(c.LogLevel))
	if !validLogLevels[c.LogLevel] {
		return fmt.Errorf("invalid log_level %q", c.LogLevel)
	}

	if c.MaxConcurrent == 0 {
		c.MaxConcurrent = 4
	}
	if c.MaxConcurrent < 1 || c.MaxConcurrent > 64 {
		return fmt.Errorf("invalid max_concurrent %d: must be between 1 and 64", c.MaxConcurrent)
	}

	if c.RemoteHub.ReconnectInitial == 0 {
		c.RemoteHub.ReconnectInitial = 2 * time.Second
	}
	if c.RemoteHub.ReconnectMax == 0 {
		c.RemoteHub.ReconnectMax = 30 * time.Second
	}
	if c.RemoteHub.HeartbeatInterval == 0 {
		c.RemoteHub.HeartbeatInterval = 25 * time.Second
	}

	if err := c.normalizeLocalAPI(); err != nil {
		return err
	}

	if err := c.normalizeAgents(); err != nil {
		return err
	}

	switch c.Mode {
	case ModeStandalone, ModeHub:
		if err := c.validateFeishuAndHub(); err != nil {
			return err
		}
	case ModeAgent:
		if err := c.validateAgentMode(); err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) normalizeLocalAPI() error {
	if c.LocalAPI.Disabled {
		return nil
	}
	if strings.TrimSpace(c.LocalAPI.Listen) == "" {
		c.LocalAPI.Listen = DefaultLocalAPIListen
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(c.LocalAPI.Listen))
	if err != nil || strings.TrimSpace(port) == "" {
		return fmt.Errorf("invalid local_api.listen %q: expected host:port", c.LocalAPI.Listen)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("local_api.listen %q must bind a loopback address (127.0.0.1, localhost, or ::1)", c.LocalAPI.Listen)
	}
	if strings.TrimSpace(c.LocalAPI.TokenFile) == "" {
		c.LocalAPI.TokenFile = filepath.Join(c.DataDir, "local_api.token")
	} else {
		c.LocalAPI.TokenFile = ResolvePath(c.baseDir, c.LocalAPI.TokenFile)
	}
	if strings.TrimSpace(c.LocalAPI.RuntimeFile) != "" {
		c.LocalAPI.RuntimeFile = ResolvePath(c.baseDir, c.LocalAPI.RuntimeFile)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (c *Config) normalizeAgents() error {
	if len(c.Agents) == 0 {
		return errors.New("at least one agent must be configured")
	}
	normalized := make(map[string]AgentConfig, len(c.Agents))
	for id, ag := range c.Agents {
		if !identifierPattern.MatchString(id) {
			return fmt.Errorf("invalid agent id %q", id)
		}
		if ag.Transport == "" {
			ag.Transport = TransportLocal
		}
		if ag.Transport != TransportLocal && ag.Transport != TransportRemote {
			return fmt.Errorf("agent %q has invalid transport %q", id, ag.Transport)
		}
		if ag.Driver == "" {
			ag.Driver = DriverAGY
		}
		if !identifierPattern.MatchString(ag.Driver) {
			return fmt.Errorf("agent %q has invalid driver %q", id, ag.Driver)
		}
		if ag.OfflinePolicy == "" {
			ag.OfflinePolicy = OfflineNotifyOnly
		}
		if ag.OfflinePolicy != OfflineNotifyOnly && ag.OfflinePolicy != OfflineNotifyAndQueue {
			return fmt.Errorf("agent %q has invalid offline_policy %q", id, ag.OfflinePolicy)
		}
		if ag.Timeout == 0 {
			ag.Timeout = 1 * time.Minute
		}
		if ag.Timeout < 5*time.Second {
			return fmt.Errorf("agent %q timeout %s must be at least 5s", id, ag.Timeout)
		}
		if ag.Driver == DriverAGY {
			if ag.AGY.Binary == "" {
				ag.AGY.Binary = "agy"
			}
			if !validAGYModes[ag.AGY.Mode] {
				return fmt.Errorf("agent %q has invalid agy.mode %q", id, ag.AGY.Mode)
			}
			if ag.AGY.Workdir != "" {
				ag.AGY.Workdir = ResolvePath(c.baseDir, ag.AGY.Workdir)
			}
			if len(ag.AGY.AddDirs) > 0 {
				absDirs := make([]string, 0, len(ag.AGY.AddDirs))
				for _, d := range ag.AGY.AddDirs {
					d = strings.TrimSpace(d)
					if d == "" {
						continue
					}
					absDirs = append(absDirs, ResolvePath(c.baseDir, d))
				}
				ag.AGY.AddDirs = absDirs
			}
		}
		normalized[id] = ag
	}
	c.Agents = normalized
	return nil
}

func (c *Config) validateFeishuAndHub() error {
	hasSingle := c.Feishu.hasAnyConfig()
	if len(c.FeishuBots) > 0 && hasSingle && !c.normalizedSingleFeishu {
		return errors.New("cannot specify both feishu and feishu_bots")
	}
	if len(c.FeishuBots) == 0 && hasSingle {
		c.FeishuBots = map[string]FeishuConfig{"default": c.Feishu}
		c.normalizedSingleFeishu = true
	}
	if len(c.FeishuBots) == 0 {
		return errors.New("feishu or feishu_bots configuration is required")
	}
	if len(c.FeishuBots) > 1 {
		return errors.New("multiple feishu_bots configured: multi-bot schema is reserved, current runtime runs 1 bot at a time")
	}

	normalizedBots := make(map[string]FeishuConfig, len(c.FeishuBots))
	for botID, fc := range c.FeishuBots {
		if !identifierPattern.MatchString(botID) {
			return fmt.Errorf("invalid feishu bot id %q", botID)
		}
		if len(fc.AllowedSenders) == 0 && fc.OwnerOpenID != "" {
			fc.AllowedSenders = []string{fc.OwnerOpenID}
		}
		fc.AllowedSenders = compactStrings(fc.AllowedSenders)
		if err := validateFeishuBot(botID, fc); err != nil {
			return err
		}
		normalizedBots[botID] = fc
		c.Feishu = fc
	}
	c.FeishuBots = normalizedBots

	hasRemote := false
	for _, ag := range c.Agents {
		if ag.Transport == TransportRemote {
			hasRemote = true
			break
		}
	}
	if c.Mode == ModeHub && strings.TrimSpace(c.Server.Listen) == "" {
		return errors.New("server.listen is required in hub mode")
	}
	if hasRemote && strings.TrimSpace(c.Server.Listen) == "" {
		return errors.New("server.listen is required when any agent uses remote transport")
	}
	if c.Server.Listen != "" && hasRemote {
		if len(c.Server.AgentTokens) == 0 {
			return errors.New("server.agent_tokens is required when remote agents are configured")
		}
		for nodeID, tok := range c.Server.AgentTokens {
			if !identifierPattern.MatchString(nodeID) {
				return fmt.Errorf("invalid agent_tokens node id %q", nodeID)
			}
			resolved := tok.resolvedToken
			if resolved == "" {
				resolved = ResolveSecret(tok.Token, tok.TokenEnv)
			}
			if isPlaceholderValue(resolved) {
				return fmt.Errorf("agent_tokens[%q] token is still a placeholder; update your secrets env file or %s", nodeID, tok.TokenEnv)
			}
			if resolved == "" {
				return fmt.Errorf("agent_tokens[%q] must specify token or token_env", nodeID)
			}
		}
	}

	for i, r := range c.Routes {
		if r.Match.BotID != "" && !identifierPattern.MatchString(r.Match.BotID) {
			return fmt.Errorf("route[%d] has invalid bot_id %q", i, r.Match.BotID)
		}
		if _, ok := c.Agents[r.Target]; !ok {
			return fmt.Errorf("route[%d] targets unknown agent %q", i, r.Target)
		}
		switch r.Match.SourceType {
		case "", model.SourcePrivateChat, model.SourceGroupMention, model.SourceDocumentComment:
		default:
			return fmt.Errorf("route[%d] has invalid source_type %q", i, r.Match.SourceType)
		}
		switch r.ReplyMode {
		case "", model.ReplyModeAuto, model.ReplyModePrivateChat, model.ReplyModeThread, model.ReplyModeOwnerPrivateChat:
		default:
			return fmt.Errorf("route[%d] has invalid reply_mode %q", i, r.ReplyMode)
		}
	}
	return nil
}

func validateFeishuBot(botID string, fc FeishuConfig) error {
	prefix := "feishu"
	if botID != "default" {
		prefix = "feishu_bots." + botID
	}
	if isPlaceholderValue(fc.AppID) {
		return fmt.Errorf("%s.app_id is still a placeholder (%q); update your secrets env file or app_id", prefix, fc.AppID)
	}
	if !strings.HasPrefix(fc.AppID, "cli_") {
		return fmt.Errorf("%s.app_id must start with cli_", prefix)
	}
	sec := fc.ResolvedAppSecret()
	if isPlaceholderValue(sec) {
		return fmt.Errorf("%s app_secret is still a placeholder; please fill your secrets env file or run scripts/setup-secrets.sh", prefix)
	}
	if sec == "" {
		return fmt.Errorf("%s app secret is required (fill secrets env file, set app_secret or app_secret_env)", prefix)
	}
	if len(fc.AllowedSenders) == 0 {
		return fmt.Errorf("%s.allowed_senders or %s.owner_open_id must be set", prefix, prefix)
	}
	for _, s := range fc.AllowedSenders {
		if isPlaceholderValue(s) || !strings.HasPrefix(s, "ou_") {
			return fmt.Errorf("%s invalid sender open_id %q: expected ou_ prefix", prefix, s)
		}
	}
	if fc.BotOpenID != "" && (isPlaceholderValue(fc.BotOpenID) || !strings.HasPrefix(fc.BotOpenID, "ou_")) {
		return fmt.Errorf("%s.bot_open_id %q must start with ou_", prefix, fc.BotOpenID)
	}
	if fc.OwnerOpenID != "" && (isPlaceholderValue(fc.OwnerOpenID) || !strings.HasPrefix(fc.OwnerOpenID, "ou_")) {
		return fmt.Errorf("%s.owner_open_id %q must start with ou_", prefix, fc.OwnerOpenID)
	}
	if fc.OwnerPrivateChatID != "" && !strings.HasPrefix(fc.OwnerPrivateChatID, "oc_") {
		return fmt.Errorf("%s.owner_private_chat_id %q must start with oc_", prefix, fc.OwnerPrivateChatID)
	}
	if fc.ActivatedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, fc.ActivatedAt); err != nil {
			return fmt.Errorf("%s.activated_at invalid: %w", prefix, err)
		}
	}
	for _, doc := range fc.AllowedDocuments {
		if strings.TrimSpace(doc.FileType) == "" || !identifierPattern.MatchString(doc.FileToken) {
			return fmt.Errorf("%s invalid allowed_documents entry: %+v", prefix, doc)
		}
	}
	return nil
}

func (c *Config) validateAgentMode() error {
	u, err := url.Parse(c.RemoteHub.URL)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
		return fmt.Errorf("invalid remote_hub.url %q: expected ws:// or wss://", c.RemoteHub.URL)
	}
	if !identifierPattern.MatchString(c.RemoteHub.NodeID) {
		return fmt.Errorf("invalid remote_hub.node_id %q", c.RemoteHub.NodeID)
	}
	tok := c.ResolvedRemoteToken()
	if isPlaceholderValue(tok) {
		return errors.New("remote_hub token is still a placeholder; please fill your secrets env file or run scripts/setup-secrets.sh")
	}
	if tok == "" {
		return errors.New("remote_hub token is required (set remote_hub.token or remote_hub.token_env)")
	}
	localCount := 0
	for _, ag := range c.Agents {
		if ag.Transport == TransportLocal {
			localCount++
		}
	}
	if localCount == 0 {
		return errors.New("agent mode requires at least one agent with transport: local")
	}
	return nil
}

// PrimaryBot returns the active bot ID and config when running in single-bot mode.
func (c *Config) PrimaryBot() (string, FeishuConfig) {
	for id, fc := range c.FeishuBots {
		return id, fc
	}
	return "default", c.Feishu
}

// Bot looks up a Feishu bot config by logical botID.
func (c *Config) Bot(botID string) (FeishuConfig, bool) {
	if fc, ok := c.FeishuBots[botID]; ok {
		return fc, true
	}
	if (botID == "" || botID == "default") && c.Feishu.AppID != "" {
		return c.Feishu, true
	}
	return FeishuConfig{}, false
}

// ResolvedAppSecret returns the primary Feishu app secret from literal config or environment.
func (c *Config) ResolvedAppSecret() string {
	_, fc := c.PrimaryBot()
	return fc.ResolvedAppSecret()
}

// ResolvedRemoteToken returns the agent node token from literal config, process env, or env_file.
func (c *Config) ResolvedRemoteToken() string {
	if strings.TrimSpace(c.RemoteHub.resolvedToken) != "" {
		return strings.TrimSpace(c.RemoteHub.resolvedToken)
	}
	return resolveValue(c.RemoteHub.Token, c.RemoteHub.TokenEnv, c.envValues)
}

// NodeToken returns the configured token for a given remote node ID.
func (c *Config) NodeToken(nodeID string) string {
	entry, ok := c.Server.AgentTokens[nodeID]
	if !ok {
		return ""
	}
	if strings.TrimSpace(entry.resolvedToken) != "" {
		return strings.TrimSpace(entry.resolvedToken)
	}
	return resolveValue(entry.Token, entry.TokenEnv, c.envValues)
}

// IsSenderAllowed checks whether an open_id is permitted to trigger the hub.
func (c *Config) IsSenderAllowed(openID string) bool {
	return openID != "" && slices.Contains(c.Feishu.AllowedSenders, openID)
}

// ActivatedMS returns the configured cutoff timestamp in Unix milliseconds, or fallbackMS if unset.
func (c *Config) ActivatedMS(fallbackMS int64) int64 {
	if c.Feishu.ActivatedAt == "" {
		return fallbackMS
	}
	t, err := time.Parse(time.RFC3339Nano, c.Feishu.ActivatedAt)
	if err != nil {
		return fallbackMS
	}
	return t.UnixMilli()
}

// LocalAgents returns all agents configured with local transport.
func (c *Config) LocalAgents() map[string]AgentConfig {
	out := make(map[string]AgentConfig)
	for id, ag := range c.Agents {
		if ag.Transport == TransportLocal {
			out[id] = ag
		}
	}
	return out
}

// ResolveSecret returns literal if non-empty, otherwise reads envName from process environment.
func ResolveSecret(literal, envName string) string {
	return resolveValue(literal, envName, nil)
}

// ParseEnvFile parses a dotenv-style KEY=VALUE file, ignoring blank lines and `#` comments.
func ParseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	values := make(map[string]string)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
			firstLine = false
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "export ") || strings.HasPrefix(trimmed, "export\t") {
			trimmed = strings.TrimSpace(trimmed[len("export"):])
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		values[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func (c *Config) resolveAllCredentials() {
	c.RemoteHub.resolvedToken = resolveValue(c.RemoteHub.Token, c.RemoteHub.TokenEnv, c.envValues)
	if len(c.Server.AgentTokens) > 0 {
		resolvedMap := make(map[string]AgentTokenConfig, len(c.Server.AgentTokens))
		for id, entry := range c.Server.AgentTokens {
			entry.resolvedToken = resolveValue(entry.Token, entry.TokenEnv, c.envValues)
			resolvedMap[id] = entry
		}
		c.Server.AgentTokens = resolvedMap
	}
	if c.Feishu.hasAnyConfig() {
		c.Feishu.resolveFields(c.envValues)
	}
	if len(c.FeishuBots) > 0 {
		resolvedBots := make(map[string]FeishuConfig, len(c.FeishuBots))
		for id, fc := range c.FeishuBots {
			fc.resolveFields(c.envValues)
			resolvedBots[id] = fc
		}
		c.FeishuBots = resolvedBots
	}
}

func (f FeishuConfig) hasAnyConfig() bool {
	return f.AppID != "" || f.AppIDEnv != "" ||
		f.AppSecret != "" || f.AppSecretEnv != "" ||
		f.TenantKey != "" || f.TenantKeyEnv != "" ||
		f.BotOpenID != "" || f.BotOpenIDEnv != "" ||
		f.OwnerOpenID != "" || f.OwnerOpenIDEnv != ""
}

func (f *FeishuConfig) resolveFields(fileEnv map[string]string) {
	f.AppID = resolveValue(f.AppID, f.AppIDEnv, fileEnv)
	f.TenantKey = resolveValue(f.TenantKey, f.TenantKeyEnv, fileEnv)
	f.BotOpenID = resolveValue(f.BotOpenID, f.BotOpenIDEnv, fileEnv)
	f.OwnerOpenID = resolveValue(f.OwnerOpenID, f.OwnerOpenIDEnv, fileEnv)
	f.resolvedAppSecret = resolveValue(f.AppSecret, f.AppSecretEnv, fileEnv)
}

func resolveValue(literal, envName string, fileEnv map[string]string) string {
	if strings.TrimSpace(literal) != "" {
		return strings.TrimSpace(literal)
	}
	key := strings.TrimSpace(envName)
	if key == "" {
		return ""
	}
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if fileEnv != nil {
		if v := strings.TrimSpace(fileEnv[key]); v != "" {
			return v
		}
	}
	return ""
}

func isPlaceholderValue(v string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(v)), "REPLACE_WITH_")
}

// BaseDir returns the configuration directory used to resolve relative paths.
func (c *Config) BaseDir() string {
	return c.baseDir
}

// ResolvePath resolves a path (supporting ~/ and relative paths) against baseDir.
func ResolvePath(baseDir, p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if baseDir == "" {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func compactStrings(items []string) []string {
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
