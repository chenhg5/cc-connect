package core

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type processMessageWriteCall struct {
	ctx      context.Context
	replyCtx any
	entries  []string
	title    string
}

// stubProcessMessageWriter records every handoff so tests can assert what the
// collector passed on, without depending on any real platform.
type stubProcessMessageWriter struct {
	calls     []processMessageWriteCall
	returnErr error
}

var _ ProcessMessageWriter = (*stubProcessMessageWriter)(nil)

func (w *stubProcessMessageWriter) WriteProcessMessages(ctx context.Context, replyCtx any, entries []string, title, panelTitle string) error {
	cp := append([]string(nil), entries...)
	w.calls = append(w.calls, processMessageWriteCall{
		ctx: ctx, replyCtx: replyCtx, entries: cp, title: title,
	})
	return w.returnErr
}

func TestProcessMessageCollector_DisabledHasNoEffect(t *testing.T) {
	w := &stubProcessMessageWriter{}

	// Default state: disabled even though a writer is available.
	c := NewProcessMessageCollector(false, w, "title", "panel", nil, "", ProcessCardLabels{})
	if c.Captures() {
		t.Fatal("disabled collector must report Captures()==false")
	}
	c.Collect(" intermediate ")
	if err := c.Finish(context.Background(), "reply", FinishCompleted); err != nil {
		t.Fatalf("disabled Finish: %v", err)
	}
	if len(w.calls) != 0 {
		t.Fatalf("disabled collector called writer %d times, want 0", len(w.calls))
	}

	// Enabled but platform does not implement the capability: still no capture.
	noWriter := NewProcessMessageCollector(true, nil, "title", "panel", nil, "", ProcessCardLabels{})
	if noWriter.Captures() {
		t.Fatal("collector without writer must report Captures()==false")
	}
	noWriter.Collect(" ignored ")
	if err := noWriter.Finish(context.Background(), "reply", FinishCompleted); err != nil {
		t.Fatalf("no-writer Finish: %v", err)
	}
}

