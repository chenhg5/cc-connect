package qq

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

type strictQQAgent struct {
	sent        chan string
	attachments chan [2]int
	started     chan struct{}
}

func (*strictQQAgent) Name() string { return "strict-qq-test" }
func (a *strictQQAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictQQSession{sent: a.sent, attachments: a.attachments, events: make(chan core.Event, 1)}, nil
}
func (*strictQQAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) { return nil, nil }
func (*strictQQAgent) Stop() error                                                   { return nil }

type strictQQSession struct {
	sent        chan string
	attachments chan [2]int
	events      chan core.Event
}

func (s *strictQQSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.sent <- id
	s.attachments <- [2]int{len(images), len(files)}
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictQQSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictQQSession) Events() <-chan core.Event                           { return s.events }
func (*strictQQSession) CurrentSessionID() string                              { return "strict-qq-test" }
func (*strictQQSession) Alive() bool                                           { return true }
func (*strictQQSession) Close() error                                          { return nil }

type strictQQSTT struct{}

func (strictQQSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "transcribed work", nil
}

func strictQQHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictQQAgent, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{}}`))
	}))
	t.Cleanup(server.Close)
	created, err := New(map[string]any{
		"allow_from": "123", "send_via_http": true, "http_url": server.URL,
		"require_mention": false, "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.groupNameCache.Store("456", "Group")
	a := &strictQQAgent{sent: make(chan string, 16), attachments: make(chan [2]int, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-qq", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictQQIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a, server.URL
}

func waitStrictQQIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("QQ turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictQQPayload(id, user int64, stamp int64) map[string]any {
	return map[string]any{
		"message_type": "private", "user_id": float64(user), "message_id": float64(id),
		"time": float64(stamp), "raw_message": "do work",
		"sender": map[string]any{"nickname": "Alice"},
	}
}
func expectStrictQQSend(t *testing.T, a *strictQQAgent, want string) {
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
func expectNoStrictQQSend(t *testing.T, a *strictQQAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictQQInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a, _ := strictQQHarness(t, store)
	now := time.Now().Unix()
	p.handleMessage(strictQQPayload(1, 123, now))
	expectStrictQQSend(t, a, "1")
	p.handleMessage(strictQQPayload(2, 999, now))
	bad := strictQQPayload(3, 123, now)
	delete(bad, "time")
	p.handleMessage(bad)
	expectNoStrictQQSend(t, a)
	waitStrictQQIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next, _ := strictQQHarness(t, store)
	restarted.handleMessage(strictQQPayload(1, 123, now))
	expectNoStrictQQSend(t, next)
	restarted.handleMessage(strictQQPayload(4, 123, time.Now().Unix()))
	expectStrictQQSend(t, next, "4")
}
func TestStrictQQOldFirstDeliveryDoesNotClaim(t *testing.T) {
	dir := t.TempDir()
	p, _, a, _ := strictQQHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleMessage(strictQQPayload(5, 123, time.Now().Add(-time.Minute).Unix()))
	expectNoStrictQQSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: %v", err)
	}
}
func TestStrictQQClaimFailureAndMediaCancellation(t *testing.T) {
	dir := t.TempDir()
	p, _, a, _ := strictQQHarness(t, filepath.Join(dir, "sessions.json"))
	media := strictQQPayload(6, 123, time.Now().Unix())
	media["message"] = []any{map[string]any{"type": "image", "data": map[string]any{"url": "://invalid"}}}
	delete(media, "raw_message")
	p.handleMessage(media)
	expectNoStrictQQSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("failed media reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.handleMessage(strictQQPayload(7, 123, time.Now().Unix()))
	expectNoStrictQQSend(t, a)
	select {
	case <-a.started:
		t.Fatal("failed claim started Agent session")
	default:
	}
}
func TestStrictQQMediaCommittedHandoffs(t *testing.T) {
	p, e, a, base := strictQQHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: strictQQSTT{}})
	image := strictQQPayload(8, 123, time.Now().Unix())
	image["message"] = []any{map[string]any{"type": "image", "data": map[string]any{"url": base + "/media"}}}
	p.handleMessage(image)
	expectStrictQQSend(t, a, "8")
	if got := <-a.attachments; got[0] != 1 {
		t.Fatalf("image attachments=%v", got)
	}
	waitStrictQQIdle(t, e)
	audio := strictQQPayload(9, 123, time.Now().Unix())
	audio["message"] = []any{map[string]any{"type": "record", "data": map[string]any{"url": base + "/media", "file": "note.mp3"}}}
	p.handleMessage(audio)
	expectStrictQQSend(t, a, "9")
	<-a.attachments
	waitStrictQQIdle(t, e)
	file := strictQQPayload(10, 123, time.Now().Unix())
	file["message"] = []any{map[string]any{"type": "file", "data": map[string]any{"url": base + "/media", "name": "notes.txt"}}}
	p.handleMessage(file)
	expectStrictQQSend(t, a, "10")
	if got := <-a.attachments; got[1] != 1 {
		t.Fatalf("file attachments=%v", got)
	}
}
func TestStrictQQGroupMessageBindsSender(t *testing.T) {
	p, _, a, _ := strictQQHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	group := strictQQPayload(11, 123, time.Now().Unix())
	group["message_type"] = "group"
	group["group_id"] = float64(456)
	p.handleMessage(group)
	expectStrictQQSend(t, a, "11")
}
func TestStrictQQSharedAndPrivateActorPolicy(t *testing.T) {
	p := &Platform{strictInbound: true, shareSessionInChannel: true, allowFrom: "123"}
	if !p.SessionIsShared("qq:g:456") || p.SessionIsShared("qq:123") ||
		!p.SessionActorAllowed("qq:g:456", "123") || p.SessionActorAllowed("qq:g:456", "999") ||
		!p.SessionActorAllowed("qq:123", "123") || p.SessionActorAllowed("qq:123", "999") {
		t.Fatal("QQ session actor policy failed")
	}
}
func TestQQStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound changed default")
	}
}
