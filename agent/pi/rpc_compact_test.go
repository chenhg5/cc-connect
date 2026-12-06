package pi

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// captureWriteCloser records everything written to pi's RPC stdin so
// tests can assert the exact RPC command JSON that sendRPC produced.
type captureWriteCloser struct {
	buf bytes.Buffer
}

func (w *captureWriteCloser) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *captureWriteCloser) Close() error                { return nil }

// ackingWriteCloser additionally publishes every written command so a test
// can answer it the way Pi's RPC mode does. Ordinary prompts wait for that
// acceptance, so a test that only records bytes would deadlock.
type ackingWriteCloser struct {
	buf  bytes.Buffer
	cmds chan map[string]any
}

func (w *ackingWriteCloser) Write(p []byte) (int, error) {
	n, _ := w.buf.Write(p)
	var cmd map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(p), &cmd); err == nil {
		w.cmds <- cmd
	}
	return n, nil
}

func (w *ackingWriteCloser) Close() error { return nil }

// sendOrdinaryRPC runs one ordinary prompt and answers its acceptance the way
// Pi does. "handled" also closes the turn, so the next case starts idle.
func sendOrdinaryRPC(t *testing.T, s *piSession, stream *ackingWriteCloser, prompt string) map[string]any {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.sendRPC(prompt, nil, nil) }()
	var cmd map[string]any
	select {
	case cmd = <-stream.cmds:
	case <-time.After(5 * time.Second):
		t.Fatalf("sendRPC(%q) wrote no command", prompt)
	}
	s.handleEvent(map[string]any{
		"type": "response", "id": cmd["id"], "command": "prompt", "success": true,
		"data": map[string]any{"disposition": "handled"},
	})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sendRPC(%q) error = %v", prompt, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("sendRPC(%q) never returned after its acknowledgement", prompt)
	}
	return cmd
}

func TestCompactCommand(t *testing.T) {
	cases := []struct {
		name    string
		prompt  string
		ok      bool
		wantCmd string
		wantIns string
	}{
		{"plain", "/compact", true, "compact", ""},
		{"with instructions", "/compact focus on the parser", true, "compact", "focus on the parser"},
		{"prefixed word is not compact", "/compactify this", false, "", ""},
		{"plain prompt", "summarize this", false, "", ""},
		{"empty", "", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, ok := compactCommand(tc.prompt)
			if ok != tc.ok {
				t.Fatalf("compactCommand(%q) ok = %v, want %v", tc.prompt, ok, tc.ok)
			}
			if !ok {
				return
			}
			if cmd["type"] != tc.wantCmd {
				t.Fatalf("compactCommand(%q) type = %v, want %v", tc.prompt, cmd["type"], tc.wantCmd)
			}
			if got, _ := cmd["customInstructions"].(string); got != tc.wantIns {
				t.Fatalf("compactCommand(%q) customInstructions = %q, want %q", tc.prompt, got, tc.wantIns)
			}
		})
	}
}

// TestSendRPC_CompactClosesTurnAfterPreviousTurn is the regression test for
// the turn bookkeeping on the compact path. pi's compact command runs
// out-of-band (no agent_start/agent_end — verified against pi's
// AgentSession.compact(), which aborts the loop and never continues the
// interrupted turn), so a compaction that follows an already-settled turn must
// still produce an EventResult. Without registering its own turn, the previous
// turn is already settled and nothing closes the compaction — the caller then
// hangs until the idle timeout instead of getting the /compress completion.
//
// The terminal comes from the correlated `compact` response, not from
// compaction_end: a compaction event must never end a turn on its own, and a
// compact acknowledged while a run is still streaming cannot end that run.
func TestSendRPC_CompactClosesTurnAfterPreviousTurn(t *testing.T) {
	t.Run("after a completed turn", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		stream := &ackingWriteCloser{cmds: make(chan map[string]any, 8)}
		s.rpcStdin = stream

		// 1. A normal turn runs to completion: the prompt is acknowledged as
		//    handled, so the served turn is already closed.
		sendOrdinaryRPC(t, s, stream, "summarise the parser")
		if events := drainEvents(s); len(events) != 1 || events[0].Type != core.EventResult {
			t.Fatalf("first turn events = %#v; want exactly one completion", events)
		}

		// 2. Compact goes out through the native channel and opens its own turn.
		if err := s.sendRPC("/compact focus on the parser", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		if !bytes.Contains(stream.buf.Bytes(), []byte(`"type":"compact"`)) {
			t.Fatalf("expected compact command on stdin, got %s", stream.buf.String())
		}
		var compactCmd map[string]any
		select {
		case compactCmd = <-stream.cmds:
		case <-time.After(5 * time.Second):
			t.Fatal("compact command was not written")
		}
		if compactCmd["id"] == nil {
			t.Fatal("compact command has no request id; its response could not be correlated")
		}

		// 3. pi compacts: no agent_start/agent_settled precede these events
		//    (compaction is out-of-band), and the events alone must not end the
		//    turn — otherwise a compaction inside a streaming run would too.
		s.handleEvent(map[string]any{"type": "compaction_start", "reason": "manual"})
		s.handleEvent(map[string]any{"type": "compaction_end", "reason": "manual", "willRetry": false})
		if events := drainEvents(s); len(events) != 0 {
			t.Fatalf("compaction events alone emitted %#v; want no terminal before the response", events)
		}

		// 4. The correlated response closes the turn exactly once.
		s.handleEvent(map[string]any{
			"type": "response", "id": compactCmd["id"], "command": "compact", "success": true,
		})
		events := drainEvents(s)
		if len(events) != 1 || events[0].Type != core.EventResult {
			t.Fatalf("compact response after a served turn emitted %#v; want one EventResult", events)
		}

		// 5. A duplicate compaction_end cannot re-close the settled turn.
		s.handleEvent(map[string]any{"type": "compaction_end", "reason": "manual"})
		if events := drainEvents(s); len(events) != 0 {
			t.Fatalf("duplicate compaction_end emitted %#v; want no further event", events)
		}
	})

	// Control: the fresh-session path that already worked before the fix.
	t.Run("fresh session control", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		stream := &ackingWriteCloser{cmds: make(chan map[string]any, 8)}
		s.rpcStdin = stream

		if err := s.sendRPC("/compact", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		var compactCmd map[string]any
		select {
		case compactCmd = <-stream.cmds:
		case <-time.After(5 * time.Second):
			t.Fatal("compact command was not written")
		}
		s.handleEvent(map[string]any{
			"type": "response", "id": compactCmd["id"], "command": "compact", "success": true,
		})
		events := drainEvents(s)
		if len(events) != 1 || events[0].Type != core.EventResult {
			t.Fatalf("compact response on a fresh session emitted %#v; want one EventResult", events)
		}
	})

	// A failed compaction surfaces its own error instead of a silent success.
	t.Run("failed compaction reports the error", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		stream := &ackingWriteCloser{cmds: make(chan map[string]any, 8)}
		s.rpcStdin = stream

		if err := s.sendRPC("/compact", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		var compactCmd map[string]any
		select {
		case compactCmd = <-stream.cmds:
		case <-time.After(5 * time.Second):
			t.Fatal("compact command was not written")
		}
		s.handleEvent(map[string]any{"type": "compaction_end", "reason": "manual", "errorMessage": "Compaction failed: nothing to compact"})
		s.handleEvent(map[string]any{
			"type": "response", "id": compactCmd["id"], "command": "compact", "success": false,
			"error": "Compaction failed: nothing to compact",
		})
		events := drainEvents(s)
		if len(events) != 1 || events[0].Type != core.EventError {
			t.Fatalf("failed compaction emitted %#v; want exactly one EventError", events)
		}
	})
}

