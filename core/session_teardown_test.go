package core

import (
	"testing"
	"time"
)

// Regression coverage for the close/spawn race guard added alongside the
// bounded-teardown fix.
//
// The bug these guard against: /stop starts an asynchronous teardown, and a
// message arriving moments later used to spawn a new agent process straight
// away. Two live processes then shared one agent session ID, reading and
// writing the same transcript and acting on it independently.
//
// beginSessionClose/awaitSessionClose serialise that, and markUnsafeResume
// records the case where the previous process could not be confirmed dead —
// there, losing conversation history is strictly better than two agents
// fighting over one transcript.

func TestAwaitSessionCloseBlocksUntilTeardownFinishes(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()

	const key = "test:chat-1:user-1"
	finish := e.beginSessionClose(key)

	returned := make(chan bool, 1)
	go func() { returned <- e.awaitSessionClose(key) }()

	select {
	case <-returned:
		t.Fatal("awaitSessionClose returned while a teardown was still in flight; " +
			"a spawn here would start a second process on the same agent session")
	case <-time.After(50 * time.Millisecond):
	}

	finish()

	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("awaitSessionClose reported an unclean wait after a normal teardown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("awaitSessionClose did not return after the teardown finished")
	}
}

func TestAwaitSessionCloseReturnsImmediatelyWhenNoTeardown(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()

	returned := make(chan bool, 1)
	go func() { returned <- e.awaitSessionClose("test:chat-2:user-2") }()

	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("awaitSessionClose reported an unclean wait with no teardown registered")
		}
	case <-time.After(time.Second):
		t.Fatal("awaitSessionClose blocked even though no teardown was registered")
	}
}

// Overlapping teardowns share one barrier; the first one finishing must not
// release a waiter while the second is still running.
func TestOverlappingTeardownKeepsSpawnBlocked(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()

	const key = "test:chat-3:user-3"
	finishFirst := e.beginSessionClose(key)
	finishSecond := e.beginSessionClose(key)

	returned := make(chan bool, 1)
	go func() { returned <- e.awaitSessionClose(key) }()

	finishFirst()

	select {
	case <-returned:
		t.Fatal("awaitSessionClose returned once the first teardown finished, " +
			"but an overlapping teardown was still running")
	case <-time.After(50 * time.Millisecond):
	}

	finishSecond()

	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("awaitSessionClose reported an unclean wait after both teardowns finished")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("awaitSessionClose did not return after the overlapping teardown finished")
	}
}

func TestCmdCancelRepliesBeforeCloseAndKeepsSpawnBarrier(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()
	p := &stubPlatformEngine{n: "test"}
	const key = "test:cancel-close-barrier"
	old := newBlockingCloseSession("old-agent")
	defer func() {
		select {
		case <-old.releaseClose:
		default:
			close(old.releaseClose)
		}
	}()
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: old, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	commandDone := make(chan struct{})
	go func() {
		e.cmdCancel(p, &Message{SessionKey: key, ReplyCtx: "ctx"})
		close(commandDone)
	}()
	select {
	case <-old.closeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("old process Close did not start")
	}
	select {
	case <-commandDone:
	case <-time.After(2 * time.Second):
		t.Fatal("/cancel waited for blocked Close before replying")
	}
	if got := p.getSent(); len(got) == 0 || got[len(got)-1] != e.i18n.T(MsgSessionCancelled) {
		t.Fatalf("/cancel reply = %v", got)
	}

	barrierDone := make(chan bool, 1)
	go func() { barrierDone <- e.awaitSessionClose(key) }()
	select {
	case <-barrierDone:
		t.Fatal("new session could start while old Close is blocked")
	case <-time.After(50 * time.Millisecond):
	}
	close(old.releaseClose)
	select {
	case clean := <-barrierDone:
		if !clean {
			t.Fatal("close barrier reported an unclean wait")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("close barrier remained after old process exited")
	}
}

func TestUnsafeResumeIsConsumedExactlyOnce(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()

	const key = "test:chat-4:user-4"
	if e.consumeUnsafeResume(key, "conv-a") {
		t.Fatal("a session key with no failed teardown must not be flagged unsafe to resume")
	}

	e.markUnsafeResume(key, newControllableSession("conv-a"))
	if e.consumeUnsafeResume(key, "conv-b") {
		t.Fatal("the mark belongs to the agent session whose teardown failed; " +
			"another conversation of the same key must still resume")
	}
	if !e.consumeUnsafeResume(key, "conv-a") {
		t.Fatal("after an unconfirmed teardown the next spawn must start a fresh agent " +
			"session instead of resuming the one that may still be live")
	}
	if e.consumeUnsafeResume(key, "conv-a") {
		t.Fatal("the unsafe-resume flag must be cleared once consumed; " +
			"leaving it set would discard conversation history on every later spawn")
	}
}

// A session that never reported an ID has nothing to resume: its mark never
// matches a spawn, and /new takes it once to report the unconfirmed close.
func TestUnsafeResumeWithoutAgentSessionID(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()

	const key = "test:chat-6:user-6"
	e.markUnsafeResume(key, newControllableSession(""))
	if e.consumeUnsafeResume(key, "") || e.consumeUnsafeResume(key, "conv-a") {
		t.Fatal("a mark without an agent session ID must not refuse any resume")
	}
	if !e.takeUnsafeClose(key, "") {
		t.Fatal("/new must still see the unconfirmed close of a session without an ID")
	}
	if e.takeUnsafeClose(key, "") {
		t.Fatal("a mark without an ID must be cleared once /new has reported it")
	}

	e.markUnsafeResume(key, newControllableSession("conv-a"))
	if !e.takeUnsafeClose(key, "conv-a") || !e.consumeUnsafeResume(key, "conv-a") {
		t.Fatal("/new must report a mark with an ID without clearing it for a later resume")
	}
}

// A wedged teardown must not outlive the engine: shutdown has to unblock the
// waiter, and the wait must be reported as unclean so the caller does not
// resume the agent session it never confirmed dead.
func TestAwaitSessionCloseGivesUpWhenEngineStops(t *testing.T) {
	e := newTestEngine()

	const key = "test:chat-5:user-5"
	e.beginSessionClose(key) // deliberately never finished

	returned := make(chan bool, 1)
	go func() { returned <- e.awaitSessionClose(key) }()

	e.cancel()

	select {
	case ok := <-returned:
		if ok {
			t.Fatal("awaitSessionClose reported a clean wait even though the engine " +
				"shut down with the teardown still in flight")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("awaitSessionClose ignored engine shutdown and kept waiting")
	}
}

// Sessions without a key (no interactive state) must not deadlock the guard.
func TestSessionCloseGuardIgnoresEmptyKey(t *testing.T) {
	e := newTestEngine()
	defer e.cancel()

	e.beginSessionClose("")() // must be a no-op, not a registration
	if !e.awaitSessionClose("") {
		t.Fatal("awaitSessionClose must not block on an empty session key")
	}
	e.markUnsafeResume("", newControllableSession("conv-a"))
	if e.consumeUnsafeResume("", "conv-a") {
		t.Fatal("an empty session key must never be flagged unsafe to resume")
	}
}
