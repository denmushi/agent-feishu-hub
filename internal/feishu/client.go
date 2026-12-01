package feishu

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const maxFeishuReplyJSONBytes = 140 * 1024

// Client abstracts Feishu OpenAPI operations for verification, reactions, and replies.
type Client interface {
	BotInfo(ctx context.Context) (botOpenID string, botName string, err error)
	VerifyMessage(ctx context.Context, ev model.IncomingEvent) (model.IncomingEvent, error)
	VerifyComment(ctx context.Context, ev model.IncomingEvent) (model.IncomingEvent, error)
	ReactMessage(ctx context.Context, messageID string) error
	ReactMessageWithEmoji(ctx context.Context, messageID, emojiType string) error
	ReactComment(ctx context.Context, meta model.CommentMeta, senderOpenID string) error
	ReplyText(ctx context.Context, messageID, text string, inThread bool, uuid string) (sentMessageID string, err error)
	SendPrivateText(ctx context.Context, chatID, text string, uuid string) (sentMessageID string, err error)
	SendUserText(ctx context.Context, openID, text string, uuid string) (sentMessageID string, err error)
	ReplyComment(ctx context.Context, fileType, fileToken, commentID, text string) (replyID string, err error)
}

// SplitReplyText splits long text into chunks whose JSON-encoded Feishu message payload fits safely within API limits.
func SplitReplyText(text string) []string {
	if text == "" {
		return []string{"(empty response)"}
	}
	if fitsFeishuJSONLimit(text) {
		return []string{text}
	}

	var chunks []string
	remaining := text
	for len(remaining) > 0 {
		if fitsFeishuJSONLimit(remaining) {
			chunks = append(chunks, remaining)
			break
		}
		// Binary search the largest rune-boundary prefix that fits within the JSON byte limit.
		runes := []rune(remaining)
		lo, hi := 1, len(runes)
		best := 1
		for lo <= hi {
			mid := (lo + hi) / 2
			candidate := string(runes[:mid])
			if fitsFeishuJSONLimit(candidate) {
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
