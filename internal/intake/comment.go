package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denmushi/agent-feishu-hub/internal/model"
	larkdrive "github.com/larksuite/oapi-sdk-go/v3/service/drive/v1"
)

const documentCommentEvent = "drive.notice.comment_add_v1"

// SupportedCommentFileType reports whether a Drive file_type supports comment readback APIs.
func SupportedCommentFileType(kind string) bool {
	switch kind {
	case larkdrive.FileTypeBatchQueryFileCommentDoc,
		larkdrive.FileTypeBatchQueryFileCommentDocx,
		larkdrive.FileTypeBatchQueryFileCommentSheet,
		larkdrive.FileTypeBatchQueryFileCommentFile,
		larkdrive.FileTypeBatchQueryFileCommentSlides,
		larkdrive.FileTypeBatchQueryFileCommentBitable,
		larkdrive.FileTypeBatchQueryFileCommentApps:
		return true
	default:
		return false
	}
}

func parseCommentEvent(raw []byte, opts Options, now time.Time) (model.IncomingEvent, bool, string) {
	if !opts.EnableDocumentComments {
		return model.IncomingEvent{}, false, "comment_disabled"
	}
	if !validID(opts.BotOpenID, "ou_") {
		return model.IncomingEvent{}, false, "bot_open_id_required"
	}
	root, ok := parseCommentEventObject(raw)
	if !ok {
		return model.IncomingEvent{}, false, "comment_invalid_envelope"
	}

	header := commentObject(root, "header")
	event := commentObject(root, "event")
	meta := commentObject(event, "notice_meta")
	from := commentObject(meta, "from_user_id")
	to := commentObject(meta, "to_user_id")

	appID := commentString(header, "app_id")
	tenant := commentString(header, "tenant_key")
	eventID := commentString(header, "event_id")
	created := commentString(header, "create_time")

	senderID := commentString(from, "open_id")
	recipientID := commentString(to, "open_id")
	fromType := commentString(meta, "from_user_type")
	fileType := commentString(meta, "file_type")
	fileToken := commentString(meta, "file_token")
	noticeType := commentString(meta, "notice_type")
	commentID := commentString(event, "comment_id")
	replyID := commentString(event, "reply_id")
	mentioned, isBool := event["is_mentioned"].(bool)

	checks := []struct {
		ok     bool
		reason string
	}{
		{appID == opts.AppID, "comment_app_mismatch"},
		{opts.TenantKey == "" || tenant == opts.TenantKey, "comment_tenant_mismatch"},
		{fromType == "user", "comment_sender_not_user"},
		{validID(senderID, "ou_") && slices.Contains(opts.AllowedSenders, senderID), "comment_sender_not_allowed"},
		{recipientID == opts.BotOpenID, "comment_recipient_mismatch"},
		{isBool && mentioned, "comment_not_mentioned"},
		{noticeType == "add_comment" || noticeType == "add_reply", "comment_notice_type"},
		{identityPattern.MatchString(eventID), "comment_event_id_format"},
		{SupportedCommentFileType(fileType), "comment_file_type"},
		{identityPattern.MatchString(fileToken), "comment_file_token_format"},
		{identityPattern.MatchString(commentID), "comment_id_format"},
		{identityPattern.MatchString(replyID), "comment_reply_id_format"},
	}
	for _, check := range checks {
		if !check.ok {
			return model.IncomingEvent{}, false, check.reason
		}
	}

	if len(opts.AllowedDocuments) > 0 {
		allowed := false
		for _, doc := range opts.AllowedDocuments {
			if doc.FileType == fileType && doc.FileToken == fileToken {
				allowed = true
				break
			}
		}
		if !allowed {
			return model.IncomingEvent{}, false, "comment_document_not_enabled"
		}
	}

	ts, ok := parseTimestampWindow(created, opts, now)
	if !ok {
		return model.IncomingEvent{}, false, "comment_event_time"
	}

	ev := model.IncomingEvent{
		SourceKey:    CommentSourceKey(opts.AppID, tenant, fileType, fileToken, commentID, replyID),
		SourceType:   model.SourceDocumentComment,
		EventID:      eventID,
		AppID:        opts.AppID,
		TenantKey:    tenant,
		SenderOpenID: senderID,
		Comment: &model.CommentMeta{
			FileType:   fileType,
			FileToken:  fileToken,
			CommentID:  commentID,
			ReplyID:    replyID,
			NoticeType: noticeType,
		},
		CreatedAtMS: ts,
	}
	return ev, true, "accepted"
}

// CommentSourceKey produces a deterministic deduplication key for a verified document comment reply.
func CommentSourceKey(appID, tenant, fileType, fileToken, commentID, replyID string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		"comment", appID, tenant, fileType, fileToken, commentID, replyID,
	}, "\n")))
	return hex.EncodeToString(sum[:])
}

func parseCommentEventObject(raw []byte) (map[string]any, bool) {
	if len(raw) == 0 || len(raw) > 256000 || !utf8.Valid(raw) || !validJSONSurrogates(string(raw)) {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	nodes := 0
	value, err := readContentValue(decoder, 0, &nodes)
	if err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	root, ok := value.(map[string]any)
	return root, ok
}

func commentObject(value map[string]any, key string) map[string]any {
	child, _ := value[key].(map[string]any)
	return child
}

func commentString(value map[string]any, key string) string {
	text, _ := value[key].(string)
	return text
}
