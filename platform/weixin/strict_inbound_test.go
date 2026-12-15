package weixin

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictWeixinAgent struct {
	sent   chan string
	images chan int
}

func (*strictWeixinAgent) Name() string { return "strict-weixin-test" }
func (a *strictWeixinAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictWeixinSession{sent: a.sent, images: a.images, events: make(chan core.Event, 1)}, nil
}
func (*strictWeixinAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictWeixinAgent) Stop() error { return nil }

type strictWeixinSession struct {
	sent   chan string
	images chan int
	events chan core.Event
}

func (s *strictWeixinSession) Send(_ string, id string, images []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.images <- len(images)
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictWeixinSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictWeixinSession) Events() <-chan core.Event                           { return s.events }
func (*strictWeixinSession) CurrentSessionID() string                              { return "strict-weixin-test" }
func (*strictWeixinSession) Alive() bool                                           { return true }
func (*strictWeixinSession) Close() error                                          { return nil }

func strictWeixinHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictWeixinAgent) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ret":0,"errcode":0}`))
	}))
	t.Cleanup(server.Close)
	created, err := New(map[string]any{"token": "test-token", "base_url": server.URL, "allow_from": "alice", "strict_inbound_admission": true})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	a := &strictWeixinAgent{sent: make(chan string, 16), images: make(chan int, 16)}
	e := core.NewEngine("strict-weixin", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	t.Cleanup(func() {
		waitStrictWeixinIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}
func waitStrictWeixinIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("Weixin turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictWeixinMessage(id int64, actor string, created int64, text string) *weixinMessage {
	return &weixinMessage{MessageType: messageTypeUser, FromUserID: actor, MessageID: id, CreateTimeMs: created, ItemList: []messageItem{{Type: messageItemText, TextItem: &textItem{Text: text}}}}
}
func expectStrictWeixinSend(t *testing.T, a *strictWeixinAgent, id string) {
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
func expectNoStrictWeixinSend(t *testing.T, a *strictWeixinAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictWeixinTextReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictWeixinHarness(t, store)
	now := time.Now().UnixMilli()
	first := strictWeixinMessage(101, "alice", now, "work")
	first.ContextToken = "accepted-token"
	p.dispatchInbound(context.Background(), first, e.ReceiveMessage)
	expectStrictWeixinSend(t, a, "101")
	if got := p.getContextToken("alice"); got != "accepted-token" {
		t.Fatalf("accepted delivery did not persist context token: %q", got)
	}
	waitStrictWeixinIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, e2, next := strictWeixinHarness(t, store)
	restarted.dispatchInbound(context.Background(), strictWeixinMessage(101, "alice", now, "work"), e2.ReceiveMessage)
	expectNoStrictWeixinSend(t, next)
	restarted.dispatchInbound(context.Background(), strictWeixinMessage(102, "alice", time.Now().UnixMilli(), "more work"), e2.ReceiveMessage)
	expectStrictWeixinSend(t, next, "102")
}
func TestStrictWeixinOldInvalidAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, e, a := strictWeixinHarness(t, filepath.Join(dir, "sessions.json"))
	p.dispatchInbound(context.Background(), strictWeixinMessage(1, "alice", core.StartTime.Add(-time.Minute).UnixMilli(), "old"), e.ReceiveMessage)
	p.dispatchInbound(context.Background(), strictWeixinMessage(2, "alice", 0, "missing time"), e.ReceiveMessage)
	p.dispatchInbound(context.Background(), strictWeixinMessage(0, "alice", time.Now().UnixMilli(), "missing ID"), e.ReceiveMessage)
	p.dispatchInbound(context.Background(), strictWeixinMessage(3, "bob", time.Now().UnixMilli(), "blocked"), e.ReceiveMessage)
	expectNoStrictWeixinSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected delivery reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
		t.Fatal(err)
	}
	diskFail := strictWeixinMessage(4, "alice", time.Now().UnixMilli(), "disk fail")
	diskFail.ContextToken = "must-not-persist"
	p.dispatchInbound(context.Background(), diskFail, e.ReceiveMessage)
	expectNoStrictWeixinSend(t, a)
	if got := p.getContextToken("alice"); got != "" {
		t.Fatalf("claim failure persisted a context token: %q", got)
	}
}
func TestStrictWeixinProviderVoiceTranscript(t *testing.T) {
	p, e, a := strictWeixinHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	msg := &weixinMessage{MessageType: messageTypeUser, FromUserID: "alice", MessageID: 501, CreateTimeMs: time.Now().UnixMilli(), ItemList: []messageItem{{Type: messageItemVoice, VoiceItem: &voiceItem{Text: "recognized work"}}}}
	p.dispatchInbound(context.Background(), msg, e.ReceiveMessage)
	expectStrictWeixinSend(t, a, "501")
}

func TestStrictWeixinImageRoute(t *testing.T) {
	p, e, a := strictWeixinHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	}))
	t.Cleanup(cdn.Close)
	p.cdnBaseURL, p.cdnHttpClient = cdn.URL, cdn.Client()
	msg := &weixinMessage{MessageType: messageTypeUser, FromUserID: "alice", MessageID: 502, CreateTimeMs: time.Now().UnixMilli(), ItemList: []messageItem{{Type: messageItemImage, ImageItem: &imageItem{Media: &cdnMedia{EncryptQueryParam: "image-ref"}}}}}
	p.dispatchInbound(context.Background(), msg, e.ReceiveMessage)
	expectStrictWeixinSend(t, a, "502")
	if got := <-a.images; got != 1 {
		t.Fatalf("image attachments=%d want 1", got)
	}
}

func TestStrictWeixinRawVoiceFailsClosedWithoutSTT(t *testing.T) {
	dir := t.TempDir()
	p, e, a := strictWeixinHarness(t, filepath.Join(dir, "sessions.json"))
	key := []byte("0123456789abcdef")
	ciphertext, err := encryptAESECB([]byte("synthetic silk audio"), key)
	if err != nil {
		t.Fatal(err)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(ciphertext) }))
	t.Cleanup(cdn.Close)
	p.cdnBaseURL, p.cdnHttpClient = cdn.URL, cdn.Client()
	msg := &weixinMessage{MessageType: messageTypeUser, FromUserID: "alice", MessageID: 503, CreateTimeMs: time.Now().UnixMilli(), ItemList: []messageItem{{Type: messageItemVoice, VoiceItem: &voiceItem{Media: &cdnMedia{EncryptQueryParam: "voice-ref", AESKey: base64.StdEncoding.EncodeToString(key)}}}}}
	p.dispatchInbound(context.Background(), msg, e.ReceiveMessage)
	expectNoStrictWeixinSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("raw voice without STT reached durable claim: %v", err)
	}
}
func TestStrictWeixinPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"token": "t"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "alice"}
	if !p.SessionActorAllowed(sessionKeyPrefix+"alice", "alice") || p.SessionActorAllowed(sessionKeyPrefix+"alice", "bob") || p.SessionIsShared(sessionKeyPrefix+"alice") {
		t.Fatal("Weixin actor policy failed")
	}
}