func TestProcessMessageCollector_CollectThenFinish(t *testing.T) {
	w := &stubProcessMessageWriter{}
	c := NewProcessMessageCollector(true, w, "my title", "my panel", nil, "", ProcessCardLabels{})
	if !c.Captures() {
		t.Fatal("enabled collector with writer must report Captures()==true")
	}

	ctx := context.WithValue(context.Background(), testCtxKey{}, "ctx-value")
	replyCtx := &struct{ ID string }{ID: "reply"}

	c.Collect("  first segment  ")
	c.Collect("second segment")
	c.Collect("")
	c.Collect("   ")
	c.Collect("\tthird segment\n")

	if len(w.calls) != 0 {
		t.Fatalf("Collect must not call writer, got %d calls", len(w.calls))
	}

	if err := c.Finish(ctx, replyCtx, FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(w.calls) != 1 {
		t.Fatalf("Finish called writer %d times, want 1", len(w.calls))
	}
	call := w.calls[0]
	want := []string{"first segment", "second segment", "third segment"}
	if !reflect.DeepEqual(call.entries, want) {
		t.Fatalf("entries = %q, want %q", call.entries, want)
	}
	if call.title != "my title" {
		t.Fatalf("title = %q, want %q", call.title, "my title")
	}
	if call.ctx != ctx {
		t.Fatal("Finish did not forward ctx to writer")
	}
	if call.replyCtx != replyCtx {
		t.Fatal("Finish did not forward replyCtx to writer")
	}
	if call.ctx.Value(testCtxKey{}) != "ctx-value" {
		t.Fatal("Finish forwarded a different context")
	}
}

type testCtxKey struct{}

func TestProcessMessageCollector_FinishClearsBuffer(t *testing.T) {
	w := &stubProcessMessageWriter{}
	c := NewProcessMessageCollector(true, w, "title", "panel", nil, "", ProcessCardLabels{})

	c.Collect("one")
	if err := c.Finish(context.Background(), nil, FinishCompleted); err != nil {
		t.Fatalf("first Finish: %v", err)
	}
	c.Collect("two")
	if err := c.Finish(context.Background(), nil, FinishCompleted); err != nil {
		t.Fatalf("second Finish: %v", err)
	}
	if len(w.calls) != 2 {
		t.Fatalf("writer called %d times, want 2", len(w.calls))
	}
	if want := []string{"one"}; !reflect.DeepEqual(w.calls[0].entries, want) {
		t.Fatalf("first call entries = %q, want %q", w.calls[0].entries, want)
	}
	if want := []string{"two"}; !reflect.DeepEqual(w.calls[1].entries, want) {
		t.Fatalf("second call entries = %q, want %q (buffer not cleared)", w.calls[1].entries, want)
	}
}

func TestProcessMessageCollector_AbortDropsBuffer(t *testing.T) {
	w := &stubProcessMessageWriter{}
	c := NewProcessMessageCollector(true, w, "title", "panel", nil, "", ProcessCardLabels{})

	c.Collect("one")
	c.Collect("two")
	c.Abort()
	if err := c.Finish(context.Background(), nil, FinishCompleted); err != nil {
		t.Fatalf("Finish after Abort: %v", err)
	}
	if len(w.calls) != 0 {
		t.Fatalf("Abort must not call writer, got %d calls", len(w.calls))
	}

	// Buffer is empty after Abort: a later collection starts fresh.
	c.Collect("three")
	if err := c.Finish(context.Background(), nil, FinishCompleted); err != nil {
		t.Fatalf("Finish after re-collect: %v", err)
	}
	if len(w.calls) != 1 {
		t.Fatalf("writer called %d times, want 1", len(w.calls))
	}
	if want := []string{"three"}; !reflect.DeepEqual(w.calls[0].entries, want) {
		t.Fatalf("entries = %q, want %q (Abort did not clear buffer)", w.calls[0].entries, want)
	}
}

func TestProcessMessageCollector_FinishPropagatesWriterError(t *testing.T) {
	wantErr := errors.New("writer failed")
	w := &stubProcessMessageWriter{returnErr: wantErr}
	c := NewProcessMessageCollector(true, w, "title", "panel", nil, "", ProcessCardLabels{})
	c.Collect("one")
	if err := c.Finish(context.Background(), nil, FinishCompleted); !errors.Is(err, wantErr) {
		t.Fatalf("Finish error = %v, want %v", err, wantErr)
	}
}

// Gap 1: segments that are blank or contain only an ellipsis marker must not
// produce a card. The engine already drops standalone ellipsis events, but the
// collector must be robust on its own so an empty card is never emitted.
func TestProcessMessageCollector_EmptyAndEllipsisSegmentsDoNotWrite(t *testing.T) {
	w := &stubProcessMessageWriter{}
	c := NewProcessMessageCollector(true, w, "title", "panel", nil, "", ProcessCardLabels{})

	// "\u2026" is the single-character ellipsis (U+2026); "...", "", and
	// whitespace-only segments are equally empty for the collector.
	for _, seg := range []string{"", "   ", "\t\n", "\u2026", "  \u2026  ", "..."} {
		c.Collect(seg)
	}
	if err := c.Finish(context.Background(), nil, FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(w.calls) != 0 {
		t.Fatalf("writer called %d times for empty/ellipsis-only segments, want 0: %#v", len(w.calls), w.calls)
	}
}

// Gap 2: the collector must buffer the original text verbatim. The design
// explicitly requires storing raw markdown/HTML, not the inlineCodeText
// cleaned-up display form produced by the Feishu card renderer.
func TestProcessMessageCollector_PreservesOriginalText(t *testing.T) {
	w := &stubProcessMessageWriter{}
	c := NewProcessMessageCollector(true, w, "title", "panel", nil, "", ProcessCardLabels{})

	original := "use `code` and <tag> and **bold**"
	c.Collect(original)
	if err := c.Finish(context.Background(), nil, FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(w.calls) != 1 {
		t.Fatalf("writer called %d times, want 1", len(w.calls))
	}
	if len(w.calls[0].entries) != 1 {
		t.Fatalf("entries = %#v, want exactly one entry", w.calls[0].entries)
	}
	if got := w.calls[0].entries[0]; got != original {
		t.Fatalf("entry = %q, want original text %q (must not be sanitized/rendered)", got, original)
	}
}

// stubProcessCardStreamer records the streamer lifecycle for tests.
type stubProcessCardStreamer struct {
	starts   []string // turnID per Start
	labels   []ProcessCardLabels
	appends  []string
	reasons  []FinishReason
	resets   int
	err      error
	startErr error        // when set, Start fails (exercises writer fallback)
	onStart  func() error // optional observation hook called inside Start
}

var _ ProcessCardStreamer = (*stubProcessCardStreamer)(nil)

func (s *stubProcessCardStreamer) Start(_ context.Context, _ any, turnID, _, _ string, labels ProcessCardLabels) error {
	s.starts = append(s.starts, turnID)
	s.labels = append(s.labels, labels)
	if s.onStart != nil {
		if err := s.onStart(); err != nil {
			return err
		}
	}
	if s.startErr != nil {
		return s.startErr
	}
	return s.err
}
func (s *stubProcessCardStreamer) Reset(_ context.Context) error {
	s.resets++
	return s.err
}
func (s *stubProcessCardStreamer) Append(_ context.Context, segment string) error {
	s.appends = append(s.appends, segment)
	return s.err
}
func (s *stubProcessCardStreamer) Finish(_ context.Context, reason FinishReason) error {
	s.reasons = append(s.reasons, reason)
	return s.err
}

// Streaming collector starts the card EAGERLY at turn start (Bind) and passes
// the localized labels so the card renders its fixed first entry itself, then
// appends process segments after it and finalizes with the caller's reason.
func TestProcessMessageCollector_StreamingEagerStartPassesLabels(t *testing.T) {
	s := &stubProcessCardStreamer{}
	labels := ProcessCardLabels{Running: "\u8fdb\u884c\u4e2d"}
	c := NewProcessMessageCollector(true, nil, "title", "panel", s, "turn-42", labels)
	if !c.Captures() {
		t.Fatal("streaming collector must capture")
	}
	// Bind creates the card right away (so the user sees running + stop button).
	c.Bind(context.Background(), "reply")
	if len(s.starts) != 1 || s.starts[0] != "turn-42" {
		t.Fatalf("Start calls after Bind = %#v, want [turn-42]", s.starts)
	}
	if len(s.labels) != 1 || s.labels[0] != labels {
		t.Fatalf("Start labels = %#v, want %#v", s.labels, labels)
	}
	if len(s.appends) != 0 {
		t.Fatalf("eager start must not append a fake process entry: %#v", s.appends)
	}
	c.Collect("  first  ")
	c.Collect("second")
	c.Collect("   ") // blank ignored
	if len(s.starts) != 1 {
		t.Fatalf("Start calls = %d, want 1", len(s.starts))
	}
	if !reflect.DeepEqual(s.appends, []string{"first", "second"}) {
		t.Fatalf("appends = %#v, want [first second]", s.appends)
	}
	if err := c.Finish(context.Background(), "reply", FinishStopped); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !reflect.DeepEqual(s.reasons, []FinishReason{FinishStopped}) {
		t.Fatalf("reasons = %#v, want [FinishStopped]", s.reasons)
	}
}

// Even a turn with no process segments starts the card eagerly so the stop
// button is available until the turn finishes.
func TestProcessMessageCollector_StreamingEmptyTurnStillStarts(t *testing.T) {
	s := &stubProcessCardStreamer{}
	c := NewProcessMessageCollector(true, nil, "title", "panel", s, "turn-1", ProcessCardLabels{})
	c.Bind(context.Background(), "reply")
	if err := c.Finish(context.Background(), "reply", FinishSilent); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(s.starts) != 1 {
		t.Fatalf("Start calls = %#v, want 1", s.starts)
	}
	if len(s.appends) != 0 {
		t.Fatalf("appends = %#v, want none", s.appends)
	}
	if !reflect.DeepEqual(s.reasons, []FinishReason{FinishSilent}) {
		t.Fatalf("reasons = %#v, want [FinishSilent]", s.reasons)
	}
}

// Abort on a live streamer must reset the card's appended rows (rejected draft
// must not stay visible); the card keeps its fixed first entry.
func TestProcessMessageCollector_AbortResetsStreamer(t *testing.T) {
	s := &stubProcessCardStreamer{}
	c := NewProcessMessageCollector(true, nil, "title", "panel", s, "turn-1", ProcessCardLabels{})
	c.Bind(context.Background(), "reply")
	c.Collect("draft")
	c.Abort()
	if s.resets != 1 {
		t.Fatalf("streamer Reset calls = %d, want 1", s.resets)
	}
	c.Collect("fresh")
	if !reflect.DeepEqual(s.appends, []string{"draft", "fresh"}) {
		t.Fatalf("appends = %#v, want [draft fresh]", s.appends)
	}
}

// TDD (process card disappeared on cardkit 5xx): when the streaming card
// cannot be started, the collector must FALL BACK to the writer so the turn's
// intermediate messages still reach the user as a one-shot folded card.
// Start must be attempted once and never retried; Append must not run.
func TestProcessMessageCollector_StreamerStartFailureFallsBackToWriter(t *testing.T) {
	w := &stubProcessMessageWriter{}
	s := &stubProcessCardStreamer{startErr: errors.New("cardkit: HTTP 500")}
	c := NewProcessMessageCollector(true, w, "title", "panel", s, "turn-1", ProcessCardLabels{})
	c.Collect("first")
	c.Collect("second")
	if len(s.starts) != 1 {
		t.Fatalf("Start attempts = %d, want 1 (no retry)", len(s.starts))
	}
	if len(s.appends) != 0 {
		t.Fatalf("Append ran after failed Start: %#v", s.appends)
	}
	if err := c.Finish(context.Background(), "reply", FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(w.calls) != 1 {
		t.Fatalf("writer calls = %d, want 1 (fallback)", len(w.calls))
	}
	if !reflect.DeepEqual(w.calls[0].entries, []string{"first", "second"}) {
		t.Fatalf("writer entries = %#v, want [first second]", w.calls[0].entries)
	}
	if len(s.reasons) != 0 {
		t.Fatalf("streamer Finish ran despite failed Start: %#v", s.reasons)
	}
}

// TDD: after a failed Start, later segments in the SAME turn must keep going
// to the writer buffer, not trigger another Start attempt.
func TestProcessMessageCollector_StreamerStartFailureDoesNotRetryLater(t *testing.T) {
	w := &stubProcessMessageWriter{}
	s := &stubProcessCardStreamer{startErr: errors.New("cardkit: HTTP 500")}
	c := NewProcessMessageCollector(true, w, "title", "panel", s, "turn-1", ProcessCardLabels{})
	c.Collect("first")
	c.Collect("second")
	c.Collect("third")
	if len(s.starts) != 1 {
		t.Fatalf("Start attempts = %d, want 1 across three segments", len(s.starts))
	}
	if err := c.Finish(context.Background(), "reply", FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(w.calls) != 1 || !reflect.DeepEqual(w.calls[0].entries, []string{"first", "second", "third"}) {
		t.Fatalf("writer did not receive all segments: %#v", w.calls)
	}
}

// Regression (ba83110c): a bare NO_REPLY segment must never be collected into
// the live process card; normal following text still is.
func TestProcessMessageCollector_SilentlyDropsNoReplySegment(t *testing.T) {
	w := &stubProcessMessageWriter{}
	c := NewProcessMessageCollector(true, w, "title", "panel", nil, "", ProcessCardLabels{})
	c.Collect("NO_REPLY")
	c.Collect("normal text")
	if err := c.Finish(context.Background(), "reply", FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(w.calls) != 1 || !reflect.DeepEqual(w.calls[0].entries, []string{"normal text"}) {
		t.Fatalf("entries = %#v, want [normal text] only", w.calls)
	}
}
