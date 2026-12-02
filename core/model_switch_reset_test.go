package core

import (
	"slices"
	"testing"
	"time"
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

	n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x")
	if n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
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
	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 0 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (0, true)", n, completed)
	}
}

// The teardown deletes the map entry only for the state it actually
// observed. A spawn that slips in between the close barrier finishing and
// the delete installs a fresh session for the same key; that replacement
// must survive the reset, otherwise the engine would orphan a live agent
// process it no longer tracks (and the next message would spawn yet another
// process on top of it).
func TestResetActiveSessionsForModelSwitch_ReplacementSurvivesCloseWindow(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"

	old := newBlockingCloseSession("old-proc")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: old, platform: p}
	e.interactiveMu.Unlock()

	resetDone := make(chan int, 1)
	go func() {
		n, _ := e.ResetActiveSessionsForModelSwitch("gpt-x")
		resetDone <- n
	}()

	// Wait until the teardown is inside the close barrier.
	select {
	case <-old.closeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("teardown never reached the session close")
	}

	// A concurrent spawn installs a fresh state for the same key while the
	// old session is still closing.
	replacement := &interactiveState{agentSession: newQueuingSession("new-proc"), platform: p}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = replacement
	e.interactiveMu.Unlock()

	close(old.releaseClose) // let the old session finish closing
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("reset did not finish after the blocked close was released")
	}

	e.interactiveMu.Lock()
	current := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if current != replacement {
		t.Fatal("reset deleted a state it did not observe: the replacement session would be orphaned")
	}
}

// A turn that is running when the switch arrives is cut short mid-stream.
// The chat whose turn was interrupted must be told why (naming the new
// model) instead of watching the answer die in silence — /stop answers the
// equivalent case with MsgExecutionStopped.
func TestResetActiveSessionsForModelSwitch_TellsBusyChatAboutInterruption(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("could not lock session")
	}
	defer session.Unlock(lockGen)

	sess := newQueuingSession("busy1")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx", busySession: session}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	want := e.i18n.Tf(MsgModelSwitchInterrupted, "gpt-x")
	if !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want interruption notice %q", p.getSent(), want)
	}
}

// An idle session (no turn in flight) is torn down silently: the next
// message simply respawns with the new model, and an interruption notice
// would be noise.
func TestResetActiveSessionsForModelSwitch_IdleSessionGetsNoNotice(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("idle1")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	want := e.i18n.Tf(MsgModelSwitchInterrupted, "gpt-x")
	if slices.Contains(p.getSent(), want) {
		t.Fatalf("idle session got the interruption notice anyway: %q", p.getSent())
	}
}

// Regression for the reviewer-reported P1: a live session that is idle
// between turns still has busySession installed on its interactive state
// (it is assigned when the state is created and not cleared when the turn
// ends). busySession != nil therefore does not mean a turn is running — the
// in-flight signal is the session's busy lock. Without the Busy() check the
// reset told every idle chat that the task in progress was interrupted: a
// claim that is false and reads as lost work.
func TestResetActiveSessionsForModelSwitch_LiveIdleWithBusySessionGetsNoNotice(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"

	// Production shape: the state carries the session in busySession, but
	// the busy lock was never taken (no turn is running right now).
	session := e.sessions.GetOrCreateActive(key)
	sess := newQueuingSession("idle-installed")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx", busySession: session}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	want := e.i18n.Tf(MsgModelSwitchInterrupted, "gpt-x")
	if slices.Contains(p.getSent(), want) {
		t.Fatalf("idle session with an installed busySession got the interruption notice anyway: %q", p.getSent())
	}

	// The notice is skipped, but the teardown itself must still happen so
	// the switch actually applies on the next message.
	e.interactiveMu.Lock()
	_, stillThere := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if stillThere {
		t.Fatal("interactive state survived the model-switch reset")
	}
}
