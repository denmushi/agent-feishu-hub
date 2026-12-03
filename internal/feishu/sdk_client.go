package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/intake"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkdrive "github.com/larksuite/oapi-sdk-go/v3/service/drive/v1"
	larkdrivev2 "github.com/larksuite/oapi-sdk-go/v3/service/drive/v2"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

const (
	messageAckEmoji  = "OneSecond"
	commentAckEmoji  = "Get"
	feishuAPITimeout = 15 * time.Second
	feishuHTTPTimeout = 30 * time.Second
)

// SDKClient implements Client using the official Feishu Go SDK.
type SDKClient struct {
	appID     string
	appSecret string
	botOpenID string
	client    *lark.Client
	logger    *slog.Logger

	botMu sync.Mutex
}

// NewSDKClient creates a Feishu SDK client with bounded HTTP timeouts and sanitized logging.
func NewSDKClient(appID, appSecret, botOpenID string, logger *slog.Logger) (*SDKClient, error) {
	return newSDKClientWithOptions(appID, appSecret, botOpenID, logger)
}

func newSDKClientWithOptions(appID, appSecret, botOpenID string, logger *slog.Logger, extraOpts ...lark.ClientOptionFunc) (*SDKClient, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if !strings.HasPrefix(appID, "cli_") || strings.TrimSpace(appSecret) == "" {
		return nil, errors.New("feishu credentials invalid")
	}
	httpClient := &http.Client{Timeout: feishuHTTPTimeout}
	opts := []lark.ClientOptionFunc{
		lark.WithLogger(sdkLogger{log: logger}),
		lark.WithHttpClient(httpClient),
		lark.WithReqTimeout(feishuAPITimeout),
	}
	opts = append(opts, extraOpts...)
	client := lark.NewClient(appID, appSecret, opts...)
	return &SDKClient{
		appID:     appID,
		appSecret: appSecret,
		botOpenID: botOpenID,
		client:    client,
		logger:    logger,
	}, nil
}

// BotInfo queries /open-apis/bot/v3/info to verify credentials and obtain the bot open_id and name.
func (c *SDKClient) BotInfo(ctx context.Context) (string, string, error) {
	v, err := c.raw(ctx, "/open-apis/bot/v3/info", http.MethodGet, nil)
	if err != nil {
		return "", "", err
	}
	bot := objVal(v["bot"])
	openID := strVal(bot, "open_id")
	name := strVal(bot, "app_name")
	if !strings.HasPrefix(openID, "ou_") {
		return "", "", errors.New("bot_open_id_unavailable")
	}
	c.botMu.Lock()
	if c.botOpenID == "" {
		c.botOpenID = openID
	}
	c.botMu.Unlock()
	return openID, name, nil
}

func (c *SDKClient) resolveBotOpenID(ctx context.Context) (string, error) {
	c.botMu.Lock()
	id := c.botOpenID
	c.botMu.Unlock()
	if id != "" {
		return id, nil
	}
	id, _, err := c.BotInfo(ctx)
	return id, err
}

