package core

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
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

	// Notice behaviour is covered by the dedicated tests below: silent
	// without ephemeral support (this stub platform), a transient toast
	// with it (ephemeralStubPlatform).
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
// ephemeralStubPlatform records SendEphemeral calls without sending anything.
type ephemeralStubPlatform struct {
	stubPlatformEngine
	ephCalls []string
	ephMu    sync.Mutex
}

func (p *ephemeralStubPlatform) SendEphemeral(_ context.Context, _ any, content string, _ time.Duration) error {
	p.ephMu.Lock()
	defer p.ephMu.Unlock()
	p.ephCalls = append(p.ephCalls, content)
	return nil
}

// The steered message is user input: it must land in the session history like
// a normal turn's user message, or /history and the status counters diverge
// from what the agent actually saw after a restart.
func TestSteerMessageForBusySession_RecordsHistory(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	e.SetSteerWhenBusy(true)

	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("could not lock session")
	}
	defer session.Unlock(lockGen)
	state.mu.Lock()
	state.busySession = session
	state.mu.Unlock()

	msg := &Message{SessionKey: key, Content: "switch to plan B", MessageID: "m1", ReplyCtx: "ctx"}
	if !e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to handle the message")
	}

	found := false
	for _, h := range session.GetHistory(session.HistoryLen()) {
		if h.Role == "user" && h.Content == "switch to plan B" {
			found = true
		}
	}
	if !found {
		t.Fatalf("steered message missing from session history: %+v", session.GetHistory(session.HistoryLen()))
	}
}

// On platforms that cannot recall a notice, steering is silent: the agent's
// own reply is the acknowledgement, and a permanent "steered" line on every
// steered message would clutter the chat.
func TestSteerMessageForBusySession_NoPermanentNoticeWithoutEphemeral(t *testing.T) {
	e, p, key, _ := setupSteerEngine(t)
	e.SetSteerWhenBusy(true)

	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}
	if !e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to handle the message")
	}
	for _, s := range p.getSent() {
		if strings.Contains(s, e.i18n.T(MsgMessageSteered)) {
			t.Fatalf("permanent steered notice sent on a platform without recall: %q", s)
		}
	}
}

// Platforms with ephemeral support still get the transient toast.
func TestSteerMessageForBusySession_EphemeralNoticeSent(t *testing.T) {
	p := &ephemeralStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetSteerWhenBusy(true)
	key := "test:user1"
	steerSess := &steeringAgentSession{queuingAgentSession: newQueuingSession("steer2"), supports: true}
	state := &interactiveState{agentSession: steerSess, platform: p}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	msg := &Message{SessionKey: key, Content: "hello", ReplyCtx: "ctx"}
	if !e.steerMessageForBusySession(p, msg, key) {
		t.Fatal("expected steer to handle the message")
	}
	p.ephMu.Lock()
	calls := append([]string(nil), p.ephCalls...)
	p.ephMu.Unlock()
	if len(calls) != 1 || !strings.Contains(calls[0], e.i18n.T(MsgMessageSteered)) {
		t.Fatalf("ephemeral calls = %v, want the steered notice", calls)
	}
}

// The steer path must read agentSession/stopped under state.mu: this test
// runs steering concurrently with session teardowns so the -race detector in
// CI flags any unsynchronized field access (the teardown writes the same
// fields under state.mu).
func TestSteerMessageForBusySession_ConcurrentTeardown_NoRace(t *testing.T) {
	e, p, key, state := setupSteerEngine(t)
	e.SetSteerWhenBusy(true)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			e.cleanupInteractiveState(key, state)
			e.interactiveMu.Lock()
			if e.interactiveStates[key] == nil {
				e.interactiveStates[key] = state
			}
			e.interactiveMu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			msg := &Message{SessionKey: key, Content: fmt.Sprintf("m%d", i), ReplyCtx: "ctx"}
			e.steerMessageForBusySession(p, msg, key) // steered or queued-to-be, both fine
		}
		close(stop)
	}()
	wg.Wait()
}
