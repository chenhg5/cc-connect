package pi

import (
	"bytes"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// captureWriteCloser records everything written to pi's RPC stdin so
// tests can assert the exact RPC command JSON that sendRPC produced.
type captureWriteCloser struct {
	buf bytes.Buffer
}

func (w *captureWriteCloser) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *captureWriteCloser) Close() error                { return nil }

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
// the turn-state reset on the compact path. pi's compact command runs
// out-of-band (no agent_start/agent_end — verified against pi's
// AgentSession.compact()), so after a session has served one normal turn,
// compaction_end must still produce an EventResult. Without the state reset
// in sendRPC, rpcResultSent is still true from the previous turn and
// emitRPCCompletion returns early — the caller then hangs until the idle
// timeout instead of getting the /compress completion.
func TestSendRPC_CompactClosesTurnAfterPreviousTurn(t *testing.T) {
	t.Run("after a completed turn", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		cap := &captureWriteCloser{}
		s.rpcStdin = cap

		// 1. A normal turn runs to completion: agent_start opens it,
		//    agent_end closes it (rpcResultSent = true afterwards).
		s.handleEvent(map[string]any{"type": "agent_start"})
		s.handleEvent(map[string]any{"type": "agent_end"})
		if events := drainEvents(s); len(events) != 1 || events[0].Type != core.EventResult {
			t.Fatalf("first turn events = %#v; want exactly one completion", events)
		}

		// 2. Compact goes out through the native channel.
		if err := s.sendRPC("/compact focus on the parser", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		if !bytes.Contains(cap.buf.Bytes(), []byte(`"type":"compact"`)) {
			t.Fatalf("expected compact command on stdin, got %s", cap.buf.String())
		}

		// 3. pi finishes compacting: no agent_start/agent_end precede this
		//    event (compaction is out-of-band), so the completion must come
		//    from the state reset in sendRPC.
		s.handleEvent(map[string]any{"type": "compaction_end"})

		// 4. The turn must close.
		events := drainEvents(s)
		if len(events) != 1 || events[0].Type != core.EventResult {
			t.Fatalf("compaction_end after a served turn emitted %#v; want one EventResult", events)
		}
	})

	// Control: the fresh-session path that already worked before the fix.
	t.Run("fresh session control", func(t *testing.T) {
		s := newTestSession(true)
		defer s.cancel()
		s.rpcStdin = &captureWriteCloser{}

		if err := s.sendRPC("/compact", nil, nil); err != nil {
			t.Fatalf("sendRPC(/compact) error = %v", err)
		}
		s.handleEvent(map[string]any{"type": "compaction_end"})
		events := drainEvents(s)
		if len(events) != 1 || events[0].Type != core.EventResult {
			t.Fatalf("compaction_end on a fresh session emitted %#v; want one EventResult", events)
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
		cap := &captureWriteCloser{}
		s.rpcStdin = cap

		for _, prompt := range []string{"hello world", "/compactify this"} {
			if err := s.sendRPC(prompt, nil, nil); err != nil {
				t.Fatalf("sendRPC(%q) error = %v", prompt, err)
			}
			if !bytes.Contains(cap.buf.Bytes(), []byte(`"type":"prompt"`)) {
				t.Fatalf("sendRPC(%q) did not use the prompt channel, got %s", prompt, cap.buf.String())
			}
		}
	})
}
