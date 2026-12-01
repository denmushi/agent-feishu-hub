package router

import (
	"errors"
	"fmt"
	"strings"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/denmushi/agent-feishu-hub/internal/store"
)

var ErrNoRouteMatched = errors.New("no route matched incoming event")

// CommandType identifies built-in control commands handled directly by the hub.
type CommandType string

const (
	CmdNone   CommandType = ""
	CmdAgents CommandType = "agents"
	CmdReset  CommandType = "reset"
	CmdTrace  CommandType = "trace"
	CmdHelp   CommandType = "help"
)

// Decision is the routing outcome for a single incoming Feishu event.
type Decision struct {
	Command        CommandType
	CommandArg     string
	AgentID        string
	SessionKey     string
	ConversationID string
	PromptText     string
	ReplyMode      model.ReplyMode
	ReplyContext   *model.ReplyContext
	MatchedRule    string
}

// Router resolves built-in commands, prefix overrides, sticky sessions, and static route rules.
type Router struct {
	cfg *config.Config
}

// New creates a Router backed by cfg.
func New(cfg *config.Config) *Router {
	return &Router{cfg: cfg}
}

// ParseCommand checks whether text is a built-in hub control command.
func ParseCommand(text string) (CommandType, string) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return CmdNone, ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return CmdNone, ""
	}
	cmd := strings.ToLower(fields[0])
	arg := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
	switch cmd {
	case "/agents":
		return CmdAgents, arg
	case "/reset":
		return CmdReset, arg
	case "/trace":
		return CmdTrace, arg
	case "/help":
		return CmdHelp, arg
	default:
		return CmdNone, ""
	}
}

func effectiveBotID(botID string) string {
	if strings.TrimSpace(botID) == "" {
		return "default"
	}
	return strings.TrimSpace(botID)
}

// ManagerSessionKey returns the single persistent manager session key scoped by botID and agentID.
func ManagerSessionKey(botID, agentID string) string {
	return fmt.Sprintf("manager:%s:%s", effectiveBotID(botID), strings.TrimSpace(agentID))
}

// Resolve determines the target agent, persistent manager session key, reply context, and cleaned prompt text.
func (r *Router) Resolve(
	ev model.IncomingEvent,
	parentLink *store.MessageLink,
	lookupSession func(sessionKey string) (store.SessionRecord, bool, error),
) (Decision, error) {
	if cmd, arg := ParseCommand(ev.Text); cmd != CmdNone {
		targetKey := ""
		if cmd == CmdReset {
			targetAgent := strings.TrimSpace(arg)
			if targetAgent == "" && parentLink != nil && parentLink.AgentID != "" {
				targetAgent = parentLink.AgentID
			}
			if targetAgent == "" {
				if rule, _, ok := r.matchRule(ev, false); ok {
					targetAgent = rule.Target
				}
			}
			if targetAgent != "" {
				targetKey = ManagerSessionKey(ev.BotID, targetAgent)
			}
		}
		return Decision{
			Command:    cmd,
			CommandArg: arg,
			SessionKey: targetKey,
			ReplyMode:  effectiveReplyMode(ev.SourceType, model.ReplyModeAuto),
		}, nil
	}

	var replyCtx *model.ReplyContext
	if parentLink != nil {
		replyCtx = &model.ReplyContext{
			QuotedMessageID: parentLink.FeishuMessageID,
			QuotedTraceID:   parentLink.TraceID,
			QuotedWorkerID:  parentLink.WorkerID,
			QuotedAgentID:   parentLink.AgentID,
		}
	}

	// 1. Explicit prefix rule always takes highest priority.
	if rule, strippedText, ok := r.matchRule(ev, true); ok {
		return r.buildDecision(ev, rule.Target, strippedText, rule.ReplyMode, ruleName(rule), replyCtx, lookupSession), nil
	}

	// 2. Quoted outbound bot reply preserves the original target agent when still configured.
	if parentLink != nil && parentLink.AgentID != "" {
		if _, exists := r.cfg.Agents[parentLink.AgentID]; exists {
			return r.buildDecision(ev, parentLink.AgentID, strings.TrimSpace(ev.Text), model.ReplyModeAuto, "reply_link", replyCtx, lookupSession), nil
		}
	}

	// 3. Fallback to non-prefix route rules in declaration order.
	if rule, strippedText, ok := r.matchRule(ev, false); ok {
		return r.buildDecision(ev, rule.Target, strippedText, rule.ReplyMode, ruleName(rule), replyCtx, lookupSession), nil
	}

	return Decision{}, ErrNoRouteMatched
}

