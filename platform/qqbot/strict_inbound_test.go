package qqbot

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictQQBotAgent struct{ sent chan string }

func (*strictQQBotAgent) Name() string { return "strict-qqbot-test" }
func (a *strictQQBotAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictQQBotSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictQQBotAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictQQBotAgent) Stop() error { return nil }

type strictQQBotSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictQQBotSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictQQBotSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictQQBotSession) Events() <-chan core.Event                           { return s.events }
func (*strictQQBotSession) CurrentSessionID() string                              { return "strict-qqbot-test" }
func (*strictQQBotSession) Alive() bool                                           { return true }
func (*strictQQBotSession) Close() error                                          { return nil }

func strictQQBotHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictQQBotAgent) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	t.Cleanup(server.Close)
	previous := apiBaseSandbox
	apiBaseSandbox = server.URL
	t.Cleanup(func() { apiBaseSandbox = previous })
	created, err := New(map[string]any{"app_id": "test-app", "app_secret": "test-secret", "sandbox": true, "allow_from": "alice", "strict_inbound_admission": true})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.token, p.tokenExpiry = "test-token", time.Now().Add(time.Hour)
	p.messageCachePath = filepath.Join(filepath.Dir(store), "qqbot-cache.json")
	a := &strictQQBotAgent{sent: make(chan string, 16)}
	e := core.NewEngine("strict-qqbot", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictQQBotIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}
func waitStrictQQBotIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		busy := false
		for _, s := range e.GetSessions().AllSessions() {
			busy = busy || s.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("QQBot turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictQQBotC2C(id, actor, timestamp string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"id": id, "content": "do work", "timestamp": timestamp, "author": map[string]string{"user_openid": actor}})
	return raw
}
func strictQQBotGroup(id, actor, timestamp string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"id": id, "group_openid": "group-1", "content": "do group work", "timestamp": timestamp, "author": map[string]string{"member_openid": actor}})
	return raw
}
func expectStrictQQBotSend(t *testing.T, a *strictQQBotAgent, id string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != id {
			t.Fatalf("Agent.Send ID=%q want %q", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", id)
	}
}
func expectNoStrictQQBotSend(t *testing.T, a *strictQQBotAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictQQBotC2CReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictQQBotHarness(t, store)
	now := time.Now().UTC().Format(time.RFC3339)
	p.handleC2CMessage(strictQQBotC2C("first", "alice", now))
	expectStrictQQBotSend(t, a, "first")
	waitStrictQQBotIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next := strictQQBotHarness(t, store)
	restarted.handleC2CMessage(strictQQBotC2C("first", "alice", now))
	expectNoStrictQQBotSend(t, next)
	restarted.handleC2CMessage(strictQQBotC2C("second", "alice", time.Now().UTC().Format(time.RFC3339)))
	expectStrictQQBotSend(t, next, "second")
}
func TestStrictQQBotOldInvalidAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictQQBotHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleC2CMessage(strictQQBotC2C("old", "alice", core.StartTime.Add(-time.Minute).UTC().Format(time.RFC3339)))
	p.handleC2CMessage(strictQQBotC2C("missing", "alice", ""))
	p.handleGroupMessageEvent(strictQQBotGroup("group-old", "alice", core.StartTime.Add(-time.Minute).UTC().Format(time.RFC3339)), true)
	p.handleGroupMessageEvent(strictQQBotGroup("group-missing", "alice", ""), true)
	p.handleC2CMessage(strictQQBotC2C("blocked", "bob", time.Now().UTC().Format(time.RFC3339)))
	expectNoStrictQQBotSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected delivery reached claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
		t.Fatal(err)
	}
	p.handleC2CMessage(strictQQBotC2C("disk-fail", "alice", time.Now().UTC().Format(time.RFC3339)))
	expectNoStrictQQBotSend(t, a)
	if _, err := os.Stat(p.messageCachePath); !os.IsNotExist(err) {
		t.Fatalf("claim failure wrote quote cache: %v", err)
	}
}
func TestStrictQQBotGroupAndCallback(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictQQBotHarness(t, store)
	p.handleGroupMessageEvent(strictQQBotGroup("group", "alice", time.Now().UTC().Format(time.RFC3339)), true)
	expectStrictQQBotSend(t, a, "group")
	waitStrictQQBotIdle(t, e)
	before, err := os.ReadFile(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json"))
	if err != nil {
		t.Fatal(err)
	}
	callback, _ := json.Marshal(map[string]any{"id": "click-1", "chat_type": 2, "user_openid": "alice", "data": map[string]any{"resolved": map[string]any{"button_data": "perm:deny:qqbot:alice"}}})
	p.handleInteractionCreate(callback)
	after, err := os.ReadFile(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json"))
	if err != nil || bytes.Equal(before, after) {
		t.Fatalf("trusted timestamp-free click was not claimed: %v", err)
	}
	wrongActor, _ := json.Marshal(map[string]any{"id": "click-wrong-actor", "chat_type": 2, "user_openid": "bob", "data": map[string]any{"resolved": map[string]any{"button_data": "perm:deny:qqbot:alice"}}})
	p.handleInteractionCreate(wrongActor)
	unchanged, err := os.ReadFile(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json"))
	if err != nil || !bytes.Equal(after, unchanged) {
		t.Fatalf("wrong actor changed durable claim: %v", err)
	}
}
func TestStrictQQBotPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"app_id": "a", "app_secret": "s"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "alice"}
	if !p.SessionActorAllowed("qqbot:alice", "alice") || p.SessionActorAllowed("qqbot:alice", "bob") || !p.SessionActorAllowed("qqbot:group-1:alice", "alice") {
		t.Fatal("per actor policy failed")
	}
	p.shareSessionInChannel = true
	if !p.SessionIsShared("qqbot:g:group-1") || !p.SessionActorAllowed("qqbot:g:group-1", "alice") || p.SessionActorAllowed("qqbot:g:group-1", "bob") {
		t.Fatal("shared policy failed")
	}
}
