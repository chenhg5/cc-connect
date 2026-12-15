package yuanbao

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictYuanbaoAgent struct {
	sent    chan string
	started chan struct{}
}

func (*strictYuanbaoAgent) Name() string { return "strict-yuanbao-test" }
func (a *strictYuanbaoAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictYuanbaoSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictYuanbaoAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictYuanbaoAgent) Stop() error { return nil }

type strictYuanbaoSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictYuanbaoSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictYuanbaoSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictYuanbaoSession) Events() <-chan core.Event                           { return s.events }
func (*strictYuanbaoSession) CurrentSessionID() string                              { return "strict-yuanbao-test" }
func (*strictYuanbaoSession) Alive() bool                                           { return true }
func (*strictYuanbaoSession) Close() error                                          { return nil }

func strictYuanbaoHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictYuanbaoAgent) {
	t.Helper()
	created, err := New(map[string]any{
		"bot_token": "app:secret", "allow_from": "alice", "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	agent := &strictYuanbaoAgent{sent: make(chan string, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-yuanbao", agent, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictYuanbaoIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, agent
}

func waitStrictYuanbaoIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("Yuanbao turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func sendStrictYuanbao(t *testing.T, p *Platform, id, actor, group string, timestamp int) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"from_account": actor, "group_code": group, "msg_id": id, "msg_time": timestamp,
		"msg_body": []map[string]any{{"msg_type": "TIMTextElem", "msg_content": map[string]any{"text": "do work"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.handleInboundPush(data)
}

func expectStrictYuanbaoSend(t *testing.T, agent *strictYuanbaoAgent, want string) {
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

func expectNoStrictYuanbaoSend(t *testing.T, agent *strictYuanbaoAgent) {
	t.Helper()
	select {
	case got := <-agent.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictYuanbaoInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, agent := strictYuanbaoHarness(t, store)
	now := int(time.Now().Unix())
	sendStrictYuanbao(t, p, "first", "alice", "", now)
	expectStrictYuanbaoSend(t, agent, "first")
	sendStrictYuanbao(t, p, "old", "alice", "", now-60)
	sendStrictYuanbao(t, p, "missing-time", "alice", "", 0)
	sendStrictYuanbao(t, p, "blocked", "bob", "", now)
	sendStrictYuanbao(t, p, "", "alice", "", now)
	expectNoStrictYuanbaoSend(t, agent)
	waitStrictYuanbaoIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, nextAgent := strictYuanbaoHarness(t, store)
	sendStrictYuanbao(t, restarted, "first", "alice", "", now)
	expectNoStrictYuanbaoSend(t, nextAgent)
	sendStrictYuanbao(t, restarted, "second", "alice", "", int(time.Now().Unix()))
	expectStrictYuanbaoSend(t, nextAgent, "second")
}

func TestStrictYuanbaoClaimWriteFailureDoesNotDispatch(t *testing.T) {
	dir := t.TempDir()
	p, _, agent := strictYuanbaoHarness(t, filepath.Join(dir, "sessions.json"))
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	sendStrictYuanbao(t, p, "disk-failure", "alice", "", int(time.Now().Unix()))
	expectNoStrictYuanbaoSend(t, agent)
	select {
	case <-agent.started:
		t.Fatal("failed claim started an Agent session")
	default:
	}
}

func TestStrictYuanbaoGroupAndOldFirstDelivery(t *testing.T) {
	dir := t.TempDir()
	p, _, agent := strictYuanbaoHarness(t, filepath.Join(dir, "sessions.json"))
	sendStrictYuanbao(t, p, "old-first", "alice", "room", int(time.Now().Add(-time.Minute).Unix()))
	expectNoStrictYuanbaoSend(t, agent)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: stat error %v", err)
	}
	sendStrictYuanbao(t, p, "group-current", "alice", "room", int(time.Now().Unix()))
	expectStrictYuanbaoSend(t, agent, "group-current")
}

func TestStrictYuanbaoSessionActorPolicy(t *testing.T) {
	p := &Platform{strictInbound: true, allowFrom: "alice"}
	if !p.SessionActorAllowed("yuanbao:dm:alice", "alice") ||
		p.SessionActorAllowed("yuanbao:dm:alice", "bob") ||
		p.SessionIsShared("yuanbao:dm:alice") {
		t.Fatal("private actor policy failed")
	}
	if !p.SessionIsShared("yuanbao:group:room") ||
		!p.SessionActorAllowed("yuanbao:group:room", "alice") ||
		p.SessionActorAllowed("yuanbao:group:room", "bob") {
		t.Fatal("shared group actor policy failed")
	}
}

func TestYuanbaoStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"bot_token": "app:secret"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound admission changed the default")
	}
}
