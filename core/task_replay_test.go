package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusRemainsAvailableWhenReplayLedgerCannotLoad(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.WriteFile(replayStorePath(storePath), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, storePath, LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:user"
	e.ReceiveMessage(p, &Message{SessionKey: key, Platform: "test", UserID: "user", MessageID: "new-task", Content: "start work", ReplyCtx: "ctx"})
	if sent := strings.Join(p.getSent(), "\n"); !strings.Contains(sent, "could not safely record") {
		t.Fatalf("new work was not rejected: %s", sent)
	}
	p.clearSent()
	e.ReceiveMessage(p, &Message{SessionKey: key, Platform: "test", UserID: "user", MessageID: "status-query", Content: "/status", ReplyCtx: "ctx"})
	if sent := strings.Join(p.getSent(), "\n"); sent == "" || strings.Contains(sent, "could not safely record") {
		t.Fatalf("read-only status unavailable after ledger failure: %s", sent)
	}
}

func TestAcceptedMessageIsNotRerunAfterEngineRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	const key, msgID = "test:user", "provider-delivery-1"
	message := func() *Message {
		return &Message{SessionKey: key, Platform: "test", UserID: "user", MessageID: msgID, Content: "run once", ReplyCtx: "ctx"}
	}
	firstPlatform := &stubPlatformEngine{n: "test"}
	firstAgent := &cujAgent{}
	first := NewEngine("test", firstAgent, []Platform{firstPlatform}, storePath, LangEnglish)
	first.ReceiveMessage(firstPlatform, message())
	deadline := time.Now().Add(3 * time.Second)
	completed := false
	for time.Now().Before(deadline) {
		status, ok := first.taskStatuses.Get(key, msgID)
		if ok && status.Phase == TaskCompleted && !first.sessions.GetOrCreateActive(key).Busy() {
			completed = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, ok := first.taskStatuses.Get(key, msgID); !completed {
		t.Fatalf("first delivery did not complete: %+v, found=%v", status, ok)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}

	secondPlatform := &stubPlatformEngine{n: "test"}
	secondAgent := &cujAgent{}
	second := NewEngine("test", secondAgent, []Platform{secondPlatform}, storePath, LangEnglish)
	t.Cleanup(func() { _ = second.Stop() })
	second.ReceiveMessage(secondPlatform, message())
	secondAgent.mu.Lock()
	started := len(secondAgent.sessions)
	secondAgent.mu.Unlock()
	if started != 0 || len(secondPlatform.getSent()) != 0 {
		t.Fatalf("replayed delivery started %d agent sessions and sent %d replies", started, len(secondPlatform.getSent()))
	}
}

func TestReplayNamespaceSurvivesSharedSessionModeChange(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	firstKey := "telegram:1234:77"
	firstPlatform := &stubPlatformEngine{n: "telegram"}
	firstAgent := &cujAgent{}
	first := NewEngine("test", firstAgent, []Platform{firstPlatform}, storePath, LangEnglish)
	first.ReceiveMessage(firstPlatform, &Message{
		SessionKey: firstKey, Platform: "telegram", ChannelKey: "1234",
		UserID: "77", MessageID: "42", Content: "run once", ReplyCtx: "ctx",
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, ok := first.taskStatuses.Get(firstKey, "42")
		if ok && status.Phase == TaskCompleted && !first.sessions.GetOrCreateActive(firstKey).Busy() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("initial turn did not finish: %+v, found=%v", status, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}

	secondPlatform := &stubPlatformEngine{n: "telegram"}
	secondAgent := &cujAgent{}
	second := NewEngine("test", secondAgent, []Platform{secondPlatform}, storePath, LangEnglish)
	t.Cleanup(func() { _ = second.Stop() })
	second.ReceiveMessage(secondPlatform, &Message{
		SessionKey: "telegram:1234", Platform: "telegram", ChannelKey: "1234",
		UserID: "77", MessageID: "42", Content: "run once", ReplyCtx: "ctx",
	})
	secondAgent.mu.Lock()
	started := len(secondAgent.sessions)
	secondAgent.mu.Unlock()
	if started != 0 || len(secondPlatform.getSent()) != 0 {
		t.Fatalf("mode-switch replay started %d sessions and sent %d replies", started, len(secondPlatform.getSent()))
	}
}

func TestPersistedTaskIsNotRerunAfterRestart(t *testing.T) {
	for _, phase := range []TaskPhase{TaskCompleted, TaskUnknown} {
		t.Run(string(phase), func(t *testing.T) {
			storePath := filepath.Join(t.TempDir(), "sessions.json")
			statuses := NewTaskStatusStore(taskStatusPath(storePath))
			const key, msgID = "feishu:chat:user", "om_replayed"
			statuses.Transition(key, msgID, TaskReceived)
			statuses.Transition(key, msgID, TaskRunning)
			if phase == TaskCompleted {
				statuses.Transition(key, msgID, TaskCompleted)
			}
			statuses.Close()

			p := &stubPlatformEngine{n: "feishu"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, storePath, LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			session := e.sessions.GetOrCreateActive(key)
			e.handleMessage(p, &Message{SessionKey: key, Platform: "feishu", MessageID: msgID, Content: "run only once", ReplyCtx: "ctx"})
			if session.Busy() {
				t.Fatal("replayed message acquired a turn lock after restart")
			}
			if got, _ := e.taskStatuses.Get(key, msgID); got.Phase != phase {
				t.Fatalf("replayed task phase = %q, want %q", got.Phase, phase)
			}
		})
	}
}

func TestDuplicateQueuedMessageIsNotEnqueuedTwice(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	const key, msgID = "feishu:chat:user", "om_queued"
	session := e.sessions.GetOrCreateActive(key)
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("failed to lock session")
	}
	defer session.Unlock(gen)
	state := &interactiveState{platform: p, busySession: session}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	msg := &Message{SessionKey: key, Platform: "feishu", MessageID: msgID, Content: "queued", ReplyCtx: "ctx"}
	if !e.queueMessageForBusySession(p, msg, key) {
		t.Fatal("queue path rejected the first message")
	}
	if !e.queueMessageForBusySession(p, msg, key) {
		t.Fatal("queue path rejected a duplicate instead of handling it")
	}
	state.mu.Lock()
	queued := len(state.pendingMessages)
	state.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queued messages = %d, want one", queued)
	}
}
