package core

import (
	"context"
	"strings"
)

// ProcessMessageCollector buffers a turn's intermediate messages so they can
// be handed off as a single batch once the turn is known to be non-silent.
//
// It owns only its private buffer: it never touches engine state such as
// textParts, segmentStart or the silent* flags, and it never advances any
// external cursor. When capturing is off it is a strict no-op.
type ProcessMessageCollector struct {
	enabled    bool
	writer     ProcessMessageWriter
	title      string
	panelTitle string
	entries    []string
}

// NewProcessMessageCollector creates a collector. enabled plus a non-nil
// writer decides whether this turn is captured; title is passed verbatim to
// the writer on Finish.
func NewProcessMessageCollector(enabled bool, writer ProcessMessageWriter, title, panelTitle string) *ProcessMessageCollector {
	return &ProcessMessageCollector{
		enabled:    enabled,
		writer:     writer,
		title:      title,
		panelTitle: panelTitle,
	}
}

// Captures reports whether this collector takes over intermediate messages.
// It is false when disabled or when the platform has no writer capability.
func (c *ProcessMessageCollector) Captures() bool {
	return c.enabled && c.writer != nil
}

// Collect buffers one segment's original text, trimmed of surrounding
// whitespace. Empty segments are ignored. It has no side effects outside the
// private buffer.
func (c *ProcessMessageCollector) Collect(segment string) {
	if !c.Captures() {
		return
	}
	s := strings.TrimSpace(segment)
	if s == "" || isEllipsisOnly(s) {
		return
	}
	c.entries = append(c.entries, s)
}

// Finish hands the buffered entries to the writer in one call, then clears
// the buffer. It is a no-op when not capturing or when nothing was collected.
func (c *ProcessMessageCollector) Finish(ctx context.Context, replyCtx any) error {
	if !c.Captures() {
		return nil
	}
	entries := c.entries
	c.entries = nil
	if len(entries) == 0 {
		return nil
	}
	return c.writer.WriteProcessMessages(ctx, replyCtx, entries, c.title, c.panelTitle)
}

// Abort discards buffered entries without calling the writer.
func (c *ProcessMessageCollector) Abort() {
	c.entries = nil
}
