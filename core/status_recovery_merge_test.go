package core

import (
	"strings"
	"testing"
)

func TestStatusTextKeepsBusyRuntimeAndRecoveryHint(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:person"
	session := e.sessions.GetOrCreateActive(key)
	generation, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(generation)
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: &stubAgentSession{}, busySession: session,
		pendingMessages: []queuedMessage{{}, {}},
	}
	e.interactiveMu.Unlock()
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: "person", ReplyCtx: "ctx", Content: "/status"})
	replies := p.getSent()
	if len(replies) != 1 {
		t.Fatalf("status replies = %d, want exactly one", len(replies))
	}
	for _, want := range []string{"Current turn: running", "agent process: alive", "queued messages: 2", "Continue your task:", "/list", "/history"} {
		if !strings.Contains(replies[0], want) {
			t.Errorf("status omitted %q: %s", want, replies[0])
		}
	}
	if strings.Index(replies[0], "Current turn: running") > strings.Index(replies[0], "Continue your task:") {
		t.Error("recovery hint must follow the runtime line")
	}
}
