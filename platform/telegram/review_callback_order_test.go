package telegram

import (
	"context"
	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
	"testing"
)

func TestReviewFeatureOffCallbackKeepsEditBeforeDispatch(t *testing.T) {
	for _, data := range []string{"cmd:/status", "askq:0:0", "perm:deny"} {
		t.Run(data, func(t *testing.T) {
			bot := newStubTelegramBot()
			p := &Platform{bot: bot}
			called := false
			p.handler = func(_ core.Platform, _ *core.Message) {
				called = true
				bot.mu.Lock()
				n := bot.editMessageTextCalls
				bot.mu.Unlock()
				if n != 1 {
					t.Fatalf("feature-off handler called before card edit: got %d edits, want legacy 1", n)
				}
			}
			p.handleCallbackQuery(context.Background(), &models.CallbackQuery{ID: "click-1", From: models.User{ID: 123}, Data: data, Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "old card"}}})
			if !called {
				t.Fatal("handler not called")
			}
		})
	}
}
