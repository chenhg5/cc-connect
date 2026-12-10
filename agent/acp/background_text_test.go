package acp

import (
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Out-of-turn text (background work, e.g. kimi acp's deferred
// "Compaction completed" chunk) must be closed with a synthetic
// EventResult so the unsolicited reader relays it to the platform
// instead of dropping it as stale at the next turn.
func TestSession_OutOfTurnTextGetsSyntheticResult(t *testing.T) {
	s, wResp, _ := newTestSession(t, nil)

	go func() {
		_, _ = wResp.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Compaction completed."}}}}` + "\n"))
	}()

	var got []core.Event
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case ev := <-s.Events():
			got = append(got, ev)
		case <-deadline:
			t.Fatalf("want EventText + synthetic EventResult, got %+v", got)
		}
	}
	if got[0].Type != core.EventText || got[0].Content != "Compaction completed." {
		t.Fatalf("first event = %+v", got[0])
	}
	if got[1].Type != core.EventResult || !got[1].Done {
		t.Fatalf("second event = %+v, want synthetic EventResult", got[1])
	}
}

// Text chunks of a foreground turn (prompt RPC in flight) must NOT get a
// synthetic EventResult — the turn's own result follows when the RPC
// returns.
func TestSession_InFlightTextGetsNoSyntheticResult(t *testing.T) {
	s, wResp, _ := newTestSession(t, nil)
	s.promptInFlight.Store(1)
	defer s.promptInFlight.Store(0)

	go func() {
		_, _ = wResp.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"streamed chunk"}}}}` + "\n"))
	}()

	select {
	case ev := <-s.Events():
		if ev.Type != core.EventText {
			t.Fatalf("first event = %+v, want EventText", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventText")
	}

	select {
	case ev := <-s.Events():
		t.Fatalf("unexpected extra event while prompt in flight: %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

// Non-text out-of-turn updates (e.g. tool_call progress with no visible
// text) must not produce a synthetic result either.
func TestSession_OutOfTurnNonTextGetsNoSyntheticResult(t *testing.T) {
	s, wResp, _ := newTestSession(t, nil)

	go func() {
		_, _ = wResp.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc1","status":"in_progress"}}}` + "\n"))
	}()

	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case ev := <-s.Events():
			if ev.Type == core.EventResult {
				t.Fatalf("unexpected synthetic EventResult: %+v", ev)
			}
			// tool_call_update legitimately maps to a progress event; keep
			// watching for a wrongly-appended EventResult.
		case <-deadline:
			return
		}
	}
}

// Streaming out-of-turn background replies (e.g. scheduled cron reports) emit
// many small agent_message_chunk notifications in rapid succession. They must
// coalesce into a single synthetic EventResult after the burst settles instead
// of sending one platform message per chunk (or trailing punctuation token).
func TestSession_OutOfTurnStreamingChunksCoalesceToSingleResult(t *testing.T) {
	s, wResp, _ := newTestSession(t, nil)
	s.outOfTurnFlushDelay = 80 * time.Millisecond

	chunks := []string{"Patrol ", "report: ", "transfer ", "running ", "smoothly", "。"}
	go func() {
		for _, ch := range chunks {
			_, _ = wResp.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + ch + `"}}}}` + "\n"))
			time.Sleep(15 * time.Millisecond)
		}
	}()

	var texts []string
	results := 0
	deadline := time.After(2 * time.Second)
	for results == 0 {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventText:
				texts = append(texts, ev.Content)
			case core.EventResult:
				results++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for coalesced EventResult (texts=%v)", texts)
		}
	}

	// Ensure no extra synthetic EventResult fires after the first one.
	select {
	case ev := <-s.Events():
		t.Fatalf("unexpected extra event after coalesced EventResult: %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}

	if len(texts) != len(chunks) {
		t.Fatalf("received %d text chunks before result (%v), want all %d", len(texts), texts, len(chunks))
	}
	if results != 1 {
		t.Fatalf("synthetic EventResult count = %d, want 1", results)
	}
}

// Starting a foreground prompt while an out-of-turn debounce timer is pending
// must cancel the synthetic EventResult so it cannot prematurely close the
// foreground turn.
func TestSession_ForegroundPromptCancelsPendingOutOfTurnFlush(t *testing.T) {
	s, wResp, _ := newTestSession(t, nil)
	s.outOfTurnFlushDelay = 100 * time.Millisecond

	go func() {
		_, _ = wResp.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"background chunk"}}}}` + "\n"))
	}()

	select {
	case ev := <-s.Events():
		if ev.Type != core.EventText {
			t.Fatalf("first event = %+v, want EventText", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventText")
	}

	// Simulate Send() claiming the session before the debounce timer fires.
	s.promptInFlight.Add(1)
	s.cancelOutOfTurnFlush(false)
	defer s.promptInFlight.Add(-1)

	select {
	case ev := <-s.Events():
		t.Fatalf("unexpected synthetic EventResult after foreground claim: %+v", ev)
	case <-time.After(220 * time.Millisecond):
	}
}

// Closing a session with a pending out-of-turn debounce timer must cleanly
// cancel the timer and never panic sending on a closed events channel.
func TestSession_CloseCancelsPendingOutOfTurnFlush(t *testing.T) {
	s, wResp, _ := newTestSession(t, nil)
	s.outOfTurnFlushDelay = 40 * time.Millisecond

	_, _ = wResp.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"before close"}}}}` + "\n"))

	select {
	case <-s.Events():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventText")
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
}
