package telegram

import (
	"context"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func TestResumeChoicesTopicCallback(t *testing.T) {
	p := &Platform{bot: newStubTelegramBot()}
	var got *core.Message
	p.handler = func(_ core.Platform, m *core.Message) { got = m }
	command := core.ResumeChoicePrefix + "retry abc"
	card := &models.Message{ID: 55, Chat: models.Chat{ID: -100, Type: models.ChatTypeSupergroup}, MessageThreadID: 42, Text: "Resume failed"}
	p.handleCallbackQuery(context.Background(), &models.CallbackQuery{ID: "click", From: models.User{ID: 123}, Data: "cmd:" + command, Message: models.MaybeInaccessibleMessage{Message: card}})
	if !p.SupportsResumeChoices() || got == nil || got.Content != command || got.SessionKey != p.buildSessionKey(-100, 42, 123) || got.UserID != "123" {
		t.Fatal("callback must retain the topic and clicker")
	}
}
