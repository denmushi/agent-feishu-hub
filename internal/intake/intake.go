package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const (
	defaultPastWindow   = 10 * time.Minute
	defaultFutureWindow = 30 * time.Second
)

var (
	identityPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	timePattern     = regexp.MustCompile(`^[0-9]{13}$`)
	mentionPattern  = regexp.MustCompile(`^@_user_[0-9]+$`)
)

// Options controls which incoming Feishu events are accepted and verified.
type Options struct {
	AppID                  string
	TenantKey              string
	BotOpenID              string
	AllowedSenders         []string
	ActivatedMS            int64
	EnableGroupMentions    bool
	EnableDocumentComments bool
	AllowedDocuments       []config.DocumentScope
	MaxPastAge             time.Duration
}

type messageEnvelope struct {
	Schema string `json:"schema"`
	Header struct {
		EventType string `json:"event_type"`
		EventID   string `json:"event_id"`
		AppID     string `json:"app_id"`
		Tenant    string `json:"tenant_key"`
		Created   string `json:"create_time"`
	} `json:"header"`
	Event struct {
		Sender struct {
			Type   string `json:"sender_type"`
			Tenant string `json:"tenant_key"`
			ID     struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
		} `json:"sender"`
		Message struct {
			ID       string `json:"message_id"`
			RootID   string `json:"root_id"`
			ParentID string `json:"parent_id"`
			ThreadID string `json:"thread_id"`
			ChatID   string `json:"chat_id"`
			ChatType string `json:"chat_type"`
			Type     string `json:"message_type"`
			Content  string `json:"content"`
			Created  string `json:"create_time"`
			Mentions []struct {
				ID struct {
					OpenID string `json:"open_id"`
				} `json:"id"`
				Type   string `json:"mentioned_type"`
				Key    string `json:"key"`
				Tenant string `json:"tenant_key"`
			} `json:"mentions"`
		} `json:"message"`
	} `json:"event"`
}

// ParseEvent validates and normalizes a raw Feishu WS event payload.
func ParseEvent(raw []byte, opts Options, now time.Time) (model.IncomingEvent, bool, string) {
	if len(raw) == 0 || len(raw) > 256000 {
		return model.IncomingEvent{}, false, "invalid_envelope"
	}
	var peek struct {
		Schema string `json:"schema"`
		Header struct {
			EventType string `json:"event_type"`
		} `json:"header"`
	}
	if json.Unmarshal(raw, &peek) != nil {
		return model.IncomingEvent{}, false, "invalid_envelope"
	}
	if peek.Schema != "2.0" {
		return model.IncomingEvent{}, false, "unsupported_schema"
	}
	switch peek.Header.EventType {
	case "im.message.receive_v1":
		return parseMessageEvent(raw, opts, now)
	case documentCommentEvent:
		return parseCommentEvent(raw, opts, now)
	default:
		return model.IncomingEvent{}, false, "unsupported_event_type"
	}
}

