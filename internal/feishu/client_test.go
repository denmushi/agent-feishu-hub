package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denmushi/agent-feishu-hub/internal/model"
	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestSplitReplyTextAndChunkUUID(t *testing.T) {
	short := "hello feishu"
	parts := SplitReplyText(short)
	if len(parts) != 1 || parts[0] != short {
		t.Fatalf("expected single chunk, got %#v", parts)
	}

	// Build a multi-line payload larger than maxFeishuReplyJSONBytes (140KB).
	line := strings.Repeat("a", 500) + "\n"
	long := strings.Repeat(line, 350) // ~175KB
	chunks := SplitReplyText(long)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if !fitsFeishuJSONLimit(c) {
			t.Fatalf("chunk %d exceeds feishu json limit (len=%d)", i, len(c))
		}
		id := chunkUUID("req-1234567890", i, len(chunks))
		if len(id) > 50 || id == "" {
			t.Fatalf("invalid chunk uuid %q", id)
		}
	}
}

func TestRecordLocationAndURL(t *testing.T) {
	anchor := map[string]any{
		"table":  "tblABC123",
		"record": "recXYZ789",
		"view":   "vew001",
	}
	loc := parseRecordLocation(anchor)
	if loc == nil || loc.TableID != "tblABC123" || loc.RecordID != "recXYZ789" || loc.ViewID != "vew001" {
		t.Fatalf("unexpected location: %+v", loc)
	}
	gotURL := buildRecordURL("https://foo.feishu.cn/base/basTok1", loc)
	if !strings.Contains(gotURL, "table=tblABC123") || !strings.Contains(gotURL, "record=recXYZ789") || !strings.Contains(gotURL, "view=vew001") {
		t.Fatalf("unexpected record URL: %q", gotURL)
	}
}

func TestSDKClientAtomicActions(t *testing.T) {
	var paths []string
	var lastOpenIDReceiveType string
	var lastMsgType string
	var lastMsgContent string
	var lastUploadedName string
	var lastUploadedType string
	var lastCommentText string
	var lastReactionEmoji string
	var lastCommentReactionEmoji string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/open-apis/im/v1/files" && r.Method == http.MethodPost {
			if err := r.ParseMultipartForm(10 << 20); err != nil {
				t.Errorf("ParseMultipartForm: %v", err)
			} else {
				lastUploadedName = r.FormValue("file_name")
				lastUploadedType = r.FormValue("file_type")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"file_key":"file_key_99"}}`))
			return
		}

		body, _ := io.ReadAll(r.Body)

		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"t-test","expire":7200}`))
		case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodPost:
			lastOpenIDReceiveType = r.URL.Query().Get("receive_id_type")
			var parsed struct {
				MsgType string `json:"msg_type"`
				Content string `json:"content"`
			}
			_ = json.Unmarshal(body, &parsed)
			lastMsgType = parsed.MsgType
			lastMsgContent = parsed.Content
			_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_sent_99"}}`))
		case r.URL.Path == "/open-apis/drive/v1/files/docTok/comments/cmt1/replies" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"reply_id":"rep1","user_id":"ou_owner","reactions":[]}],"has_more":false}}`))
		case r.URL.Path == "/open-apis/drive/v1/files/docTok/comments/cmt1/replies" && r.Method == http.MethodPost:
			var parsed struct {
				Content struct {
					Elements []struct {
						TextRun struct {
							Text string `json:"text"`
						} `json:"text_run"`
					} `json:"elements"`
				} `json:"content"`
			}
			_ = json.Unmarshal(body, &parsed)
			if len(parsed.Content.Elements) > 0 {
				lastCommentText = parsed.Content.Elements[0].TextRun.Text
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"reply_id":"rep_77"}}`))
		case r.URL.Path == "/open-apis/drive/v2/files/docTok/comments/reaction" && r.Method == http.MethodPost:
			var parsed struct {
				ReactionType string `json:"reaction_type"`
			}
			_ = json.Unmarshal(body, &parsed)
			lastCommentReactionEmoji = parsed.ReactionType
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case r.URL.Path == "/open-apis/im/v1/messages/om_target/reactions" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[],"has_more":false}}`))
		case r.URL.Path == "/open-apis/im/v1/messages/om_target/reactions" && r.Method == http.MethodPost:
			var parsed struct {
				ReactionType struct {
					EmojiType string `json:"emoji_type"`
				} `json:"reaction_type"`
			}
			_ = json.Unmarshal(body, &parsed)
			lastReactionEmoji = parsed.ReactionType.EmojiType
			_, _ = w.Write([]byte(`{"code":0,"data":{"reaction_id":"r1"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"msg":"unexpected endpoint"}`))
		}
	}))
	defer srv.Close()

	c, err := newSDKClientWithOptions("cli_test", "sec_test", "ou_bot", nil, lark.WithOpenBaseUrl(srv.URL))
	if err != nil {
		t.Fatalf("newSDKClientWithOptions: %v", err)
	}

	ctx := context.Background()
	msgID, err := c.SendUserText(ctx, "ou_owner", "hi owner", "uuid-1")
	if err != nil || msgID != "om_sent_99" || lastOpenIDReceiveType != "open_id" || lastMsgType != "text" {
		t.Fatalf("SendUserText got msgID=%q receive_id_type=%q msgType=%q err=%v", msgID, lastOpenIDReceiveType, lastMsgType, err)
	}

	cardID, err := c.SendUserCard(ctx, "ou_owner", "排查结论", "green", "- **状态**：已定位", "uuid-card-1")
	if err != nil || cardID != "om_sent_99" || lastMsgType != "interactive" || !strings.Contains(lastMsgContent, `"schema":"2.0"`) || !strings.Contains(lastMsgContent, `"排查结论"`) {
		t.Fatalf("SendUserCard got cardID=%q type=%q content=%s err=%v", cardID, lastMsgType, lastMsgContent, err)
	}

	fileID, err := c.SendUserFile(ctx, "ou_owner", "report.pdf", []byte("%PDF-1.4\n"), "uuid-file-1")
	if err != nil || fileID != "om_sent_99" || lastUploadedName != "report.pdf" || lastUploadedType != "pdf" || lastMsgType != "file" || !strings.Contains(lastMsgContent, `"file_key":"file_key_99"`) {
		t.Fatalf("SendUserFile got fileID=%q name=%q type=%q msgType=%q content=%s err=%v", fileID, lastUploadedName, lastUploadedType, lastMsgType, lastMsgContent, err)
	}

	replyID, err := c.ReplyComment(ctx, "docx", "docTok", "cmt1", "reply comment ok")
	if err != nil || replyID != "rep_77" || lastCommentText != "reply comment ok" {
		t.Fatalf("ReplyComment got replyID=%q text=%q err=%v", replyID, lastCommentText, err)
	}

	if err := c.ReactMessageWithEmoji(ctx, "om_target", "OK"); err != nil || lastReactionEmoji != "OK" {
		t.Fatalf("ReactMessageWithEmoji emoji=%q err=%v", lastReactionEmoji, err)
	}

	if err := c.ReactCommentWithEmoji(ctx, model.CommentMeta{
		FileType:  "docx",
		FileToken: "docTok",
		CommentID: "cmt1",
		ReplyID:   "rep1",
	}, "", "THUMBSUP"); err != nil || lastCommentReactionEmoji != "THUMBSUP" {
		t.Fatalf("ReactCommentWithEmoji emoji=%q err=%v", lastCommentReactionEmoji, err)
	}
}
