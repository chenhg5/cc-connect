package telegram

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func TestSessionPickerCallbackHidesOpaqueToken(t *testing.T) {
	scope := strings.Repeat("a", 32)
	hash := strings.Repeat("b", 16)
	for _, tc := range []struct {
		name, label, command string
	}{
		{"session", "▶ #1 task", "/switch id:" + scope + ":" + hash},
		{"resume", "Retry", core.ResumeChoicePrefix + "retry tok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := tc.command
			data := "cmd:" + command
			bot := newStubTelegramBot()
			p := &Platform{bot: bot}
			var got *core.Message
			p.handler = func(_ core.Platform, m *core.Message) { got = m }
			markup := models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{Text: tc.label, CallbackData: data}}}}
			card := &models.Message{ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "sessions", ReplyMarkup: &markup}
			p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
				ID: "click", From: models.User{ID: 123}, Data: data,
				Message: models.MaybeInaccessibleMessage{Message: card},
			})
			if got == nil || got.Content != command {
				t.Fatalf("dispatched content = %+v, want %q", got, command)
			}
			if !strings.Contains(bot.lastEditText, "\n\n> "+tc.label) {
				t.Fatalf("edited text = %q, want clicked label", bot.lastEditText)
			}
			if strings.Contains(bot.lastEditText, scope) || strings.Contains(bot.lastEditText, hash) {
				t.Fatalf("edited text leaked opaque token: %q", bot.lastEditText)
			}
		})
	}
}
