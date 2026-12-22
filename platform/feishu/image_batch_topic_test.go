package feishu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestIsPlainImageBatchParent(t *testing.T) {
	cases := []struct {
		name     string
		parentID string
		rootID   string
		threadID string
		want     bool
	}{
		{name: "channel top-level", parentID: "", rootID: "", threadID: "", want: true},
		{name: "topic plain reply", parentID: "om_root", rootID: "om_root", threadID: "omt_1", want: true},
		{name: "topic quote specific reply", parentID: "om_reply", rootID: "om_root", threadID: "omt_1", want: false},
		{name: "non-topic quote root message", parentID: "om_root", rootID: "om_root", threadID: "", want: false},
		{name: "channel quote without root", parentID: "om_quoted", rootID: "", threadID: "", want: false},
	}
	for _, tc := range cases {
		if got := isPlainImageBatchParent(tc.parentID, tc.rootID, tc.threadID); got != tc.want {
			t.Errorf("%s: isPlainImageBatchParent(%q, %q, %q) = %v, want %v", tc.name, tc.parentID, tc.rootID, tc.threadID, got, tc.want)
		}
	}
}

func TestDispatchMessageCoalescesTopicImages(t *testing.T) {
	const (
		appID      = "cli_topic_batch"
		appSecret  = "secret-topic-batch"
		chatID     = "oc_topic"
		userID     = "ou_user"
		rootID     = "om_root"
		imageCount = 3
	)
	imageBytes := map[string][]byte{}
	for i := 0; i < imageCount; i++ {
		imageBytes["img_"+strconv.Itoa(i)] = []byte{0x89, 'P', 'N', 'G', byte(i + 1), '\r', '\n', 0x1a, '\n'}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "tenant-token"})
		case strings.Contains(r.URL.Path, "/resources/"):
			key := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imageBytes[key])
		default:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	received := make(chan *core.Message, imageCount+1)
	p := &Platform{
		platformName:         "feishu",
		domain:               srv.URL,
		appID:                appID,
		appSecret:            appSecret,
		dedup:                &core.MessageDedup{},
		client:               lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
		resourceDownloadHTTP: srv.Client(),
		imageBatch:           make(map[string]*imageBatchEntry),
		imageBatchWindow:     80 * time.Millisecond,
		threadIsolation:      true,
		handler: func(_ core.Platform, msg *core.Message) {
			received <- msg
		},
	}

	sessionKey := "feishu:" + chatID + ":root:" + rootID
	for i := 0; i < imageCount; i++ {
		msgID := "om_img_" + strconv.Itoa(i)
		content := `{"image_key":"img_` + strconv.Itoa(i) + `"}`
		p.dispatchMessage(
			context.Background(),
			"image",
			content,
			nil,
			msgID,
			sessionKey,
			userID,
			chatID,
			replyContext{messageID: msgID, chatID: chatID, sessionKey: sessionKey, rootID: rootID, threadID: "omt_topic", admittedBeforeAsync: true},
			rootID, // Feishu sets parent_id == root_id for plain topic replies
			int64(1710000000000+i),
		)
	}

	var first *core.Message
	select {
	case first = <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced topic image batch")
	}
	select {
	case extra := <-received:
		t.Fatalf("expected 1 batched message, got extra %q with %d images", extra.MessageID, len(extra.Images))
	case <-time.After(p.batchWindow() + 100*time.Millisecond):
	}
	if len(first.Images) != imageCount {
		t.Fatalf("batched image count = %d, want %d", len(first.Images), imageCount)
	}
	for i, img := range first.Images {
		want := imageBytes["img_"+strconv.Itoa(i)]
		if string(img.Data) != string(want) {
			t.Errorf("image[%d] = %x, want %x", i, img.Data, want)
		}
	}
}

func TestDispatchMessageQuotedTopicImageNotBatched(t *testing.T) {
	const (
		appID     = "cli_topic_quote"
		appSecret = "secret-topic-quote"
		chatID    = "oc_topic_quote"
		userID    = "ou_user"
		rootID    = "om_root"
		quotedID  = "om_reply"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "tenant-token"})
		case strings.Contains(r.URL.Path, "/resources/"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		default:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	received := make(chan *core.Message, 4)
	p := &Platform{
		platformName:         "feishu",
		domain:               srv.URL,
		appID:                appID,
		appSecret:            appSecret,
		dedup:                &core.MessageDedup{},
		client:               lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
		resourceDownloadHTTP: srv.Client(),
		imageBatch:           make(map[string]*imageBatchEntry),
		imageBatchWindow:     300 * time.Millisecond,
		threadIsolation:      true,
		handler: func(_ core.Platform, msg *core.Message) {
			received <- msg
		},
	}

	sessionKey := "feishu:" + chatID + ":root:" + rootID
	for i := 0; i < 2; i++ {
		msgID := "om_q_" + strconv.Itoa(i)
		p.dispatchMessage(
			context.Background(),
			"image",
			`{"image_key":"k"}`,
			nil,
			msgID,
			sessionKey,
			userID,
			chatID,
			replyContext{messageID: msgID, chatID: chatID, sessionKey: sessionKey, rootID: rootID, threadID: "omt_topic", admittedBeforeAsync: true},
			quotedID, // non-root parent_id denotes a reply quoting a specific message
			int64(1710000000000+i),
		)
	}

	for i := 0; i < 2; i++ {
		select {
		case msg := <-received:
			if len(msg.Images) != 1 {
				t.Fatalf("quoted topic image %d merged %d images, want 1", i, len(msg.Images))
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("expected quoted topic image %d to dispatch immediately", i)
		}
	}
}
