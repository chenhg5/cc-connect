package core

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// webTargetAgent starts one resultAgentSession per StartSession call and
// records which agent session each process was started for.
type webTargetAgent struct {
	mu      sync.Mutex
	started []string
	closed  int
}

type webTargetAgentSession struct {
	*resultAgentSession
	id    string
	agent *webTargetAgent
}

func (s *webTargetAgentSession) CurrentSessionID() string { return s.id }
func (s *webTargetAgentSession) Close() error {
	s.agent.mu.Lock()
	s.agent.closed++
	s.agent.mu.Unlock()
	return nil
}

func (a *webTargetAgent) Name() string { return "stub" }
func (a *webTargetAgent) StartSession(_ context.Context, sessionID string) (AgentSession, error) {
	a.mu.Lock()
	a.started = append(a.started, sessionID)
	a.mu.Unlock()
	return &webTargetAgentSession{resultAgentSession: newResultAgentSession("reply for " + sessionID), id: sessionID, agent: a}, nil
}
func (a *webTargetAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) { return nil, nil }
func (a *webTargetAgent) Stop() error                                              { return nil }

func (a *webTargetAgent) snapshot() (started []string, closed int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.started...), a.closed
}

// newWebTargetEngine returns an engine whose chat key has two sessions:
// "older" (agent-old) and the active "current" (agent-current).
func newWebTargetEngine(t *testing.T) (*Engine, *stubPlatformEngine, *webTargetAgent, string, *Session, *Session) {
	t.Helper()
	p := &stubPlatformEngine{n: "test"}
	agent := &webTargetAgent{}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(e.cancel)
	key := "test:chat:user1"
	older := e.sessions.NewSession(key, "older")
	older.SetAgentSessionID("agent-old", agent.Name())
	current := e.sessions.NewSession(key, "current")
	current.SetAgentSessionID("agent-current", agent.Name())
	if got := e.sessions.ActiveSessionID(key); got != current.ID {
		t.Fatalf("active session = %q, want %q", got, current.ID)
	}
	return e, p, agent, key, older, current
}

func waitForInteractiveStateGone(t *testing.T, e *Engine, key string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.interactiveMu.Lock()
		_, ok := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("interactive state %q still present after the turn", key)
}

func TestTargetSession_RunsInPickedSessionWithoutSwitching(t *testing.T) {
	e, p, agent, key, older, current := newWebTargetEngine(t)

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "hi old chat", ReplyCtx: "ctx", TargetSessionID: older.ID})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || !strings.Contains(sent[0], "reply for agent-old") {
		t.Fatalf("reply = %q, want the picked session's reply", sent)
	}
	waitForInteractiveStateGone(t, e, key+webSideRunMarker+older.ID)

	if got := e.sessions.ActiveSessionID(key); got != current.ID {
		t.Fatalf("active session changed to %q, want it to stay %q", got, current.ID)
	}
	started, closed := agent.snapshot()
	if len(started) != 1 || started[0] != "agent-old" {
		t.Fatalf("agent processes started for %v, want only agent-old", started)
	}
	if closed != 1 {
		t.Fatalf("side-run process closed %d times, want 1", closed)
	}
	if older.HistoryLen() < 2 {
		t.Fatalf("picked session history len = %d, want the user turn and reply", older.HistoryLen())
	}
	if current.HistoryLen() != 0 {
		t.Fatalf("active session history len = %d, want it untouched", current.HistoryLen())
	}
	e.interactiveMu.Lock()
	_, plain := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if plain {
		t.Fatal("side run must not create the chat's own interactive state")
	}
}

func TestTargetSession_ActiveTargetUsesNormalPath(t *testing.T) {
	e, p, agent, key, _, current := newWebTargetEngine(t)

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "hi", ReplyCtx: "ctx", TargetSessionID: current.ID})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || !strings.Contains(sent[0], "reply for agent-current") {
		t.Fatalf("reply = %q, want the active session's reply", sent)
	}
	started, _ := agent.snapshot()
	if len(started) != 1 || started[0] != "agent-current" {
		t.Fatalf("agent processes started for %v, want only agent-current", started)
	}
	e.interactiveMu.Lock()
	_, plain := e.interactiveStates[key]
	_, side := e.interactiveStates[key+webSideRunMarker+current.ID]
	e.interactiveMu.Unlock()
	if !plain || side {
		t.Fatalf("active target should use the chat's own state (plain=%v side=%v)", plain, side)
	}
}

