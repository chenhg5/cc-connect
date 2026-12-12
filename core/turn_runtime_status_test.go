package core

import (
	"strings"
	"testing"
)

func TestCmdStatusShowsLiveTurnAndQueueWithoutClaimingHealth(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	const key = "test:person"
	session := e.sessions.GetOrCreateActive(key)
	if got := e.turnRuntimeStatus(key, session); got != "" {
		t.Fatalf("idle turn status = %q, want no runtime line", got)
	}
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(gen)
	state := &interactiveState{
		agentSession:    &stubAgentSession{},
		busySession:     session,
		pendingMessages: []queuedMessage{{}, {}},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	msg := &Message{SessionKey: key, ReplyCtx: "ctx", UserID: "person"}
	e.cmdStatus(p, msg)
	got := strings.Join(p.getSent(), "\n")
	if !strings.Contains(got, "Current turn: running") || !strings.Contains(got, "agent process: alive") || !strings.Contains(got, "queued messages: 2") {
		t.Fatalf("status omitted runtime state: %q", got)
	}
	card := e.renderStatusCard(key, "person")
	if text := card.RenderText(); !strings.Contains(text, "queued messages: 2") {
		t.Fatalf("card status omitted runtime state: %q", text)
	}

	// A dead process holding the lock must be reported as exited, even
	// though the session itself still says busy.
	state.mu.Lock()
	state.agentSession = &controllableAgentSession{alive: false}
	state.mu.Unlock()
	if line := e.turnRuntimeStatus(key, session); !strings.Contains(line, "agent process: exited") {
		t.Fatalf("dead agent reported as healthy: %q", line)
	}
}

func TestTurnRuntimeStatusDoesNotUseOtherSessionState(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangChinese)
	const key = "test:person"
	session := e.sessions.GetOrCreateActive(key)
	other := e.sessions.GetOrCreateActive("test:other")
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(gen)
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{busySession: other, agentSession: &stubAgentSession{}, pendingMessages: []queuedMessage{{}}}
	e.interactiveMu.Unlock()
	line := e.turnRuntimeStatus(key, session)
	if !strings.Contains(line, "Agent 进程：未知") || !strings.Contains(line, "排队消息：0") {
		t.Fatalf("status borrowed another session's agent or queue: %q", line)
	}
}
