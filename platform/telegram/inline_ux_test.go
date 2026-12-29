package telegram

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

// failingNativeTransport makes the direct Bot API "rich" HTTP calls fail fast
// so tests exercise the stub telegramBot fallback path.
type failingNativeTransport struct{}

func (failingNativeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("native rich api disabled in test")
}

func newInlineUXTestPlatform(bot *stubTelegramBot) *Platform {
	return &Platform{
		token:      "test-token",
		bot:        bot,
		inlineUX:   true,
		httpClient: &http.Client{Transport: failingNativeTransport{}},
	}
}

func callbackCard(data, label string) *models.Message {
	markup := models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{Text: label, CallbackData: data}}}}
	return &models.Message{
		ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate},
		Text: "old card", ReplyMarkup: &markup,
	}
}

func TestInlineUXCallbackReplyEditsInPlace(t *testing.T) {
	bot := newStubTelegramBot()
	p := newInlineUXTestPlatform(bot)
	var got *core.Message
	p.handler = func(_ core.Platform, m *core.Message) {
		got = m
		if err := p.Reply(context.Background(), m.ReplyCtx, "✅ done"); err != nil {
			t.Fatalf("reply failed: %v", err)
		}
	}
	p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
		ID: "cb1", From: models.User{ID: 123}, Data: "cmd:/status",
		Message: models.MaybeInaccessibleMessage{Message: callbackCard("cmd:/status", "Status")},
	})
	if got == nil || !got.FromCallback {
		t.Fatalf("callback message = %+v, want FromCallback", got)
	}
	if got.ReplyCtx != (replyContext{chatID: 123, threadID: 0, messageID: 55}) {
		t.Fatalf("reply context = %#v, want plain comparable value", got.ReplyCtx)
	}
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if bot.editMessageTextCalls != 1 {
		t.Fatalf("edit calls = %d, want 1 in-place edit", bot.editMessageTextCalls)
	}
	if !strings.Contains(bot.lastEditText, "done") || strings.Contains(bot.lastEditText, "\n\n> Status") {
		t.Fatalf("edited text = %q, want in-place result without fallback label", bot.lastEditText)
	}
	markup, ok := bot.lastReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 0 {
		t.Fatalf("reply markup = %#v, want empty keyboard", bot.lastReplyMarkup)
	}
}

func TestInlineUXCallbackFallbackCollapsesWithLabel(t *testing.T) {
	bot := newStubTelegramBot()
	p := newInlineUXTestPlatform(bot)
	p.handler = func(_ core.Platform, _ *core.Message) {}
	p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
		ID: "cb2", From: models.User{ID: 123}, Data: "cmd:/status",
		Message: models.MaybeInaccessibleMessage{Message: callbackCard("cmd:/status", "My Status")},
	})
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if bot.editMessageTextCalls != 1 {
		t.Fatalf("edit calls = %d, want fallback collapse edit", bot.editMessageTextCalls)
	}
	if !strings.Contains(bot.lastEditText, "\n\n> My Status") {
		t.Fatalf("fallback text = %q, want clicked label", bot.lastEditText)
	}
	markup, ok := bot.lastReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 0 {
		t.Fatalf("fallback markup = %#v, want empty keyboard", bot.lastReplyMarkup)
	}
}

func TestInlineUXOpaqueCallbackNeverEchoed(t *testing.T) {
	bot := newStubTelegramBot()
	p := newInlineUXTestPlatform(bot)
	p.handler = func(_ core.Platform, _ *core.Message) {}
	scope := strings.Repeat("a", 32)
	hash := strings.Repeat("b", 16)
	command := "/switch id:" + scope + ":" + hash
	data := "cmd:" + command
	card := &models.Message{ID: 55, Chat: models.Chat{ID: 123, Type: models.ChatTypePrivate}, Text: "sessions"}
	p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
		ID: "cb3", From: models.User{ID: 123}, Data: data,
		Message: models.MaybeInaccessibleMessage{Message: card},
	})
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if strings.Contains(bot.lastEditText, scope) || strings.Contains(bot.lastEditText, hash) ||
		strings.Contains(bot.lastEditText, "id:") {
		t.Fatalf("opaque token leaked into edited text: %q", bot.lastEditText)
	}
	if bot.lastEditText != "sessions" {
		t.Fatalf("edited text = %q, want unchanged card text", bot.lastEditText)
	}
}

func TestInlineUXSendWithButtonsCallbackEditsInPlace(t *testing.T) {
	bot := newStubTelegramBot()
	p := newInlineUXTestPlatform(bot)
	buttons := [][]core.ButtonOption{{{Text: "▶ #1 Task", Data: "cmd:/switch id:" + strings.Repeat("a", 32) + ":" + strings.Repeat("b", 16)}}}
	p.handler = func(_ core.Platform, m *core.Message) {
		if err := p.SendWithButtons(context.Background(), m.ReplyCtx, "list body", buttons); err != nil {
			t.Fatalf("SendWithButtons failed: %v", err)
		}
	}
	p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
		ID: "cb4", From: models.User{ID: 123}, Data: "cmd:/list",
		Message: models.MaybeInaccessibleMessage{Message: callbackCard("cmd:/list", "Next")},
	})
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if bot.editMessageTextCalls != 1 || bot.sendMessageCalls != 0 {
		t.Fatalf("edits=%d sends=%d, want one in-place edit and no new send", bot.editMessageTextCalls, bot.sendMessageCalls)
	}
	if bot.lastEditText != "list body" && !strings.Contains(bot.lastEditText, "list body") {
		t.Fatalf("edited text = %q", bot.lastEditText)
	}
	markup, ok := bot.lastReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 1 ||
		markup.InlineKeyboard[0][0].CallbackData != buttons[0][0].Data {
		t.Fatalf("edited markup = %#v, want new button row", bot.lastReplyMarkup)
	}
}

