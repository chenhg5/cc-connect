package max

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

type strictMaxAgent struct {
	sent chan string
}

func (*strictMaxAgent) Name() string { return "strict-max-test" }
func (a *strictMaxAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictMaxSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictMaxAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictMaxAgent) Stop() error { return nil }

type strictMaxSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictMaxSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictMaxSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictMaxSession) Events() <-chan core.Event                           { return s.events }
func (*strictMaxSession) CurrentSessionID() string                              { return "strict-max-test" }
func (*strictMaxSession) Alive() bool                                           { return true }
func (*strictMaxSession) Close() error                                          { return nil }

type strictMaxSTT struct{}

func (strictMaxSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "transcribed work", nil
}

func strictMaxHarness(t *testing.T, store string, apiBase string) (*Platform, *core.Engine, *strictMaxAgent) {
	t.Helper()
	created, err := New(map[string]any{
		"token": "test-token", "api_base": apiBase,
		"allow_from": "123", "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	a := &strictMaxAgent{sent: make(chan string, 16)}
	e := core.NewEngine("strict-max", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictMaxIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}

func waitStrictMaxIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("MAX turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func strictMaxMessage(id string, timestamp int64) *maxMessage {
	return &maxMessage{
		Sender:    maxUser{UserID: 123, Name: "Tester"},
		Recipient: maxRecipient{ChatID: 456, ChatType: "dialog"},
		Timestamp: timestamp,
		Body:      maxBody{Mid: id, Text: "do work"},
	}
}

func strictMaxCallback(id string) *maxCallback {
	return &maxCallback{
		CallbackID: id, User: maxUser{UserID: 123, Name: "Tester"},
		Payload: "do callback work",
		Message: maxMessage{Recipient: maxRecipient{ChatID: 456}, Body: maxBody{Mid: "button-message"}},
	}
}

func expectStrictMaxSend(t *testing.T, a *strictMaxAgent, id string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != id {
			t.Fatalf("Agent.Send ID=%q want %q", got, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", id)
	}
}
func expectNoStrictMaxSend(t *testing.T, a *strictMaxAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictMaxReplayAndCallback(t *testing.T) {
	m := newMockAPI(t)
	t.Cleanup(m.close)
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictMaxHarness(t, store, m.server.URL)
	now := time.Now().UnixMilli()
	p.handleUpdate(context.Background(), &maxUpdate{UpdateType: "message_created", Message: strictMaxMessage("first", now)})
	expectStrictMaxSend(t, a, "first")
	waitStrictMaxIdle(t, e)
	p.handleUpdate(context.Background(), &maxUpdate{UpdateType: "message_callback", Timestamp: now, Callback: strictMaxCallback("click")})
	expectStrictMaxSend(t, a, "click")
	waitStrictMaxIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next := strictMaxHarness(t, store, m.server.URL)
	restarted.handleMessage(context.Background(), strictMaxMessage("first", now))
	restarted.handleUpdate(context.Background(), &maxUpdate{UpdateType: "message_callback", Timestamp: now, Callback: strictMaxCallback("click")})
	expectNoStrictMaxSend(t, next)
	restarted.handleMessage(context.Background(), strictMaxMessage("second", time.Now().UnixMilli()))
	expectStrictMaxSend(t, next, "second")
}

func TestStrictMaxOldAndInvalidDoNotClaim(t *testing.T) {
	m := newMockAPI(t)
	t.Cleanup(m.close)
	dir := t.TempDir()
	p, _, a := strictMaxHarness(t, filepath.Join(dir, "sessions.json"), m.server.URL)
	p.handleMessage(context.Background(), strictMaxMessage("old", core.StartTime.Add(-time.Minute).UnixMilli()))
	p.handleMessage(context.Background(), strictMaxMessage("missing-time", 0))
	unauthorized := strictMaxMessage("unauthorized", time.Now().UnixMilli())
	unauthorized.Sender.UserID = 999
	p.handleMessage(context.Background(), unauthorized)
	p.handleUpdate(context.Background(), &maxUpdate{UpdateType: "message_callback", Timestamp: 0, Callback: strictMaxCallback("missing-click-time")})
	p.handleUpdate(context.Background(), &maxUpdate{UpdateType: "message_callback", Timestamp: core.StartTime.Add(-time.Minute).UnixMilli(), Callback: strictMaxCallback("old-click")})
	expectNoStrictMaxSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old or invalid delivery reached durable claim: %v", err)
	}
}

func TestStrictMaxClaimFailureStopsMessageAndCallback(t *testing.T) {
	m := newMockAPI(t)
	t.Cleanup(m.close)
	dir := t.TempDir()
	p, _, a := strictMaxHarness(t, filepath.Join(dir, "sessions.json"), m.server.URL)
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	p.handleMessage(context.Background(), strictMaxMessage("disk-message", now))
	p.handleUpdate(context.Background(), &maxUpdate{UpdateType: "message_callback", Timestamp: now, Callback: strictMaxCallback("disk-click")})
	expectNoStrictMaxSend(t, a)
	if _, cached := p.chatOfUser.Load("123"); cached {
		t.Fatal("failed claim cached private dialog")
	}
}

func TestStrictMaxMediaFailureCancelsAndVoiceCommits(t *testing.T) {
	m := newMockAPI(t)
	t.Cleanup(m.close)
	dir := t.TempDir()
	p, e, a := strictMaxHarness(t, filepath.Join(dir, "sessions.json"), m.server.URL)
	failed := strictMaxMessage("bad-image", time.Now().UnixMilli())
	failed.Body.Text = ""
	failed.Body.Attachments = []maxAttachmentRaw{{Type: "image", Payload: maxAttachmentPayld{URL: "://invalid"}}}
	p.handleMessage(context.Background(), failed)
	expectNoStrictMaxSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("failed media reached durable claim: %v", err)
	}
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: strictMaxSTT{}})
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("synthetic audio for the STT stub"))
	}))
	t.Cleanup(media.Close)
	voice := strictMaxMessage("voice", time.Now().UnixMilli())
	voice.Body.Text = ""
	voice.Body.Attachments = []maxAttachmentRaw{{Type: "audio", Payload: maxAttachmentPayld{URL: media.URL}}}
	p.handleMessage(context.Background(), voice)
	expectStrictMaxSend(t, a, "voice")
}

func TestStrictMaxActorPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"token": "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict MAX admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "123"}
	if !p.SessionActorAllowed("max:456:123", "123") || p.SessionActorAllowed("max:456:123", "999") ||
		p.SessionActorAllowed("max:456:999", "123") || p.SessionIsShared("max:456:123") {
		t.Fatal("MAX actor policy failed")
	}
}
