package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// unsafeResumeAgent records the agent session ID each spawn asked to resume
// and hands out fresh IDs (fresh-1, fresh-2, ...) for spawns that resume none.
type unsafeResumeAgent struct {
	controllableAgent
	mu     sync.Mutex
	starts []string
}

func newUnsafeResumeAgent() *unsafeResumeAgent {
	a := &unsafeResumeAgent{}
	a.startSessionFn = func(_ context.Context, id string) (AgentSession, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.starts = append(a.starts, id)
		if id == "" {
			id = fmt.Sprintf("fresh-%d", len(a.starts))
		}
		return newControllableSession(id), nil
	}
	return a
}

func (a *unsafeResumeAgent) lastStart() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.starts) == 0 {
		return "<none>"
	}
	return a.starts[len(a.starts)-1]
}

// unconfirmedCloseSession is a process whose close is reported failed, so
// the engine cannot confirm it dead.
type unconfirmedCloseSession struct{ *controllableAgentSession }

func (s *unconfirmedCloseSession) Close() error { return errors.New("kill EPERM") }

// installFailingClose puts a process for key, on agent session
// agentSessionID, whose close will fail.
func installFailingClose(e *Engine, key, agentSessionID string, busy *Session, p Platform) {
	stuck := &unconfirmedCloseSession{newControllableSession(agentSessionID)}
	st := &interactiveState{agentSession: stuck, busySession: busy, platform: p, replyCtx: "ctx"}
	st.noteAgentSessionID(agentSessionID)
	e.interactiveMu.Lock()
	e.interactiveStates[key] = st
	e.interactiveMu.Unlock()
}

func sentResumeUnsafe(e *Engine, p *stubPlatformEngine) bool {
	return strings.Contains(strings.Join(p.getSent(), "\n"), e.i18n.T(MsgSessionResumeUnsafe))
}

// A's close fails and /new switches the topic to B. B starts fresh, saves its
// own agent session ID, and once its process is recycled the next turn must
// resume that ID: the unsafe mark belongs to A's conversation, not the topic.
func TestUnsafeResumeOfFailedConversationSparesTheNextOne(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	agent := newUnsafeResumeAgent()
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	const key = "plain:chat:switch-after-failed-close"

	a := e.sessions.GetOrCreateActive(key)
	a.SetAgentSessionID("conv-a", agent.Name())
	if _, ok := a.TryLock(); !ok {
		t.Fatal("failed to mark A's turn busy")
	}
	installFailingClose(e, key, "conv-a", a, p)
	e.cmdNew(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, nil)
	if sent := p.getSent(); len(sent) == 0 || !strings.Contains(sent[len(sent)-1], e.i18n.T(MsgPreviousTaskUnconfirmed)) {
		t.Fatalf("/new must report A's close as unconfirmed, sent %q", sent)
	}

	b := e.sessions.GetOrCreateActive(key)
	if b == a {
		t.Fatal("/new did not switch the topic to a new conversation")
	}
	e.getOrCreateInteractiveStateWith(key, p, "ctx", b, e.sessions, nil, "", key)
	savedB := b.GetAgentSessionID()
	if savedB == "" {
		t.Fatal("B's first turn did not save its agent session ID")
	}

	// B's process is recycled normally (idle park, restart) and comes back.
	e.cleanupInteractiveState(key)
	p.clearSent()
	e.getOrCreateInteractiveStateWith(key, p, "ctx", b, e.sessions, nil, "", key)
	if got := agent.lastStart(); got != savedB {
		t.Fatalf("B's next turn resumed %q, want its saved ID %q", got, savedB)
	}
	if got := b.GetAgentSessionID(); got != savedB {
		t.Fatalf("B's saved agent session ID = %q, want %q kept", got, savedB)
	}
	if sentResumeUnsafe(e, p) {
		t.Fatalf("B was told its resume is unsafe: %q", p.getSent())
	}
}

// A's own conversation is still refused resume: it starts fresh once.
func TestUnsafeResumeStartsTheFailedConversationFresh(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	agent := newUnsafeResumeAgent()
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	const key = "plain:chat:failed-fresh"

	a := e.sessions.GetOrCreateActive(key)
	a.SetAgentSessionID("conv-a", agent.Name())
	installFailingClose(e, key, "conv-a", nil, p)
	e.cleanupInteractiveState(key)

	e.getOrCreateInteractiveStateWith(key, p, "ctx", a, e.sessions, nil, "", key)
	if got := agent.lastStart(); got != "" {
		t.Fatalf("A resumed %q after its close was unconfirmed, want a fresh start", got)
	}
	if got := a.GetAgentSessionID(); got == "conv-a" || got == "" {
		t.Fatalf("A's ID = %q, want the fresh session's ID instead of conv-a", got)
	}
	if !sentResumeUnsafe(e, p) {
		t.Fatalf("A's fresh start was not explained: %q", p.getSent())
	}
}

