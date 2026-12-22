package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type countingCancellerSession struct {
	*controllableAgentSession
	sendCalls atomic.Int32
	closed    atomic.Bool
}

func (s *countingCancellerSession) Send(prompt, msgID string, images []ImageAttachment, files []FileAttachment) error {
	s.sendCalls.Add(1)
	return s.controllableAgentSession.Send(prompt, msgID, images, files)
}

func (s *countingCancellerSession) Alive() bool {
	return !s.closed.Load()
}

func (s *countingCancellerSession) Close() error {
	s.closed.Store(true)
	return s.controllableAgentSession.Close()
}

func waitStopCondition(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func TestCmdStop_IdleCancellerSessionRepliesNoExecution(t *testing.T) {
	base := newControllableSession("canceller-idle")
	base.cancelTurnFn = func() error { return nil }
	sess := &countingCancellerSession{controllableAgentSession: base}
	agent := &controllableAgent{nextSession: sess}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", agent, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:alice", Platform: "test", MessageID: "m1",
		UserID: "alice", UserName: "Alice", Content: "start task", ReplyCtx: "r1",
	})
	waitStopCondition(t, "first turn sent", func() bool { return sess.sendCalls.Load() == 1 })

	// First /stop cancels the running turn and keeps the session alive.
	e.cmdStop(p, &Message{
		SessionKey: "test:alice", Platform: "test", MessageID: "stop1",
		UserID: "alice", UserName: "Alice", Content: "/stop", ReplyCtx: "rs1",
	})
	if calls := sess.cancelCalls.Load(); calls != 1 {
		t.Fatalf("CancelTurn calls after first /stop = %d, want 1", calls)
	}
	if !sess.Alive() {
		t.Fatal("first /stop closed cancellable session")
	}

	// Second /stop on the now-idle session must not call CancelTurn again or
	// claim execution was stopped.
	e.cmdStop(p, &Message{
		SessionKey: "test:alice", Platform: "test", MessageID: "stop2",
		UserID: "alice", UserName: "Alice", Content: "/stop", ReplyCtx: "rs2",
	})
	if calls := sess.cancelCalls.Load(); calls != 1 {
		t.Fatalf("CancelTurn calls after second /stop = %d, want 1", calls)
	}
	sent := p.getSent()
	if len(sent) < 2 {
		t.Fatalf("sent replies = %v, want at least 2", sent)
	}
	if sent[0] != e.i18n.T(MsgExecutionStopped) {
		t.Fatalf("first /stop reply = %q, want %q", sent[0], e.i18n.T(MsgExecutionStopped))
	}
	if sent[1] != e.i18n.T(MsgNoExecution) {
		t.Fatalf("second /stop reply = %q, want %q", sent[1], e.i18n.T(MsgNoExecution))
	}
}

func TestStopInteractiveSession_IdleCancellerSkipsUnsolicitedReader(t *testing.T) {
	base := newControllableSession("canceller-unsolicited")
	base.cancelTurnFn = func() error { return nil }
	sess := &countingCancellerSession{controllableAgentSession: base}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	userSess := e.sessions.GetOrCreateActive("test:alice")
	var readerCancelled atomic.Bool
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	close(done)

	e.interactiveMu.Lock()
	e.interactiveStates["test:alice"] = &interactiveState{
		agentSession:      sess,
		platform:          p,
		replyCtx:          "ctx",
		busySession:       userSess,
		unsolicitedCancel: func() { readerCancelled.Store(true); cancel() },
		unsolicitedDone:   done,
	}
	e.interactiveMu.Unlock()

	if stopped := e.stopInteractiveSession("test:alice", p, "ctx"); stopped {
		t.Fatal("stopInteractiveSession returned true for idle cancellable session")
	}
	if readerCancelled.Load() {
		t.Fatal("idle /stop cancelled unsolicited reader")
	}
	if calls := sess.cancelCalls.Load(); calls != 0 {
		t.Fatalf("CancelTurn calls = %d, want 0", calls)
	}
	if !sess.Alive() {
		t.Fatal("idle /stop closed cancellable session")
	}
}

func TestStopInteractiveSession_CancelTurnNoActiveTurnKeepsSessionAlive(t *testing.T) {
	base := newControllableSession("canceller-race")
	base.cancelTurnFn = func() error { return ErrNoActiveTurn }
	sess := &countingCancellerSession{controllableAgentSession: base}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	userSess := e.sessions.GetOrCreateActive("test:alice")
	userSess.SetResumeGoal(true)
	if _, ok := userSess.TryLock(); !ok {
		t.Fatal("failed to lock test session")
	}
	e.interactiveMu.Lock()
	e.interactiveStates["test:alice"] = &interactiveState{
		agentSession:     sess,
		platform:         p,
		replyCtx:         "ctx",
		busySession:      userSess,
		goalSessionStore: e.sessions,
	}
	e.interactiveMu.Unlock()

	if stopped := e.stopInteractiveSession("test:alice", p, "ctx"); stopped {
		t.Fatal("stopInteractiveSession returned true on ErrNoActiveTurn")
	}
	if !sess.Alive() || sess.closeFinished.Load() {
		t.Fatal("ErrNoActiveTurn must not close the live session")
	}
	if userSess.Busy() {
		t.Fatal("ErrNoActiveTurn must release stale busy lock")
	}
	if !userSess.GetResumeGoal() {
		t.Fatal("ErrNoActiveTurn must not clear ResumeGoal")
	}
	e.interactiveMu.Lock()
	st := e.interactiveStates["test:alice"]
	e.interactiveMu.Unlock()
	if st == nil || st.turnCancelled {
		t.Fatalf("state after ErrNoActiveTurn = %+v, want live state with turnCancelled=false", st)
	}
}
