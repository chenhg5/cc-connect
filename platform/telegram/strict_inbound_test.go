package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

type strictTelegramAgent struct{ sent chan string }

type strictTelegramSTT struct{ calls chan struct{} }

func (s *strictTelegramSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	s.calls <- struct{}{}
	return "voice task", nil
}

func (*strictTelegramAgent) Name() string { return "strict-telegram-test" }
func (a *strictTelegramAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictTelegramSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictTelegramAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictTelegramAgent) Stop() error { return nil }

type strictTelegramSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictTelegramSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictTelegramSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictTelegramSession) Events() <-chan core.Event                           { return s.events }
func (*strictTelegramSession) CurrentSessionID() string                              { return "strict-telegram-test" }
func (*strictTelegramSession) Alive() bool                                           { return true }
func (*strictTelegramSession) Close() error                                          { return nil }

func strictTelegramHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictTelegramAgent) {
	t.Helper()
	created, err := New(map[string]any{"token": "test-token", "allow_from": "123", "strict_inbound_admission": true})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.newTypingTicker = func(d time.Duration) typingTicker { return &stdlibTypingTicker{Ticker: time.NewTicker(d)} }
	a := &strictTelegramAgent{sent: make(chan string, 16)}
	e := core.NewEngine("strict-telegram", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictTelegramIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}
func waitStrictTelegramIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("Telegram turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictTelegramMessage(id, actor int, date int) *models.Message {
	return &models.Message{ID: id, Date: date, From: &models.User{ID: int64(actor), FirstName: "test"}, Chat: models.Chat{ID: int64(actor), Type: models.ChatTypePrivate}, Text: "do work"}
}
func expectStrictTelegramSend(t *testing.T, a *strictTelegramAgent, id string) {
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
func expectNoStrictTelegramSend(t *testing.T, a *strictTelegramAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictTelegramTextReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictTelegramHarness(t, store)
	now := int(time.Now().Unix())
	p.handleMessage(context.Background(), strictTelegramMessage(101, 123, now))
	expectStrictTelegramSend(t, a, "101")
	waitStrictTelegramIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next := strictTelegramHarness(t, store)
	restarted.handleMessage(context.Background(), strictTelegramMessage(101, 123, now))
	expectNoStrictTelegramSend(t, next)
	restarted.handleMessage(context.Background(), strictTelegramMessage(102, 123, int(time.Now().Unix())))
	expectStrictTelegramSend(t, next, "102")
}
func TestStrictTelegramOldInvalidAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictTelegramHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleMessage(context.Background(), strictTelegramMessage(1, 123, int(core.StartTime.Add(-time.Minute).Unix())))
	p.handleMessage(context.Background(), strictTelegramMessage(2, 123, 0))
	p.handleMessage(context.Background(), strictTelegramMessage(3, 999, int(time.Now().Unix())))
	expectNoStrictTelegramSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected delivery reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
		t.Fatal(err)
	}
	p.handleMessage(context.Background(), strictTelegramMessage(4, 123, int(time.Now().Unix())))
	expectNoStrictTelegramSend(t, a)
}
func TestStrictTelegramTimestampFreeCallback(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, _, a := strictTelegramHarness(t, store)
	msg := &core.Message{SessionKey: "telegram:123:123", Platform: "telegram", UserID: "123", MessageID: "old-card-id", Content: "deny", IsPermissionResponse: true}
	p.dispatchCallbackMessage(msg, "click-1", "123")
	if msg.MessageID != "click-1" || !msg.ProviderTimestampAbsent || msg.ChatID != "123" {
		t.Fatal("callback did not bind provider click identity")
	}
	before, err := os.ReadFile(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json"))
	if err != nil {
		t.Fatal(err)
	}
	p.dispatchCallbackMessage(&core.Message{SessionKey: "telegram:123:123", Platform: "telegram", UserID: "999", MessageID: "old-card-id", Content: "deny", IsPermissionResponse: true}, "click-bob", "123")
	after, err := os.ReadFile(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("wrong actor changed durable claim: %v", err)
	}
	expectNoStrictTelegramSend(t, a)
}

func TestStrictTelegramCallbackEntryBindsClickActor(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, _, a := strictTelegramHarness(t, store)
	p.bot = newStubTelegramBot()
	card := &models.Message{ID: 55, Date: int(core.StartTime.Add(-time.Hour).Unix()), Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "allow?"}
	click := &models.CallbackQuery{ID: "click-123", From: models.User{ID: 123}, Data: "perm:deny", Message: models.MaybeInaccessibleMessage{Message: card}}
	p.handleCallbackQuery(context.Background(), click)
	path := filepath.Join(filepath.Dir(store), "sessions-replay-claims.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An unauthorized click may be acknowledged by Telegram but cannot claim
	// the permitted actor's session or reach an Agent.
	click.ID = "click-999"
	click.From.ID = 999
	p.handleCallbackQuery(context.Background(), click)
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("unauthorized click changed durable claim: %v", err)
	}
	expectNoStrictTelegramSend(t, a)
}

func TestStrictTelegramMediaAdmitBeforeDownloadAndClaim(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictTelegramHarness(t, store)
	bot := newStubTelegramBot()
	p.bot = bot
	p.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte("image-data")))}, nil
	})}
	now := int(time.Now().Unix())
	stale := strictTelegramMessage(201, 123, int(core.StartTime.Add(-time.Minute).Unix()))
	stale.Text = ""
	stale.Photo = []models.PhotoSize{{FileID: "photo-old"}}
	p.handleMessage(context.Background(), stale)
	if bot.GetFileCallCount() != 0 {
		t.Fatal("stale media downloaded before admission")
	}
	good := strictTelegramMessage(202, 123, now)
	good.Text = ""
	good.Photo = []models.PhotoSize{{FileID: "photo-good"}}
	p.handleMessage(context.Background(), good)
	expectStrictTelegramSend(t, a, "202")
	waitStrictTelegramIdle(t, e)
	if bot.GetFileCallCount() != 1 {
		t.Fatalf("accepted photo download count=%d, want 1", bot.GetFileCallCount())
	}
	p.handleMessage(context.Background(), good)
	if bot.GetFileCallCount() != 1 {
		t.Fatalf("replay downloaded media before rejection, download count=%d", bot.GetFileCallCount())
	}
	expectNoStrictTelegramSend(t, a)
}

