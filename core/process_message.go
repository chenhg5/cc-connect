package core

import (
	"context"
	"log/slog"
	"strings"
)

// ProcessMessageCollector buffers a turn's intermediate messages. It has two
// strategies, chosen at construction:
//   - writer (one-shot): buffer segments, hand them off once the turn is known
//     to be non-silent (the original folded-card behavior).
//   - streamer (live): start a streaming card eagerly at Bind, append each
//     segment, and finalize with a reason. The card renders a fixed first
//     entry (running -> terminal label) itself; byte budgeting, sealing and
//     numbering are the adapter's concern.
//
// The collector owns only this state; it never touches engine cursors or the
// silent* flags. Capturing off is a strict no-op.
type ProcessMessageCollector struct {
	enabled        bool
	writer         ProcessMessageWriter
	streamer       ProcessCardStreamer
	turnID         string
	title          string
	panelTitle     string
	labels         ProcessCardLabels
	entries        []string
	started        bool
	streamerFailed bool // Start failed; this turn falls back to the writer
	replyCtx       any
	ctx            context.Context
}

// NewProcessMessageCollector creates a walled-off collector. Exactly one of
// writer/streamer should be non-nil. title/panelTitle are passed verbatim to
// whichever strategy is active. turnID identifies the turn for a stop button.
func NewProcessMessageCollector(enabled bool, writer ProcessMessageWriter, title, panelTitle string, streamer ProcessCardStreamer, turnID string, labels ProcessCardLabels) *ProcessMessageCollector {
	return &ProcessMessageCollector{
		enabled:    enabled,
		writer:     writer,
		streamer:   streamer,
		turnID:     turnID,
		title:      title,
		panelTitle: panelTitle,
		labels:     labels,
	}
}

// Captures reports whether this collector takes over intermediate messages.
func (c *ProcessMessageCollector) Captures() bool {
	return c.enabled && (c.writer != nil || c.streamer != nil)
}

// startStreamer starts the live card once. Bind calls it eagerly so the user
// sees the turn is in progress (and can stop it) even when no process segment
// ever arrives. Collect calls it too as a fallback for standalone collectors
// that never call Bind. The card renders its fixed first entry (running label)
// itself, so nothing is appended here.
func (c *ProcessMessageCollector) startStreamer() {
	if c.started || c.streamer == nil || c.streamerFailed || !c.Captures() {
		return
	}
	c.started = true // mark attempted even on failure to avoid repeat Start calls
	if err := c.streamer.Start(c.ctx, c.replyCtx, c.turnID, c.title, c.panelTitle, c.labels); err != nil {
		// Card entity creation can fail transiently (e.g. Feishu cardkit
		// HTTP 500). Degrade to the one-shot writer for this turn so the
		// user still sees the folded card, and log it (previously silent,
		// which made "cards disappeared" undiagnosable).
		c.streamerFailed = true
		slog.Warn("process card streamer start failed; falling back to writer",
			"error", err, "turn", c.turnID)
	}
}

// Collect consumes one segment. For a writer it buffers; for a streamer it
// appends to the live card (starting it first if Bind has not already done
// so). Empty and ellipsis-only segments are ignored.
func (c *ProcessMessageCollector) Collect(segment string) {
	if !c.Captures() {
		return
	}
	s := strings.TrimSpace(segment)
	if s == "" || isEllipsisOnly(s) || isSilentReply(s) {
		return
	}
	if c.streamer != nil && !c.streamerFailed {
		c.startStreamer()
		if !c.streamerFailed {
			if err := c.streamer.Append(c.ctx, s); err != nil {
				// A started card already exists; switching to the writer now
				// would duplicate it, so keep streaming and just log.
				slog.Warn("process card streamer append failed", "error", err, "turn", c.turnID)
			}
			return
		}
	}
	if c.writer != nil {
		c.entries = append(c.entries, s)
	}
}

// Bind supplies the context and reply context, then eagerly starts the live
// stream card (with its fixed first entry) so the user sees the turn is in
// progress and can stop it even when no process segment arrives. It is a
// storage-only no-op for the writer path and when capturing is off.
func (c *ProcessMessageCollector) Bind(ctx context.Context, replyCtx any) {
	c.ctx, c.replyCtx = ctx, replyCtx
	if c.streamer != nil && !c.streamerFailed {
		c.startStreamer()
	}
}

// Finish finalizes the collector. For a streamer it calls Finish(reason) only
// if a card was actually started (Bind starts it eagerly; a failed Start or a
// disabled collector never does). For a writer it hands off buffered entries
// once, unless the reason is FinishSilent (the turn was silent) — matching the
// original abort-on-silent behavior.
func (c *ProcessMessageCollector) Finish(ctx context.Context, replyCtx any, reason FinishReason) error {
	if !c.Captures() {
		return nil
	}
	if c.streamer != nil && !c.streamerFailed {
		if !c.started {
			return nil
		}
		return c.streamer.Finish(ctx, reason)
	}
	if c.writer == nil {
		return nil
	}
	entries := c.entries
	c.entries = nil
	if len(entries) == 0 || reason == FinishSilent {
		return nil
	}
	return c.writer.WriteProcessMessages(ctx, replyCtx, entries, c.title, c.panelTitle)
}

// Abort discards already-collected entries without emitting them. For a live
// streamer it also resets the card's appended rows (leaving the card and its
// fixed first entry in place) so a rejected draft does not stay visible. The
// card still finishes via the deferred Finish.
func (c *ProcessMessageCollector) Abort() {
	c.entries = nil
	if c.streamer != nil && c.started && !c.streamerFailed {
		if err := c.streamer.Reset(c.ctx); err != nil {
			slog.Warn("process card streamer reset failed", "error", err, "turn", c.turnID)
		}
	}
}