func (r *Router) buildDecision(
	ev model.IncomingEvent,
	agentID string,
	promptText string,
	configuredReplyMode model.ReplyMode,
	matchedRule string,
	replyCtx *model.ReplyContext,
	lookupSession func(sessionKey string) (store.SessionRecord, bool, error),
) Decision {
	sessKey := ManagerSessionKey(ev.BotID, agentID)
	var convID string
	if lookupSession != nil {
		if sess, found, err := lookupSession(sessKey); err == nil && found && sess.AgentID == agentID {
			convID = sess.ConversationID
		}
	}
	return Decision{
		AgentID:        agentID,
		SessionKey:     sessKey,
		ConversationID: convID,
		PromptText:     promptText,
		ReplyMode:      effectiveReplyMode(ev.SourceType, configuredReplyMode),
		ReplyContext:   replyCtx,
		MatchedRule:    matchedRule,
	}
}

func (r *Router) matchRule(ev model.IncomingEvent, prefixOnly bool) (config.RouteRule, string, bool) {
	trimmed := strings.TrimSpace(ev.Text)
	botID := effectiveBotID(ev.BotID)
	for _, rule := range r.cfg.Routes {
		hasPrefix := strings.TrimSpace(rule.Match.Prefix) != ""
		if prefixOnly != hasPrefix {
			continue
		}
		if rule.Match.BotID != "" && rule.Match.BotID != botID {
			continue
		}
		if rule.Match.SourceType != "" && rule.Match.SourceType != ev.SourceType {
			continue
		}
		if rule.Match.ChatID != "" && rule.Match.ChatID != ev.ChatID {
			continue
		}
		if rule.Match.SenderOpenID != "" && rule.Match.SenderOpenID != ev.SenderOpenID {
			continue
		}
		if hasPrefix {
			rest, matched := matchPrefix(trimmed, strings.TrimSpace(rule.Match.Prefix))
			if !matched {
				continue
			}
			if rule.StripPrefix {
				return rule, rest, true
			}
			return rule, trimmed, true
		}
		return rule, trimmed, true
	}
	return config.RouteRule{}, "", false
}

func matchPrefix(text, prefix string) (string, bool) {
	if text == prefix {
		return "", true
	}
	if strings.HasPrefix(text, prefix) {
		after := text[len(prefix):]
		if len(after) > 0 && (after[0] == ' ' || after[0] == '\t' || after[0] == '\n' || after[0] == ':') {
			return strings.TrimSpace(strings.TrimPrefix(after, ":")), true
		}
	}
	return "", false
}

func effectiveReplyMode(src model.SourceType, configured model.ReplyMode) model.ReplyMode {
	if configured != "" && configured != model.ReplyModeAuto {
		return configured
	}
	switch src {
	case model.SourceGroupMention:
		return model.ReplyModeThread
	case model.SourceDocumentComment:
		return model.ReplyModeOwnerPrivateChat
	default:
		return model.ReplyModePrivateChat
	}
}

func ruleName(rule config.RouteRule) string {
	if rule.Name != "" {
		return rule.Name
	}
	if rule.Match.Prefix != "" {
		return "prefix:" + rule.Match.Prefix
	}
	return "target:" + rule.Target
}
