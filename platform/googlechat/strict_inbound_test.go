package googlechat

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictChatTransport func(*http.Request) (*http.Response, error)

func (f strictChatTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type strictChatAgent struct {
	sent    chan string
	started chan struct{}
}

func (*strictChatAgent) Name() string { return "strict-googlechat-test" }
func (a *strictChatAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictChatSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictChatAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictChatAgent) Stop() error { return nil }

type strictChatSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictChatSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictChatSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictChatSession) Events() <-chan core.Event                           { return s.events }
func (*strictChatSession) CurrentSessionID() string                              { return "strict-googlechat-test" }
func (*strictChatSession) Alive() bool                                           { return true }
func (*strictChatSession) Close() error                                          { return nil }

func strictChatHarness(t *testing.T, store, scope string) (*Platform, *core.Engine, *strictChatAgent) {
	t.Helper()
	p := newTestPlatform("users/123", scope)
	p.strictInbound = true
	p.botClient = &http.Client{Transport: strictChatTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	agent := &strictChatAgent{sent: make(chan string, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-googlechat", agent, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictChatIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, agent
}

func waitStrictChatIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		busy := false
		for _, session := range e.GetSessions().AllSessions() {
			busy = busy || session.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Google Chat turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func sendStrictChat(t *testing.T, p *Platform, id, actor, createTime string) *fakeAckMsg {
	t.Helper()
	data := humanMessage("do work", "do work")
	data["name"] = id
	data["createTime"] = createTime
	data["sender"] = map[string]any{"name": actor, "displayName": actor, "type": "HUMAN"}
	ack := &fakeAckMsg{}
	p.dispatchMessage(ack, messageEvent(t, data))
	if !ack.acked || ack.nacked {
		t.Fatalf("Pub/Sub ack state = ack:%v nack:%v", ack.acked, ack.nacked)
	}
	return ack
}

func expectStrictChatSend(t *testing.T, agent *strictChatAgent, want string) {
	t.Helper()
	select {
	case got := <-agent.sent:
		if got != want {
			t.Fatalf("Agent.Send ID = %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", want)
	}
}

func expectNoStrictChatSend(t *testing.T, agent *strictChatAgent) {
	t.Helper()
	select {
	case got := <-agent.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictGoogleChatInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, agent := strictChatHarness(t, store, "user")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sendStrictChat(t, p, "spaces/AAA/messages/first", "users/123", now)
	expectStrictChatSend(t, agent, "spaces/AAA/messages/first")
	sendStrictChat(t, p, "spaces/AAA/messages/old", "users/123", time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano))
	sendStrictChat(t, p, "spaces/AAA/messages/no-time", "users/123", "")
	sendStrictChat(t, p, "spaces/AAA/messages/blocked", "users/other", now)
	sendStrictChat(t, p, "", "users/123", now)
	expectNoStrictChatSend(t, agent)
	waitStrictChatIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, nextAgent := strictChatHarness(t, store, "user")
	sendStrictChat(t, restarted, "spaces/AAA/messages/first", "users/123", now)
	expectNoStrictChatSend(t, nextAgent)
	sendStrictChat(t, restarted, "spaces/AAA/messages/second", "users/123", time.Now().UTC().Format(time.RFC3339Nano))
	expectStrictChatSend(t, nextAgent, "spaces/AAA/messages/second")
}

func TestStrictGoogleChatClaimWriteFailureDoesNotDispatch(t *testing.T) {
	dir := t.TempDir()
	p, _, agent := strictChatHarness(t, filepath.Join(dir, "sessions.json"), "user")
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	sendStrictChat(t, p, "spaces/AAA/messages/disk-failure", "users/123", time.Now().UTC().Format(time.RFC3339Nano))
	expectNoStrictChatSend(t, agent)
	select {
	case <-agent.started:
		t.Fatal("failed claim started an Agent session")
	default:
	}
}

func TestStrictGoogleChatSessionActorPolicy(t *testing.T) {
	p := newTestPlatform("users/123", "user")
	p.strictInbound = true
	if p.SessionActorAllowed("googlechat:spaces/AAA:users/123", "users/other") ||
		!p.SessionActorAllowed("googlechat:spaces/AAA:users/123", "users/123") ||
		p.SessionIsShared("googlechat:spaces/AAA:users/123") {
		t.Fatal("user-scoped actor policy failed")
	}
	if !p.SessionIsShared("googlechat:spaces/AAA") ||
		!p.SessionIsShared("googlechat:spaces/AAA:t:spaces/AAA/threads/TTT") ||
		p.SessionActorAllowed("googlechat:spaces/AAA", "users/other") ||
		!p.SessionActorAllowed("googlechat:spaces/AAA", "users/123") {
		t.Fatal("shared scope actor policy failed")
	}
}

func TestGoogleChatStrictModeDefaultOff(t *testing.T) {
	if newTestPlatform("*", "space").RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound admission changed the default")
	}
}
