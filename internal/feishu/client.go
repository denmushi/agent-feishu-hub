package feishu

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const (
	maxFeishuReplyJSONBytes = 140 * 1024
	maxFeishuCardJSONBytes  = 24 * 1024
	// MaxUploadFileBytes caps raw attachment size for Feishu IM file uploads.
	MaxUploadFileBytes = 20 * 1024 * 1024
)

// Client abstracts Feishu OpenAPI operations for verification, reactions, replies, cards, and files.
type Client interface {
	BotInfo(ctx context.Context) (botOpenID string, botName string, err error)
	VerifyMessage(ctx context.Context, ev model.IncomingEvent) (model.IncomingEvent, error)
	VerifyComment(ctx context.Context, ev model.IncomingEvent) (model.IncomingEvent, error)
	ReactMessage(ctx context.Context, messageID string) error
	ReactMessageWithEmoji(ctx context.Context, messageID, emojiType string) error
	ReactComment(ctx context.Context, meta model.CommentMeta, senderOpenID string) error
	ReactCommentWithEmoji(ctx context.Context, meta model.CommentMeta, senderOpenID, emojiType string) error
	ReplyText(ctx context.Context, messageID, text string, inThread bool, uuid string) (sentMessageID string, err error)
	SendPrivateText(ctx context.Context, chatID, text string, uuid string) (sentMessageID string, err error)
	SendUserText(ctx context.Context, openID, text string, uuid string) (sentMessageID string, err error)
	ReplyCard(ctx context.Context, messageID, title, template, markdown string, inThread bool, uuid string) (sentMessageID string, err error)
	SendPrivateCard(ctx context.Context, chatID, title, template, markdown string, uuid string) (sentMessageID string, err error)
	SendUserCard(ctx context.Context, openID, title, template, markdown string, uuid string) (sentMessageID string, err error)
	SendPrivateFile(ctx context.Context, chatID, fileName string, data []byte, uuid string) (sentMessageID string, err error)
	SendUserFile(ctx context.Context, openID, fileName string, data []byte, uuid string) (sentMessageID string, err error)
	ReplyComment(ctx context.Context, fileType, fileToken, commentID, text string) (replyID string, err error)
}

// BuildInteractiveCardJSON encodes a Feishu Schema 2.0 Markdown interactive card JSON string.
func BuildInteractiveCardJSON(title, template, markdown string) (string, error) {
	payload := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"wide_screen_mode": true,
			"update_multi":     true,
		},
		"body": map[string]any{
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": markdown,
				},
			},
		},
	}
	if t := strings.TrimSpace(title); t != "" {
		tmpl := strings.TrimSpace(template)
		if tmpl == "" {
			tmpl = "blue"
		}
		payload["header"] = map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": t,
			},
			"template": tmpl,
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// SplitReplyText splits long text into chunks whose JSON-encoded Feishu message payload fits safely within API limits.
func SplitReplyText(text string) []string {
	return splitByLimit(text, "(empty response)", fitsFeishuJSONLimit)
}

// SplitCardMarkdown splits long Markdown into chunks whose interactive card JSON stays within Feishu's card size limit.
func SplitCardMarkdown(title, template, markdown string) []string {
	return splitByLimit(markdown, "(empty)", func(candidate string) bool {
		return fitsFeishuCardJSONLimit(title, template, candidate)
	})
}

func splitByLimit(text, emptyFallback string, fits func(string) bool) []string {
	if text == "" {
		return []string{emptyFallback}
	}
	if fits(text) {
		return []string{text}
	}

	var chunks []string
	remaining := text
	for len(remaining) > 0 {
		if fits(remaining) {
			chunks = append(chunks, remaining)
			break
		}
		// Binary search the largest rune-boundary prefix that fits within the payload limit.
		runes := []rune(remaining)
		lo, hi := 1, len(runes)
		best := 1
		for lo <= hi {
			mid := (lo + hi) / 2
			candidate := string(runes[:mid])
			if fits(candidate) {
				best = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		cut := best
		// Prefer splitting at a nearby newline when available in the latter half of the chunk.
		if best > 20 {
			prefix := string(runes[:best])
			if nl := strings.LastIndex(prefix, "\n"); nl > len(prefix)/2 {
				nlRunes := len([]rune(prefix[:nl+1]))
				if nlRunes > 0 {
					cut = nlRunes
				}
			}
		}
		part := strings.TrimRight(string(runes[:cut]), "\n")
		if part == "" {
			part = string(runes[:cut])
		}
		chunks = append(chunks, part)
		remaining = strings.TrimLeft(string(runes[cut:]), "\n")
	}
	return chunks
}

func fitsFeishuJSONLimit(text string) bool {
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return false
	}
	envelope, err := json.Marshal(map[string]any{
		"content":         string(content),
		"msg_type":        "text",
		"reply_in_thread": true,
		"uuid":            strings.Repeat("x", 50),
	})
	if err != nil {
		return false
	}
	return len(envelope) <= maxFeishuReplyJSONBytes
}

func fitsFeishuCardJSONLimit(title, template, markdown string) bool {
	cardJSON, err := BuildInteractiveCardJSON(title, template, markdown)
	if err != nil {
		return false
	}
	return len(cardJSON) <= maxFeishuCardJSONBytes
}
