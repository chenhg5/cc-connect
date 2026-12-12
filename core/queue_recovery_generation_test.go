package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type blockedStopPlatformForRecovery struct {
	stubPlatformEngine
	starts     atomic.Int32
	oldStopped chan struct{}
	releaseOld chan struct{}
}

func (p *blockedStopPlatformForRecovery) StartTyping(context.Context, any) func() {
	if p.starts.Add(1) == 1 {
		return func() {
			select {
			case <-p.oldStopped:
			default:
				close(p.oldStopped)
			}
			<-p.releaseOld
		}
	}
	return func() {}
}

type oldDeadSessionForRecovery struct{ *dyingQueueSession }

func (*oldDeadSessionForRecovery) Close() error { return nil }

type freshSessionForRecovery struct {
	*queuingAgentSession
	sent chan string
}

func (s *freshSessionForRecovery) Send(prompt, id string, images []ImageAttachment, files []FileAttachment) error {
	_ = s.queuingAgentSession.Send(prompt, id, images, files)
	s.sent <- id
	return nil
}
func (*freshSessionForRecovery) Alive() bool { return true }

func TestDeadQueueRecoveryOldForegroundCannotDrainNewGeneration(t *testing.T) {
	p := &blockedStopPlatformForRecovery{stubPlatformEngine: stubPlatformEngine{n: "test"}, oldStopped: make(chan struct{}), releaseOld: make(chan struct{})}
	old := &oldDeadSessionForRecovery{&dyingQueueSession{queuingAgentSession: newQueuingSession("old")}}
	fresh := &freshSessionForRecovery{queuingAgentSession: newQueuingSession("fresh"), sent: make(chan string, 8)}
	var starts atomic.Int32
	agent := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
		if starts.Add(1) == 1 {
			return old, nil
		}
		return fresh, nil
	}}
	e := NewEngine("review", agent, []Platform{p}, "", LangEnglish)
	e.staleLockBreakAfter = 40 * time.Millisecond
	t.Cleanup(func() {
		select {
		case <-p.releaseOld:
		default:
			close(p.releaseOld)
		}
		_ = e.Stop()
	})
	key := "test:review-recovery"
	send := func(id string) {
		e.handleMessage(p, &Message{SessionKey: key, Platform: "test", UserID: "user", Content: id, MessageID: id, ReplyCtx: "reply"})
	}
	send("original")
	deadline := time.Now().Add(2 * time.Second)
	for {
		old.sendMu.Lock()
		n := len(old.sendCalls)
		old.sendMu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original did not start")
		}
		time.Sleep(time.Millisecond)
	}
	send("queued-1")
	send("queued-2")
	old.dead.Store(true)
	select {
	case id := <-fresh.sent:
		if id != "queued-1" {
			t.Fatalf("first recovered=%s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queue did not recover")
	}
	select {
	case <-p.oldStopped:
	case <-time.After(time.Second):
		t.Fatal("old foreground did not reach cleanup")
	}
	// Let the old generation finish after a replacement is already processing
	// queued-1, while queued-2 is still waiting. No result has been emitted.
	close(p.releaseOld)
	select {
	case id := <-fresh.sent:
		t.Fatalf("stale foreground dispatched %s before queued-1 completed", id)
	case <-time.After(150 * time.Millisecond):
	}
	fresh.events <- Event{Type: EventResult, Content: "first answer", Done: true}
	select {
	case id := <-fresh.sent:
		if id != "queued-2" {
			t.Fatalf("second recovered=%s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("second queued message lost")
	}
	fresh.events <- Event{Type: EventResult, Content: "second answer", Done: true}
}

type poppedQueueAliveBarrier struct {
	*queuingAgentSession
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (s *poppedQueueAliveBarrier) Alive() bool {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
		return true
	}
	return false
}

func (*poppedQueueAliveBarrier) Close() error { return nil }

func TestPoppedQueuedMessageSurvivesGenerationTransfer(t *testing.T) {
	for _, cleanupFirst := range []bool{true, false} {
		name := "return-before-cleanup"
		if cleanupFirst {
			name = "cleanup-before-return"
		}
		t.Run(name, func(t *testing.T) {
			testPoppedQueuedMessageSurvivesGenerationTransfer(t, cleanupFirst)
		})
	}
}

func testPoppedQueuedMessageSurvivesGenerationTransfer(t *testing.T, cleanupFirst bool) {
	p := &stubPlatformEngine{n: "test"}
	agent := &controllableAgent{}
	e := NewEngine("queue-transfer", agent, []Platform{p}, "", LangEnglish)
	old := &poppedQueueAliveBarrier{
		queuingAgentSession: newQueuingSession("old"),
		entered:             make(chan struct{}),
		release:             make(chan struct{}),
	}
	t.Cleanup(func() {
		select {
		case <-old.release:
		default:
			close(old.release)
		}
		_ = e.Stop()
	})
	const key = "test:queue-transfer"
	session := e.sessions.GetOrCreateActive(key)
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("lock unavailable")
	}
	state := &interactiveState{
		agentSession: old, agent: agent, platform: p, busySession: session,
		pendingMessages: []queuedMessage{
			{messageID: "queued-1", content: "one", msgSessionKey: key, msgPlatform: "test", platform: p},
			{messageID: "queued-2", content: "two", msgSessionKey: key, msgPlatform: "test", platform: p},
		},
	}
	for _, id := range []string{"queued-1", "queued-2"} {
		if !e.taskStatuses.Transition(key, id, TaskReceived) {
			t.Fatalf("could not record receipt for %s", id)
		}
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	drained := make(chan struct{})
	go func() {
		e.drainPendingMessages(state, session, e.sessions, key, gen)
		close(drained)
	}()
	select {
	case <-old.entered:
	case <-time.After(time.Second):
		t.Fatal("drainer did not reach liveness check")
	}
	e.interactiveMu.Lock()
	state.mu.Lock()
	if old.Alive() {
		t.Fatal("watchdog must confirm process death")
	}
	_, broken := session.breakStaleLockIfGeneration(time.Nanosecond, gen)
	state.mu.Unlock()
	e.interactiveMu.Unlock()
	if !broken {
		t.Fatal("watchdog did not break old generation")
	}
	nextGen, ok := session.TryLock()
	if !ok {
		t.Fatal("replacement lock unavailable")
	}
	defer session.Unlock(nextGen)
	if cleanupFirst {
		e.cleanupInteractiveStateForRestart(key, state)
	}
	close(old.release)
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("old drainer did not exit")
	}
	if !cleanupFirst {
		e.cleanupInteractiveStateForRestart(key, state)
	}
	e.interactiveMu.Lock()
	current := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if current == nil || current == state {
		t.Fatal("replacement state was not installed")
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	if len(current.pendingMessages) != 2 || current.pendingMessages[0].messageID != "queued-1" || current.pendingMessages[1].messageID != "queued-2" {
		t.Fatalf("replacement queue lost order or message: %#v", current.pendingMessages)
	}
	for _, id := range []string{"queued-1", "queued-2"} {
		status, ok := e.taskStatuses.Get(key, id)
		if !ok || status.Phase != TaskReceived {
			t.Fatalf("unsent message %s status = %+v, found=%v", id, status, ok)
		}
	}
}
