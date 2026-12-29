package telegram

import (
	"encoding/json"
	"strings"
)

const (
	maxRichReplyDepth = 48
	maxRichReplyNodes = 8192
)

// Render the Bot API wire format so future variants can retain readable
// fields even when the library's tagged unions discard the variant payload.
func telegramRichReplyText(raw []byte, blocks bool) (string, bool) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	renderer := richReplyRenderer{remaining: maxRichReplyNodes}
	separator := "\n" // Telegram joins quotable texts with newlines.
	if blocks {
		value = richReplyObject(value)["blocks"]
	}
	return renderer.sequence(value, separator, 0), renderer.limited
}

type richReplyRenderer struct {
	remaining int
	limited   bool
}

func richReplyObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func (r *richReplyRenderer) sequence(value any, separator string, depth int) string {
	items, _ := value.([]any)
	if depth >= maxRichReplyDepth && len(items) > 0 {
		r.limited = true // skip the whole subsequence instead of visiting every item
		return ""
	}
	var b strings.Builder
	for _, item := range items {
		if r.remaining == 0 {
			r.limited = true
			break
		}
		if item == nil {
			r.remaining-- // empty nodes count too, so they cannot bypass the budget
			continue
		}
		if text := r.render(item, depth); text != "" {
			if b.Len() > 0 {
				b.WriteString(separator)
			}
			b.WriteString(text)
		}
	}
	return b.String()
}

func (r *richReplyRenderer) render(value any, depth int) string {
	if value == nil {
		return ""
	}
	if depth >= maxRichReplyDepth || r.remaining == 0 {
		r.limited = true
		return ""
	}
	r.remaining--
	switch value := value.(type) {
	case string:
		return value
	case []any:
		return r.sequence(value, "", depth+1)
	case map[string]any:
		return r.object(value, depth+1)
	default:
		return ""
	}
}

func (r *richReplyRenderer) object(value map[string]any, depth int) string {
	kind, _ := value["type"].(string)
	switch kind {
	case "anchor", "divider":
		return ""
	case "pre":
		code := r.render(value["text"], depth)
		if code == "" {
			return ""
		}
		// Keep code whitespace verbatim and use a fence longer than any
		// backtick run in the code.
		fence := "```"
		for run := 0; ; {
			start := strings.IndexByte(code[run:], '`')
			if start < 0 {
				break
			}
			start += run
			run = start
			for run < len(code) && code[run] == '`' {
				run++
			}
			if n := run - start; n >= len(fence) {
				fence = strings.Repeat("`", n+1)
			}
		}
		language, _ := value["language"].(string)
		language = strings.TrimSpace(strings.SplitN(language, "\n", 2)[0])
		if strings.ContainsRune(language, '`') {
			language = ""
		}
		end := "\n"
		if strings.HasSuffix(code, "\n") {
			end = ""
		}
		return fence + language + "\n" + code + end + fence
	case "list":
		return r.list(value["items"], depth)
	case "table":
		return joinRichReply(r.table(value["cells"], depth), r.render(value["caption"], depth))
	case "blockquote", "expandable_blockquote":
		body := r.sequence(value["blocks"], "\n", depth)
		if body == "" {
			body = r.render(value["text"], depth) // older expandable quotes
		}
		return joinRichReply(body, r.render(value["credit"], depth))
	case "pullquote":
		return joinRichReply(r.render(value["text"], depth), r.render(value["credit"], depth))
	case "details":
		return joinRichReply(r.render(value["summary"], depth), r.sequence(value["blocks"], "\n", depth))
	case "collage", "slideshow":
		return joinRichReply(r.sequence(value["blocks"], "\n", depth), r.render(value["caption"], depth))
	case "buttons":
		return r.sequence(value["buttons"], "\n", depth)
	case "button":
		return r.render(value["button"], depth)
	case "custom_emoji":
		return r.render(value["alternative_text"], depth)
	case "mathematical_expression":
		return r.render(value["expression"], depth)
	case "photo", "animation", "document", "audio", "video", "voice_note", "map":
		return r.media(kind, value, depth)
	}

	// Regular text variants, captions and table cells expose text. For an
	// unknown object, follow visible content fields only, in a fixed order.
	// Avoid writing identifiers, callback data, URLs or file metadata.
	if text := r.render(value["text"], depth); text != "" {
		return joinRichReply(text, r.render(value["credit"], depth))
	}
	return joinRichReply(
		r.render(value["alternative_text"], depth),
		r.render(value["summary"], depth),
		r.sequence(value["blocks"], "\n", depth),
		r.sequence(value["rich_texts"], "\n", depth),
		r.render(value["caption"], depth),
		r.render(value["label"], depth),
	)
}

func (r *richReplyRenderer) list(value any, depth int) string {
	items, _ := value.([]any)
	var lines []string
	for _, item := range items {
		if r.remaining == 0 {
			r.limited = true
			break
		}
		r.remaining--
		entry := richReplyObject(item)
		label, _ := entry["label"].(string)
		if checkbox, _ := entry["has_checkbox"].(bool); label == "" && checkbox {
			label = "[ ]"
			if checked, _ := entry["is_checked"].(bool); checked {
				label = "[x]"
			}
		}
		text := r.sequence(entry["blocks"], "\n", depth)
		lines = append(lines, strings.TrimSpace(label+" "+text))
	}
	return joinRichReply(lines...)
}

func (r *richReplyRenderer) table(value any, depth int) string {
	rows, _ := value.([]any)
	var lines []string
	for _, row := range rows {
		if r.remaining == 0 {
			r.limited = true
			break
		}
		r.remaining--
		cells, _ := row.([]any)
		var columns []string
		for _, cell := range cells {
			if r.remaining == 0 {
				r.limited = true
				break
			}
			r.remaining-- // count every cell, including empty ones
			columns = append(columns, r.render(richReplyObject(cell)["text"], depth))
		}
		lines = append(lines, strings.Join(columns, " | "))
	}
	return joinRichReply(lines...)
}

func (r *richReplyRenderer) media(kind string, value map[string]any, depth int) string {
	labels := map[string]string{
		"photo": "Image", "animation": "Animation", "document": "File",
		"audio": "Audio", "video": "Video", "voice_note": "Voice Message", "map": "Map",
	}
	label := labels[kind]
	if name, _ := richReplyObject(value[kind])["file_name"].(string); name != "" {
		label += ": " + name
	}
	return joinRichReply("["+label+"]", r.render(value["caption"], depth))
}

func joinRichReply(parts ...string) string {
	var b strings.Builder
	for _, part := range parts {
		if part != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(part)
		}
	}
	return b.String()
}

// Flatten models supplied by callers that already decoded a Telegram update.
// The polling adapter has access to the original JSON and also handles fields
// that those models could not preserve.
func decodedRichReplyText(value any, blocks bool) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	text, limited := telegramRichReplyText(raw, blocks)
	return truncateTelegramReply(text, limited)
}
