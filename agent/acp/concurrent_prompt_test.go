package acp

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// TestACPSession_ConcurrentPromptSteerOrdersEvents verifies that on Antigravity
// ACP servers, StartConcurrentPrompt dispatches a second session/prompt while
// the first is still open (e.g. waiting on a schedule timer) and strictly orders
// Turn 1's EventResult ahead of Turn 2's streaming chunks on s.events.
func TestACPSession_ConcurrentPromptSteerOrdersEvents(t *testing.T) {
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	defer func() { _ = srvIn.Close() }()
	defer func() { _ = cliOut.Close() }()
	defer func() { _ = cliIn.Close() }()
	defer func() { _ = srvOut.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &acpSession{
		workDir:                  t.TempDir(),
		events:                   make(chan core.Event, 64),
		ctx:                      ctx,
		cancel:                   cancel,
		permByID:                 make(map[string]permState),
		toolInputByID:            make(map[string]string),
		acpSessID:                "sess-1",
		supportsConcurrentPrompt: true,
	}
	s.alive.Store(true)
	s.tr = newTransport(cliIn, cliOut, s.onNotification, s.onServerRequest)
	go s.tr.readLoop(ctx)

	// Fake Antigravity ACP server: holds prompt 1 open until prompt 2 arrives,
	// then immediately closes prompt 1 (end_turn), streams prompt 2's reply,
	// and closes prompt 2.
	prompt1Received := make(chan struct{})
	go func() {
		dec := json.NewDecoder(srvIn)
		enc := json.NewEncoder(srvOut)
		var firstID json.RawMessage
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			if req.Method != "session/prompt" {
				continue
			}
			if firstID == nil {
				firstID = req.ID
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "sess-1",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "TIMER_SET"},
						},
					},
				})
				close(prompt1Received)
				continue
			}
			// Prompt 2 arrived while Prompt 1 was waiting: resolve Prompt 1 first,
			// then immediately emit Prompt 2's chunk and resolution.
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      firstID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "sess-1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "MID_TIMER_ANSWER"},
					},
				},
			})
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
			return
		}
	}()

	turn1Done := make(chan error, 1)
	go func() {
		turn1Done <- s.Send("start 1h patrol", "m1", nil, nil)
	}()

	select {
	case <-prompt1Received:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prompt 1")
	}

	// Read prompt 1's initial text chunk before steering.
	ev1 := <-s.Events()
	if ev1.Type != core.EventText || ev1.Content != "TIMER_SET" {
		t.Fatalf("ev1 = %+v, want EventText TIMER_SET", ev1)
	}

	turn2Done, ok := s.StartConcurrentPrompt("quick question", "m2", nil, nil)
	if !ok {
		t.Fatal("expected StartConcurrentPrompt to succeed on Antigravity ACP session")
	}

	// Strict ordering check: Turn 1 EventResult MUST arrive before Turn 2 text!
	ev2 := <-s.Events()
	if ev2.Type != core.EventResult || !ev2.Done {
		t.Fatalf("ev2 = %+v, want Turn 1 EventResult before Turn 2 chunks", ev2)
	}
	ev3 := <-s.Events()
	if ev3.Type != core.EventText || ev3.Content != "MID_TIMER_ANSWER" {
		t.Fatalf("ev3 = %+v, want Turn 2 EventText MID_TIMER_ANSWER", ev3)
	}
	ev4 := <-s.Events()
	if ev4.Type != core.EventResult || !ev4.Done {
		t.Fatalf("ev4 = %+v, want Turn 2 EventResult", ev4)
	}

	if err := <-turn1Done; err != nil {
		t.Fatalf("turn 1 error: %v", err)
	}
	if err := <-turn2Done; err != nil {
		t.Fatalf("turn 2 error: %v", err)
	}
}

func TestACPSession_ConcurrentPromptDisabledForNonAntigravity(t *testing.T) {
	s := &acpSession{supportsConcurrentPrompt: false}
	s.alive.Store(true)
	if _, ok := s.StartConcurrentPrompt("hi", "m1", nil, nil); ok {
		t.Fatal("expected StartConcurrentPrompt to return false when server is not Antigravity")
	}
}
