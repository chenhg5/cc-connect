package core

import (
	"context"
	"testing"
	"testing/synctest"
)

func TestIssue2181_NewTaskWaitsForOldCloseAndRemainsControllable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &stubPlatformEngine{n: "test"}
		old := newBlockingCloseSession("old-agent")
		fresh := &receiptAgentSession{queuingAgentSession: newQueuingSession("fresh-agent")}
		starts := make(chan struct{}, 2)
		agent := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
			starts <- struct{}{}
			if len(starts) == 1 {
				return old, nil
			}
			return fresh, nil
		}}
		e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
		defer func() {
			select {
			case <-old.releaseClose:
			default:
				close(old.releaseClose)
			}
			e.cancel()
			synctest.Wait()
		}()
		const key = "test:issue2181-control"
		send := func(content string) {
			e.ReceiveMessage(p, &Message{Platform: p.Name(), SessionKey: key,
				Content: content, MessageID: content, ReplyCtx: "ctx"})
		}
		send("old task")
		synctest.Wait()
		firstDone := make(chan struct{})
		go func() { send("/new first"); close(firstDone) }()
		<-old.closeStarted
		send("/new latest")
		send("latest task")
		synctest.Wait()
		if len(starts) != 1 {
			t.Fatal("new process started before old Close returned")
		}
		close(old.releaseClose)
		<-firstDone
		synctest.Wait()
		fresh.sendMu.Lock()
		got := append([]string(nil), fresh.sendCalls...)
		fresh.sendMu.Unlock()
		if len(got) != 1 || got[0] != "latest task" {
			t.Fatalf("latest agent received %v, want latest task", got)
		}
		if name := e.sessions.GetOrCreateActive(key).GetName(); name != "latest" {
			t.Fatalf("active session = %q, want latest", name)
		}
		send("/stop")
		synctest.Wait()
		for _, msg := range p.getSent() {
			if msg == e.i18n.T(MsgNoExecution) {
				t.Fatalf("/stop lost control of the latest agent: %v", p.getSent())
			}
		}
	})
}

func TestIssue2181_OverlappingNewKeepsLatestSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &stubPlatformEngine{n: "test"}
		e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
		defer e.cancel()
		key := "test:issue2181"
		old := newBlockingCloseSession("old-agent")
		defer func() {
			select {
			case <-old.releaseClose:
			default:
				close(old.releaseClose)
			}
		}()
		e.interactiveStates[key] = &interactiveState{agentSession: old, platform: p, replyCtx: "ctx"}

		firstDone := make(chan struct{})
		go func() {
			e.cmdNew(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"first"})
			close(firstDone)
		}()
		<-old.closeStarted

		secondDone := make(chan struct{})
		go func() {
			e.cmdNew(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"latest"})
			close(secondDone)
		}()
		// Wait for the second reset to publish its session, while the first
		// teardown is still blocked. This avoids a real-time scheduling guess.
		synctest.Wait()
		if got := e.sessions.GetOrCreateActive(key).GetName(); got != "latest" {
			t.Fatalf("second /new did not publish latest session: %q", got)
		}
		close(old.releaseClose)
		<-firstDone
		<-secondDone
		if got := e.sessions.GetOrCreateActive(key).GetName(); got != "latest" {
			t.Fatalf("active session = %q, want latest", got)
		}
	})
}

func TestIssue2181_NilSnapshotDoesNotDeleteReplacement(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()
	key := "test:issue2181-nil"
	replacement := &interactiveState{agentSession: newControllableSession("replacement")}
	e.interactiveStates[key] = replacement
	e.cleanupInteractiveState(key, nil)
	if e.interactiveStates[key] != replacement {
		t.Fatal("cleanup with an absent-state snapshot removed a new agent")
	}
}
