package core

import (
	"context"
	"strings"
)

// ProcessMessageCollector buffers a turn's intermediate messages. It has two
// strategies, chosen at construction:
//   - writer (one-shot): buffer segments, hand them off once the turn is known
//     to be non-silent (the original folded-card behavior).
//   - streamer (live): lazily start a streaming card on the first segment,
//     append each segment, and finalize with a reason. Byte budgeting, card
//     sealing and numbering are the adapter's concern.
//
// The collector owns only this state; it never touches engine cursors or the
// silent* flags. Capturing off is a strict no-op.
type ProcessMessageCollector struct {
	enabled    bool
	writer     ProcessMessageWriter
	streamer   ProcessCardStreamer
	turnID     string
	title      string
	panelTitle string
	entries    []string
	started    bool
	replyCtx   any
	ctx        context.Context
}

// NewProcessMessageCollector creates a walled-off collector. Exactly one of
// writer/streamer should be non-nil. title/panelTitle are passed verbatim to
// whichever strategy is active. turnID identifies the turn for a stop button.
func NewProcessMessageCollector(enabled bool, writer ProcessMessageWriter, title, panelTitle string, streamer ProcessCardStreamer, turnID string) *ProcessMessageCollector {
	return &ProcessMessageCollector{
		enabled:    enabled,
		writer:     writer,
		streamer:   streamer,
		turnID:     turnID,
		title:      title,
		panelTitle: panelTitle,
	}
}

// Captures reports whether this collector takes over intermediate messages.
func (c *ProcessMessageCollector) Captures() bool {
	return c.enabled && (c.writer != nil || c.streamer != nil)
}

// Collect consumes one segment. For a writer it buffers; for a streamer it
// starts the card lazily on the first non-empty segment and appends. Empty and
// ellipsis-only segments are ignored.
func (c *ProcessMessageCollector) Collect(segment string) {
	if !c.Captures() {
		return
	}
	s := strings.TrimSpace(segment)
	if s == "" || isEllipsisOnly(s) {
		return
	}
	if c.streamer != nil {
		if !c.started {
			c.started = true // mark attempted even on failure to avoid repeat Start calls
			if err := c.streamer.Start(c.ctx, c.replyCtx, c.turnID, c.title, c.panelTitle); err != nil {
				return
			}
		}
		_ = c.streamer.Append(c.ctx, s)
		return
	}
	c.entries = append(c.entries, s)
}

// Bind supplies the context and reply context needed for lazy streamer Start.
// Called by the engine right after construction; no-op for the writer path.
func (c *ProcessMessageCollector) Bind(ctx context.Context, replyCtx any) {
	c.ctx, c.replyCtx = ctx, replyCtx
}

// Finish finalizes the collector. For a streamer it calls Finish(reason) only
// if a card was actually started (so pure NO_REPLY never creates one). For a
// writer it hands off buffered entries once, unless the reason is FinishSilent
// (the turn was silent) — matching the original abort-on-silent behavior.
func (c *ProcessMessageCollector) Finish(ctx context.Context, replyCtx any, reason FinishReason) error {
	if !c.Captures() {
		return nil
	}
	if c.streamer != nil {
		if !c.started {
			return nil
		}
		return c.streamer.Finish(ctx, reason)
	}
	entries := c.entries
	c.entries = nil
	if len(entries) == 0 || reason == FinishSilent {
		return nil
	}
	return c.writer.WriteProcessMessages(ctx, replyCtx, entries, c.title, c.panelTitle)
}

// Abort discards buffered entries without emitting anything. For a streamer,
// prefer Finish(FinishSilent) so the card can be finalized rather than left
// dangling; Abort only clears the buffer.
func (c *ProcessMessageCollector) Abort() {
	c.entries = nil
}