// VerifyMessage reads back the incoming IM message via official API, checks it is not deleted,
// resolves thread IDs, and extracts any merged-forward sub-messages.
func (c *SDKClient) VerifyMessage(ctx context.Context, ev model.IncomingEvent) (model.IncomingEvent, error) {
	resp, err := c.client.Im.V1.Message.Get(
		ctx,
		larkim.NewGetMessageReqBuilder().MessageId(ev.MessageID).UserIdType("open_id").Build(),
	)
	if err != nil || resp == nil || !resp.Success() || resp.Data == nil {
		return ev, errors.New("feishu_message_readback_unavailable")
	}
	var target *larkim.Message
	byID := make(map[string]*larkim.Message, len(resp.Data.Items))
	for _, item := range resp.Data.Items {
		if item == nil {
			continue
		}
		id := strPtr(item.MessageId)
		if id != "" {
			byID[id] = item
		}
		if id == ev.MessageID {
			target = item
		}
	}
	if target == nil || (target.Deleted != nil && *target.Deleted) {
		return ev, errors.New("feishu_message_deleted_or_missing")
	}
	if strPtr(target.ChatId) != ev.ChatID {
		return ev, errors.New("feishu_message_chat_mismatch")
	}
	if target.Sender == nil || strPtr(target.Sender.Id) != ev.SenderOpenID || strPtr(target.Sender.SenderType) != "user" {
		return ev, errors.New("feishu_message_sender_mismatch")
	}

	if v := strPtr(target.RootId); v != "" {
		ev.RootID = v
	}
	if v := strPtr(target.ParentId); v != "" {
		ev.ParentID = v
	}
	if v := strPtr(target.ThreadId); v != "" {
		ev.ThreadID = v
	}

	if target.Body != nil && strPtr(target.Body.Content) != "" {
		kind := strPtr(target.MsgType)
		if kind == "" {
			kind = ev.MessageType
		}
		parsed, err := intake.ParseMessageContent(kind, strPtr(target.Body.Content))
		if err == nil {
			ev.Resources = intake.ExtractResources(parsed, ev.MessageID)
			if kind == "merge_forward" {
				var lines []string
				for _, child := range resp.Data.Items {
					if child == nil || child == target || child.Body == nil {
						continue
					}
					if !isConnectedMessage(child, ev.MessageID, byID) {
						continue
					}
					ckind := strPtr(child.MsgType)
					cval, cerr := intake.ParseMessageContent(ckind, strPtr(child.Body.Content))
					if cerr == nil {
						ev.Resources = append(ev.Resources, intake.ExtractResources(cval, strPtr(child.MessageId))...)
						if txt := strings.TrimSpace(intake.ExtractText(ckind, cval)); txt != "" {
							lines = append(lines, txt)
						}
					}
				}
				if len(lines) > 0 {
					ev.Text = "[merged forward messages]\n" + strings.Join(lines, "\n---\n")
				}
			}
		}
	}
	return ev, nil
}

func isConnectedMessage(item *larkim.Message, rootID string, byID map[string]*larkim.Message) bool {
	seen := make(map[string]bool)
	cur := item
	for depth := 0; depth < 32 && cur != nil; depth++ {
		id := strPtr(cur.MessageId)
		if seen[id] {
			return false
		}
		seen[id] = true
		upper := strPtr(cur.UpperMessageId)
		if upper == rootID || upper == "" {
			return true
		}
		cur = byID[upper]
	}
	return false
}