func TestPromptTextInputForceReplyClearsCallbackKeyboard(t *testing.T) {
	bot := newStubTelegramBot()
	p := newInlineUXTestPlatform(bot)
	p.handler = func(_ core.Platform, m *core.Message) {
		if err := p.PromptTextInput(context.Background(), m.ReplyCtx, "Rename to?", "new name"); err != nil {
			t.Fatalf("PromptTextInput failed: %v", err)
		}
	}
	p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
		ID: "cb5", From: models.User{ID: 123}, Data: "cmd:/name",
		Message: models.MaybeInaccessibleMessage{Message: callbackCard("cmd:/name", "Rename")},
	})
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if bot.editReplyMarkupCalls != 1 {
		t.Fatalf("editReplyMarkupCalls = %d, want old panel keyboard cleared", bot.editReplyMarkupCalls)
	}
	if bot.editMessageTextCalls != 0 {
		t.Fatalf("fallback collapse should be skipped after prompt, got %d text edits", bot.editMessageTextCalls)
	}
	if bot.sendMessageCalls != 1 || bot.lastSendParams == nil {
		t.Fatalf("sendMessageCalls = %d, want prompt message", bot.sendMessageCalls)
	}
	fr, ok := bot.lastSendParams.ReplyMarkup.(*models.ForceReply)
	if !ok || fr == nil || !fr.ForceReply || fr.InputFieldPlaceholder != "new name" {
		t.Fatalf("prompt markup = %#v, want ForceReply with placeholder", bot.lastSendParams.ReplyMarkup)
	}
	if !strings.Contains(bot.lastSendParams.Text, "Rename to?") {
		t.Fatalf("prompt text = %q", bot.lastSendParams.Text)
	}
}

func TestPreviewButtonsLifecycle(t *testing.T) {
	bot := newStubTelegramBot()
	p := newInlineUXTestPlatform(bot)
	buttons := [][]core.ButtonOption{{{Text: "⏹ Stop", Data: "cmd:/stop"}}}
	handle, err := p.SendPreviewStartWithButtons(context.Background(), replyContext{chatID: 123}, "working", buttons)
	if err != nil {
		t.Fatalf("start preview with buttons: %v", err)
	}
	bot.mu.Lock()
	if bot.lastSendParams == nil {
		bot.mu.Unlock()
		t.Fatal("preview start did not send a message")
	}
	markup, ok := bot.lastSendParams.ReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 1 || markup.InlineKeyboard[0][0].CallbackData != "cmd:/stop" {
		bot.mu.Unlock()
		t.Fatalf("preview start markup = %#v, want stop button", bot.lastSendParams.ReplyMarkup)
	}
	bot.mu.Unlock()

	if err := p.UpdateMessageWithButtons(context.Background(), handle, "still working", buttons); err != nil {
		t.Fatalf("update preview with buttons: %v", err)
	}
	bot.mu.Lock()
	if bot.editMessageTextCalls != 1 {
		bot.mu.Unlock()
		t.Fatalf("editMessageTextCalls = %d, want 1", bot.editMessageTextCalls)
	}
	markup, ok = bot.lastReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 1 || markup.InlineKeyboard[0][0].CallbackData != "cmd:/stop" {
		bot.mu.Unlock()
		t.Fatalf("update markup = %#v, want stop button kept", bot.lastReplyMarkup)
	}
	bot.mu.Unlock()

	if err := p.UpdateMessageWithButtons(context.Background(), handle, "final", nil); err != nil {
		t.Fatalf("final preview update: %v", err)
	}
	bot.mu.Lock()
	markup, ok = bot.lastReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 0 {
		bot.mu.Unlock()
		t.Fatalf("final markup = %#v, want empty keyboard", bot.lastReplyMarkup)
	}
	bot.mu.Unlock()

	if err := p.ClearMessageButtons(context.Background(), handle); err != nil {
		t.Fatalf("clear buttons: %v", err)
	}
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if bot.editReplyMarkupCalls != 1 {
		t.Fatalf("editReplyMarkupCalls = %d, want 1", bot.editReplyMarkupCalls)
	}
	markup, ok = bot.lastReplyMarkup.(*models.InlineKeyboardMarkup)
	if !ok || markup == nil || len(markup.InlineKeyboard) != 0 {
		t.Fatalf("cleared markup = %#v, want empty keyboard", bot.lastReplyMarkup)
	}
}