func parseMessageEvent(raw []byte, opts Options, now time.Time) (model.IncomingEvent, bool, string) {
	var e messageEnvelope
	if json.Unmarshal(raw, &e) != nil {
		return model.IncomingEvent{}, false, "invalid_envelope"
	}
	h, sender, m := e.Header, e.Event.Sender, e.Event.Message

	if h.AppID == "" || h.AppID != opts.AppID {
		return model.IncomingEvent{}, false, "app_mismatch"
	}
	if opts.TenantKey != "" && (h.Tenant != opts.TenantKey || (sender.Tenant != "" && sender.Tenant != opts.TenantKey)) {
		return model.IncomingEvent{}, false, "tenant_mismatch"
	}
	if sender.Type != "user" {
		return model.IncomingEvent{}, false, "sender_not_user"
	}
	if !validID(sender.ID.OpenID, "ou_") || !slices.Contains(opts.AllowedSenders, sender.ID.OpenID) {
		return model.IncomingEvent{}, false, "sender_not_allowed"
	}
	if !identityPattern.MatchString(h.EventID) {
		return model.IncomingEvent{}, false, "event_id_format"
	}
	if !validID(m.ID, "om_") || !validID(m.ChatID, "oc_") {
		return model.IncomingEvent{}, false, "message_or_chat_id_format"
	}
	if !SupportedMessageType(m.Type) {
		return model.IncomingEvent{}, false, "unsupported_message_type"
	}

	msgTime, ok := parseTimestampWindow(m.Created, opts, now)
	if !ok {
		return model.IncomingEvent{}, false, "message_time_out_of_window"
	}
	if _, ok := parseTimestampWindow(h.Created, opts, now); !ok {
		return model.IncomingEvent{}, false, "event_time_out_of_window"
	}

	content, err := ParseMessageContent(m.Type, m.Content)
	if err != nil {
		return model.IncomingEvent{}, false, "invalid_message_content"
	}
	rawText := ExtractText(m.Type, content)
	if m.Type == "text" && (strings.TrimSpace(rawText) == "" || len(utf16.Encode([]rune(rawText))) > 40000) {
		return model.IncomingEvent{}, false, "empty_or_oversized_text"
	}

	var srcType model.SourceType
	var botMentionKeys []string

	switch m.ChatType {
	case "p2p":
		srcType = model.SourcePrivateChat
	case "group":
		if !opts.EnableGroupMentions || !validID(opts.BotOpenID, "ou_") || len(m.Mentions) > 100 {
			return model.IncomingEvent{}, false, "group_mentions_disabled"
		}
		found := false
		for _, mention := range m.Mentions {
			if mention.ID.OpenID != opts.BotOpenID {
				continue
			}
			if mention.Type != "" && mention.Type != "bot" {
				continue
			}
			if !mentionPattern.MatchString(mention.Key) {
				continue
			}
			if AuthoredMention(m.Type, rawText, content, mention.Key, opts.BotOpenID) {
				found = true
				botMentionKeys = append(botMentionKeys, mention.Key)
			}
		}
		if !found {
			return model.IncomingEvent{}, false, "missing_verified_bot_mention"
		}
		srcType = model.SourceGroupMention
	default:
		return model.IncomingEvent{}, false, "unsupported_chat_type"
	}

	cleanText := rawText
	if len(botMentionKeys) > 0 {
		cleanText = StripMentionKeys(rawText, botMentionKeys)
	}
	// Strip bot open_id token in post text extraction if present.
	if m.Type == "post" && opts.BotOpenID != "" {
		cleanText = StripMentionKeys(cleanText, []string{opts.BotOpenID})
	}

	tenant := h.Tenant
	if tenant == "" {
		tenant = opts.TenantKey
	}

	ev := model.IncomingEvent{
		SourceKey:    MessageSourceKey(opts.AppID, m.ID),
		SourceType:   srcType,
		EventID:      h.EventID,
		AppID:        opts.AppID,
		TenantKey:    tenant,
		SenderOpenID: sender.ID.OpenID,
		ChatID:       m.ChatID,
		ChatType:     m.ChatType,
		MessageID:    m.ID,
		RootID:       m.RootID,
		ParentID:     m.ParentID,
		ThreadID:     m.ThreadID,
		MessageType:  m.Type,
		RawContent:   m.Content,
		Text:         cleanText,
		Resources:    ExtractResources(content, m.ID),
		CreatedAtMS:  msgTime,
	}
	return ev, true, "accepted"
}

// MessageSourceKey produces the deterministic deduplication key for a Feishu IM message.
func MessageSourceKey(appID, messageID string) string {
	sum := sha256.Sum256([]byte("msg:" + appID + ":" + messageID))
	return hex.EncodeToString(sum[:])
}

func parseTimestampWindow(raw string, opts Options, now time.Time) (int64, bool) {
	if !timePattern.MatchString(raw) {
		return 0, false
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	if opts.ActivatedMS > 0 && ts < opts.ActivatedMS {
		return 0, false
	}
	if ts > now.UnixMilli()+defaultFutureWindow.Milliseconds() {
		return 0, false
	}
	pastLimit := opts.MaxPastAge
	if pastLimit <= 0 {
		pastLimit = defaultPastWindow
	}
	if now.UnixMilli()-ts > pastLimit.Milliseconds() {
		return 0, false
	}
	return ts, true
}

func validID(v, prefix string) bool {
	if !strings.HasPrefix(v, prefix) || len(v) <= len(prefix) || len(v) > 128 {
		return false
	}
	return identityPattern.MatchString(v)
}
