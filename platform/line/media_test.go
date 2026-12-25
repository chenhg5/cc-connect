package line

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// deliverMedia posts one signed message event to the webhook while LINE's
// content endpoint gives the stated answer, and returns what reached the handler.
func deliverMedia(t *testing.T, message string, status int, body string) []*core.Message {
	t.Helper()
	previous := core.HTTPClient
	core.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() { core.HTTPClient = previous })

	var got []*core.Message
	p := &Platform{channelSecret: "test-secret", channelToken: "test-token"}
	p.handler = func(_ core.Platform, m *core.Message) { got = append(got, m) }
	p.userNameCache.Store("U1", "Alice") // skip the profile lookup

	payload := fmt.Sprintf(`{"destination":"U0","events":[{"type":"message","source":{"type":"user","userId":"U1"},"message":%s}]}`, message)
	mac := hmac.New(sha256.New, []byte(p.channelSecret))
	mac.Write([]byte(payload))
	req := httptest.NewRequest(http.MethodPost, "/callback", strings.NewReader(payload))
	req.Header.Set("X-Line-Signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	p.webhookHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook status = %d, want 200", rec.Code)
	}
	return got
}

const (
	imageMessage = `{"id":"m1","type":"image","contentProvider":{"type":"line"}}`
	audioMessage = `{"id":"m1","type":"audio","duration":1000,"contentProvider":{"type":"line"}}`
)

// LINE reports missing and not-yet-ready content through the status code. The
// body of such an answer must not be passed on as the user's image or audio.
func TestWebhookMedia_IgnoresErrorResponseBody(t *testing.T) {
	tests := []struct {
		name    string
		message string
		status  int
		body    string
	}{
		{"image not found", imageMessage, http.StatusNotFound, `{"message":"Not found"}`},
		{"image gone", imageMessage, http.StatusGone, `{"message":"Gone"}`},
		{"audio not found", audioMessage, http.StatusNotFound, `{"message":"Not found"}`},
		{"audio still being prepared", audioMessage, http.StatusAccepted, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deliverMedia(t, tt.message, tt.status, tt.body); len(got) != 0 {
				t.Fatalf("HTTP %d response was delivered as media: %+v", tt.status, got[0])
			}
		})
	}
}

func TestWebhookMedia_DeliversDownload(t *testing.T) {
	got := deliverMedia(t, imageMessage, http.StatusOK, "jpeg-bytes")
	if len(got) != 1 || len(got[0].Images) != 1 || string(got[0].Images[0].Data) != "jpeg-bytes" {
		t.Fatalf("downloaded image was not delivered: %+v", got)
	}
	got = deliverMedia(t, audioMessage, http.StatusOK, "m4a-bytes")
	if len(got) != 1 || got[0].Audio == nil || string(got[0].Audio.Data) != "m4a-bytes" {
		t.Fatalf("downloaded audio was not delivered: %+v", got)
	}
}
