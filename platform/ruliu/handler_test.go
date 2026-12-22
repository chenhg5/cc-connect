package ruliu

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	testNonce     = "test-nonce"
	testTimestamp = "1700000000"
	testParams    = "rn=" + testNonce + "&timestamp=" + testTimestamp
)

func testSignature() string {
	sum := md5.Sum([]byte(testNonce + testTimestamp + testCallbackToken))
	return hex.EncodeToString(sum[:])
}

func TestCallbackHandlerHandshake(t *testing.T) {
	const badSignature = "invalid-signature-value"
	signed := testParams + "&signature=" + testSignature()
	invalid := testParams + "&signature=" + badSignature
	jsonBody, err := json.Marshal(map[string]string{
		"rn": testNonce, "timestamp": testTimestamp, "signature": testSignature(), "echostr": "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name        string
		method      string
		query       string
		contentType string
		body        string
		skipVerify  bool
		wantStatus  int
		wantEcho    string
	}{
		{name: "non POST", method: http.MethodGet, wantStatus: http.StatusMethodNotAllowed},
		{name: "missing signature", query: testParams, wantStatus: http.StatusBadRequest},
		{name: "missing nonce", query: "timestamp=" + testTimestamp + "&signature=" + badSignature, wantStatus: http.StatusBadRequest},
		{name: "bad signature", query: invalid + "&echostr=hello", wantStatus: http.StatusForbidden},
		{name: "query", query: signed + "&echostr=a%2Bb", wantStatus: http.StatusOK, wantEcho: "a+b"},
		{
			name: "form", contentType: "application/x-www-form-urlencoded",
			body: signed + "&echostr=hello", wantStatus: http.StatusOK, wantEcho: "hello",
		},
		{
			name: "JSON", contentType: "application/json",
			body: string(jsonBody), wantStatus: http.StatusOK, wantEcho: "hello",
		},
		{
			name: "skip missing signature", query: "echostr=hello", skipVerify: true,
			wantStatus: http.StatusOK, wantEcho: "hello",
		},
		{
			name: "skip invalid signature", query: invalid + "&echostr=hello", skipVerify: true,
			wantStatus: http.StatusOK, wantEcho: "hello",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			opts := map[string]any{
				"webhook":          "https://example.com/hook",
				"token":            testCallbackToken,
				"encoding_aes_key": encodingAESKeyFor(t, []byte(testAESKeyMaterial)),
				"allow_from":       "*",
			}
			if tc.skipVerify {
				opts["skip_signature_check"] = true
			}
			platform, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			req := httptest.NewRequest(method, defaultCallbackURL+"?"+tc.query, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			platform.(*Platform).callbackHandler(rec, req)
			if rec.Code != tc.wantStatus || rec.Body.String() != tc.wantEcho {
				t.Fatalf("got (%d, %q), want (%d, %q)", rec.Code, rec.Body.String(), tc.wantStatus, tc.wantEcho)
			}
			if tc.wantEcho != "" && rec.Header().Get("Content-Type") != "text/plain" {
				t.Errorf("expected a plain text echo, got %q", rec.Header().Get("Content-Type"))
			}
			if strings.Contains(logs.String(), badSignature) || strings.Contains(logs.String(), testSignature()) {
				t.Error("callback logs exposed a received or expected signature")
			}
		})
	}
}

type trackedBody struct {
	*strings.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true
	return nil
}

func TestCallbackHandlerBodyLimit(t *testing.T) {
	const limit = 1 << 20
	p := &Platform{token: testCallbackToken}
	target := defaultCallbackURL + "?" + testParams + "&signature=" + testSignature() + "&echostr=ok"
	for _, tc := range []struct {
		name       string
		size       int
		wantStatus int
	}{
		{"at limit", limit, http.StatusOK},
		{"one byte over", limit + 1, http.StatusRequestEntityTooLarge},
		{"oversized stream", 2 * limit, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackedBody{Reader: strings.NewReader(strings.Repeat("x", tc.size))}
			req := httptest.NewRequest(http.MethodPost, target, body)
			rec := httptest.NewRecorder()
			p.callbackHandler(rec, req)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if !body.closed {
				t.Error("request body was not closed")
			}
			if n := tc.size - body.Len(); n > limit+1 {
				t.Errorf("read %d bytes from a stream with a %d byte limit", n, limit)
			}
		})
	}
}

func TestCallbackHandlerEncryptedMessages(t *testing.T) {
	target := defaultCallbackURL + "?" + testParams + "&signature=" + testSignature()
	cases := []struct {
		name        string
		edit        func(*callbackEnvelope)
		shared      bool
		retry       bool
		wantSession string
		wantContent string
	}{
		{name: "per user", wantSession: "ruliu:42:alice", wantContent: "hi 如流"},
		{name: "shared", shared: true, wantSession: "ruliu:42", wantContent: "[alice]: hi 如流"},
		{name: "duplicate message ID", retry: true, wantSession: "ruliu:42:alice", wantContent: "hi 如流"},
		{name: "allow_from denied", edit: func(e *callbackEnvelope) { e.Message.Header.FromUserID = "bob" }},
		{name: "old message", edit: func(e *callbackEnvelope) { e.Time = core.StartTime.Add(-time.Minute).Unix() }},
		{name: "no text", edit: func(e *callbackEnvelope) { e.Message.Body = []callbackBodyItem{{Type: "AT"}} }},
		{name: "missing group", edit: func(e *callbackEnvelope) { e.GroupID = 0 }},
		{
			name: "group from header", edit: func(e *callbackEnvelope) {
				e.GroupID = 0
				e.Message.Header.ToID = 43
			},
			wantSession: "ruliu:43:alice", wantContent: "hi 如流",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envelope := callbackEnvelope{
				EventType: "MESSAGE_RECEIVE", GroupID: 42, Time: time.Now().UnixMilli(),
				Message: callbackMessage{
					Header: callbackHeader{FromUserID: "alice", MessageID: 123},
					Body:   []callbackBodyItem{{Type: "TEXT", Content: "hi 如流"}},
				},
			}
			if tc.edit != nil {
				tc.edit(&envelope)
			}
			plain, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			key := []byte(testAESKeyMaterial)
			body := base64.RawURLEncoding.EncodeToString(encryptECBWithPKCS7(t, plain, key))
			var got []*core.Message
			p := &Platform{
				token: testCallbackToken, aesKey: key, allowFrom: "alice", shareSessionInGroup: tc.shared,
				handler: func(_ core.Platform, msg *core.Message) { got = append(got, msg) },
			}
			deliver := func() {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
				rec := httptest.NewRecorder()
				p.callbackHandler(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
			}
			deliver()
			if tc.retry {
				deliver()
			}
			if tc.wantSession == "" {
				if len(got) != 0 {
					t.Errorf("handler received %d messages, want none", len(got))
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("handler received %d messages, want 1", len(got))
			}
			msg := got[0]
			if msg.SessionKey != tc.wantSession || msg.Content != tc.wantContent || msg.UserID != "alice" || msg.MessageID != "123" {
				t.Errorf("unexpected message: %+v", msg)
			}
		})
	}
}