// VerifyComment reads back the exact comment reply from Feishu Drive API, verifies author & @bot,
// and resolves document/bitable record coordinates.
func (c *SDKClient) VerifyComment(ctx context.Context, ev model.IncomingEvent) (model.IncomingEvent, error) {
	if ev.Comment == nil {
		return ev, errors.New("comment_meta_missing")
	}
	botOpenID, err := c.resolveBotOpenID(ctx)
	if err != nil {
		return ev, err
	}
	meta := *ev.Comment
	base := "/open-apis/drive/v1/files/" + url.PathEscape(meta.FileToken) + "/comments"
	query := "file_type=" + url.QueryEscape(meta.FileType) + "&user_id_type=open_id"

	batchResp, err := c.raw(ctx, base+"/batch_query?"+query, http.MethodPost, map[string]any{
		"comment_ids":   []string{meta.CommentID},
		"need_reaction": false,
	})
	if err != nil {
		return ev, err
	}
	items, _ := objVal(batchResp["data"])["items"].([]any)
	if len(items) != 1 {
		return ev, errors.New("comment_not_found")
	}
	root := objVal(items[0])
	if strVal(root, "comment_id") != meta.CommentID {
		return ev, errors.New("comment_id_mismatch")
	}

	var reply, rootReply map[string]any
	cursor := ""
	seen := make(map[string]bool)
	for page := 0; page < 10; page++ {
		listResp, err := c.raw(ctx, base+"/"+url.PathEscape(meta.CommentID)+"/replies?"+query+"&need_reaction=false&page_size=100&page_token="+url.QueryEscape(cursor), http.MethodGet, nil)
		if err != nil {
			return ev, err
		}
		d := objVal(listResp["data"])
		pageItems, _ := d["items"].([]any)
		if page == 0 && len(pageItems) > 0 {
			first := objVal(pageItems[0])
			if strVal(first, "user_id") == strVal(root, "user_id") && numVal(first, "create_time") == numVal(root, "create_time") {
				rootReply = first
			}
		}
		for _, rawItem := range pageItems {
			item := objVal(rawItem)
			if strVal(item, "reply_id") == meta.ReplyID {
				reply = item
				break
			}
		}
		more, _ := d["has_more"].(bool)
		if !more {
			break
		}
		cursor = strVal(d, "page_token")
		if cursor == "" || seen[cursor] {
			return ev, errors.New("comment_replies_incomplete")
		}
		seen[cursor] = true
	}

	if reply == nil || strVal(reply, "user_id") != ev.SenderOpenID {
		return ev, errors.New("comment_reply_author_mismatch")
	}
	elements, _ := objVal(reply["content"])["elements"].([]any)
	if len(elements) == 0 {
		return ev, errors.New("comment_reply_empty")
	}

	var text strings.Builder
	mentionedBot := false
	for _, rawElem := range elements {
		elem := objVal(rawElem)
		switch strVal(elem, "type") {
		case "person":
			p := objVal(elem["person"])
			uid := strVal(p, "user_id")
			if uid == botOpenID {
				mentionedBot = true
				continue // Strip direct @bot from prompt text for cleaner prefix matching.
			}
			if uid != "" {
				text.WriteString("@" + uid + " ")
			}
		case "text_run":
			text.WriteString(strVal(objVal(elem["text_run"]), "text"))
		}
	}
	if !mentionedBot {
		return ev, errors.New("comment_missing_bot_mention")
	}

	meta.Quote = strVal(root, "quote")
	meta.DocURL = c.lookupDocumentURL(ctx, meta.FileType, meta.FileToken)
	if meta.FileType == "bitable" {
		anchor := objVal(objVal(reply["extra"])["notify_extra"])
		if len(anchor) == 0 && meta.NoticeType == "add_reply" && rootReply != nil {
			anchor = objVal(objVal(rootReply["extra"])["notify_extra"])
		}
		if loc := parseRecordLocation(anchor); loc != nil {
			baseURL := meta.DocURL
			if baseURL == "" {
				baseURL = "https://www.feishu.cn/base/" + url.PathEscape(meta.FileToken)
			}
			loc.URL = buildRecordURL(baseURL, loc)
			meta.Record = loc
		}
	}

	ev.Text = strings.TrimSpace(text.String())
	ev.Comment = &meta
	return ev, nil
}

func (c *SDKClient) lookupDocumentURL(ctx context.Context, fileType, fileToken string) string {
	meta, err := c.raw(ctx, "/open-apis/drive/v1/metas/batch_query", http.MethodPost, map[string]any{
		"request_docs": []map[string]string{{"doc_token": fileToken, "doc_type": fileType}},
		"with_url":     true,
	})
	if err == nil {
		metas, _ := objVal(meta["data"])["metas"].([]any)
		for _, rawItem := range metas {
			m := objVal(rawItem)
			if strVal(m, "doc_token") != fileToken {
				continue
			}
			u, perr := url.Parse(strVal(m, "url"))
			if perr == nil && u.Scheme == "https" && u.Host != "" &&
				(strings.HasSuffix(u.Hostname(), ".feishu.cn") || strings.HasSuffix(u.Hostname(), ".larksuite.com")) {
				u.RawQuery, u.Fragment, u.ForceQuery = "", "", false
				return u.String()
			}
		}
	}
	switch fileType {
	case "bitable":
		return "https://www.feishu.cn/base/" + url.PathEscape(fileToken)
	case "docx":
		return "https://www.feishu.cn/docx/" + url.PathEscape(fileToken)
	case "sheet":
		return "https://www.feishu.cn/sheets/" + url.PathEscape(fileToken)
	default:
		return ""
	}
}

