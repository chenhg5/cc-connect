package slack

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
	slackapi "github.com/slack-go/slack"
)

// Slack truncates text above this boundary. Keep shorter messages unchanged.
// https://docs.slack.dev/reference/methods/chat.postMessage/#truncating-content
const maxSlackTextRunes = 40000

// These spans must not be cut in half by an ordinary text boundary. Oversized
// code is split separately with balanced fences; oversized references fail
// before any request rather than silently changing their action target.
var slackTextSpans = regexp.MustCompile("(?s)```[^\n]*\n.*?(?:```|$)|`[^`\n]+`|<[^>\n]+>")

func (p *Platform) sendText(ctx context.Context, rc replyContext, content string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("slack: send: %w", err)
	}
	chunks, err := splitSlackText(core.MarkdownToSlackMrkdwn(content))
	if err != nil {
		return err
	}
	for _, text := range chunks {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("slack: send: %w", err)
		}
		opts := []slackapi.MsgOption{slackapi.MsgOptionText(text, false)}
		if rc.timestamp != "" {
			opts = append(opts, slackapi.MsgOptionPostMessageParameters(slackapi.PostMessageParameters{ThreadTimestamp: rc.timestamp}))
		}
		if _, _, err := p.client.PostMessageContext(ctx, rc.channel, opts...); err != nil {
			return fmt.Errorf("slack: send: %w", err)
		}
	}
	return nil
}

func splitSlackText(text string) ([]string, error) {
	if utf8.RuneCountInString(text) <= maxSlackTextRunes {
		return []string{text}, nil
	}
	var chunks []string
	var current strings.Builder
	length := 0
	flush := func() {
		// Padding-only transport pieces have no visible message. Fenced blank
		// code remains nonblank and is retained below, as is all mixed content.
		if s := current.String(); strings.TrimSpace(s) != "" {
			chunks = append(chunks, s)
		}
		current.Reset()
		length = 0
	}
	appendPlain := func(plain string) {
		runes := []rune(plain)
		for len(runes) > 0 {
			if length == maxSlackTextRunes {
				flush()
			}
			take := min(len(runes), maxSlackTextRunes-length)
			if take < len(runes) {
				for i := take - 1; i >= 0; i-- {
					if runes[i] == '\n' {
						take = i + 1
						break
					}
				}
			}
			current.WriteString(string(runes[:take]))
			length += take
			runes = runes[take:]
			if len(runes) > 0 {
				flush()
			}
		}
	}
	position := 0
	for _, span := range slackTextSpans.FindAllStringIndex(text, -1) {
		appendPlain(text[position:span[0]])
		atom := text[span[0]:span[1]]
		size := utf8.RuneCountInString(atom)
		if size > maxSlackTextRunes {
			if strings.HasPrefix(atom, "<") {
				return nil, fmt.Errorf("slack: a single message reference exceeds the %d-character text limit", maxSlackTextRunes)
			}
			flush()
			if !strings.HasPrefix(atom, "```") {
				atom = "```\n" + atom[1:len(atom)-1] + "\n```"
			}
			header, _, _ := strings.Cut(atom, "\n")
			for _, chunk := range core.SplitMessageCodeFenceAware(atom, maxSlackTextRunes) {
				// A long first code line can flush a header-only synthetic
				// piece. It carries no code; actual blank lines/spaces remain.
				if chunk != header+"\n```" {
					chunks = append(chunks, chunk)
				}
			}
		} else {
			if length+size > maxSlackTextRunes {
				flush()
			}
			current.WriteString(atom)
			length += size
		}
		position = span[1]
	}
	appendPlain(text[position:])
	flush()
	return chunks, nil
}
