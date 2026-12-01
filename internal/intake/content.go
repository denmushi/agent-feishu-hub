package intake

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const (
	maxMessageContentBytes = 200000
	maxContentDepth        = 32
	maxContentNodes        = 10000
)

var (
	errContent        = errors.New("invalid_message_content")
	postLocalePattern = regexp.MustCompile(`^[a-z]{2}_[a-z]{2}$`)
)

// SupportedMessageType reports whether a Feishu message_type is recognized.
func SupportedMessageType(kind string) bool {
	switch kind {
	case "text", "post", "image", "file", "audio", "video", "media",
		"sticker", "interactive", "share_chat", "share_user", "location",
		"merge_forward", "folder", "share_calendar_event", "calendar",
		"general_calendar", "video_chat", "system", "todo", "vote", "hongbao":
		return true
	default:
		return false
	}
}

// ParseMessageContent safely parses bounded Feishu message content JSON.
func ParseMessageContent(kind, raw string) (any, error) {
	if len(raw) == 0 || len(raw) > maxMessageContentBytes || !utf8.ValidString(raw) || strings.TrimSpace(raw) == "" {
		return nil, errContent
	}
	if !json.Valid([]byte(raw)) {
		if kind == "merge_forward" {
			return raw, nil
		}
		return nil, errContent
	}
	if !validJSONSurrogates(raw) {
		return nil, errContent
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	nodes := 0
	value, err := readContentValue(decoder, 0, &nodes)
	if err != nil {
		return nil, errContent
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errContent
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errContent
	}
	if kind == "interactive" && len(object) == 1 {
		if userDSL, ok := object["user_dsl"].(string); ok {
			return ParseMessageContent("card_original", userDSL)
		}
	}
	return value, nil
}

func validJSONSurrogates(raw string) bool {
	inString := false
	for i := 0; i < len(raw); i++ {
		if raw[i] == '"' {
			inString = !inString
			continue
		}
		if !inString || raw[i] != '\\' || i+1 >= len(raw) {
			continue
		}
		i++
		if raw[i] != 'u' || i+4 >= len(raw) {
			continue
		}
		u, err := strconv.ParseUint(raw[i+1:i+5], 16, 16)
		if err != nil {
			continue
		}
		i += 4
		if u >= 0xDC00 && u <= 0xDFFF {
			return false
		}
		if u < 0xD800 || u > 0xDBFF {
			continue
		}
		if i+6 >= len(raw) || raw[i+1:i+3] != "\\u" {
			return false
		}
		low, err := strconv.ParseUint(raw[i+3:i+7], 16, 16)
		if err != nil || low < 0xDC00 || low > 0xDFFF {
			return false
		}
		i += 6
	}
	return true
}

func readContentValue(d *json.Decoder, depth int, nodes *int) (any, error) {
	(*nodes)++
	if depth > maxContentDepth || *nodes > maxContentNodes {
		return nil, errContent
	}
	token, err := d.Token()
	if err != nil {
		return nil, errContent
	}
	switch v := token.(type) {
	case nil, bool, string:
		return v, nil
	case json.Number:
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || (math.Trunc(f) == f && math.Abs(f) > 9007199254740991) {
			return nil, errContent
		}
		if f == 0 {
			f = 0
		}
		return f, nil
	case json.Delim:
		switch v {
		case '{':
			object := make(map[string]any)
			for d.More() {
				keyToken, err := d.Token()
				if err != nil {
					return nil, errContent
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, errContent
				}
				if _, exists := object[key]; exists {
					return nil, errContent
				}
				value, err := readContentValue(d, depth+1, nodes)
				if err != nil {
					return nil, errContent
				}
				object[key] = value
			}
			end, err := d.Token()
			if err != nil || end != json.Delim('}') {
				return nil, errContent
			}
			return object, nil
		case '[':
			array := make([]any, 0)
			for d.More() {
				value, err := readContentValue(d, depth+1, nodes)
				if err != nil {
					return nil, errContent
				}
				array = append(array, value)
			}
			end, err := d.Token()
			if err != nil || end != json.Delim(']') {
				return nil, errContent
			}
			return array, nil
		}
	}
	return nil, errContent
}

// ExtractResources collects unique image_key and file_key references inside parsed message content.
func ExtractResources(content any, messageID string) []model.ResourceRef {
	var out []model.ResourceRef
	seen := make(map[string]bool)
	var visit func(any, int)
	visit = func(v any, depth int) {
		if depth > maxContentDepth || len(out) >= 100 {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if key, ok := val.(string); ok && len(key) <= 256 {
					var kind string
					switch {
					case k == "image_key" && strings.HasPrefix(key, "img_"):
						kind = "image"
					case k == "file_key" && strings.HasPrefix(key, "file_"):
						kind = "file"
					}
					if kind != "" && !seen[kind+":"+key] {
						seen[kind+":"+key] = true
						out = append(out, model.ResourceRef{
							Key:       key,
							Type:      kind,
							MessageID: messageID,
						})
					}
				}
				visit(val, depth+1)
			}
		case []any:
			for _, item := range x {
				visit(item, depth+1)
			}
		}
	}
	visit(content, 0)
	return out
}