// ReactMessage idempotently adds a OneSecond reaction to an incoming Feishu message.
func (c *SDKClient) ReactMessage(ctx context.Context, messageID string) error {
	if messageID == "" {
		return nil
	}
	return c.ReactMessageWithEmoji(ctx, messageID, messageAckEmoji)
}

// ReactMessageWithEmoji idempotently adds an emoji reaction to a Feishu message.
func (c *SDKClient) ReactMessageWithEmoji(ctx context.Context, messageID, emojiType string) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return errors.New("message_id is required")
	}
	emojiType = strings.TrimSpace(emojiType)
	if emojiType == "" {
		emojiType = messageAckEmoji
	}
	cursor := ""
	for page := 0; page < 10; page++ {
		v, err := c.raw(ctx, "/open-apis/im/v1/messages/"+url.PathEscape(messageID)+"/reactions?reaction_type="+url.QueryEscape(emojiType)+"&user_id_type=open_id&page_size=50&page_token="+url.QueryEscape(cursor), http.MethodGet, nil)
		if err != nil {
			return err
		}
		d := objVal(v["data"])
		items, _ := d["items"].([]any)
		for _, rawItem := range items {
			item := objVal(rawItem)
			op := objVal(item["operator"])
			if strVal(op, "operator_type") == "app" && strVal(op, "operator_id") == c.appID &&
				strVal(objVal(item["reaction_type"]), "emoji_type") == emojiType {
				return nil
			}
		}
		more, _ := d["has_more"].(bool)
		if !more {
			_, err = c.raw(ctx, "/open-apis/im/v1/messages/"+url.PathEscape(messageID)+"/reactions", http.MethodPost, map[string]any{
				"reaction_type": map[string]string{"emoji_type": emojiType},
			})
			return err
		}
		cursor = strVal(d, "page_token")
		if cursor == "" {
			break
		}
	}
	return nil
}

// ReactComment idempotently adds a "Get" reaction to the triggering document comment reply.
func (c *SDKClient) ReactComment(ctx context.Context, meta model.CommentMeta, senderOpenID string) error {
	return c.ReactCommentWithEmoji(ctx, meta, senderOpenID, commentAckEmoji)
}

// ReactCommentWithEmoji idempotently adds an emoji reaction to a Drive / Doc / Bitable comment reply.
func (c *SDKClient) ReactCommentWithEmoji(ctx context.Context, meta model.CommentMeta, senderOpenID, emojiType string) error {
	meta.FileType = strings.TrimSpace(meta.FileType)
	meta.FileToken = strings.TrimSpace(meta.FileToken)
	meta.CommentID = strings.TrimSpace(meta.CommentID)
	meta.ReplyID = strings.TrimSpace(meta.ReplyID)
	if meta.FileType == "" || meta.FileToken == "" || meta.CommentID == "" || meta.ReplyID == "" {
		return errors.New("file_type, file_token, comment_id, and reply_id are required to react to a comment")
	}
	emojiType = strings.TrimSpace(emojiType)
	if emojiType == "" {
		emojiType = commentAckEmoji
	}

	botOpenID, err := c.resolveBotOpenID(ctx)
	if err != nil {
		return err
	}
	present, err := c.hasCommentReaction(ctx, meta, botOpenID, senderOpenID, emojiType)
	if err != nil || present {
		return err
	}
	resp, writeErr := c.client.Drive.V2.CommentReaction.UpdateReaction(
		ctx,
		larkdrivev2.NewUpdateReactionCommentReactionReqBuilder().
			FileToken(meta.FileToken).
			FileType(meta.FileType).
			Body(larkdrivev2.NewUpdateReactionCommentReactionReqBodyBuilder().
				Action(larkdrivev2.ActionAdd).
				ReplyId(meta.ReplyID).
				ReactionType(emojiType).
				Build()).
			Build(),
	)
	if writeErr != nil {
		return writeErr
	}
	if resp == nil || !resp.Success() {
		return errors.New("comment_reaction_rejected")
	}
	return nil
}