// /new reports only the close it just did: a mark left by an earlier
// conversation of the topic does not turn B's clean stop into "unconfirmed".
func TestNewReportsOnlyItsOwnUnconfirmedClose(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	agent := newUnsafeResumeAgent()
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	const key = "plain:chat:new-after-earlier-failure"

	a := e.sessions.GetOrCreateActive(key)
	a.SetAgentSessionID("conv-a", agent.Name())
	installFailingClose(e, key, "conv-a", nil, p)
	e.cleanupInteractiveState(key)

	// B starts fresh (nothing saved yet), so no spawn has looked at A's mark.
	b := e.sessions.NewSession(key, "b")
	st := e.getOrCreateInteractiveStateWith(key, p, "ctx", b, e.sessions, nil, "", key)
	if st == nil || st.agentSession == nil {
		t.Fatal("B did not start")
	}
	if _, ok := b.TryLock(); !ok {
		t.Fatal("failed to mark B's turn busy")
	}
	st.mu.Lock()
	st.busySession = b
	st.mu.Unlock()
	p.clearSent()
	e.cmdNew(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, nil)
	sent := p.getSent()
	if len(sent) == 0 {
		t.Fatal("/new sent nothing")
	}
	final := sent[len(sent)-1]
	if strings.Contains(final, e.i18n.T(MsgPreviousTaskUnconfirmed)) || !strings.Contains(final, e.i18n.T(MsgPreviousTaskStopped)) {
		t.Fatalf("/new after B's clean close must report it stopped, got %q", final)
	}
}

// wedgedSession models a backend stuck in a call that holds its session
// lock: Close does not return and CurrentSessionID waits on the same lock.
type wedgedSession struct {
	*controllableAgentSession
	release chan struct{}
}

func (s *wedgedSession) CurrentSessionID() string {
	<-s.release
	return s.controllableAgentSession.CurrentSessionID()
}

func (s *wedgedSession) Close() error {
	<-s.release
	return nil
}

// A close that times out on a wedged backend must not then wait on that
// backend for its ID: the cleanup returns, the close barrier is released, and
// the mark uses the ID the engine saved for the harness.
func TestUnsafeResumeCloseTimeoutDoesNotReadTheWedgedSession(t *testing.T) {
	oldTimeout := closeTimeout
	closeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { closeTimeout = oldTimeout })
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", newUnsafeResumeAgent(), []Platform{p}, "", LangEnglish)
	defer e.cancel()
	const key = "plain:chat:wedged-close"

	wedged := &wedgedSession{newControllableSession("conv-a"), make(chan struct{})}
	defer close(wedged.release)
	st := &interactiveState{agentSession: wedged, platform: p, replyCtx: "ctx"}
	st.noteAgentSessionID("conv-a")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = st
	e.interactiveMu.Unlock()

	done := make(chan struct{})
	go func() {
		e.cleanupInteractiveState(key)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup after a timed-out close blocked on the wedged session")
	}
	if !e.awaitSessionClose(key) {
		t.Fatal("the close barrier was not released after the timed-out close")
	}
	if e.consumeUnsafeResume(key, "conv-b") || !e.consumeUnsafeResume(key, "conv-a") {
		t.Fatal("the timed-out close must mark the ID the engine saved for the harness, and only that ID")
	}
}

// A harness that never reported an ID leaves no mark when its close fails;
// /new after another ID-less harness closed cleanly reports it stopped.
func TestNewAfterIDlessFailureReportsCleanCloseStopped(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	agent := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
		return newControllableSession(""), nil
	}}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	const key = "plain:chat:idless"

	installFailingClose(e, key, "", nil, p)
	e.cleanupInteractiveState(key)

	b := e.sessions.NewSession(key, "b")
	st := e.getOrCreateInteractiveStateWith(key, p, "ctx", b, e.sessions, nil, "", key)
	if st == nil || st.agentSession == nil {
		t.Fatal("B did not start")
	}
	if _, ok := b.TryLock(); !ok {
		t.Fatal("failed to mark B's turn busy")
	}
	st.mu.Lock()
	st.busySession = b
	st.mu.Unlock()
	p.clearSent()
	e.cmdNew(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, nil)
	sent := p.getSent()
	if len(sent) == 0 {
		t.Fatal("/new sent nothing")
	}
	final := sent[len(sent)-1]
	if strings.Contains(final, e.i18n.T(MsgPreviousTaskUnconfirmed)) || !strings.Contains(final, e.i18n.T(MsgPreviousTaskStopped)) {
		t.Fatalf("/new after B's clean close must report it stopped, got %q", final)
	}
}
