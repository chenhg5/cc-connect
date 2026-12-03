package core

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func steerTestEngine(t *testing.T) (*Engine, *stubPlatformEngine) {
	t.Helper()
	p := &stubPlatformEngine{n: "test"}
	sess := newResultAgentSession("ok")
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangChinese)
	t.Cleanup(e.cancel)
	return e, p
}

func TestSteerBusySession_ForwardsIntoRunningTurn(t *testing.T) {
	e, p := steerTestEngine(t)
	state := &interactiveState{agentSession: newResultAgentSession("ok"), platform: p, replyCtx: "ctx", turnActive: true}
	e.interactiveStates["k"] = state
	sessions := e.sessions
	session := sessions.GetOrCreateActive("k")

	msg := &Message{SessionKey: "k", Platform: "test", UserID: "u1", UserName: "amy", Content: "快点", ReplyCtx: "ctx"}
	if !e.steerBusySession(p, msg, "k", session, sessions, e.busyMode) {
		t.Fatal("steerBusySession() = false, want true for a running claude-style session")
	}
	if len(state.pendingMessages) != 0 {
		t.Fatalf("pendingMessages = %d, want 0 (steered messages must not queue)", len(state.pendingMessages))
	}
	if len(p.sent) == 0 || !strings.Contains(p.sent[len(p.sent)-1], "插话") {
		t.Fatalf("replies = %v, want a steer ack", p.sent)
	}
}

func TestSteerBusySession_QueueModeAndIdleFallBack(t *testing.T) {
	e, p := steerTestEngine(t)
	state := &interactiveState{agentSession: newResultAgentSession("ok"), platform: p, replyCtx: "ctx", turnActive: true}
	e.interactiveStates["k"] = state
	sessions := e.sessions
	session := sessions.GetOrCreateActive("k")
	msg := &Message{SessionKey: "k", Content: "hi", ReplyCtx: "ctx"}

	e.SetBusyMode("queue")
	if e.steerBusySession(p, msg, "k", session, sessions, "queue") {
		t.Fatal("steerBusySession() = true in queue mode, want false")
	}

	e.SetBusyMode("steer")
	state.mu.Lock()
	state.turnActive = false
	state.mu.Unlock()
	if e.steerBusySession(p, msg, "k", session, sessions, "steer") {
		t.Fatal("steerBusySession() = true while idle, want false")
	}
}

// Without a deferred-ack handle the engine falls back to a plain reply.
func TestSteerBusySession_FallsBackToPlainReply(t *testing.T) {
	e, p := steerTestEngine(t)
	state := &interactiveState{agentSession: newResultAgentSession("ok"), platform: p, replyCtx: "ctx", turnActive: true}
	e.interactiveStates["k"] = state
	sessions := e.sessions
	session := sessions.GetOrCreateActive("k")

	msg := &Message{SessionKey: "k", Platform: "test", UserID: "u", Content: "快点", ReplyCtx: "ctx"}
	if !e.steerBusySession(p, msg, "k", session, sessions, e.busyMode) {
		t.Fatal("steerBusySession() = false, want true")
	}
	found := false
	for _, sent := range p.sent {
		if strings.Contains(sent, "插话") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no steer ack sent: %v", p.sent)
	}
}

type ackStubPlatform struct {
	stubPlatformEngine
	mu      sync.Mutex
	updated []string
}

func (p *ackStubPlatform) AddAckReaction(_ any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updated = append(p.updated, "reaction")
}

// Steering acknowledges with both an emoji reaction and a short text.
func TestSteerRewritesExistingAck(t *testing.T) {
	p := &ackStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{p}, "", LangChinese)
	t.Cleanup(e.cancel)

	state := &interactiveState{agentSession: newResultAgentSession("ok"), platform: p, replyCtx: "ctx", turnActive: true}
	e.interactiveStates["k"] = state
	sessions := e.sessions
	session := sessions.GetOrCreateActive("k")

	msg := &Message{SessionKey: "k", Platform: "test", UserID: "u", Content: "快点", ReplyCtx: "ctx"}
	if !e.steerBusySession(p, msg, "k", session, sessions, e.busyMode) {
		t.Fatal("steerBusySession() = false")
	}

	p.mu.Lock()
	updated := append([]string(nil), p.updated...)
	sent := append([]string(nil), p.sent...)
	p.mu.Unlock()

	foundText := false
	for _, s := range sent {
		if strings.Contains(s, "插话") {
			foundText = true
		}
	}
	if !foundText {
		t.Fatalf("no steer text reply: %v", sent)
	}
	if len(updated) != 1 {
		t.Fatalf("reactions = %v, want exactly one emoji reaction too", updated)
	}
}

// blockingSendSession holds Send open so a test can flip turnActive while the
// steer write is in flight.
type blockingSendSession struct {
	events  chan Event
	started chan struct{}
	release chan struct{}
}

func (s *blockingSendSession) Send(_ string, _ []ImageAttachment, _ []FileAttachment) error {
	close(s.started)
	<-s.release
	return nil
}
func (s *blockingSendSession) RespondPermission(_ string, _ PermissionResult) error { return nil }
func (s *blockingSendSession) Events() <-chan Event                                 { return s.events }
func (s *blockingSendSession) CurrentSessionID() string                             { return "blocking-session" }
func (s *blockingSendSession) Alive() bool                                          { return true }
func (s *blockingSendSession) Close() error                                         { return nil }

func TestSteerBusySession_RoutesReplyAfterTurnEnd(t *testing.T) {
	e, p := steerTestEngine(t)
	sess := &blockingSendSession{
		events:  make(chan Event),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	state := &interactiveState{
		agentSession: sess, platform: p,
		replyCtx: "old-ctx", currentMessageID: "m1", turnActive: true,
	}
	e.interactiveStates["k"] = state
	sessions := e.sessions
	session := sessions.GetOrCreateActive("k")

	msg := &Message{SessionKey: "k", Platform: "test", MessageID: "m2", Content: "after end", ReplyCtx: "new-ctx"}
	result := make(chan bool, 1)
	go func() { result <- e.steerBusySession(p, msg, "k", session, sessions, e.busyMode) }()

	<-sess.started
	state.mu.Lock()
	state.turnActive = false
	state.mu.Unlock()
	close(sess.release)

	if !<-result {
		t.Fatal("steerBusySession() = false, want true")
	}
	state.mu.Lock()
	gotCtx, gotMsgID, gotPlatform := state.replyCtx, state.currentMessageID, state.platform
	state.mu.Unlock()
	if gotCtx != "new-ctx" || gotMsgID != "m2" || gotPlatform != Platform(p) {
		t.Fatalf("reply routing = (%v,%v,%v), want the steered message context", gotCtx, gotMsgID, gotPlatform)
	}
	sent := p.getSent()
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "作为新一轮处理") {
		t.Fatalf("sent = %v, want the after-turn-end steer ack", sent)
	}
}