func (c *SDKClient) hasCommentReaction(ctx context.Context, meta model.CommentMeta, botOpenID, senderOpenID, emojiType string) (bool, error) {
	cursor := ""
	for page := 0; page < 10; page++ {
		resp, err := c.client.Drive.V1.FileCommentReply.List(
			ctx,
			larkdrive.NewListFileCommentReplyReqBuilder().
				FileToken(meta.FileToken).
				FileType(meta.FileType).
				CommentId(meta.CommentID).
				UserIdType("open_id").
				NeedReaction(true).
				PageSize(100).
				PageToken(cursor).
				Build(),
		)
		if err != nil || resp == nil || !resp.Success() || resp.Data == nil {
			return false, errors.New("comment_reaction_read_unavailable")
		}
		for _, item := range resp.Data.Items {
			if item == nil || strPtr(item.ReplyId) != meta.ReplyID {
				continue
			}
			if senderOpenID != "" && strPtr(item.UserId) != senderOpenID {
				return false, errors.New("comment_reply_author_mismatch")
			}
			for _, r := range item.Reactions {
				if r == nil || strPtr(r.ReactionKey) != emojiType {
					continue
				}
				for _, uid := range r.AheadUsers {
					if uid == botOpenID {
						return true, nil
					}
				}
			}
			return false, nil
		}
		if resp.Data.HasMore == nil || !*resp.Data.HasMore {
			break
		}
		cursor = strPtr(resp.Data.PageToken)
		if cursor == "" {
			break
		}
	}
	return false, nil
}

// ReplyText replies to an existing Feishu message, automatically chunking oversized text.
func (c *SDKClient) ReplyText(ctx context.Context, messageID, text string, inThread bool, uuid string) (string, error) {
	return c.sendIndexedParts(uuid, SplitReplyText(text), encodeTextPart, func(contentJSON, partUUID string) (string, error) {
		return c.replyPayload(ctx, messageID, "text", contentJSON, inThread, partUUID)
	})
}

// SendPrivateText creates a new text message in a target chat (e.g., group or p2p chat_id), chunking if needed.
func (c *SDKClient) SendPrivateText(ctx context.Context, chatID, text string, uuid string) (string, error) {
	return c.sendTextByReceiveID(ctx, "chat_id", chatID, text, uuid)
}

// SendUserText creates a direct message from the bot to a user by open_id, chunking if needed.
func (c *SDKClient) SendUserText(ctx context.Context, openID, text string, uuid string) (string, error) {
	return c.sendTextByReceiveID(ctx, "open_id", openID, text, uuid)
}

// ReplyCard replies to an existing Feishu message with a Markdown interactive card, chunking if needed.
func (c *SDKClient) ReplyCard(ctx context.Context, messageID, title, template, markdown string, inThread bool, uuid string) (string, error) {
	parts := SplitCardMarkdown(title, template, markdown)
	return c.sendIndexedParts(uuid, parts, func(part string, idx, total int) (string, error) {
		return BuildInteractiveCardJSON(numberedCardTitle(title, idx, total), template, numberedCardBody(title, part, idx, total))
	}, func(contentJSON, partUUID string) (string, error) {
		return c.replyPayload(ctx, messageID, "interactive", contentJSON, inThread, partUUID)
	})
}

// SendPrivateCard creates a Markdown interactive card message in a target chat_id.
func (c *SDKClient) SendPrivateCard(ctx context.Context, chatID, title, template, markdown string, uuid string) (string, error) {
	return c.sendCardByReceiveID(ctx, "chat_id", chatID, title, template, markdown, uuid)
}

