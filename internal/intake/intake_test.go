package intake

import (
	"fmt"
	"testing"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

func baseOptions(now time.Time) Options {
	return Options{
		AppID:                  "cli_bot1",
		TenantKey:              "tenant_1",
		BotOpenID:              "ou_bot_1",
		AllowedSenders:         []string{"ou_owner_1"},
		ActivatedMS:            now.Add(-time.Hour).UnixMilli(),
		EnableGroupMentions:    true,
		EnableDocumentComments: true,
	}
}

func TestParsePrivateChatTextAndImage(t *testing.T) {
	now := time.Unix(1700000000, 0)
	opts := baseOptions(now)
	ts := fmt.Sprintf("%d", now.Add(-10*time.Second).UnixMilli())

	rawText := fmt.Sprintf(`{
		"schema": "2.0",
		"header": {"event_type":"im.message.receive_v1","event_id":"evt_1","app_id":"cli_bot1","tenant_key":"tenant_1","create_time":%q},
		"event": {
			"sender": {"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message": {
				"message_id":"om_msg_1","chat_id":"oc_p2p_1","chat_type":"p2p","message_type":"text",
				"content":"{\"text\":\"/agy hello\"}","create_time":%q
			}
		}
	}`, ts, ts)

	ev, ok, reason := ParseEvent([]byte(rawText), opts, now)
	if !ok {
		t.Fatalf("expected accepted, got reason=%q", reason)
	}
	if ev.SourceType != model.SourcePrivateChat || ev.Text != "/agy hello" || ev.MessageID != "om_msg_1" {
		t.Fatalf("unexpected event: %+v", ev)
	}

	rawPost := fmt.Sprintf(`{
		"schema": "2.0",
		"header": {"event_type":"im.message.receive_v1","event_id":"evt_2","app_id":"cli_bot1","tenant_key":"tenant_1","create_time":%q},
		"event": {
			"sender": {"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message": {
				"message_id":"om_msg_2","chat_id":"oc_p2p_1","chat_type":"p2p","message_type":"post",
				"content":"{\"zh_cn\":{\"title\":\"看图\",\"content\":[[{\"tag\":\"text\",\"text\":\"请分析\"},{\"tag\":\"img\",\"image_key\":\"img_v2_abc\"}]]}}","create_time":%q
			}
		}
	}`, ts, ts)

	ev2, ok, reason := ParseEvent([]byte(rawPost), opts, now)
	if !ok {
		t.Fatalf("expected post accepted, got reason=%q", reason)
	}
	if len(ev2.Resources) != 1 || ev2.Resources[0].Key != "img_v2_abc" || ev2.Resources[0].Type != "image" {
		t.Fatalf("unexpected resources: %+v", ev2.Resources)
	}
}

func TestParseGroupMentionAndFiltering(t *testing.T) {
	now := time.Unix(1700000000, 0)
	opts := baseOptions(now)
	ts := fmt.Sprintf("%d", now.Add(-5*time.Second).UnixMilli())

	// Valid group @bot message with prefix after mention
	rawGroup := fmt.Sprintf(`{
		"schema": "2.0",
		"header": {"event_type":"im.message.receive_v1","event_id":"evt_g1","app_id":"cli_bot1","tenant_key":"tenant_1","create_time":%q},
		"event": {
			"sender": {"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message": {
				"message_id":"om_g1","root_id":"om_root","chat_id":"oc_grp_1","chat_type":"group","message_type":"text",
				"content":"{\"text\":\"@_user_1 /mb check status\"}","create_time":%q,
				"mentions":[{"id":{"open_id":"ou_bot_1"},"mentioned_type":"bot","key":"@_user_1","tenant_key":"tenant_1"}]
			}
		}
	}`, ts, ts)

	ev, ok, reason := ParseEvent([]byte(rawGroup), opts, now)
	if !ok {
		t.Fatalf("expected group mention accepted, got reason=%q", reason)
	}
	if ev.SourceType != model.SourceGroupMention || ev.Text != "/mb check status" || ev.RootID != "om_root" {
		t.Fatalf("unexpected group event: %+v", ev)
	}

	// Unauthorized sender must be rejected
	unauth := fmt.Sprintf(`{
		"schema": "2.0",
		"header": {"event_type":"im.message.receive_v1","event_id":"evt_g2","app_id":"cli_bot1","tenant_key":"tenant_1","create_time":%q},
		"event": {
			"sender": {"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_stranger"}},
			"message": {
				"message_id":"om_g2","chat_id":"oc_grp_1","chat_type":"group","message_type":"text",
				"content":"{\"text\":\"@_user_1 hi\"}","create_time":%q,
				"mentions":[{"id":{"open_id":"ou_bot_1"},"mentioned_type":"bot","key":"@_user_1","tenant_key":"tenant_1"}]
			}
		}
	}`, ts, ts)
	if _, ok, reason := ParseEvent([]byte(unauth), opts, now); ok || reason != "sender_not_allowed" {
		t.Fatalf("expected sender_not_allowed, got ok=%v reason=%q", ok, reason)
	}

	// Old timestamp before activated_at must be rejected
	oldTs := fmt.Sprintf("%d", now.Add(-2*time.Hour).UnixMilli())
	oldMsg := fmt.Sprintf(`{
		"schema": "2.0",
		"header": {"event_type":"im.message.receive_v1","event_id":"evt_old","app_id":"cli_bot1","tenant_key":"tenant_1","create_time":%q},
		"event": {
			"sender": {"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message": {
				"message_id":"om_old","chat_id":"oc_p2p_1","chat_type":"p2p","message_type":"text",
				"content":"{\"text\":\"old\"}","create_time":%q
			}
		}
	}`, oldTs, oldTs)
	if _, ok, _ := ParseEvent([]byte(oldMsg), opts, now); ok {
		t.Fatalf("expected old message to be rejected")
	}
}

func TestParseDocumentCommentEvent(t *testing.T) {
	now := time.Unix(1700000000, 0)
	opts := baseOptions(now)
	ts := fmt.Sprintf("%d", now.Add(-5*time.Second).UnixMilli())

	rawComment := fmt.Sprintf(`{
		"schema": "2.0",
		"header": {"event_type":"drive.notice.comment_add_v1","event_id":"evt_c1","app_id":"cli_bot1","tenant_key":"tenant_1","create_time":%q},
		"event": {
			"comment_id":"cmt_1",
			"reply_id":"rep_1",
			"is_mentioned":true,
			"notice_meta":{
				"from_user_type":"user",
				"from_user_id":{"open_id":"ou_owner_1"},
				"to_user_id":{"open_id":"ou_bot_1"},
				"file_type":"bitable",
				"file_token":"bas_tok_1",
				"notice_type":"add_comment"
			}
		}
	}`, ts)

	ev, ok, reason := ParseEvent([]byte(rawComment), opts, now)
	if !ok {
		t.Fatalf("expected comment event accepted, got reason=%q", reason)
	}
	if ev.SourceType != model.SourceDocumentComment || ev.Comment == nil {
		t.Fatalf("unexpected comment event: %+v", ev)
	}
	if ev.Comment.FileType != "bitable" || ev.Comment.FileToken != "bas_tok_1" || ev.Comment.ReplyID != "rep_1" {
		t.Fatalf("unexpected comment meta: %+v", ev.Comment)
	}

	// Restricted document list blocks unlisted documents
	opts.AllowedDocuments = []config.DocumentScope{{FileType: "docx", FileToken: "dox_other"}}
	if _, ok, reason := ParseEvent([]byte(rawComment), opts, now); ok || reason != "comment_document_not_enabled" {
		t.Fatalf("expected comment_document_not_enabled, got ok=%v reason=%q", ok, reason)
	}
}
