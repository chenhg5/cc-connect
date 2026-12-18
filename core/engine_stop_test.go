package core

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// blockingSendPlatform blocks the turn's final reply until the test releases
// it. The engine's Stop must not return while that turn goroutine is still
// running (and persisting session state).
type blockingSendPlatform struct {
	stubPlatformEngine
	sendStarted chan struct{}
	release     chan struct{}
	once        sync.Once
}

func newBlockingSendPlatform() *blockingSendPlatform {
	return &blockingSendPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
		sendStarted:        make(chan struct{}),
		release:            make(chan struct{}),
	}
}

func (p *blockingSendPlatform) Send(ctx context.Context, replyCtx any, content string) error {
	p.once.Do(func() { close(p.sendStarted) })
	<-p.release
	return p.stubPlatformEngine.Send(ctx, replyCtx, content)
}

// TestEngineStopWaitsForInFlightTurn locks down the shutdown ordering that
// made TestTaskStatusTracksQueuedMessagesSeparately flaky: the turn goroutine
// persists session history after the task-status phase flips to completed, so
// Stop returning early let t.TempDir() cleanup race sessions.Save().
func TestEngineStopWaitsForInFlightTurn(t *testing.T) {
	p := newBlockingSendPlatform()
	sess := newQueuingSession("stop-wait")
	e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p},
		filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)

	const key = "test:stop-wait"
	e.ReceiveMessage(p, &Message{
		SessionKey: key, Platform: p.Name(), UserID: "user",
		MessageID: "m1", Content: "hello", ReplyCtx: "ctx",
	})

	// Wait until the prompt reached the agent before completing the turn.
	deadline := time.Now().Add(3 * time.Second)
	for {
		sess.sendMu.Lock()
		sends := len(sess.sendCalls)
		sess.sendMu.Unlock()
		if sends >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent Send was not reached")
		}
		time.Sleep(time.Millisecond)
	}

	// The final reply blocks inside the turn goroutine.
	sess.events <- Event{Type: EventResult, Content: "answer", Done: true}
	select {
	case <-p.sendStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not reach the final reply")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- e.Stop() }()

	select {
	case err := <-stopDone:
		t.Fatalf("Engine.Stop returned while a turn was still in flight: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(p.release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Engine.Stop returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Engine.Stop did not return after the turn finished")
	}
}

// TestEngineStopRejectsLateTurnAdmission verifies the other half of the
// lifecycle: once Stop has closed admission, a synchronous caller that managed
// to take the busy lock before shutdown must be rejected and must not leave the
// session locked or persist anything.
func TestEngineStopRejectsLateTurnAdmission(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("stop-late")
	e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p}, "", LangEnglish)

	if err := e.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	session := e.sessions.GetOrCreateActive("test:late")
	lockGen, locked := session.TryLock()
	if !locked {
		t.Fatal("could not lock session")
	}
	e.processInteractiveMessage(p, &Message{
		SessionKey: "test:late", Platform: p.Name(), Content: "late", ReplyCtx: "ctx",
	}, session, lockGen)

	if session.Busy() {
		t.Fatal("turn admitted after Stop left the session locked")
	}
	sess.sendMu.Lock()
	sends := len(sess.sendCalls)
	sess.sendMu.Unlock()
	if sends != 0 {
		t.Fatalf("turn admitted after Stop sent %d prompts, want 0", sends)
	}
}

// TestEngineStopUnblocksPendingPermission covers the wait a turn cannot cancel
// by itself: the event loop parked on <-pending.Resolved. Stop must resolve it
// (and close the stop signal) or the turn wait would deadlock.
func TestEngineStopUnblocksPendingPermission(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("stop-perm")
	e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p}, "", LangEnglish)

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:perm", Platform: p.Name(), UserID: "user",
		MessageID: "m1", Content: "needs approval", ReplyCtx: "ctx",
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		sess.sendMu.Lock()
		sends := len(sess.sendCalls)
		sess.sendMu.Unlock()
		if sends >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent Send was not reached")
		}
		time.Sleep(time.Millisecond)
	}

	sess.events <- Event{Type: EventPermissionRequest, RequestID: "req-1", ToolName: "Bash", ToolInput: "echo hi"}
	deadline = time.Now().Add(3 * time.Second)
	for {
		e.interactiveMu.Lock()
		state := e.interactiveStates["test:perm"]
		e.interactiveMu.Unlock()
		if state != nil {
			state.mu.Lock()
			pending := state.pending
			state.mu.Unlock()
			if pending != nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("permission request was not registered")
		}
		time.Sleep(time.Millisecond)
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- e.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Engine.Stop hung on a pending permission")
	}
}
