package core

import (
	"fmt"
	"strings"
	"testing"
)

// --- steer_when_busy (Steerer optional interface) ---

// steeringAgentSession wraps queuingAgentSession with Steerer support.
type steeringAgentSession struct {
	*queuingAgentSession
	supports bool
}

func (s *steeringAgentSession) SupportsSteer() bool { return s.supports }

// failingSendSteeringSession claims steer support but fails on Send.
type failingSendSteeringSession struct {
	steeringAgentSession
}

func (s *failingSendSteeringSession) Send(_ string, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	return fmt.Errorf("stdin closed")
}

func setupSteerEngine(t *testing.T) (*Engine, *stubPlatformEngine, string, *interactiveState) {
	t.Helper()
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("steer1")
	steerSess := &steeringAgentSession{queuingAgentSession: sess, supports: true}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	state := &interactiveState{agentSession: steerSess, platform: p}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	return e, p, key, state
}

func TestSteerMessageForBusySession_DisabledByDefault_FallsBack(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}

	if e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to be skipped when disabled")
	}
	state.mu.Lock()
	n := len(state.pendingMessages)
	state.mu.Unlock()
	if n != 0 {
		t.Fatalf("pendingMessages = %d, want 0", n)
	}
}

func TestSteerMessageForBusySession_NonSteererAgent_FallsBack(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	// Replace with a plain (non-Steerer) session.
	plain := newQueuingSession("plain1")
	state.mu.Lock()
	state.agentSession = plain
	state.mu.Unlock()
	e.SetSteerWhenBusy(true)

	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}
	if e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to fall back for non-Steerer agent")
	}
	plain.sendMu.Lock()
	n := len(plain.sendCalls)
	plain.sendMu.Unlock()
	if n != 0 {
		t.Fatalf("plain session got %d Send call(s), want 0", n)
	}
}

func TestSteerMessageForBusySession_DeadSession_FallsBack(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	e.SetSteerWhenBusy(true)
	state.mu.Lock()
	if s, ok := state.agentSession.(*steeringAgentSession); ok {
		s.alive = false
	}
	state.mu.Unlock()

	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}
	if e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to fall back when session is not alive")
	}
}

func TestSteerMessageForBusySession_InjectsAndReplies(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	e.SetSteerWhenBusy(true)

	msg := &Message{SessionKey: key, Content: "switch to plan B", MessageID: "m1", ReplyCtx: "ctx"}
	if !e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to handle the message")
	}

	steerSess := state.agentSession.(*steeringAgentSession)
	steerSess.sendMu.Lock()
	calls := append([]string(nil), steerSess.sendCalls...)
	steerSess.sendMu.Unlock()
	if len(calls) != 1 || calls[0] != "switch to plan B" {
		t.Fatalf("sendCalls = %v, want [switch to plan B]", calls)
	}

	state.mu.Lock()
	n := len(state.pendingMessages)
	state.mu.Unlock()
	if n != 0 {
		t.Fatalf("steered message must not enter the queue, pendingMessages = %d", n)
	}

	found := false
	for _, s := range p.getSent() {
		if strings.Contains(s, e.i18n.T(MsgMessageSteered)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected MsgMessageSteered reply, got %v", p.getSent())
	}
}

func TestSteerMessageForBusySession_SendError_FallsBackToQueue(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	fail := &failingSendSteeringSession{steeringAgentSession{queuingAgentSession: newQueuingSession("fail1"), supports: true}}
	state.mu.Lock()
	state.agentSession = fail
	state.mu.Unlock()
	e.SetSteerWhenBusy(true)

	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}
	if e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to fall back when Send fails")
	}
	// The caller (handleMessage) then queues; simulate it to prove the
	// fallback path works.
	if !e.queueMessageForBusySession(p, msg, key) {
		t.Fatal("expected queue fallback to succeed")
	}
}

func TestSteerMessageForBusySession_SupportsSteerFalse_FallsBack(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	e.SetSteerWhenBusy(true)
	state.mu.Lock()
	state.agentSession.(*steeringAgentSession).supports = false
	state.mu.Unlock()

	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}
	if e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to fall back when SupportsSteer() is false")
	}
}
