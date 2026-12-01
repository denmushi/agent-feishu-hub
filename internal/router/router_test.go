package router

import (
	"testing"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/denmushi/agent-feishu-hub/internal/store"
)

func testConfig() *config.Config {
	return &config.Config{
		Mode: config.ModeStandalone,
		Feishu: config.FeishuConfig{
			AppID:       "cli_1",
			AppSecret:   "sec_1",
			OwnerOpenID: "ou_owner",
		},
		Agents: map[string]config.AgentConfig{
			"agy-local":  {Transport: config.TransportLocal, Driver: config.DriverAGY},
			"agy-remote": {Transport: config.TransportRemote, Driver: config.DriverAGY},
		},
		Routes: []config.RouteRule{
			{
				Name:        "prefix-remote",
				Match:       config.RouteMatch{Prefix: "/remote"},
				Target:      "agy-remote",
				StripPrefix: true,
			},
			{
				Name:   "work-bot-p2p",
				Match:  config.RouteMatch{BotID: "work", SourceType: model.SourcePrivateChat},
				Target: "agy-remote",
			},
			{
				Name:   "doc-comment",
				Match:  config.RouteMatch{SourceType: model.SourceDocumentComment},
				Target: "agy-local",
			},
			{
				Name:   "group-fixed",
				Match:  config.RouteMatch{SourceType: model.SourceGroupMention, ChatID: "oc_grp1"},
				Target: "agy-local",
			},
			{
				Name:   "p2p-default",
				Match:  config.RouteMatch{SourceType: model.SourcePrivateChat},
				Target: "agy-local",
			},
		},
	}
}

func TestRouterCommandsManagerSessionAndPrefix(t *testing.T) {
	r := New(testConfig())

	// Built-in /trace command works.
	dec, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourcePrivateChat,
		ChatID:     "oc_p2p",
		Text:       "/trace FS-000012",
	}, nil, nil)
	if err != nil || dec.Command != CmdTrace || dec.CommandArg != "FS-000012" {
		t.Fatalf("unexpected command decision: %+v err=%v", dec, err)
	}

	// /reset targets the unified manager session key for default or specified agent.
	resetDec, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourcePrivateChat,
		ChatID:     "oc_p2p",
		Text:       "/reset",
	}, nil, nil)
	if err != nil || resetDec.Command != CmdReset || resetDec.SessionKey != "manager:default:agy-local" {
		t.Fatalf("unexpected reset decision: %+v err=%v", resetDec, err)
	}

	resetArg, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourcePrivateChat,
		ChatID:     "oc_p2p",
		Text:       "/reset agy-remote",
	}, nil, nil)
	if err != nil || resetArg.Command != CmdReset || resetArg.SessionKey != "manager:default:agy-remote" {
		t.Fatalf("unexpected reset-with-arg decision: %+v err=%v", resetArg, err)
	}

	// /cancel routes directly to the manager session.
	cancelPass, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourcePrivateChat,
		ChatID:     "oc_p2p",
		Text:       "/cancel please stop",
	}, nil, nil)
	if err != nil || cancelPass.Command != CmdNone || cancelPass.AgentID != "agy-local" || cancelPass.SessionKey != "manager:default:agy-local" {
		t.Fatalf("expected /cancel to pass through to manager, got %+v err=%v", cancelPass, err)
	}

	// All channels targeting the same bot+agent share the single persistent manager session.
	lookup := func(key string) (store.SessionRecord, bool, error) {
		if key == "manager:default:agy-local" {
			return store.SessionRecord{
				SessionKey:     key,
				BotID:          "default",
				AgentID:        "agy-local",
				ConversationID: "conv-manager-1",
			}, true, nil
		}
		return store.SessionRecord{}, false, nil
	}

	p2pDec, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourcePrivateChat,
		ChatID:     "oc_p2p",
		Text:       "hello from p2p",
	}, nil, lookup)
	if err != nil || p2pDec.SessionKey != "manager:default:agy-local" || p2pDec.ConversationID != "conv-manager-1" {
		t.Fatalf("unexpected p2p manager decision: %+v err=%v", p2pDec, err)
	}

	grpDec, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourceGroupMention,
		ChatID:     "oc_grp1",
		MessageID:  "om_grp_1",
		Text:       "hello from group",
	}, nil, lookup)
	if err != nil || grpDec.SessionKey != "manager:default:agy-local" || grpDec.ConversationID != "conv-manager-1" {
		t.Fatalf("unexpected group manager decision: %+v err=%v", grpDec, err)
	}

	// Prefix beats default rule and targets its configured manager session.
	prefDec, err := r.Resolve(model.IncomingEvent{
		BotID:      "default",
		SourceType: model.SourceGroupMention,
		ChatID:     "oc_grp1",
		MessageID:  "om_1",
		Text:       "/remote check disk space",
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prefDec.AgentID != "agy-remote" || prefDec.PromptText != "check disk space" || prefDec.SessionKey != "manager:default:agy-remote" {
		t.Fatalf("unexpected prefix decision: %+v", prefDec)
	}
}

func TestRouterReplyContextAndQuotedFollowup(t *testing.T) {
	r := New(testConfig())

	link := &store.MessageLink{
		FeishuMessageID: "om_bot_report",
		SessionKey:      "manager:personal:agy-remote",
		AgentID:         "agy-remote",
		TraceID:         "FS-000001",
		WorkerID:        "worker-log-01",
	}
	followup, err := r.Resolve(model.IncomingEvent{
		BotID:      "personal",
		SourceType: model.SourcePrivateChat,
		ChatID:     "oc_owner_p2p",
		ParentID:   "om_bot_report",
		MessageID:  "om_owner_q",
		Text:       "dig deeper into field X",
	}, link, func(key string) (store.SessionRecord, bool, error) {
		if key == "manager:personal:agy-remote" {
			return store.SessionRecord{
				SessionKey:     key,
				BotID:          "personal",
				AgentID:        "agy-remote",
				ConversationID: "conv-mgr-remote",
			}, true, nil
		}
		return store.SessionRecord{}, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if followup.AgentID != "agy-remote" || followup.SessionKey != "manager:personal:agy-remote" || followup.ConversationID != "conv-mgr-remote" {
		t.Fatalf("unexpected quoted follow-up routing: %+v", followup)
	}
	if followup.ReplyContext == nil || followup.ReplyContext.QuotedMessageID != "om_bot_report" || followup.ReplyContext.QuotedTraceID != "FS-000001" || followup.ReplyContext.QuotedWorkerID != "worker-log-01" {
		t.Fatalf("expected full ReplyContext, got %+v", followup.ReplyContext)
	}
}