func TestTargetSession_UnknownSessionIsRejected(t *testing.T) {
	e, p, agent, key, _, current := newWebTargetEngine(t)

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "hi", ReplyCtx: "ctx", TargetSessionID: "s-missing"})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || !strings.Contains(sent[0], "no longer exists") {
		t.Fatalf("reply = %q, want the missing-session notice", sent)
	}
	if started, _ := agent.snapshot(); len(started) != 0 {
		t.Fatalf("agent started for %v, want no process", started)
	}
	if got := e.sessions.ActiveSessionID(key); got != current.ID {
		t.Fatalf("active session changed to %q", got)
	}
}

func TestTargetSession_OtherChatsSessionIsRejected(t *testing.T) {
	e, p, agent, key, _, _ := newWebTargetEngine(t)
	other := e.sessions.NewSession("test:chat:user2", "someone else")

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "hi", ReplyCtx: "ctx", TargetSessionID: other.ID})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || !strings.Contains(sent[0], "no longer exists") {
		t.Fatalf("reply = %q, want the missing-session notice", sent)
	}
	if started, _ := agent.snapshot(); len(started) != 0 {
		t.Fatalf("agent started for %v, want no process", started)
	}
	if other.HistoryLen() != 0 {
		t.Fatal("another chat's session must not receive the message")
	}
}

func TestTargetSession_BusySessionIsRefused(t *testing.T) {
	e, p, agent, key, older, _ := newWebTargetEngine(t)
	gen, ok := older.TryLock()
	if !ok {
		t.Fatal("could not mark the picked session busy")
	}
	defer older.Unlock(gen)

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "hi", ReplyCtx: "ctx", TargetSessionID: older.ID})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || sent[0] != e.i18n.T(MsgPreviousProcessing) {
		t.Fatalf("reply = %q, want the busy notice", sent)
	}
	if started, _ := agent.snapshot(); len(started) != 0 {
		t.Fatalf("agent started for %v while the session was busy", started)
	}
}

// A permission button click only carries the chat's key; it must still reach
// a prompt waiting in a web side run.
func TestHandlePendingPermission_WebSideRunFallback(t *testing.T) {
	e := newTestEngine()
	p := &stubPlatformEngine{n: "test"}
	rec := &recordingAgentSession{}
	webKey := "test:chat:user1" + webSideRunMarker + "s7"

	e.interactiveMu.Lock()
	e.interactiveStates[webKey] = &interactiveState{
		agentSession: rec,
		platform:     p,
		replyCtx:     "ctx",
		pending: &pendingPermission{
			RequestID: "req-web",
			ToolInput: map[string]any{"path": "/tmp/x"},
			Resolved:  make(chan struct{}),
		},
	}
	e.interactiveMu.Unlock()

	msg := &Message{SessionKey: "test:chat:user1", ReplyCtx: "ctx", IsPermissionResponse: true}
	if !e.handlePendingPermission(p, msg, "allow", "") {
		t.Fatal("expected the web side run's permission to be handled")
	}
	if rec.calls != 1 || rec.lastID != "req-web" || rec.lastResult.Behavior != "allow" {
		t.Fatalf("RespondPermission = (%d, %q, %q), want one allow for req-web", rec.calls, rec.lastID, rec.lastResult.Behavior)
	}
}

func TestBridgeMessage_SessionIDBecomesTargetSessionID(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	got := make(chan *Message, 1)
	bp.handler = func(_ Platform, msg *Message) { got <- msg }

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "web", []string{"text"})
	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m1",
		"session_key": "telegram:chat:user1",
		"session_id":  "s3",
		"user_id":     "web-admin",
		"content":     "hi",
		"reply_ctx":   "telegram:chat:user1",
	})

	select {
	case msg := <-got:
		if msg.TargetSessionID != "s3" {
			t.Fatalf("TargetSessionID = %q, want s3", msg.TargetSessionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bridge message was not dispatched")
	}
}

func putWaitingState(e *Engine, p Platform, key, reqID, cbID string) *recordingAgentSession {
	rec := &recordingAgentSession{}
	e.interactiveMu.Lock()
	base, _, _ := strings.Cut(key, webSideRunMarker)
	e.interactiveStates[key] = &interactiveState{
		agentSession:   rec,
		platform:       p,
		replyCtx:       "ctx",
		baseSessionKey: base,
		pending: &pendingPermission{
			RequestID:  reqID,
			CallbackID: cbID,
			ToolInput:  map[string]any{"path": "/tmp/x"},
			Resolved:   make(chan struct{}),
		},
	}
	e.interactiveMu.Unlock()
	return rec
}

// pendingResolved returns the Resolved channel of key's waiting prompt. It is
// closed after the answer reached the agent, so reading the recorder after it
// is race-free.
func pendingResolved(t *testing.T, e *Engine, key string) chan struct{} {
	t.Helper()
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	return e.interactiveStates[key].pending.Resolved
}

func waitResolved(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the prompt was not answered")
	}
}