// SendUserCard sends a direct Markdown interactive card message to a user by open_id.
func (c *SDKClient) SendUserCard(ctx context.Context, openID, title, template, markdown string, uuid string) (string, error) {
	return c.sendCardByReceiveID(ctx, "open_id", openID, title, template, markdown, uuid)
}

// SendPrivateFile uploads an attachment to Feishu and sends it to a target chat_id.
func (c *SDKClient) SendPrivateFile(ctx context.Context, chatID, fileName string, data []byte, uuid string) (string, error) {
	return c.sendFileByReceiveID(ctx, "chat_id", chatID, fileName, data, uuid)
}

// SendUserFile uploads an attachment to Feishu and sends it to a user by open_id.
func (c *SDKClient) SendUserFile(ctx context.Context, openID, fileName string, data []byte, uuid string) (string, error) {
	return c.sendFileByReceiveID(ctx, "open_id", openID, fileName, data, uuid)
}

func (c *SDKClient) sendTextByReceiveID(ctx context.Context, receiveIDType, receiveID, text, uuid string) (string, error) {
	receiveID = strings.TrimSpace(receiveID)
	if receiveID == "" {
		return "", fmt.Errorf("%s is required", receiveIDType)
	}
	return c.sendIndexedParts(uuid, SplitReplyText(text), encodeTextPart, func(contentJSON, partUUID string) (string, error) {
		return c.createMessageByReceiveID(ctx, receiveIDType, receiveID, "text", contentJSON, partUUID)
	})
}

func (c *SDKClient) sendCardByReceiveID(ctx context.Context, receiveIDType, receiveID, title, template, markdown, uuid string) (string, error) {
	receiveID = strings.TrimSpace(receiveID)
	if receiveID == "" {
		return "", fmt.Errorf("%s is required", receiveIDType)
	}
	parts := SplitCardMarkdown(title, template, markdown)
	return c.sendIndexedParts(uuid, parts, func(part string, idx, total int) (string, error) {
		return BuildInteractiveCardJSON(numberedCardTitle(title, idx, total), template, numberedCardBody(title, part, idx, total))
	}, func(contentJSON, partUUID string) (string, error) {
		return c.createMessageByReceiveID(ctx, receiveIDType, receiveID, "interactive", contentJSON, partUUID)
	})
}

func (c *SDKClient) sendFileByReceiveID(ctx context.Context, receiveIDType, receiveID, fileName string, data []byte, uuid string) (string, error) {
	receiveID = strings.TrimSpace(receiveID)
	if receiveID == "" {
		return "", fmt.Errorf("%s is required", receiveIDType)
	}
	fileKey, err := c.uploadFile(ctx, fileName, data)
	if err != nil {
		return "", err
	}
	contentBytes, err := json.Marshal(map[string]string{"file_key": fileKey})
	if err != nil {
		return "", err
	}
	return c.createMessageByReceiveID(ctx, receiveIDType, receiveID, "file", string(contentBytes), chunkUUID(uuid, 0, 1))
}

func (c *SDKClient) uploadFile(ctx context.Context, fileName string, data []byte) (string, error) {
	base := strings.TrimSpace(filepath.Base(strings.TrimSpace(fileName)))
	if base == "" || base == "." || base == "/" {
		base = "attachment.bin"
	}
	if len(data) == 0 {
		return "", errors.New("file content is empty")
	}
	if len(data) > MaxUploadFileBytes {
		return "", fmt.Errorf("file exceeds %dMB upload limit", MaxUploadFileBytes/(1024*1024))
	}
	resp, err := c.client.Im.V1.File.Create(
		ctx,
		larkim.NewCreateFileReqBuilder().
			Body(larkim.NewCreateFileReqBodyBuilder().
				FileType(feishuFileType(base)).
				FileName(base).
				File(bytes.NewReader(data)).
				Build()).
			Build(),
	)
	if err != nil {
		return "", fmt.Errorf("feishu upload file: %w", err)
	}
	if resp == nil || !resp.Success() || resp.Data == nil {
		code := 0
		msg := "unknown"
		if resp != nil {
			code = resp.Code
			msg = resp.Msg
		}
		return "", fmt.Errorf("feishu upload file rejected (code=%d): %s", code, msg)
	}
	key := strPtr(resp.Data.FileKey)
	if key == "" {
		return "", errors.New("feishu upload file returned empty file_key")
	}
	return key, nil
}

