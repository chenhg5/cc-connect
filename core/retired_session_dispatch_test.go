package core

import (
	"context"
	"testing"
)

func TestRetiredSessionDispatchDoesNotStartAgent(t *testing.T) {
	for _, command := range []string{"new", "cancel"} {
		t.Run(command, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			starts := 0
			agent := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
				starts++
				return newResultAgentSession("unexpected"), nil
			}}
			e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
			defer e.cancel()
			key := "test:retired-dispatch"
			old := e.sessions.GetOrCreateActive(key)
			msg := &Message{SessionKey: key, Platform: p.Name(), Content: "before reset", ReplyCtx: "ctx"}
			switch command {
			case "new":
				e.cmdNew(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, nil)
			case "cancel":
				e.cmdCancel(p, &Message{SessionKey: key, ReplyCtx: "ctx"})
			}
			if old.ID == e.sessions.ActiveSessionID(key) {
				t.Fatal("reset did not retire the old session")
			}
			lockGen, locked := old.TryLock()
			if !locked {
				t.Fatal("old session unexpectedly busy")
			}
			beforeReplies := len(p.getSent())
			e.processInteractiveMessageWith(p, msg, old, agent, e.sessions, key, "", key, key, lockGen)
			if old.HistoryLen() != 0 {
				t.Fatal("discarded turn left an unanswered user entry in old history")
			}
			if sent := p.getSent()[beforeReplies:]; len(sent) != 1 || sent[0] != e.i18n.T(MsgMessageDiscardedBySessionReset) {
				t.Fatalf("discarded turn replies = %v, want one reset notice", sent)
			}
			if starts != 0 {
				t.Fatalf("retired session started %d agent process(es)", starts)
			}
			e.interactiveMu.Lock()
			state := e.interactiveStates[key]
			e.interactiveMu.Unlock()
			if state != nil && state.busySession == old && state.agentSession != nil {
				t.Fatal("retired session installed a live interactive process")
			}
		})
	}
}
