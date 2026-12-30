package telegram

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"

	"github.com/go-telegram/bot/models"
)

func newStickerTestPlatform(groupReplyAll bool) (*Platform, chan *core.Message) {
	return newStickerTestPlatformWith(groupReplyAll, true)
}

func newStickerTestPlatformWith(groupReplyAll, forwardStickers bool) (*Platform, chan *core.Message) {
	handled := make(chan *core.Message, 2)
	p := &Platform{token: "token", httpClient: &http.Client{}, groupReplyAll: groupReplyAll, forwardStickers: forwardStickers}
	p.handler = func(_ core.Platform, msg *core.Message) { handled <- msg }
	p.bot = newStubTelegramBot()
	p.selfUser = &models.User{ID: 42, Username: "mybot"}
	return p, handled
}

func stickerMessage(chat models.Chat, sticker *models.Sticker) *models.Message {
	return &models.Message{
		ID:      5,
		Date:    int(time.Now().Unix()),
		From:    &models.User{ID: 7, Username: "alice"},
		Chat:    chat,
		Sticker: sticker,
	}
}

func TestHandleMessageStickerDispatchesText(t *testing.T) {
	p, handled := newStickerTestPlatform(false)
	p.handleMessage(context.Background(), stickerMessage(
		models.Chat{ID: 100, Type: models.ChatTypePrivate},
		&models.Sticker{FileID: " file-123 ", Emoji: "😺", SetName: "cats", IsAnimated: true},
	))

	select {
	case got := <-handled:
		want := "[Telegram sticker]\nemoji: 😺\nset: cats\nformat: animated (tgs)\nfile_id: file-123"
		if got.Content != want {
			t.Fatalf("Content = %q, want %q", got.Content, want)
		}
		if len(got.Images) != 0 || len(got.Files) != 0 {
			t.Fatalf("sticker should not be downloaded, got images=%d files=%d", len(got.Images), len(got.Files))
		}
	case <-time.After(time.Second):
		t.Fatal("sticker was not dispatched")
	}
}

func TestFormatStickerContentOmitsEmptyFields(t *testing.T) {
	got := formatStickerContent(&models.Sticker{FileID: "f", IsVideo: true})
	want := "[Telegram sticker]\nformat: video (webm)\nfile_id: f"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	got = formatStickerContent(&models.Sticker{FileID: "s", Emoji: "👍"})
	want = "[Telegram sticker]\nemoji: 👍\nformat: static (webp)\nfile_id: s"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestHandleMessageGroupStickerRequiresDirection(t *testing.T) {
	p, handled := newStickerTestPlatform(false)
	group := models.Chat{ID: -100, Type: models.ChatTypeGroup, Title: "group"}

	p.handleMessage(context.Background(), stickerMessage(group, &models.Sticker{FileID: "ignored", Emoji: "🙂"}))
	select {
	case got := <-handled:
		t.Fatalf("undirected group sticker dispatched: %q", got.Content)
	case <-time.After(50 * time.Millisecond):
	}

	reply := stickerMessage(group, &models.Sticker{FileID: "answer", Emoji: "🙂"})
	reply.ReplyToMessage = &models.Message{ID: 4, From: &models.User{ID: 42, Username: "mybot"}}
	p.handleMessage(context.Background(), reply)
	select {
	case got := <-handled:
		if got.Content == "" || got.SessionKey == "" {
			t.Fatalf("unexpected dispatch: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("sticker replying to the bot was not dispatched")
	}
}

func TestHandleMessageStickerIgnoredWhenOptionUnset(t *testing.T) {
	p, handled := newStickerTestPlatformWith(false, false)
	p.handleMessage(context.Background(), stickerMessage(
		models.Chat{ID: 100, Type: models.ChatTypePrivate},
		&models.Sticker{FileID: "file-123", Emoji: "😺"},
	))
	select {
	case got := <-handled:
		t.Fatalf("sticker dispatched without forward_stickers: %q", got.Content)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestNewReadsForwardStickersOption(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts map[string]any
		want bool
	}{
		{"unset", map[string]any{"token": "t"}, false},
		{"enabled", map[string]any{"token": "t", "forward_stickers": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plat, err := New(tc.opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := plat.(*Platform).forwardStickers; got != tc.want {
				t.Fatalf("forwardStickers = %v, want %v", got, tc.want)
			}
		})
	}
}
