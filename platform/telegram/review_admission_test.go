package telegram

import (
	"context"
	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewTelegramDefaultOffSharedPolicy(t *testing.T) {
	p := &Platform{shareSessionInChannel: true}
	if p.SessionIsShared("telegram:-100") {
		t.Fatal("feature-off now advertises a shared-session command policy; parent had no SessionAccessPolicy")
	}
}
func TestReviewTelegramCallbackClaimBeforeEdit(t *testing.T) {
	for _, data := range []string{"cmd:/new", "askq:0:0", "perm:deny"} {
		t.Run(data, func(t *testing.T) {
			dir := t.TempDir()
			p, _, _ := strictTelegramHarness(t, filepath.Join(dir, "sessions.json"))
			bot := newStubTelegramBot()
			p.bot = bot
			if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
				t.Fatal(err)
			}
			p.handleCallbackQuery(context.Background(), &models.CallbackQuery{ID: "blocked-click", From: models.User{ID: 123}, Data: data, Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "pending"}}})
			bot.mu.Lock()
			n := bot.editMessageTextCalls
			bot.mu.Unlock()
			if n != 0 {
				t.Fatalf("blocked durable claim still edited/removed controls %d time(s)", n)
			}
		})
	}
}

func TestTelegramCallbackReplayDoesNotEditAgain(t *testing.T) {
	p, _, _ := strictTelegramHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	bot := newStubTelegramBot()
	p.bot = bot
	cb := &models.CallbackQuery{ID: "once-click", From: models.User{ID: 123}, Data: "cmd:/help", Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "choose"}}}
	p.handleCallbackQuery(context.Background(), cb)
	p.handleCallbackQuery(context.Background(), cb)
	bot.mu.Lock()
	count := bot.editMessageTextCalls
	bot.mu.Unlock()
	if count != 1 {
		t.Fatalf("callback replay edited card %d times, want 1", count)
	}
}

func TestTelegramTimestampFreeClaimResultClearsOnMessageReuse(t *testing.T) {
	p, e, _ := strictTelegramHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	msg := &core.Message{Platform: "telegram", SessionKey: "telegram:123:123", ChatID: "123", UserID: "123", MessageID: "reused-click", Content: "/help", ProviderTimestampAbsent: true}
	if !e.ReceiveTimestampFreeOriginal(p, msg) {
		t.Fatal("first original was not claimed")
	}
	if e.ReceiveTimestampFreeOriginal(p, msg) {
		t.Fatal("replayed message pointer retained its first claim result")
	}
}
func TestReviewTelegramCallbackNewInvalidatesToken(t *testing.T) {
	for _, cmd := range []string{"/new", "/NEW", "/new named"} {
		t.Run(cmd, func(t *testing.T) {
			p, e, a := strictTelegramHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
			p.bot = newStubTelegramBot()
			created := time.Now().Unix() * 1000
			token, err := e.AdmitInbound(core.InboundAdmissionRequest{Platform: p, Namespace: "123", SessionKey: "telegram:123:123", ActorID: "123", MessageID: "77", CreateTimeMs: created, TTL: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			old := e.GetSessions().GetOrCreateActive("telegram:123:123").ID
			p.handleCallbackQuery(context.Background(), &models.CallbackQuery{ID: "reset-click", From: models.User{ID: 123}, Data: "cmd:" + cmd, Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "reset"}}})
			if e.GetSessions().GetOrCreateActive("telegram:123:123").ID == old {
				t.Fatal("reset command did not execute")
			}
			err = e.ReceiveAdmittedMessage(p, &core.Message{Platform: "telegram", SessionKey: "telegram:123:123", ChatID: "123", UserID: "123", MessageID: "77", UserMessageTimeMs: created, Content: "late media"}, []*core.InboundAdmission{token})
			if err == nil {
				waitStrictTelegramIdle(t, e)
				t.Fatal("pre-reset token accepted into new session after callback reset")
			}
			expectNoStrictTelegramSend(t, a)
		})
	}
}

type reviewOffTelegram struct {
	*Platform
	replies chan string
}

func (p *reviewOffTelegram) Reply(_ context.Context, _ any, text string) error {
	p.replies <- text
	return nil
}
func (p *reviewOffTelegram) Send(_ context.Context, _ any, text string) error {
	p.replies <- text
	return nil
}
func TestReviewTelegramFeatureOffListJourney(t *testing.T) {
	p := &reviewOffTelegram{Platform: &Platform{shareSessionInChannel: true}, replies: make(chan string, 8)}
	a := &strictTelegramAgent{sent: make(chan string, 8)}
	e := core.NewEngine("off", a, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	defer func() { _ = e.Stop() }()
	e.ReceiveMessage(p, &core.Message{Platform: "telegram", SessionKey: "telegram:-100", UserID: "123", MessageID: "off-list", Content: "/list"})
	select {
	case got := <-p.replies:
		if strings.Contains(got, "unavailable in shared conversations") {
			t.Fatalf("feature-off /list now refused: %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no /list response")
	}
}
