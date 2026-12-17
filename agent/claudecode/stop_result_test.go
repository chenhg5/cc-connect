package claudecode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// interruptingStdin plays the Claude Code CLI side of an interrupt: when
// CancelTurn writes the control_request, it answers with the result event the
// CLI uses for an interrupted turn.
type interruptingStdin struct {
	parser *claudeSession
	mu     sync.Mutex
	closed bool
	sent   bool
	wg     sync.WaitGroup
}

func (s *interruptingStdin) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"interrupt"`) {
		s.mu.Lock()
		if !s.sent && !s.closed {
			s.sent = true
			data, _ := json.Marshal(map[string]any{
				"type": "result", "subtype": "error_during_execution", "is_error": true,
				"session_id": "sdk-result-fixture",
			})
			s.wg.Add(1)
			s.mu.Unlock()
			go func() {
				defer s.wg.Done()
				s.parser.handleReadLoopLine(string(data))
			}()
		} else {
			s.mu.Unlock()
		}
	}
	return len(p), nil
}

func (s *interruptingStdin) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.wg.Wait()
	return nil
}

// stoppableSDKSession starts a turn that stays active (thinking) until /stop.
type stoppableSDKSession struct {
	sdkReplySession
	stdin *interruptingStdin
}

func (s *stoppableSDKSession) Send(string, string, []core.ImageAttachment, []core.FileAttachment) error {
	s.parser.turnActive.Store(true)
	s.parser.handleReadLoopLine(`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"working on it"}]}}`)
	return nil
}

func (s *stoppableSDKSession) CancelTurn() error { return s.parser.CancelTurn() }

func (s *stoppableSDKSession) Close() error {
	s.parser.alive.Store(false)
	s.parser.cancel()
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	return s.sdkReplySession.Close()
}

type stoppableSDKAgent struct{ session *stoppableSDKSession }

func (*stoppableSDKAgent) Name() string { return "sdk-fixture" }
func (a *stoppableSDKAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return a.session, nil
}
func (*stoppableSDKAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*stoppableSDKAgent) Stop() error { return nil }

// richCardPlatform records plain messages and every rich-card status it renders.
type richCardPlatform struct {
	sdkReplyPlatform
	cards chan core.CardStatus
}

func (*richCardPlatform) BuildRichCard(status core.CardStatus, _ string, _ []core.ToolStep, _ string, _ bool, _ string) string {
	return string(status)
}
func (p *richCardPlatform) SendPreviewStart(_ context.Context, _ any, content string) (any, error) {
	p.cards <- core.CardStatus(content)
	return "card", nil
}
func (p *richCardPlatform) UpdateMessage(_ context.Context, _ any, content string) error {
	p.cards <- core.CardStatus(content)
	return nil
}

// TestStopDoesNotReportInterruptAsError drives /stop end to end through the
// Engine and the real result parser. Claude Code acknowledges the interrupt
// with subtype=error_during_execution and is_error=true; that must end the
// turn silently: no error message, and the rich card is not finalized as
// failed. (The error hook is emitted in the same branch as the error message,
// so no error message also means no HookEventError.)
func TestStopDoesNotReportInterruptAsError(t *testing.T) {
	parser := newSDKResultSession(t)
	stdin := &interruptingStdin{parser: parser}
	parser.stdin = stdin
	parser.done = make(chan struct{})
	parser.cancelConfirmTimeout = 5 * time.Second
	s := &stoppableSDKSession{sdkReplySession: sdkReplySession{parser: parser}, stdin: stdin}
	p := &richCardPlatform{sdkReplyPlatform: sdkReplyPlatform{sent: make(chan string, 16)}, cards: make(chan core.CardStatus, 16)}
	e := core.NewEngine("sdk-stop", &stoppableSDKAgent{session: s}, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "full", CardMode: "rich", ThinkingMessages: true, ToolMessages: true})
	t.Cleanup(func() { _ = e.Stop() })
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}

	const sessionKey = "fixture:chat:root:message"
	e.ReceiveMessage(p, &core.Message{Platform: p.Name(), SessionKey: sessionKey, MessageID: "m1", UserID: "fixture", Content: "long task", ReplyCtx: "fixture"})
	deadline := time.After(5 * time.Second)
	select {
	case status := <-p.cards:
		if status != core.CardStatusThinking {
			t.Fatalf("first card status = %q, want %q", status, core.CardStatusThinking)
		}
	case text := <-p.sent:
		t.Fatalf("unexpected message before /stop: %q", text)
	case <-deadline:
		t.Fatal("turn did not start a thinking card")
	}

	e.ReceiveMessage(p, &core.Message{Platform: p.Name(), SessionKey: sessionKey, MessageID: "m2", UserID: "fixture", Content: "/stop", ReplyCtx: "fixture"})
	var stopped, finalized bool
	for !stopped || !finalized {
		select {
		case text := <-p.sent:
			if strings.Contains(strings.ToLower(text), "error") {
				t.Fatalf("/stop sent an error message: %q", text)
			}
			if strings.Contains(text, "Execution stopped") {
				stopped = true
			}
		case status := <-p.cards:
			switch status {
			case core.CardStatusError:
				t.Fatal("/stop finalized the rich card as failed")
			case core.CardStatusDone:
				finalized = true
			}
		case <-deadline:
			t.Fatalf("/stop did not finish the turn (stopped=%v finalized=%v)", stopped, finalized)
		}
	}
	// Give a late error reply the chance to show up before declaring success.
	grace := time.After(200 * time.Millisecond)
	for {
		select {
		case text := <-p.sent:
			if strings.Contains(strings.ToLower(text), "error") {
				t.Fatalf("/stop sent an error message: %q", text)
			}
		case status := <-p.cards:
			if status == core.CardStatusError {
				t.Fatal("/stop finalized the rich card as failed")
			}
		case <-grace:
			return
		}
	}
}

// TestInterruptExemptionNeedsPendingCancel pins the scope of the /stop
// exemption: error_during_execution is a normal end only while CancelTurn is
// waiting for it. Without a pending interrupt, and for any other failure shape
// that arrives during an interrupt, the result is still an error.
func TestInterruptExemptionNeedsPendingCancel(t *testing.T) {
	interrupt := `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"sdk-result-fixture"}`
	apiFailure := `{"type":"result","subtype":"success","is_error":true,"result":"API Error: 500","session_id":"sdk-result-fixture"}`
	for _, tc := range []struct {
		name    string
		raw     string
		pending bool
		want    core.EventType
	}{
		{"interrupt_ack_while_cancelling", interrupt, true, core.EventResult},
		{"same_subtype_without_cancel", interrupt, false, core.EventError},
		{"api_failure_while_cancelling", apiFailure, true, core.EventError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSDKResultSession(t)
			s.turnActive.Store(true)
			if tc.pending {
				wait, ok := s.beginCancelWait()
				if !ok {
					t.Fatal("beginCancelWait refused an active turn")
				}
				defer s.endCancelWait(wait)
			}
			s.handleReadLoopLine(tc.raw)
			select {
			case evt := <-s.events:
				if evt.Type != tc.want {
					t.Fatalf("event type = %v, want %v", evt.Type, tc.want)
				}
				if evt.Type == core.EventResult && (evt.Content != "" || !evt.Done) {
					t.Fatalf("interrupt result = %+v, want an empty terminal result", evt)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("no event emitted")
			}
		})
	}
}

// TestSDKFailureKeepsIdleCloseArmed checks that a turn ending in an SDK
// failure leaves the live session reclaimable: the engine still arms the idle
// close, so the CLI process is not kept alive indefinitely.
func TestSDKFailureKeepsIdleCloseArmed(t *testing.T) {
	s := &sdkReplySession{parser: newSDKResultSession(t), raw: `{"type":"result","subtype":"success","is_error":true,"result":"API Error: 500","session_id":"sdk-result-fixture"}`}
	p := &sdkReplyPlatform{sent: make(chan string, 16)}
	e := core.NewEngine("sdk-idle", &sdkReplyAgent{session: s}, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetAgentSessionIdleTimeout(50 * time.Millisecond)
	t.Cleanup(func() { _ = e.Stop() })
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	e.ReceiveMessage(p, &core.Message{Platform: p.Name(), SessionKey: "fixture:chat:root:message", MessageID: "message", UserID: "fixture", Content: "hi", ReplyCtx: "fixture"})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-p.sent:
		case <-s.parser.ctx.Done():
			return // idle close reached Close()
		case <-deadline:
			t.Fatal("failed turn did not arm the idle close; the CLI session was never reclaimed")
		}
	}
}
