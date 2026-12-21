package telegram

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func newAllowChatTestPlatform(allowChat string, handled chan *core.Message) *Platform {
	p := &Platform{
		token:         "token",
		httpClient:    &http.Client{},
		groupReplyAll: true,
		allowChat:     allowChat,
	}
	p.handler = func(_ core.Platform, msg *core.Message) {
		handled <- msg
	}
	p.bot = newStubTelegramBot()
	p.selfUser = &models.User{ID: 42, Username: "mybot"}
	return p
}

func allowChatTestMessage(chatID int64, chatType models.ChatType) *models.Message {
	return &models.Message{
		ID:   10,
		Text: "hello",
		Date: int(time.Now().Unix()),
		From: &models.User{ID: 7, Username: "alice"},
		Chat: models.Chat{ID: chatID, Type: chatType, Title: "Group"},
	}
}

func TestHandleMessageAllowChat(t *testing.T) {
	cases := []struct {
		name      string
		allowChat string
		chatID    int64
		chatType  models.ChatType
		want      bool
	}{
		{"empty allows every group", "", -1001, models.ChatTypeSupergroup, true},
		{"star allows every group", "*", -1001, models.ChatTypeSupergroup, true},
		{"listed supergroup", "-1009, -1001", -1001, models.ChatTypeSupergroup, true},
		{"listed basic group", "-55", -55, models.ChatTypeGroup, true},
		{"unlisted supergroup dropped", "-1009", -1001, models.ChatTypeSupergroup, false},
		{"unlisted basic group dropped", "-1009", -55, models.ChatTypeGroup, false},
		{"private chat not filtered", "-1009", 7, models.ChatTypePrivate, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handled := make(chan *core.Message, 1)
			p := newAllowChatTestPlatform(tc.allowChat, handled)
			p.handleMessage(context.Background(), allowChatTestMessage(tc.chatID, tc.chatType))
			select {
			case <-handled:
				if !tc.want {
					t.Fatal("message from a chat outside allow_chat reached the handler")
				}
			case <-time.After(200 * time.Millisecond):
				if tc.want {
					t.Fatal("message not handled")
				}
			}
		})
	}
}

func TestHandleCallbackQueryAllowChat(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chatID int64
		want   bool
	}{
		{"listed group", -1001, true},
		{"unlisted group dropped", -1002, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handled := make(chan *core.Message, 1)
			p := newAllowChatTestPlatform("-1001", handled)
			stub := p.bot.(*stubTelegramBot)
			p.handleCallbackQuery(context.Background(), &models.CallbackQuery{
				ID:   "click-1",
				From: models.User{ID: 7},
				Data: "cmd:/status",
				Message: models.MaybeInaccessibleMessage{Message: &models.Message{
					ID: 55, Chat: models.Chat{ID: tc.chatID, Type: models.ChatTypeSupergroup}, Text: "card",
				}},
			})
			select {
			case <-handled:
				if !tc.want {
					t.Fatal("callback from a chat outside allow_chat reached the handler")
				}
			case <-time.After(200 * time.Millisecond):
				if tc.want {
					t.Fatal("callback not handled")
				}
			}
			stub.mu.Lock()
			edits := stub.editMessageTextCalls
			stub.mu.Unlock()
			if !tc.want && edits != 0 {
				t.Fatalf("callback from unlisted chat edited the card %d times", edits)
			}
		})
	}
}
