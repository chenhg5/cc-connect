package slack

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"

	"github.com/slack-go/slack"
)

// cardUpdateMinInterval coalesces chat.update calls for the streaming card.
// Slack recommends updating a streamed message at most once every ~3s; faster
// risks chat.update rate limits.
const cardUpdateMinInterval = 3 * time.Second

// slackUpdateMaxText is the conservative payload-size cap (in bytes of the
// post-conversion mrkdwn text) for `chat.update`. Slack documents the text
// parameter as ~4000 chars but enforces it server-side as a byte count and
// occasionally tightens it; once exceeded the API returns `msg_too_long`.
// We stop attempting in-place edits past this threshold and let Finalize
// deliver the full reply as a fresh message instead. 3500 leaves headroom
// for multi-byte CJK content where Go's `len()` (bytes) overshoots Slack's
// effective limit.
const slackUpdateMaxText = 3500

// slackStreamingCard aggregates one agent turn (thinking + tool steps + answer)
// into a single Slack message that updates in place — the cc-connect equivalent
// of DingTalk's AI Card. The message is posted LAZILY on the first non-empty
// content, so the native "is thinking…" status (set in StartTyping) stays
// visible until the bot actually has something to show. Implements
// core.StreamingCard.
type slackStreamingCard struct {
	client   *slack.Client
	channel  string
	threadTS string

	mu         sync.Mutex
	ts         string // empty until the first post
	failed     bool
	lastUpdate time.Time
	lastSent   string
}

// CreateStreamingCard prepares a lazy streaming card; the Slack message is not
// posted until the first content arrives. Implements core.StreamingCardPlatform
// — when present, the engine routes the whole turn through this card and skips
// the plain streaming preview (mutually exclusive, so no double-post).
func (p *Platform) CreateStreamingCard(ctx context.Context, rctx any) (core.StreamingCard, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("slack: invalid reply context type %T", rctx)
	}
	return &slackStreamingCard{client: p.client, channel: rc.channel, threadTS: rc.timestamp}, nil
}

// postFresh posts a brand-new message — the lazy first post for an unseen
// card, or the "too long for chat.update" overflow path used by Finalize.
// Caller must hold c.mu.
func (c *slackStreamingCard) postFresh(ctx context.Context, rendered string) (string, error) {
	opts := []slack.MsgOption{slack.MsgOptionText(rendered, false)}
	if c.threadTS != "" {
		opts = append(opts, slack.MsgOptionPostMessageParameters(slack.PostMessageParameters{ThreadTimestamp: c.threadTS}))
	}
	_, ts, err := c.client.PostMessageContext(ctx, c.channel, opts...)
	return ts, err
}

// render posts the card on first use, then edits it in place thereafter.
// Caller must hold c.mu.
func (c *slackStreamingCard) render(ctx context.Context, rendered string) error {
	if c.ts == "" {
		ts, err := c.postFresh(ctx, rendered)
		if err != nil {
			return err
		}
		c.ts = ts
		return nil
	}
	_, _, _, err := c.client.UpdateMessageContext(ctx, c.channel, c.ts, slack.MsgOptionText(rendered, false))
	return err
}

// Update renders the latest aggregated content. The first post is immediate;
// subsequent edits are coalesced to ~cardUpdateMinInterval. Transient errors are
// swallowed (Finalize retries) so a blip doesn't abort the turn.
//
// Once the rendered payload exceeds slackUpdateMaxText we stop attempting
// chat.update edits (which would fail with `msg_too_long`); the existing
// streaming card stays at the last fitting snapshot and Finalize delivers the
// full reply via a fresh postMessage.
func (c *slackStreamingCard) Update(ctx context.Context, content string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed || content == "" {
		return nil
	}
	if c.ts != "" && time.Since(c.lastUpdate) < cardUpdateMinInterval {
		return nil
	}
	rendered := core.MarkdownToSlackMrkdwn(content)
	if rendered == "" || rendered == c.lastSent {
		return nil
	}
	if c.ts != "" && len(rendered) > slackUpdateMaxText {
		slog.Debug("slack: streaming card update skipped: payload exceeds chat.update limit",
			"size", len(rendered), "limit", slackUpdateMaxText)
		return nil
	}
	if err := c.render(ctx, rendered); err != nil {
		slog.Debug("slack: streaming card update failed (will retry on next tick / finalize)", "error", err)
		return nil
	}
	c.lastUpdate = time.Now()
	c.lastSent = rendered
	return nil
}

