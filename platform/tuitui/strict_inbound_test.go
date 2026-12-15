package tuitui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictTuituiAgent struct {
	sent        chan string
	attachments chan [2]int
	started     chan struct{}
}

func (*strictTuituiAgent) Name() string { return "strict-tuitui-test" }
func (a *strictTuituiAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictTuituiSession{sent: a.sent, attachments: a.attachments, events: make(chan core.Event, 1)}, nil
}
func (*strictTuituiAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictTuituiAgent) Stop() error { return nil }

type strictTuituiSession struct {
	sent        chan string
	attachments chan [2]int
	events      chan core.Event
}

func (s *strictTuituiSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.sent <- id
	s.attachments <- [2]int{len(images), len(files)}
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictTuituiSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictTuituiSession) Events() <-chan core.Event                           { return s.events }
func (*strictTuituiSession) CurrentSessionID() string                              { return "strict-tuitui-test" }
func (*strictTuituiSession) Alive() bool                                           { return true }
func (*strictTuituiSession) Close() error                                          { return nil }

type strictTuituiSTT struct{}

func (strictTuituiSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "transcribed work", nil
}

func strictTuituiHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictTuituiAgent, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/media.mp3" {
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("media"))
			return
		}
		if r.URL.Path == "/media" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("media"))
			return
		}
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"msgids":[]}`))
	}))
	t.Cleanup(server.Close)
	created, err := New(map[string]any{
		"app_id": "app", "app_secret": "secret", "api_base": server.URL,
		"allow_from": "alice", "group_policy": "open", "require_mention": false,
		"receive_reaction": "", "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.client = server.Client()
	a := &strictTuituiAgent{sent: make(chan string, 16), attachments: make(chan [2]int, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-tuitui", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictTuituiIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a, server.URL
}
func waitStrictTuituiIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		busy := false
		for _, s := range e.GetSessions().AllSessions() {
			busy = busy || s.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("TuiTui turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictTuituiFrame(id, actor string, stamp int64) *tuituiFrame {
	return &tuituiFrame{Body: tuituiBody{Event: "user_chat", User: actor, Timestamp: float64(stamp), Data: tuituiData{MsgID: id, Text: "do work"}}}
}
func expectStrictTuituiSend(t *testing.T, a *strictTuituiAgent, want string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != want {
			t.Fatalf("Agent.Send ID=%q want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", want)
	}
}
func expectNoStrictTuituiSend(t *testing.T, a *strictTuituiAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictTuituiInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a, _ := strictTuituiHarness(t, store)
	now := time.Now().UnixMilli()
	p.handleEvent(context.Background(), strictTuituiFrame("first", "alice", now))
	expectStrictTuituiSend(t, a, "first")
	p.handleEvent(context.Background(), strictTuituiFrame("blocked", "bob", now))
	missing := strictTuituiFrame("missing", "alice", now)
	missing.Body.Timestamp = nil
	p.handleEvent(context.Background(), missing)
	expectNoStrictTuituiSend(t, a)
	waitStrictTuituiIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next, _ := strictTuituiHarness(t, store)
	restarted.handleEvent(context.Background(), strictTuituiFrame("first", "alice", now))
	expectNoStrictTuituiSend(t, next)
	restarted.handleEvent(context.Background(), strictTuituiFrame("second", "alice", time.Now().UnixMilli()))
	expectStrictTuituiSend(t, next, "second")
}
func TestStrictTuituiOldFirstDeliveryDoesNotClaim(t *testing.T) {
	dir := t.TempDir()
	p, _, a, _ := strictTuituiHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleEvent(context.Background(), strictTuituiFrame("old", "alice", time.Now().Add(-time.Minute).UnixMilli()))
	expectNoStrictTuituiSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: %v", err)
	}
}
func TestStrictTuituiClaimAndMediaFailures(t *testing.T) {
	dir := t.TempDir()
	p, _, a, base := strictTuituiHarness(t, filepath.Join(dir, "sessions.json"))
	media := strictTuituiFrame("media-fail", "alice", time.Now().UnixMilli())
	media.Body.Data.Text = ""
	media.Body.Data.Images = []string{base + "/missing"}
	p.handleEvent(context.Background(), media)
	expectNoStrictTuituiSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("failed media reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.handleEvent(context.Background(), strictTuituiFrame("disk-fail", "alice", time.Now().UnixMilli()))
	expectNoStrictTuituiSend(t, a)
	select {
	case <-a.started:
		t.Fatal("failed claim started Agent session")
	default:
	}
}
func TestStrictTuituiMediaCommittedHandoffs(t *testing.T) {
	p, e, a, base := strictTuituiHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: strictTuituiSTT{}})
	image := strictTuituiFrame("image", "alice", time.Now().UnixMilli())
	image.Body.Data.Images = []string{base + "/media"}
	p.handleEvent(context.Background(), image)
	expectStrictTuituiSend(t, a, "image")
	if got := <-a.attachments; got[0] != 1 {
		t.Fatalf("image attachments=%v", got)
	}
	waitStrictTuituiIdle(t, e)
	file := strictTuituiFrame("file", "alice", time.Now().UnixMilli())
	file.Body.Data.File = tuituiFile{URL: base + "/media", Name: "note.txt"}
	p.handleEvent(context.Background(), file)
	expectStrictTuituiSend(t, a, "file")
	if got := <-a.attachments; got[1] != 1 {
		t.Fatalf("file attachments=%v", got)
	}
	waitStrictTuituiIdle(t, e)
	voice := strictTuituiFrame("voice", "alice", time.Now().UnixMilli())
	voice.Body.Data.Voice = base + "/media.mp3"
	p.handleEvent(context.Background(), voice)
	expectStrictTuituiSend(t, a, "voice")
}
func TestStrictTuituiGroupAndActorPolicy(t *testing.T) {
	p, _, a, _ := strictTuituiHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	group := strictTuituiFrame("group", "alice", time.Now().UnixMilli())
	group.Body.Event = "group_chat"
	group.Body.Data.GroupID = "123"
	p.handleEvent(context.Background(), group)
	expectStrictTuituiSend(t, a, "group")
	policy := &Platform{strictInbound: true, allowFrom: "alice", groupPolicy: "open"}
	if !policy.SessionActorAllowed("tuitui:d:alice", "alice") || policy.SessionActorAllowed("tuitui:d:alice", "bob") ||
		!policy.SessionActorAllowed("tuitui:g:123:alice", "alice") || policy.SessionActorAllowed("tuitui:g:123:alice", "bob") ||
		policy.SessionIsShared("tuitui:g:123:alice") {
		t.Fatal("private/group actor policy failed")
	}
	policy.shareSessionInChannel = true
	if !policy.SessionIsShared("tuitui:g:123") || !policy.SessionActorAllowed("tuitui:g:123", "alice") || !policy.SessionActorAllowed("tuitui:g:123", "bob") {
		t.Fatal("shared group actor policy failed")
	}
	for _, tc := range []struct{ key, kind, id string }{
		{"tuitui:d:alice", chatTypeDirect, "alice"},
		{"tuitui:g:123:alice", chatTypeGroup, "123"},
		{"tuitui:c:teams_t_c_p", chatTypeChannel, "teams_t_c_p"},
	} {
		got, err := policy.ReconstructReplyCtx(tc.key)
		if err != nil {
			t.Fatal(err)
		}
		rc := got.(replyContext)
		if rc.chatType != tc.kind || rc.chatID != tc.id {
			t.Fatalf("reconstructed %q = %+v", tc.key, rc)
		}
	}
}

func TestStrictTuituiUnmentionedContentCannotStageWithoutClaim(t *testing.T) {
	p, _, a, _ := strictTuituiHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	p.requireMention = true
	group := strictTuituiFrame("unmentioned", "alice", time.Now().UnixMilli())
	group.Body.Event = "group_chat"
	group.Body.Data.GroupID = "123"
	p.handleEvent(context.Background(), group)
	expectNoStrictTuituiSend(t, a)
	if len(p.pendingHistory) != 0 {
		t.Fatalf("unadmitted message entered history: %+v", p.pendingHistory)
	}
}
func TestTuituiStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"app_id": "app", "app_secret": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound changed default")
	}
}
