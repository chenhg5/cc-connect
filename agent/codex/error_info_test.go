package codex

import (
	"encoding/json"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestParseCodexErrorInfoAndMetadata(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantCode   string
		wantStatus int
	}{
		{"string variant", `"usageLimitExceeded"`, "usageLimitExceeded", 0},
		{"too many failed attempts 429", `{"responseTooManyFailedAttempts":{"httpStatusCode":429}}`, "responseTooManyFailedAttempts", 429},
		{"http connection failed 403", `{"httpConnectionFailed":{"httpStatusCode":403}}`, "httpConnectionFailed", 403},
		{"stream disconnected 503", `{"responseStreamDisconnected":{"httpStatusCode":503}}`, "responseStreamDisconnected", 503},
		{"empty object value", `{"other":{}}`, "other", 0},
		{"invalid status ignored", `{"httpConnectionFailed":{"httpStatusCode":999}}`, "httpConnectionFailed", 0},
		{"null", `null`, "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, status := parseCodexErrorInfo(json.RawMessage(tc.raw))
			if code != tc.wantCode || status != tc.wantStatus {
				t.Fatalf("parseCodexErrorInfo(%s) = (%q, %d), want (%q, %d)", tc.raw, code, status, tc.wantCode, tc.wantStatus)
			}
		})
	}

	s := &appServerSession{events: make(chan core.Event, 2)}
	s.emitError(&codexTurnError{message: "exceeded retry limit", code: "responseTooManyFailedAttempts", httpStatus: 429})
	ev := <-s.events
	if ev.Metadata["codex_error_info"] != "responseTooManyFailedAttempts" || ev.Metadata["http_status"] != 429 {
		t.Fatalf("unexpected metadata: %#v", ev.Metadata)
	}
}