// ExtractText renders a clean plain-text representation of parsed Feishu message content.
func ExtractText(kind string, content any) string {
	switch kind {
	case "text":
		if m, ok := content.(map[string]any); ok {
			if t, ok := m["text"].(string); ok {
				return t
			}
		}
	case "post":
		return extractPostText(content)
	case "image":
		return "[image]"
	case "file":
		if m, ok := content.(map[string]any); ok {
			if name, ok := m["file_name"].(string); ok && name != "" {
				return "[file: " + name + "]"
			}
		}
		return "[file]"
	case "audio":
		return "[audio]"
	case "media", "video":
		if m, ok := content.(map[string]any); ok {
			if name, ok := m["file_name"].(string); ok && name != "" {
				return "[media: " + name + "]"
			}
		}
		return "[media]"
	case "sticker":
		return "[sticker]"
	case "merge_forward":
		return "[merged forward messages]"
	}
	if s, ok := content.(string); ok {
		return s
	}
	b, err := json.Marshal(content)
	if err != nil {
		return fmt.Sprintf("[%s]", kind)
	}
	return string(b)
}

func extractPostText(content any) string {
	bodies := postBodies(content)
	if len(bodies) == 0 {
		return ""
	}
	var lines []string
	for _, body := range bodies {
		if title, ok := body["title"].(string); ok && strings.TrimSpace(title) != "" {
			lines = append(lines, strings.TrimSpace(title))
		}
		blocks, _ := body["content_v2"].([]any)
		if len(blocks) == 0 {
			blocks, _ = body["content"].([]any)
		}
		for _, rawLine := range blocks {
			lineNodes, _ := rawLine.([]any)
			var sb strings.Builder
			for _, rawNode := range lineNodes {
				node, _ := rawNode.(map[string]any)
				tag, _ := node["tag"].(string)
				switch tag {
				case "text":
					if t, _ := node["text"].(string); t != "" {
						sb.WriteString(t)
					}
				case "a":
					text, _ := node["text"].(string)
					href, _ := node["href"].(string)
					if text != "" && href != "" && text != href {
						sb.WriteString(text + " (" + href + ")")
					} else if text != "" {
						sb.WriteString(text)
					} else if href != "" {
						sb.WriteString(href)
					}
				case "at":
					if uid, _ := node["user_id"].(string); uid != "" {
						sb.WriteString(uid)
					}
				case "img":
					sb.WriteString("[image]")
				case "media":
					sb.WriteString("[media]")
				case "emotion":
					if emoji, _ := node["emoji_type"].(string); emoji != "" {
						sb.WriteString("[" + emoji + "]")
					}
				}
			}
			if trimmed := strings.TrimSpace(sb.String()); trimmed != "" {
				lines = append(lines, trimmed)
			}
		}
		if len(lines) > 0 {
			break // Prefer the first non-empty locale body.
		}
	}
	return strings.Join(lines, "\n")
}

func postBodies(content any) []map[string]any {
	root, ok := content.(map[string]any)
	if !ok {
		return nil
	}
	_, hasContent := root["content"]
	_, hasV2 := root["content_v2"]
	_, hasTitle := root["title"]
	if hasContent || hasV2 || hasTitle {
		return []map[string]any{root}
	}
	var bodies []map[string]any
	for locale, value := range root {
		if postLocalePattern.MatchString(locale) {
			if body, ok := value.(map[string]any); ok {
				bodies = append(bodies, body)
			}
		}
	}
	return bodies
}

// PostContainsMention reports whether a rich-text post explicitly mentions key or botID.
func PostContainsMention(content any, key, botID string) bool {
	for _, body := range postBodies(content) {
		blocks, _ := body["content_v2"].([]any)
		if len(blocks) == 0 {
			blocks, _ = body["content"].([]any)
		}
		for _, rawLine := range blocks {
			line, _ := rawLine.([]any)
			for _, rawNode := range line {
				node, _ := rawNode.(map[string]any)
				if node["tag"] != "at" {
					continue
				}
				id, _ := node["user_id"].(string)
				if (key != "" && id == key) || (botID != "" && id == botID) {
					return true
				}
			}
		}
	}
	return false
}

// AuthoredMention confirms that key or botID appears as a genuine authored @mention.
func AuthoredMention(kind, text string, content any, key, botID string) bool {
	switch kind {
	case "text":
		if key == "" {
			return false
		}
		return regexp.MustCompile(regexp.QuoteMeta(key) + `([^A-Za-z0-9_]|$)`).MatchString(text)
	case "post":
		return PostContainsMention(content, key, botID)
	default:
		return false
	}
}

// StripMentionKeys removes bot @placeholder tokens from plain text so prefixes like /mb remain clean.
func StripMentionKeys(text string, keys []string) string {
	out := text
	for _, k := range keys {
		if k == "" {
			continue
		}
		re := regexp.MustCompile(`(?:^|\s*)` + regexp.QuoteMeta(k) + `\s*`)
		out = re.ReplaceAllString(out, " ")
	}
	return strings.TrimSpace(out)
}