func TestStrictTelegramVoiceClaimBeforeSTT(t *testing.T) {
	p, e, a := strictTelegramHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	bot := newStubTelegramBot()
	p.bot = bot
	p.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte("audio-data")))}, nil
	})}
	stt := &strictTelegramSTT{calls: make(chan struct{}, 2)}
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: stt})
	msg := strictTelegramMessage(301, 123, int(time.Now().Unix()))
	msg.Text = ""
	msg.Audio = &models.Audio{FileID: "audio", MimeType: "audio/mpeg"}
	p.handleMessage(context.Background(), msg)
	expectStrictTelegramSend(t, a, "301")
	select {
	case <-stt.calls:
	default:
		t.Fatal("accepted voice was not transcribed")
	}
	waitStrictTelegramIdle(t, e)
	p.handleMessage(context.Background(), msg)
	expectNoStrictTelegramSend(t, a)
	select {
	case <-stt.calls:
		t.Fatal("replayed voice reached STT")
	default:
	}
}
func TestStrictTelegramPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"token": "t"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "123"}
	if !p.SessionActorAllowed("telegram:123:123", "123") || p.SessionActorAllowed("telegram:123:123", "999") || p.SessionIsShared("telegram:123:123") {
		t.Fatal("per actor policy failed")
	}
	p.shareSessionInChannel = true
	if !p.SessionIsShared("telegram:123") || !p.SessionActorAllowed("telegram:123", "123") || p.SessionActorAllowed("telegram:123", "999") {
		t.Fatal("shared actor policy failed")
	}
}

func strictTelegramGroupMessage(id, date int, text string) *models.Message {
	return &models.Message{ID: id, Date: date, From: &models.User{ID: 123, Username: "alice"}, Chat: models.Chat{ID: -100, Type: models.ChatTypeSupergroup, Title: "team"}, Text: text}
}

func strictTelegramGroupContextHarness(t *testing.T, store string) (*Platform, *strictTelegramAgent) {
	t.Helper()
	p, _, a := strictTelegramHarness(t, store)
	p.groupContextEnabled = true
	p.bot = newStubTelegramBot()
	p.selfUser = &models.User{ID: 42, Username: "mybot"}
	return p, a
}

func TestStrictTelegramGroupContextAdmitsBeforeCaching(t *testing.T) {
	p, a := strictTelegramGroupContextHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	old := int(core.StartTime.Add(-time.Minute).Unix())
	p.handleMessage(context.Background(), strictTelegramGroupMessage(1, old, "stale chatter"))
	staleDirected := strictTelegramGroupMessage(2, old, "@mybot stale question")
	staleDirected.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeMention, Offset: 0, Length: 6}}
	p.handleMessage(context.Background(), staleDirected)
	p.handleMessage(context.Background(), strictTelegramGroupMessage(3, 0, "undated chatter"))
	expectNoStrictTelegramSend(t, a)
	p.groupContextMu.Lock()
	cached := len(p.groupContext["-100"])
	p.groupContextMu.Unlock()
	if cached != 0 {
		t.Fatalf("messages that fail strict admission were cached: %d", cached)
	}
}

