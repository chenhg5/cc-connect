package telegram

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func TestNewReactionEmojiOption(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  any
		want string
	}{
		{"unset keeps lightning", nil, "⚡"},
		{"blank keeps lightning", "  ", "⚡"},
		{"custom emoji", " 👀 ", "👀"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{"token": "123:abc", "allow_from": "*", "enable_reactions": true}
			if tc.opt != nil {
				opts["reaction_emoji"] = tc.opt
			}
			pl, err := New(opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := pl.(*Platform).incomingReactionEmoji(); got != tc.want {
				t.Fatalf("reaction emoji = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHandleMessageUsesConfiguredReactionEmoji(t *testing.T) {
	handled := make(chan *core.Message, 1)
	stub := newStubTelegramBot()
	p := &Platform{
		token:           "token",
		httpClient:      &http.Client{},
		enableReactions: true,
		reactionEmoji:   "👀",
		bot:             stub,
		selfUser:        &models.User{ID: 42, Username: "mybot"},
	}
	p.handler = func(_ core.Platform, msg *core.Message) { handled <- msg }

	p.handleMessage(context.Background(), &models.Message{
		ID:   10,
		Text: "hello",
		Date: int(time.Now().Unix()),
		From: &models.User{ID: 7, Username: "alice"},
		Chat: models.Chat{ID: 7, Type: models.ChatTypePrivate},
	})
	select {
	case <-handled:
	case <-time.After(time.Second):
		t.Fatal("message not handled")
	}

	deadline := time.Now().Add(time.Second)
	for {
		stub.mu.Lock()
		got := stub.lastReactionEmoji
		stub.mu.Unlock()
		if got == "👀" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reaction emoji = %q, want 👀", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
