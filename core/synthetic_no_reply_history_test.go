package core

import (
	"strings"
	"testing"
	"time"
)

func TestProcessInteractiveEvents_SyntheticNoReplySkipsHistory(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*interactiveState)
	}{
		{
			name:  "cancelled",
			setup: func(st *interactiveState) { st.turnCancelled = true },
		},
		{
			name:  "silentEmpty",
			setup: func(st *interactiveState) { st.silentEmpty = true },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			s := newControllableSession("synthetic-no-reply-" + tc.name)
			e := NewEngine("test", &controllableAgent{nextSession: s}, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })

			key := "test:synthetic-" + tc.name
			session := e.sessions.GetOrCreateActive(key)
			session.AddHistoryWithMsgID("user", "task", "u1")

			state := &interactiveState{
				agentSession: s,
				platform:     p,
				replyCtx:     "ctx",
			}
			tc.setup(state)
			s.events <- Event{Type: EventResult, Content: "", Done: true}

			done := make(chan struct{})
			go func() {
				e.processInteractiveEvents(state, session, e.sessions, key, "m1", time.Now(), nil, nil, "ctx", 0)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("turn did not complete")
			}

			if sent := p.getSent(); len(sent) != 0 {
				t.Fatalf("synthetic silent turn sent %v, want silence", sent)
			}
			history := session.GetHistory(10)
			if len(history) != 1 {
				t.Fatalf("history len = %d (%+v), want only user entry", len(history), history)
			}
			for _, h := range history {
				if h.Role == "assistant" && strings.TrimSpace(h.Content) == "NO_REPLY" {
					t.Fatalf("synthetic NO_REPLY persisted into history: %+v", h)
				}
			}
			state.mu.Lock()
			turnCancelled := state.turnCancelled
			state.mu.Unlock()
			if tc.name == "cancelled" && turnCancelled {
				t.Fatal("turnCancelled was not cleared after empty cancelled turn")
			}
		})
	}
}

func TestProcessInteractiveEvents_AgentEmittedNoReplyPersistsHistory(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	s := newControllableSession("genuine-no-reply")
	e := NewEngine("test", &controllableAgent{nextSession: s}, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	key := "test:genuine-no-reply"
	session := e.sessions.GetOrCreateActive(key)
	session.AddHistoryWithMsgID("user", "check quietly", "u1")

	state := &interactiveState{
		agentSession: s,
		platform:     p,
		replyCtx:     "ctx",
	}
	s.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}

	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m1", time.Now(), nil, nil, "ctx", 0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not complete")
	}

	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("genuine NO_REPLY leaked to platform: %v", sent)
	}
	history := session.GetHistory(10)
	if len(history) != 2 || history[1].Role != "assistant" || strings.TrimSpace(history[1].Content) != "NO_REPLY" {
		t.Fatalf("history = %+v, want user entry plus genuine assistant NO_REPLY", history)
	}
}