func feishuFileType(fileName string) string {
	switch strings.ToLower(filepath.Ext(fileName)) {
	case ".pdf":
		return "pdf"
	case ".doc", ".docx":
		return "doc"
	case ".xls", ".xlsx", ".csv":
		return "xls"
	case ".ppt", ".pptx":
		return "ppt"
	case ".mp4":
		return "mp4"
	case ".opus":
		return "opus"
	default:
		return "stream"
	}
}

func (c *SDKClient) replyPayload(ctx context.Context, messageID, msgType, contentJSON string, inThread bool, partUUID string) (string, error) {
	resp, err := c.client.Im.V1.Message.Reply(
		ctx,
		larkim.NewReplyMessageReqBuilder().
			MessageId(messageID).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType(msgType).
				Content(contentJSON).
				ReplyInThread(inThread).
				Uuid(partUUID).
				Build()).
			Build(),
	)
	if err != nil {
		return "", fmt.Errorf("feishu reply: %w", err)
	}
	if resp == nil || !resp.Success() || resp.Data == nil {
		code, msg := 0, "unknown"
		if resp != nil {
			code, msg = resp.Code, resp.Msg
		}
		return "", fmt.Errorf("feishu reply rejected (code=%d): %s", code, msg)
	}
	return strPtr(resp.Data.MessageId), nil
}

func (c *SDKClient) createMessageByReceiveID(ctx context.Context, receiveIDType, receiveID, msgType, contentJSON, partUUID string) (string, error) {
	resp, err := c.client.Im.V1.Message.Create(
		ctx,
		larkim.NewCreateMessageReqBuilder().
			ReceiveIdType(receiveIDType).
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(receiveID).
				MsgType(msgType).
				Content(contentJSON).
				Uuid(partUUID).
				Build()).
			Build(),
	)
	if err != nil {
		return "", fmt.Errorf("feishu send message: %w", err)
	}
	if resp == nil || !resp.Success() || resp.Data == nil {
		code, msg := 0, "unknown"
		if resp != nil {
			code, msg = resp.Code, resp.Msg
		}
		return "", fmt.Errorf("feishu send rejected (code=%d): %s", code, msg)
	}
	return strPtr(resp.Data.MessageId), nil
}