// A typed "allow" sent from the web with a non-active session picked answers
// that session's prompt, not the one of the chat's active turn.
func TestTargetSession_TypedAnswerGoesToPickedSession(t *testing.T) {
	e, p, _, key, older, _ := newWebTargetEngine(t)
	active := putWaitingState(e, p, key, "req-active", "cb-active")
	side := putWaitingState(e, p, key+webSideRunMarker+older.ID, "req-web", "cb-web")
	sideDone := pendingResolved(t, e, key+webSideRunMarker+older.ID)

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "allow", ReplyCtx: "ctx", TargetSessionID: older.ID})

	waitResolved(t, sideDone)
	if side.calls != 1 || side.lastID != "req-web" {
		t.Fatalf("picked session RespondPermission = (%d, %q), want one for req-web", side.calls, side.lastID)
	}
	if active.calls != 0 {
		t.Fatalf("active turn's prompt was answered %d times, want 0", active.calls)
	}
}

// A button click carries the prompt's callback ID; it reaches the side run
// that owns that prompt even while the active turn is also waiting.
func TestHandlePendingPermission_CallbackIDPicksOwningTurn(t *testing.T) {
	e := newTestEngine()
	p := &stubPlatformEngine{n: "test"}
	key := "test:chat:user1"
	active := putWaitingState(e, p, key, "req-active", "cb-active")
	side := putWaitingState(e, p, key+webSideRunMarker+"s7", "req-web", "cb-web")

	msg := &Message{SessionKey: key, ReplyCtx: "ctx", IsPermissionResponse: true}
	if !e.handlePendingPermission(p, msg, "perm:cb-web:allow", "") {
		t.Fatal("expected the click to be handled")
	}
	if side.calls != 1 || side.lastID != "req-web" || active.calls != 0 {
		t.Fatalf("calls: side=(%d,%q) active=%d, want the side run answered only", side.calls, side.lastID, active.calls)
	}
}

// /stop from the web with a non-active session picked stops that session's
// turn and leaves the chat's active turn running.
func TestTargetSession_StopStopsPickedSession(t *testing.T) {
	e, p, _, key, older, _ := newWebTargetEngine(t)
	putWaitingState(e, p, key, "req-active", "cb-active")
	sideKey := key + webSideRunMarker + older.ID
	putWaitingState(e, p, sideKey, "req-web", "cb-web")

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "/stop", ReplyCtx: "ctx", TargetSessionID: older.ID})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) == 0 || sent[len(sent)-1] != e.i18n.T(MsgExecutionStopped) {
		t.Fatalf("reply = %q, want the stopped notice", sent)
	}
	e.interactiveMu.Lock()
	_, sideLeft := e.interactiveStates[sideKey]
	_, activeLeft := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if sideLeft {
		t.Fatal("picked session's turn is still running")
	}
	if !activeLeft {
		t.Fatal("/stop for the picked session stopped the active turn")
	}
}

// After /switch to a session whose web turn is still running, a chat message
// is refused instead of queued behind a turn that never drains it.
func TestTargetSession_SwitchedWhileWebTurnRunsRefusesQueue(t *testing.T) {
	e, p, agent, key, older, _ := newWebTargetEngine(t)
	gen, ok := older.TryLock()
	if !ok {
		t.Fatal("could not mark the session busy")
	}
	defer older.Unlock(gen)
	e.interactiveMu.Lock()
	e.interactiveStates[key+webSideRunMarker+older.ID] = &interactiveState{platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()
	if _, err := e.sessions.SwitchSession(key, older.ID); err != nil {
		t.Fatalf("switch: %v", err)
	}

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "hi", ReplyCtx: "ctx"})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || sent[0] != e.i18n.T(MsgPreviousProcessing) {
		t.Fatalf("reply = %q, want the busy notice", sent)
	}
	if started, _ := agent.snapshot(); len(started) != 0 {
		t.Fatalf("agent started for %v", started)
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if state != nil {
		state.mu.Lock()
		queued := len(state.pendingMessages)
		state.mu.Unlock()
		if queued != 0 {
			t.Fatalf("%d message(s) queued on the chat key", queued)
		}
	}
}
