package core

import (
	"testing"
)

// Regression: a model switch that arrives over the management API (panel,
// scripts, quota hooks) only updated the in-memory selection and the
// persisted config. A live agent process keeps the --model it was spawned
// with, so without a teardown the switch silently did not apply until some
// unrelated restart: the hook switched the model, the next message still ran
// the old one, until a manual /model tore the session down.
func TestResetActiveSessionsForModelSwitch_TearsDownLiveSessions(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("sw1")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p}
	e.interactiveMu.Unlock()

	if n := e.ResetActiveSessionsForModelSwitch(); n != 1 {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = %d, want 1", n)
	}

	e.interactiveMu.Lock()
	_, stillThere := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if stillThere {
		t.Fatal("interactive state survived the model-switch reset; the live process would keep serving the old model")
	}
}

func TestResetActiveSessionsForModelSwitch_NoActiveSessions(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	if n := e.ResetActiveSessionsForModelSwitch(); n != 0 {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = %d, want 0", n)
	}
}
