package core

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestTaskStatusClosesTurnWithoutTerminalEvent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sendErr error
		idle    time.Duration
	}{
		{name: "send failure", sendErr: errors.New("prompt rejected before execution")},
		{name: "idle timeout", idle: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("task-status", &controllableAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.eventIdleTimeout = tc.idle
			const key, id = "test:task-status", "message"
			session := e.sessions.GetOrCreateActive(key)
			gen, ok := session.TryLock()
			if !ok {
				t.Fatal("could not lock test session")
			}
			defer session.Unlock(gen)
			state := &interactiveState{
				agentSession: newControllableSession("task-status"),
				platform:     p, currentTaskSessionKey: key,
				currentMessageID: id, busySession: session,
			}
			e.taskStatuses.Transition(key, id, TaskReceived)
			e.taskStatuses.Transition(key, id, TaskRunning)
			var sendDone <-chan error
			if tc.sendErr != nil {
				done := make(chan error, 1)
				done <- tc.sendErr
				sendDone = done
			}
			e.processInteractiveEvents(state, session, e.sessions, key, id, time.Now(), nil, sendDone, nil, gen)
			got, _ := e.taskStatuses.Get(key, id)
			if got.Phase != TaskFailed {
				t.Fatalf("turn without terminal event left phase %q, want failed", got.Phase)
			}
		})
	}
}

func TestTaskStatusStorePersistsMonotonicTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "task-status.json")
	store := NewTaskStatusStore(path)
	const sessionKey, messageID = "feishu:chat:person", "om_123"
	for _, phase := range []TaskPhase{TaskReceived, TaskRunning, TaskWaitingApproval, TaskRunning, TaskCompleted} {
		if !store.Transition(sessionKey, messageID, phase) {
			t.Fatalf("transition to %q rejected", phase)
		}
	}
	if store.Transition(sessionKey, messageID, TaskRunning) || store.Transition(sessionKey, messageID, TaskFailed) {
		t.Fatal("completed task was reopened")
	}
	reloaded := NewTaskStatusStore(path)
	got, ok := reloaded.Get(sessionKey, messageID)
	if !ok || got.Phase != TaskCompleted || got.UpdatedAt.IsZero() {
		t.Fatalf("reloaded status = %+v, found=%v", got, ok)
	}
	if _, ok := reloaded.Get("feishu:other", messageID); ok {
		t.Fatal("message ID leaked across sessions")
	}
	reloaded.Close()
	if reloaded.Transition(sessionKey, "late", TaskReceived) {
		t.Fatal("closed store accepted a late task")
	}
}

func TestTaskStatusTracksQueuedMessagesSeparately(t *testing.T) {
	env := newReceiptAckEnv(t, nil)
	const key = "test:receipt-user"
	assertPhase := func(id string, want TaskPhase) {
		env.t.Helper()
		env.waitFor("task phase", 3*time.Second, func() bool {
			got, ok := env.engine.taskStatuses.Get(key, id)
			return ok && got.Phase == want
		})
	}

	env.send("first", "first task", 1000)
	env.awaitStartup()
	assertPhase("first", TaskReceived)
	close(env.startup.release)
	env.awaitSendCount(1)
	assertPhase("first", TaskRunning)
	session := env.engine.sessions.GetOrCreateActive(key)

	env.send("second", "follow-up task", 2000)
	assertPhase("second", TaskReceived)
	env.startup.session.events <- Event{Type: EventResult, Content: "first answer", Done: true}
	env.awaitSendCount(2)
	assertPhase("first", TaskCompleted)
	assertPhase("second", TaskRunning)
	env.startup.session.events <- Event{Type: EventResult, Content: "second answer", Done: true}
	assertPhase("second", TaskCompleted)
	// TaskCompleted is recorded before processInteractiveEvents persists the
	// assistant turn. Wait for the foreground owner to finish rather than
	// letting TempDir cleanup race with its final sessions.Save().
	env.waitFor("queued turn idle", 3*time.Second, func() bool {
		return !session.Busy()
	})

	// A new process can read the same statuses after a platform reconnect.
	path := taskStatusPath(env.engine.sessions.StorePath())
	reloaded := NewTaskStatusStore(path)
	if got, ok := reloaded.Get(key, "second"); !ok || got.Phase != TaskCompleted {
		t.Fatalf("reloaded queued status = %+v, found=%v", got, ok)
	}
}

func TestTaskStatusStoreBoundsHistoryAndSeparatesProjects(t *testing.T) {
	dir := t.TempDir()
	if taskStatusPath(filepath.Join(dir, "one.json")) == taskStatusPath(filepath.Join(dir, "two.json")) {
		t.Fatal("project session stores share a task status file")
	}
	store := NewTaskStatusStore("")
	for i := range maxTaskStatusRecords + 1 {
		if !store.Transition("project", fmt.Sprint(i), TaskReceived) {
			t.Fatalf("failed to accept task %d", i)
		}
	}
	if _, ok := store.Get("project", "0"); ok {
		t.Fatal("oldest task was not pruned")
	}
	if _, ok := store.Get("project", fmt.Sprint(maxTaskStatusRecords)); !ok {
		t.Fatal("latest task was pruned")
	}
}

func TestTaskStatusStoreMarksInterruptedWorkUnknownAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	store := NewTaskStatusStore(path)
	store.Transition("chat", "in-flight", TaskReceived)
	store.Transition("chat", "in-flight", TaskRunning)
	store.Transition("chat", "done", TaskReceived)
	store.Transition("chat", "done", TaskRunning)
	store.Transition("chat", "done", TaskCompleted)
	store.Close()

	restarted := NewTaskStatusStore(path)
	if got, _ := restarted.Get("chat", "in-flight"); got.Phase != TaskUnknown {
		t.Fatalf("interrupted task status = %q, want unknown", got.Phase)
	}
	if got, _ := restarted.Get("chat", "done"); got.Phase != TaskCompleted {
		t.Fatalf("completed task status changed to %q", got.Phase)
	}
	if restarted.Transition("chat", "in-flight", TaskRunning) {
		t.Fatal("unknown task was automatically rerun")
	}
}
