package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCompactProgressWriter_RecordsStableStepTimestamps(t *testing.T) {
	p := &previewCapturePlatform{}
	w := newCompactProgressWriter(context.Background(), p, progressHintReplyCtx{
		style: progressStyleCard, payload: true,
	}, "codex", LangEnglish, nil)
	w.maxEntries = 2
	before := time.Now()
	w.Append("first")
	w.Append("second")
	readTimes := func(content string) []time.Time {
		t.Helper()
		var payload struct {
			Items []struct {
				Timestamp time.Time `json:"timestamp"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(content, ProgressCardPayloadPrefix)), &payload); err != nil {
			t.Fatal(err)
		}
		var times []time.Time
		for _, item := range payload.Items {
			if item.Timestamp.Before(before) || item.Timestamp.After(time.Now()) {
				t.Fatalf("step timestamp %v is outside the event interval", item.Timestamp)
			}
			times = append(times, item.Timestamp)
		}
		return times
	}
	initial := readTimes(w.content)
	if len(initial) != 2 {
		t.Fatalf("got %d steps, want 2", len(initial))
	}
	w.Append("third")
	w.Finalize(ProgressCardStateCompleted)
	final := readTimes(p.updated[len(p.updated)-1])
	if len(final) != 2 || !final[0].Equal(initial[1]) {
		t.Fatalf("timestamp changed after truncation/finalization: %v -> %v", initial, final)
	}
}

func TestCompactProgressWriter_PreservesProvidedTimestamp(t *testing.T) {
	for _, payload := range []bool{true, false} {
		p := &previewCapturePlatform{}
		w := newCompactProgressWriter(context.Background(), p, progressHintReplyCtx{
			style: progressStyleCard, payload: payload,
		}, "codex", LangEnglish, nil)
		at := time.Date(2026, 10, 23, 14, 3, 7, 0, time.FixedZone("UTC+8", 8*60*60))
		if !w.AppendStructured(ProgressCardEntry{Text: "step", Timestamp: at}, "step") {
			t.Fatal("AppendStructured failed")
		}
		if payload {
			parsed, ok := ParseProgressCardPayload(w.content)
			if !ok || len(parsed.Items) != 1 || !parsed.Items[0].Timestamp.Equal(at) {
				t.Fatalf("timestamp lost in payload: %s", w.content)
			}
		} else if !strings.Contains(w.content, "14:03:07 · step") {
			t.Fatalf("plain card fallback is missing time: %s", w.content)
		}
	}
	content := BuildProgressCardPayloadV2([]ProgressCardEntry{{Text: "legacy"}}, false, "", LangEnglish, "")
	if strings.Contains(content, "timestamp") {
		t.Fatalf("zero timestamp should be omitted: %s", content)
	}
}

type timestampRichPlatform struct {
	stubCompactProgressPlatform
	rows [][]ToolStep
}

func (p *timestampRichPlatform) BuildRichCard(_ CardStatus, _ string, steps []ToolStep, _ string, _ bool, _ string) string {
	p.rows = append(p.rows, append([]ToolStep(nil), steps...))
	return "rich card"
}

func TestProcessInteractiveEvents_RecordsStableRichStepTimestamps(t *testing.T) {
	p := &timestampRichPlatform{}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(DisplayCfg{ThinkingMessages: true, ToolMessages: true, CardMode: "rich"})
	key := "test:timestamps"
	session := e.sessions.GetOrCreateActive(key)
	as := newControllableSession("timestamps")
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state
	as.events <- Event{Type: EventThinking, Content: "planning"}
	as.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "pwd"}
	as.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"}
	as.events <- Event{Type: EventResult, Content: "done", Done: true}
	before := time.Now()
	e.processInteractiveEvents(state, session, e.sessions, key, "m", before, nil, nil, state.replyCtx, 0)
	if len(p.rows) < 3 || len(p.rows[0]) != 1 || len(p.rows[1]) != 2 {
		t.Fatalf("unexpected card updates: %+v", p.rows)
	}
	final := p.rows[len(p.rows)-1]
	for i, step := range final {
		if step.Timestamp.Before(before) || step.Timestamp.After(time.Now()) {
			t.Fatalf("step %d has invalid occurrence time: %v", i, step.Timestamp)
		}
		if !step.Timestamp.Equal(p.rows[i][i].Timestamp) {
			t.Fatalf("step %d occurrence time changed on refresh", i)
		}
	}
	if len(final) != 2 || !final[1].Done {
		t.Fatalf("tool result should update the original row: %+v", final)
	}
	orphan := mergeRichToolResult(nil, Event{ToolName: "Bash"}, "ok", 0)
	if len(orphan) != 1 || orphan[0].Timestamp.Before(before) {
		t.Fatalf("result without a tool-use row needs its own occurrence time: %+v", orphan)
	}
}

// TestAppendToolStep_TodoWriteReplacementShowsLatestCallTime pins the time of
// the rich-card TodoWrite row, which each TodoWrite call replaces with the
// current checklist: the row shows when that latest call was observed, and the
// rows around it keep their own times.
func TestAppendToolStep_TodoWriteReplacementShowsLatestCallTime(t *testing.T) {
	steps := appendToolStep(nil, "TodoWrite", "⬜ first")
	steps = appendToolStep(steps, "Bash", "pwd")
	bashTime := steps[1].Timestamp
	time.Sleep(2 * time.Millisecond)
	mid := time.Now()
	steps = appendToolStep(steps, "TodoWrite", "✅ first")
	if len(steps) != 2 || steps[0].Summary != "✅ first" {
		t.Fatalf("TodoWrite should replace its earlier row: %+v", steps)
	}
	if steps[0].Timestamp.Before(mid) || steps[0].Timestamp.After(time.Now()) {
		t.Fatalf("replaced TodoWrite row should show the latest call's time, got %v (latest call after %v)", steps[0].Timestamp, mid)
	}
	if !steps[1].Timestamp.Equal(bashTime) {
		t.Fatalf("other rows must keep their occurrence time: %v != %v", steps[1].Timestamp, bashTime)
	}
}

func TestCompactProgressWriter_PreservesSeparateToolOccurrenceTimes(t *testing.T) {
	start := time.Date(2026, 10, 23, 14, 3, 7, 0, time.FixedZone("UTC+8", 8*60*60))
	for _, payload := range []bool{true, false} {
		p := &previewCapturePlatform{}
		w := newCompactProgressWriter(context.Background(), p, progressHintReplyCtx{
			style: progressStyleCard, payload: payload,
		}, "codex", LangEnglish, nil)
		w.AppendStructured(ProgressCardEntry{Kind: ProgressEntryToolUse, Tool: "Bash", Timestamp: start}, "Bash started")
		w.AppendStructured(ProgressCardEntry{Kind: ProgressEntryToolResult, Tool: "Bash", Timestamp: start.Add(30 * time.Second)}, "Bash completed")
		w.Finalize(ProgressCardStateCompleted)
		if payload {
			parsed, ok := ParseProgressCardPayload(w.content)
			if !ok || len(parsed.Items) != 2 {
				t.Fatalf("unexpected payload: %s", w.content)
			}
			for i, item := range parsed.Items {
				if !item.Timestamp.Equal(start.Add(time.Duration(i) * 30 * time.Second)) {
					t.Fatalf("row %d lost its occurrence time: %+v", i, item)
				}
			}
		} else {
			for _, want := range []string{"14:03:07 · Bash started", "14:03:37 · Bash completed"} {
				if !strings.Contains(w.content, want) {
					t.Fatalf("missing occurrence row %q: %s", want, w.content)
				}
			}
		}
	}
}

func TestCompactProgressWriter_ToolResultGetsArrivalTime(t *testing.T) {
	p := &previewCapturePlatform{}
	w := newCompactProgressWriter(context.Background(), p, progressHintReplyCtx{
		style: progressStyleCard, payload: true,
	}, "codex", LangEnglish, nil)
	start := time.Now().Add(-time.Minute)
	w.AppendStructured(ProgressCardEntry{Kind: ProgressEntryToolUse, Tool: "Bash", Timestamp: start}, "Bash started")
	beforeResult := time.Now()
	w.AppendStructured(ProgressCardEntry{Kind: ProgressEntryToolResult, Tool: "Bash"}, "Bash completed")
	afterResult := time.Now()
	parsed, ok := ParseProgressCardPayload(w.content)
	if !ok || len(parsed.Items) != 2 {
		t.Fatalf("unexpected payload: %s", w.content)
	}
	if !parsed.Items[0].Timestamp.Equal(start) {
		t.Fatalf("tool-use time changed: %+v", parsed.Items[0])
	}
	if at := parsed.Items[1].Timestamp; at.Before(beforeResult) || at.After(afterResult) {
		t.Fatalf("result time %v is outside arrival interval [%v, %v]", at, beforeResult, afterResult)
	}
}

// TestProcessInteractiveEvents_StructuredToolRowsRecordDistinctTimes covers the
// structured card end to end: the tool-use row keeps the time it was observed,
// and the separate tool-result row records when the result arrived.
func TestProcessInteractiveEvents_StructuredToolRowsRecordDistinctTimes(t *testing.T) {
	p := &stubCompactProgressPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "feishu"},
		style:              "card",
		supportPayload:     true,
	}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "feishu:structured-timestamps"
	session := e.sessions.GetOrCreateActive(key)
	as := newControllableSession("structured-timestamps")
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state

	before := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.processInteractiveEvents(state, session, e.sessions, key, "m", before, nil, nil, state.replyCtx, 0)
	}()
	as.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "pwd"}
	deadline := time.Now().Add(5 * time.Second)
	for len(p.getPreviewStarts()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("tool-use row was never rendered")
		}
		time.Sleep(time.Millisecond)
	}
	const gap = 20 * time.Millisecond
	time.Sleep(gap)
	resultSent := time.Now()
	as.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"}
	as.events <- Event{Type: EventResult, Content: "done", Done: true}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("processInteractiveEvents did not finish")
	}

	edits := p.getPreviewEdits()
	if len(edits) == 0 {
		t.Fatal("no progress card updates")
	}
	parsed, ok := ParseProgressCardPayload(edits[len(edits)-1])
	if !ok {
		t.Fatalf("final progress card is not a structured payload: %q", edits[len(edits)-1])
	}
	var use, result *ProgressCardEntry
	for i := range parsed.Items {
		switch parsed.Items[i].Kind {
		case ProgressEntryToolUse:
			use = &parsed.Items[i]
		case ProgressEntryToolResult:
			result = &parsed.Items[i]
		}
	}
	if use == nil || result == nil {
		t.Fatalf("want separate tool-use and tool-result rows: %+v", parsed.Items)
	}
	if use.Timestamp.Before(before) || !use.Timestamp.Before(resultSent) {
		t.Fatalf("tool-use time %v should be observed before the result was sent at %v", use.Timestamp, resultSent)
	}
	if result.Timestamp.Before(resultSent) || result.Timestamp.After(time.Now()) {
		t.Fatalf("tool-result time %v should be its arrival time (after %v)", result.Timestamp, resultSent)
	}
	if result.Timestamp.Sub(use.Timestamp) < gap {
		t.Fatalf("tool-use and tool-result rows should carry distinct times: %v vs %v", use.Timestamp, result.Timestamp)
	}
}
