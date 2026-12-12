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
