package weibo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictTestAgent struct {
	sent        chan string
	attachments chan [2]int
	started     chan struct{}
}

func (*strictTestAgent) Name() string { return "strict-weibo-test" }
func (a *strictTestAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictTestSession{sent: a.sent, attachments: a.attachments, events: make(chan core.Event, 1)}, nil
}
func (*strictTestAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictTestAgent) Stop() error { return nil }

type strictTestSession struct {
	sent        chan string
	attachments chan [2]int
	events      chan core.Event
}

func (s *strictTestSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.attachments <- [2]int{len(images), len(files)}
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictTestSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictTestSession) Events() <-chan core.Event                           { return s.events }
func (*strictTestSession) CurrentSessionID() string                              { return "strict-weibo-test" }
func (*strictTestSession) Alive() bool                                           { return true }
func (*strictTestSession) Close() error                                          { return nil }

func strictWeiboHarness(t *testing.T, sessionStore string) (*Platform, *core.Engine, *strictTestAgent) {
	t.Helper()
	created, err := New(map[string]any{
		"app_id": "id", "app_secret": "secret", "allow_from": "alice",
		"strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	agent := &strictTestAgent{sent: make(chan string, 16), attachments: make(chan [2]int, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-weibo", agent, []core.Platform{p}, sessionStore, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictWeiboIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, agent
}

func waitStrictWeiboIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("strict Weibo turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func sendStrictWeibo(t *testing.T, p *Platform, id, actor string, timestamp int64) {
	t.Helper()
	raw, err := json.Marshal(messagePayload{
		MessageID: id, FromUserID: actor, Text: "do work", Timestamp: timestamp,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.handleInbound(raw)
}

func expectStrictWeiboSend(t *testing.T, agent *strictTestAgent, want string) [2]int {
	t.Helper()
	select {
	case got := <-agent.sent:
		if got != want {
			t.Fatalf("Agent.Send ID = %q, want %q", got, want)
		}
		return <-agent.attachments
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", want)
	}
	return [2]int{}
}

func expectNoStrictWeiboSend(t *testing.T, agent *strictTestAgent) {
	t.Helper()
	select {
	case got := <-agent.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictWeiboInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, agent := strictWeiboHarness(t, store)
	now := time.Now().Unix()
	sendStrictWeibo(t, p, "first", "alice", now)
	expectStrictWeiboSend(t, agent, "first")
	sendStrictWeibo(t, p, "old", "alice", now-60)
	sendStrictWeibo(t, p, "missing-time", "alice", 0)
	sendStrictWeibo(t, p, "blocked", "bob", now)
	sendStrictWeibo(t, p, "", "alice", now)
	expectNoStrictWeiboSend(t, agent)
	// A fresh adapter/process must still reject an already claimed provider ID.
	waitStrictWeiboIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, nextAgent := strictWeiboHarness(t, store)
	sendStrictWeibo(t, restarted, "first", "alice", now)
	expectNoStrictWeiboSend(t, nextAgent)
	sendStrictWeibo(t, restarted, "second", "alice", time.Now().UnixMilli())
	expectStrictWeiboSend(t, nextAgent, "second")
}

func TestStrictWeiboFailsClosedOnClaimWriteFailure(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "sessions.json")
	p, _, agent := strictWeiboHarness(t, store)
	// The durable claim rename must fail before any command or Agent side effect.
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	sendStrictWeibo(t, p, "disk-failure", "alice", time.Now().Unix())
	expectNoStrictWeiboSend(t, agent)
	select {
	case <-agent.started:
		t.Fatal("failed claim started an Agent session")
	default:
	}
}

func TestStrictWeiboRejectsOldFirstDelivery(t *testing.T) {
	dir := t.TempDir()
	p, _, agent := strictWeiboHarness(t, filepath.Join(dir, "sessions.json"))
	sendStrictWeibo(t, p, "old-first", "alice", time.Now().Add(-time.Minute).Unix())
	expectNoStrictWeiboSend(t, agent)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: stat error %v", err)
	}
	select {
	case <-agent.started:
		t.Fatal("old first delivery started an Agent session")
	default:
	}
}

func TestStrictWeiboMediaUsesSameCommittedEntry(t *testing.T) {
	p, _, agent := strictWeiboHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	raw, err := json.Marshal(messagePayload{
		MessageID: "media", FromUserID: "alice", Timestamp: time.Now().Unix(),
		Input: []messageInputItem{{Type: "message", Role: "user", Content: []contentPart{
			{Type: "input_image", FileName: "photo.png", Source: &inputSource{Type: "base64", MediaType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("image"))}},
			{Type: "input_file", FileName: "note.txt", Source: &inputSource{Type: "base64", MediaType: "text/plain", Data: base64.StdEncoding.EncodeToString([]byte("file"))}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.handleInbound(raw)
	if got := expectStrictWeiboSend(t, agent, "media"); got != [2]int{1, 1} {
		t.Fatalf("Agent.Send media counts = %v, want [1 1]", got)
	}
}

func TestWeiboStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"app_id": "id", "app_secret": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound admission changed the default")
	}
}
