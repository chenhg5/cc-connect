package line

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
	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"
	"github.com/line/line-bot-sdk-go/v8/linebot/webhook"
)

type strictLineAgent struct {
	sent    chan string
	images  chan int
	started chan struct{}
}

func (*strictLineAgent) Name() string { return "strict-line-test" }
func (a *strictLineAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictLineSession{sent: a.sent, images: a.images, events: make(chan core.Event, 1)}, nil
}
func (*strictLineAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictLineAgent) Stop() error { return nil }

type strictLineSession struct {
	sent   chan string
	images chan int
	events chan core.Event
}

func (s *strictLineSession) Send(_ string, id string, images []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.images <- len(images)
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictLineSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictLineSession) Events() <-chan core.Event                           { return s.events }
func (*strictLineSession) CurrentSessionID() string                              { return "strict-line-test" }
func (*strictLineSession) Alive() bool                                           { return true }
func (*strictLineSession) Close() error                                          { return nil }

func strictLineHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictLineAgent) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sentMessages":[]}`))
	}))
	t.Cleanup(server.Close)
	created, err := New(map[string]any{
		"channel_secret": "test", "channel_token": "test", "allow_from": "alice",
		"strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.bot, err = messaging_api.NewMessagingApiAPI("test", messaging_api.WithEndpoint(server.URL), messaging_api.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	p.userNameCache.Store("alice", "Alice")
	a := &strictLineAgent{sent: make(chan string, 16), images: make(chan int, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-line", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictLineIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}

func waitStrictLineIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("LINE turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func strictLineText(id, actor string, stamp int64) webhook.MessageEvent {
	return webhook.MessageEvent{
		Source: webhook.UserSource{UserId: actor}, Timestamp: stamp,
		Message: webhook.TextMessageContent{Id: id, Text: "do work"},
	}
}
func expectStrictLineSend(t *testing.T, a *strictLineAgent, want string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != want {
			t.Fatalf("Agent.Send ID = %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", want)
	}
}
func expectNoStrictLineSend(t *testing.T, a *strictLineAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictLineInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictLineHarness(t, store)
	now := time.Now().UnixMilli()
	p.handleMessageEvent(strictLineText("first", "alice", now))
	expectStrictLineSend(t, a, "first")
	p.handleMessageEvent(strictLineText("blocked", "bob", now))
	p.handleMessageEvent(strictLineText("missing", "alice", 0))
	expectNoStrictLineSend(t, a)
	waitStrictLineIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next := strictLineHarness(t, store)
	restarted.handleMessageEvent(strictLineText("first", "alice", now))
	expectNoStrictLineSend(t, next)
	restarted.handleMessageEvent(strictLineText("second", "alice", time.Now().UnixMilli()))
	expectStrictLineSend(t, next, "second")
}

func TestStrictLineOldFirstDeliveryDoesNotClaim(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictLineHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleMessageEvent(strictLineText("old", "alice", time.Now().Add(-time.Minute).UnixMilli()))
	expectNoStrictLineSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: %v", err)
	}
}

func TestStrictLineClaimFailureAndMediaCancellation(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictLineHarness(t, filepath.Join(dir, "sessions.json"))
	p.downloadContentFunc = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	p.handleMessageEvent(webhook.MessageEvent{
		Source: webhook.UserSource{UserId: "alice"}, Timestamp: time.Now().UnixMilli(),
		Message: webhook.ImageMessageContent{Id: "image-fail"},
	})
	p.handleMessageEvent(webhook.MessageEvent{
		Source: webhook.UserSource{UserId: "alice"}, Timestamp: time.Now().UnixMilli(),
		Message: webhook.AudioMessageContent{Id: "audio-fail"},
	})
	expectNoStrictLineSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("failed media download reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.handleMessageEvent(strictLineText("disk-fail", "alice", time.Now().UnixMilli()))
	expectNoStrictLineSend(t, a)
	select {
	case <-a.started:
		t.Fatal("failed claim started Agent session")
	default:
	}
}

type strictLineSTT struct{}

func (strictLineSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "transcribed work", nil
}

func TestStrictLineMediaCommittedHandoffs(t *testing.T) {
	p, e, a := strictLineHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	p.downloadContentFunc = func(string) ([]byte, error) { return []byte("media"), nil }
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: strictLineSTT{}})
	now := time.Now().UnixMilli()
	p.handleMessageEvent(webhook.MessageEvent{
		Source: webhook.UserSource{UserId: "alice"}, Timestamp: now,
		Message: webhook.ImageMessageContent{Id: "image"},
	})
	expectStrictLineSend(t, a, "image")
	if got := <-a.images; got != 1 {
		t.Fatalf("image attachments = %d, want 1", got)
	}
	waitStrictLineIdle(t, e)
	p.handleMessageEvent(webhook.MessageEvent{
		Source: webhook.UserSource{UserId: "alice"}, Timestamp: time.Now().UnixMilli(),
		Message: webhook.AudioMessageContent{Id: "audio"},
	})
	expectStrictLineSend(t, a, "audio")
}

func TestStrictLineSessionActorPolicy(t *testing.T) {
	p := &Platform{strictInbound: true, allowFrom: "alice"}
	if !p.SessionActorAllowed("line:user:alice", "alice") ||
		p.SessionActorAllowed("line:user:alice", "bob") || p.SessionIsShared("line:user:alice") {
		t.Fatal("private actor policy failed")
	}
	if !p.SessionIsShared("line:group:g1") || !p.SessionIsShared("line:room:r1") ||
		!p.SessionActorAllowed("line:group:g1", "alice") || p.SessionActorAllowed("line:group:g1", "bob") {
		t.Fatal("shared actor policy failed")
	}
	for _, tc := range []struct{ key, wantID, wantType string }{
		{"line:user:alice", "alice", "user"},
		{"line:group:g1", "g1", "group"},
		{"line:room:r1", "r1", "room"},
	} {
		got, err := p.ReconstructReplyCtx(tc.key)
		if err != nil {
			t.Fatal(err)
		}
		rctx := got.(replyContext)
		if rctx.targetID != tc.wantID || rctx.targetType != tc.wantType {
			t.Fatalf("reconstructed %q = %+v", tc.key, rctx)
		}
	}
}

func TestStrictLineGroupMessageBindsActualSender(t *testing.T) {
	p, _, a := strictLineHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	p.groupNameCache.Store("group1", "Group One")
	p.handleMessageEvent(webhook.MessageEvent{
		Source:    webhook.GroupSource{GroupId: "group1", UserId: "alice"},
		Timestamp: time.Now().UnixMilli(), Message: webhook.TextMessageContent{Id: "group-msg", Text: "do work"},
	})
	expectStrictLineSend(t, a, "group-msg")
}

func TestLineStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"channel_secret": "test", "channel_token": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound admission changed the default")
	}
}
