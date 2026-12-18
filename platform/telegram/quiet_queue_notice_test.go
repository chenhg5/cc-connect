package telegram

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func TestDispatchMarksQuietQueueNoticeOnlyInGroups(t *testing.T) {
	for _, tc := range []struct {
		name     string
		option   bool
		chatType models.ChatType
		want     bool
	}{
		{"option off group", false, models.ChatTypeSupergroup, false},
		{"option on supergroup", true, models.ChatTypeSupergroup, true},
		{"option on basic group", true, models.ChatTypeGroup, true},
		{"option on private", true, models.ChatTypePrivate, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handled := make(chan *core.Message, 1)
			p := &Platform{
				token:                 "token",
				httpClient:            &http.Client{},
				groupReplyAll:         true,
				quietGroupQueueNotice: tc.option,
				bot:                   newStubTelegramBot(),
				selfUser:              &models.User{ID: 42, Username: "mybot"},
			}
			p.handler = func(_ core.Platform, msg *core.Message) { handled <- msg }
			p.handleMessage(context.Background(), &models.Message{
				ID:   10,
				Text: "hello",
				Date: int(time.Now().Unix()),
				From: &models.User{ID: 7, Username: "alice"},
				Chat: models.Chat{ID: -1001, Type: tc.chatType, Title: "Group"},
			})
			select {
			case got := <-handled:
				if got.QuietQueueNotice != tc.want {
					t.Fatalf("QuietQueueNotice = %v, want %v", got.QuietQueueNotice, tc.want)
				}
			case <-time.After(time.Second):
				t.Fatal("message not handled")
			}
		})
	}
}

func TestNewReadsQuietGroupQueueNotice(t *testing.T) {
	pl, err := New(map[string]any{"token": "123:abc", "allow_from": "*", "quiet_group_queue_notice": true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !pl.(*Platform).quietGroupQueueNotice {
		t.Fatal("quiet_group_queue_notice not read")
	}
}