func encodeTextPart(part string, idx, total int) (string, error) {
	if total > 1 {
		part = fmt.Sprintf("[%d/%d]\n%s", idx+1, total, part)
	}
	b, err := json.Marshal(map[string]string{"text": part})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func numberedCardTitle(title string, idx, total int) string {
	t := strings.TrimSpace(title)
	if t == "" || total <= 1 {
		return t
	}
	return fmt.Sprintf("%s (%d/%d)", t, idx+1, total)
}

func numberedCardBody(title, part string, idx, total int) string {
	if strings.TrimSpace(title) == "" && total > 1 {
		return fmt.Sprintf("**[%d/%d]**\n%s", idx+1, total, part)
	}
	return part
}

func (c *SDKClient) sendIndexedParts(
	baseUUID string,
	parts []string,
	encode func(part string, idx, total int) (string, error),
	send func(contentJSON, partUUID string) (string, error),
) (string, error) {
	var lastID string
	total := len(parts)
	for idx, part := range parts {
		contentJSON, err := encode(part, idx, total)
		if err != nil {
			return lastID, err
		}
		partUUID := chunkUUID(baseUUID, idx, total)
		id, err := send(contentJSON, partUUID)
		if err != nil {
			return lastID, err
		}
		if id != "" {
			lastID = id
		}
	}
	return lastID, nil
}

// ReplyComment posts a reply to an existing Feishu Drive file / document / bitable comment.
func (c *SDKClient) ReplyComment(ctx context.Context, fileType, fileToken, commentID, text string) (string, error) {
	fileType = strings.TrimSpace(fileType)
	fileToken = strings.TrimSpace(fileToken)
	commentID = strings.TrimSpace(commentID)
	text = strings.TrimSpace(text)
	if fileType == "" || fileToken == "" || commentID == "" {
		return "", errors.New("file_type, file_token, and comment_id are required")
	}
	if text == "" {
		return "", errors.New("comment reply text is required")
	}
	resp, err := c.client.Drive.V1.FileCommentReply.Create(
		ctx,
		larkdrive.NewCreateFileCommentReplyReqBuilder().
			FileToken(fileToken).
			CommentId(commentID).
			FileType(fileType).
			UserIdType("open_id").
			Body(larkdrive.NewCreateFileCommentReplyReqBodyBuilder().
				Content(larkdrive.NewReplyContentBuilder().
					Elements([]*larkdrive.ReplyElement{
						larkdrive.NewReplyElementBuilder().
							Type("text_run").
							TextRun(larkdrive.NewTextRunBuilder().Text(text).Build()).
							Build(),
					}).
					Build()).
				Build()).
			Build(),
	)
	if err != nil {
		return "", fmt.Errorf("feishu reply comment: %w", err)
	}
	if resp == nil || !resp.Success() || resp.Data == nil {
		code := 0
		msg := "unknown"
		if resp != nil {
			code = resp.Code
			msg = resp.Msg
		}
		return "", fmt.Errorf("feishu reply comment rejected (code=%d): %s", code, msg)
	}
	return strPtr(resp.Data.ReplyId), nil
}

func chunkUUID(base string, idx, total int) string {
	if base == "" {
		return ""
	}
	if total <= 1 {
		if len(base) > 50 {
			return base[:50]
		}
		return base
	}
	suffix := fmt.Sprintf("-p%d", idx+1)
	maxPrefix := 50 - len(suffix)
	if len(base) > maxPrefix {
		base = base[:maxPrefix]
	}
	return base + suffix
}

func (c *SDKClient) raw(ctx context.Context, path, method string, body any) (map[string]any, error) {
	resp, err := c.client.Do(ctx, &larkcore.ApiReq{
		HttpMethod:                method,
		ApiPath:                   path,
		Body:                      body,
		SupportedAccessTokenTypes: []larkcore.AccessTokenType{larkcore.AccessTokenTypeTenant},
	})
	if err != nil || resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || len(resp.RawBody) > 512*1024 {
		return nil, errors.New("feishu_api_unavailable")
	}
	var out map[string]any
	if json.Unmarshal(resp.RawBody, &out) != nil {
		return nil, errors.New("feishu_api_invalid_response")
	}
	code, ok := out["code"].(float64)
	if !ok {
		return nil, errors.New("feishu_api_invalid_response")
	}
	if code != 0 {
		return nil, fmt.Errorf("feishu_api_rejected_%d", int(code))
	}
	return out, nil
}

type sdkLogger struct{ log *slog.Logger }

func (l sdkLogger) Debug(context.Context, ...interface{}) {}
func (l sdkLogger) Info(ctx context.Context, _ ...interface{}) {
	l.log.InfoContext(ctx, "feishu_sdk_info")
}
func (l sdkLogger) Warn(ctx context.Context, _ ...interface{}) {
	l.log.WarnContext(ctx, "feishu_sdk_warn")
}
func (l sdkLogger) Error(ctx context.Context, _ ...interface{}) {
	l.log.ErrorContext(ctx, "feishu_sdk_error")
}

func strPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func objVal(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func strVal(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func numVal(m map[string]any, key string) int64 {
	f, _ := m[key].(float64)
	return int64(f)
}