// Undirected group text is kept only if the engine itself would admit it. Bob
// is allowed by the adapter and passes the local precheck, but the engine
// refuses him (his admission scope is full); his chatter must never reach a
// later directed message from Alice.
func TestStrictTelegramGroupContextEngineRefusedMemberNeverEntersContext(t *testing.T) {
	p, e, a := strictTelegramHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	p.allowFrom = "123,456"
	p.groupContextEnabled = true
	p.bot = newStubTelegramBot()
	p.selfUser = &models.User{ID: 42, Username: "mybot"}

	now := int(time.Now().Unix())
	bobSession := p.buildSessionKey(-100, 0, 456)
	var held []*core.InboundAdmission
	for i := 0; ; i++ {
		tok, err := e.AdmitInbound(core.InboundAdmissionRequest{
			Platform: p, Namespace: "-100", SessionKey: bobSession, ActorID: "456",
			MessageID: fmt.Sprintf("held-%d", i), CreateTimeMs: int64(now) * 1000, TTL: 25 * time.Hour,
		})
		if err != nil {
			if !errors.Is(err, core.ErrInboundCapacity) {
				t.Fatalf("filling bob's scope: %v", err)
			}
			break
		}
		held = append(held, tok)
	}
	t.Cleanup(func() {
		for _, tok := range held {
			_ = e.CancelInbound(tok)
		}
	})

	bob := strictTelegramGroupMessage(10, now, "bob secret plan")
	bob.From = &models.User{ID: 456, Username: "bob"}
	p.handleMessage(context.Background(), bob)
	p.handleMessage(context.Background(), strictTelegramGroupMessage(11, now, "alice status update"))

	directed := strictTelegramGroupMessage(12, now, "@mybot summarize")
	directed.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeMention, Offset: 0, Length: 6}}
	p.handleMessage(context.Background(), directed)
	expectStrictTelegramSend(t, a, "12")

	got := p.groupContextText("-100", "later-session", 13)
	if strings.Contains(got, "bob secret plan") {
		t.Fatalf("text from a member the engine refused entered context: %q", got)
	}
	if !strings.Contains(got, "@alice: alice status update") {
		t.Fatalf("admissible chatter was not kept: %q", got)
	}
}

func TestStrictTelegramGroupContextCursorWaitsForDelivery(t *testing.T) {
	p, a := strictTelegramGroupContextHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	now := int(time.Now().Unix())
	p.handleMessage(context.Background(), strictTelegramGroupMessage(1, now, "deploy failed again"))
	sessionKey := p.buildSessionKey(-100, 0, 123)
	directed := strictTelegramGroupMessage(2, now, "@mybot what broke?")
	msg := &core.Message{SessionKey: sessionKey, ChannelKey: "-100", Platform: "telegram", MessageID: "2", UserID: "123", Content: directed.Text}
	// A token the engine never issued: the claim is rejected.
	p.dispatchMessage(msg, directed, &strictTelegramDelivery{token: &core.InboundAdmission{}})
	expectNoStrictTelegramSend(t, a)
	if !strings.Contains(msg.ExtraContent, "@alice: deploy failed again") {
		t.Fatalf("rejected delivery did not carry the context: %q", msg.ExtraContent)
	}
	p.groupContextMu.Lock()
	cursor := p.groupContextLastSent[sessionKey]
	p.groupContextMu.Unlock()
	if cursor != 0 {
		t.Fatalf("context cursor advanced to %d after a rejected delivery", cursor)
	}
	if got := p.groupContextText("-100", "other-session", 3); strings.Contains(got, "what broke") {
		t.Fatalf("a refused delivery was kept as context: %q", got)
	}
	if got := p.groupContextText("-100", sessionKey, 3); !strings.Contains(got, "@alice: deploy failed again") {
		t.Fatalf("next directed message lost the undelivered context: %q", got)
	}

	// A delivered message does advance the cursor.
	retry := strictTelegramGroupMessage(4, now, "@mybot try again")
	retry.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeMention, Offset: 0, Length: 6}}
	p.handleMessage(context.Background(), retry)
	expectStrictTelegramSend(t, a, "4")
	p.groupContextMu.Lock()
	cursor = p.groupContextLastSent[sessionKey]
	p.groupContextMu.Unlock()
	if cursor != 4 {
		t.Fatalf("context cursor = %d after a delivered message, want 4", cursor)
	}
	if got := p.groupContextText("-100", "other-session", 5); !strings.Contains(got, "@alice: @mybot try again") {
		t.Fatalf("a delivered directed message was not kept as context: %q", got)
	}
}
