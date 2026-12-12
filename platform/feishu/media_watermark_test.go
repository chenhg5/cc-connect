package feishu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestDownloadedMediaCompletesAfterNewerTextWithoutStaleTimestamp(t *testing.T) {
	tests := []struct {
		name     string
		msgType  string
		content  string
		parentID string
		batch    bool
		check    func(*testing.T, *core.Message)
	}{
		{"image batch", "image", `{"image_key":"image-key"}`, "", true, func(t *testing.T, msg *core.Message) {
			if len(msg.Images) != 1 || string(msg.Images[0].Data) != "media bytes" {
				t.Fatalf("image lost: %+v", msg)
			}
		}},
		{"reply image", "image", `{"image_key":"image-key"}`, "om_parent", false, func(t *testing.T, msg *core.Message) {
			if len(msg.Images) != 1 || string(msg.Images[0].Data) != "media bytes" {
				t.Fatalf("reply image lost: %+v", msg)
			}
		}},
		{"sticker", "sticker", `{"file_key":"sticker-key"}`, "", false, func(t *testing.T, msg *core.Message) {
			if len(msg.Images) != 1 || string(msg.Images[0].Data) != "media bytes" {
				t.Fatalf("sticker lost: %+v", msg)
			}
		}},
		{"audio", "audio", `{"file_key":"audio-key","duration":1000}`, "", false, func(t *testing.T, msg *core.Message) {
			if msg.Audio == nil || string(msg.Audio.Data) != "media bytes" {
				t.Fatalf("audio lost: %+v", msg)
			}
		}},
		{"video", "media", `{"file_key":"video-key","file_name":"clip.mp4"}`, "", false, func(t *testing.T, msg *core.Message) {
			if len(msg.Files) != 1 || string(msg.Files[0].Data) != "media bytes" {
				t.Fatalf("video lost: %+v", msg)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				once.Do(func() { close(started) })
				<-release
				_, _ = fmt.Fprint(w, "media bytes")
			}))
			defer srv.Close()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()

			delivered := make(chan *core.Message, 2)
			p := &Platform{
				platformName:         "feishu",
				domain:               srv.URL,
				resourceDownloadHTTP: srv.Client(),
				fetchResourceToken:   func(context.Context) (string, error) { return "test-token", nil },
				threadIsolation:      true,
				handler:              func(_ core.Platform, msg *core.Message) { delivered <- msg },
			}
			const sessionKey = "feishu:oc_test:root:om_parent"
			mediaDone := make(chan struct{})
			go func() {
				defer close(mediaDone)
				p.dispatchMessage(context.Background(), tt.msgType, tt.content, nil,
					"om_media", sessionKey, "", "", replyContext{}, tt.parentID, 1000)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("media download did not start")
			}
			p.dispatchMessage(context.Background(), "text", `{"text":"inspect the attachment"}`, nil,
				"om_text", sessionKey, "", "", replyContext{}, "", 2000)
			select {
			case msg := <-delivered:
				if msg.MessageID != "om_text" || msg.UserMessageTimeMs != 2000 {
					t.Fatalf("newer text was not delivered first: %+v", msg)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("newer text was not delivered")
			}
			close(release)
			<-mediaDone
			if tt.batch {
				p.flushImageBatchForSession(sessionKey)
			}
			select {
			case msg := <-delivered:
				if msg.MessageID != "om_media" || msg.UserMessageTimeMs != 0 {
					t.Fatalf("late media retains stale ordering timestamp: %+v", msg)
				}
				tt.check(t, msg)
			case <-time.After(5 * time.Second):
				t.Fatal("downloaded media was not delivered")
			}
		})
	}
}
