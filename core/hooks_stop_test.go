package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCUJ_C4_StopCancelsSynchronousHook(t *testing.T) {
	t.Run("ordinary permission and session close", func(t *testing.T) {
		testStopCancelsSynchronousHook(t, false)
	})
	t.Run("managed permission and graceful turn stop", func(t *testing.T) {
		testStopCancelsSynchronousHook(t, true)
	})
}

func testStopCancelsSynchronousHook(t *testing.T, graceful bool) {
	t.Helper()
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	stopDelivered := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Consume the request so net/http can observe the client's disconnect.
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("X-Hook-Event") == string(HookEventSessionEnded) {
			stopDelivered <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		started <- struct{}{}
		select {
		case <-r.Context().Done():
			cancelled <- struct{}{}
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)

	platform := &cujReviewCardPlatform{cujPermissionCardPlatform: &cujPermissionCardPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
		cards:              make(chan *Card, 4),
	}}
	agent := &hookStopAgent{cujAgent: &cujAgent{}, graceful: graceful}
	engine := NewEngine("test", agent, []Platform{platform}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	registerCUJEngineCleanup(t, engine)
	if graceful {
		engine.SetPermissionReview([]string{"test:reviewer"}, 15*time.Second)
	}
	send := func(id int, content string) {
		engine.ReceiveMessage(platform, &Message{
			SessionKey: "test:tester", Platform: "test", UserID: "tester",
			MessageID: fmt.Sprintf("msg-%d", id), Content: content,
		})
	}
	engine.SetHooks(NewHookManager("test", []HookConfig{
		{Event: string(HookEventPermissionRequested), Type: "http", URL: server.URL, Async: boolPtr(false), Timeout: 15},
		{Event: string(HookEventSessionEnded), Type: "http", URL: server.URL, Async: boolPtr(false)},
	}, "", "", ""))
	agent.setNextSessionEvents([]Event{
		{Type: EventPermissionRequest, RequestID: "review", ToolName: "Read", ToolInput: "sample"},
	}, 0)

	send(1, "read example")
	awaitHookSignal(t, started, "permission hook did not start")
	send(2, "/stop")
	awaitHookSignal(t, cancelled, "/stop did not cancel the in-flight synchronous HTTP hook")
	awaitHookSignal(t, stopDelivered, "/stop did not deliver the session.ended hook")
	if graceful {
		select {
		case <-platform.cards:
			t.Fatal("managed approval card was delivered after its hook was cancelled")
		default:
		}
	}

	env := &cujEnv{t: t, engine: engine, plat: &platform.stubPlatformEngine}
	env.waitFor("stop acknowledgement", 3*time.Second, func() bool {
		return strings.Contains(strings.Join(platform.getSent(), "\n"), engine.i18n.T(MsgExecutionStopped))
	})

	send(3, "continue")
	env.waitFor("follow-up reply", 3*time.Second, func() bool { return env.sentContains("ok") })
	env.waitForSessionIdle(env.activeSession("test:tester"))
	agent.mu.Lock()
	starts := agent.nextID
	agent.mu.Unlock()
	if graceful && starts != 1 {
		t.Fatalf("graceful stop spawned %d sessions, want to reuse the original session", starts)
	}
}

type hookStopAgent struct {
	*cujAgent
	graceful bool
}

func (a *hookStopAgent) StartSession(ctx context.Context, sessionID string) (AgentSession, error) {
	session, err := a.cujAgent.StartSession(ctx, sessionID)
	if err != nil || !a.graceful {
		return session, err
	}
	return &hookStopSession{AgentSession: session}, nil
}

type hookStopSession struct {
	AgentSession
}

func (*hookStopSession) CancelTurn() error { return nil }

func awaitHookSignal(t *testing.T, ch <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal(message)
	}
}