// splitSlackChunks splits text into code-fence-aware chunks where every
// emitted chunk has UTF-8 byte length <= maxBytes.
func splitSlackChunks(text string, maxBytes int) []string {
	if maxBytes < 32 {
		maxBytes = 32
	}
	if len(text) <= maxBytes {
		return []string{text}
	}

	const closingFence = "\n```"
	const closingFenceBytes = len(closingFence)

	lines := strings.Split(text, "\n")
	var chunks []string
	var current []string
	// currentBytes tracks len(strings.Join(current, "\n")) + 1 when non-empty.
	currentBytes := 0
	openFence := ""

	effectiveLimit := func(fenceLine bool) int {
		inCode := openFence != ""
		if fenceLine {
			inCode = !inCode
		}
		if inCode {
			return maxBytes - closingFenceBytes
		}
		return maxBytes
	}

	flush := func() {
		if len(current) == 0 {
			return
		}
		chunk := strings.Join(current, "\n")
		if openFence != "" {
			chunk += closingFence
		}
		chunks = append(chunks, chunk)
		current = nil
		currentBytes = 0
		if openFence != "" {
			current = append(current, openFence)
			currentBytes = len(openFence) + 1
		}
	}

	for _, line := range lines {
		isFenceLine := strings.HasPrefix(strings.TrimSpace(line), "```")
		if isFenceLine && openFence == "" && len(line)+closingFenceBytes+1 >= maxBytes {
			// Opening fence itself leaves no room to reopen in subsequent chunks.
			isFenceLine = false
		}
		limit := effectiveLimit(isFenceLine)

		if currentBytes+len(line) <= limit {
			current = append(current, line)
			currentBytes += len(line) + 1
		} else {
			flush()
			limit = effectiveLimit(isFenceLine)
			if currentBytes+len(line) <= limit {
				current = append(current, line)
				currentBytes += len(line) + 1
			} else {
				rem := line
				for len(rem) > 0 {
					limit = effectiveLimit(isFenceLine)
					avail := limit - currentBytes
					if avail < 4 {
						flush()
						limit = effectiveLimit(isFenceLine)
						avail = limit - currentBytes
					}
					part := takeUTF8Prefix(rem, avail)
					current = append(current, part)
					currentBytes += len(part) + 1
					rem = rem[len(part):]
					if len(rem) > 0 {
						flush()
					}
				}
			}
		}

		if isFenceLine {
			if openFence == "" {
				openFence = line
			} else {
				openFence = ""
			}
		}
	}

	if len(current) > 0 {
		if !(openFence != "" && len(current) == 1 && current[0] == openFence) {
			chunk := strings.Join(current, "\n")
			if openFence != "" {
				chunk += closingFence
			}
			chunks = append(chunks, chunk)
		}
	}

	return chunks
}

// takeUTF8Prefix returns the longest valid UTF-8 prefix of s whose byte length
// is <= maxBytes (at least one rune when s is non-empty).
func takeUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for n < len(s) {
		_, size := utf8.DecodeRuneInString(s[n:])
		if n+size > maxBytes {
			if n == 0 {
				return s[:size]
			}
			break
		}
		n += size
	}
	return s[:n]
}

// updateAndContinue edits an already-posted card in place with chunk 0 and
// posts only the overflow tail chunks below, preventing duplicate full-text
// messages when a streaming reply crosses slackUpdateMaxText.
// Caller must hold c.mu.
func (c *slackStreamingCard) updateAndContinue(ctx context.Context, rendered string) error {
	chunks := splitSlackChunks(rendered, slackUpdateMaxText)
	if len(chunks) == 0 {
		return nil
	}
	if chunks[0] != c.lastSent {
		if _, _, _, err := c.client.UpdateMessageContext(ctx, c.channel, c.ts, slack.MsgOptionText(chunks[0], false)); err != nil {
			oldTS := c.ts
			for _, ch := range chunks {
				if _, postErr := c.postFresh(ctx, ch); postErr != nil {
					return postErr
				}
			}
			_, _, _ = c.client.DeleteMessageContext(ctx, c.channel, oldTS)
			c.lastSent = chunks[len(chunks)-1]
			return nil
		}
		c.lastSent = chunks[0]
	}
	for _, ch := range chunks[1:] {
		if _, err := c.postFresh(ctx, ch); err != nil {
			return err
		}
		c.lastSent = ch
	}
	return nil
}

// Finalize writes the final content unconditionally (no throttle); it posts the
// card if it was never posted. When the final payload exceeds the chat.update
// size limit AND a card has already been posted, we edit the existing card in
// place with chunk 0 and post only the remaining continuation chunks below so
// the user never sees two copies of the same reply.
func (c *slackStreamingCard) Finalize(ctx context.Context, content string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed {
		return nil
	}
	rendered := core.MarkdownToSlackMrkdwn(content)
	if rendered == "" || rendered == c.lastSent {
		return nil
	}
	if c.ts != "" && len(rendered) > slackUpdateMaxText {
		slog.Debug("slack: streaming card finalize continuing oversize payload in chunks",
			"size", len(rendered), "limit", slackUpdateMaxText)
		if err := c.updateAndContinue(ctx, rendered); err != nil {
			c.failed = true
			return fmt.Errorf("slack: finalize streaming card: %w", err)
		}
		return nil
	}
	if c.ts == "" && len(rendered) > slackUpdateMaxText {
		for _, ch := range splitSlackChunks(rendered, slackUpdateMaxText) {
			ts, err := c.postFresh(ctx, ch)
			if err != nil {
				c.failed = true
				return fmt.Errorf("slack: finalize streaming card: %w", err)
			}
			if c.ts == "" {
				c.ts = ts
			}
			c.lastSent = ch
		}
		return nil
	}
	if err := c.render(ctx, rendered); err != nil {
		c.failed = true
		return fmt.Errorf("slack: finalize streaming card: %w", err)
	}
	c.lastSent = rendered
	return nil
}

// Failed reports whether the card has entered a terminal failed state.
func (c *slackStreamingCard) Failed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

var _ core.StreamingCardPlatform = (*Platform)(nil)