// TestPiAgent_CompressCommand_RPCOnly: only RPC mode has a live session to
// compact; one-shot JSON mode must report unsupported ("") so the engine's
// /compress answers with the not-supported message.
func TestPiAgent_CompressCommand_RPCOnly(t *testing.T) {
	rpc := &Agent{rpc: true}
	if got := rpc.CompressCommand(); got != "/compact" {
		t.Fatalf("CompressCommand() = %q, want /compact", got)
	}
	json := &Agent{}
	if got := json.CompressCommand(); got != "" {
		t.Fatalf("CompressCommand() = %q, want empty for json mode", got)
	}
}

// TestSendRPC_TranslatesCompactCommand asserts that the engine's compress
// string is translated into pi's native {"type":"compact"} RPC command,
// while ordinary prompts (and slash-prefixed words like "/compactify")
// still go through the regular prompt channel — pi's prompt channel only
// resolves "/"-prefixed text for extension commands, so a literal
// "/compact" prompt would reach the model as text.
func TestSendRPC_TranslatesCompactCommand(t *testing.T) {
	t.Run("compact is translated to the native RPC command", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		cap := &captureWriteCloser{}
		s.rpcStdin = cap

		if err := s.sendRPC("/compact focus on the parser", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		out := cap.buf.String()
		if !bytes.Contains(cap.buf.Bytes(), []byte(`"type":"compact"`)) {
			t.Fatalf("expected native compact command on stdin, got %s", out)
		}
		if !bytes.Contains(cap.buf.Bytes(), []byte(`"customInstructions":"focus on the parser"`)) {
			t.Fatalf("expected customInstructions on stdin, got %s", out)
		}
		if bytes.Contains(cap.buf.Bytes(), []byte(`"type":"prompt"`)) {
			t.Fatalf("compact must not be sent through the prompt channel, got %s", out)
		}
	})

	t.Run("plain compact without instructions", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		cap := &captureWriteCloser{}
		s.rpcStdin = cap

		if err := s.sendRPC("/compact", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		if !bytes.Contains(cap.buf.Bytes(), []byte(`"type":"compact"`)) {
			t.Fatalf("expected native compact command on stdin, got %s", cap.buf.String())
		}
		if bytes.Contains(cap.buf.Bytes(), []byte("customInstructions")) {
			t.Fatalf("bare /compact must not carry customInstructions, got %s", cap.buf.String())
		}
	})

	t.Run("ordinary prompts keep the prompt channel", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		stream := &ackingWriteCloser{cmds: make(chan map[string]any, 8)}
		s.rpcStdin = stream

		for _, prompt := range []string{"hello world", "/compactify this"} {
			cmd := sendOrdinaryRPC(t, s, stream, prompt)
			if cmd["type"] != "prompt" {
				t.Fatalf("sendRPC(%q) used command %v, want the prompt channel", prompt, cmd["type"])
			}
			if msg, _ := cmd["message"].(string); msg != prompt {
				t.Fatalf("sendRPC(%q) message = %q, want the prompt text unchanged", prompt, msg)
			}
		}
		drainEvents(s) // the handled acknowledgements emit their own terminals
	})
}
