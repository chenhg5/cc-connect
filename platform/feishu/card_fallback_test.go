package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestQuotedCardDefaultFallback(t *testing.T) {
	const placeholder = "[interactive card]"
	const empty = `{"json_card":"{\"body\":{\"elements\":[{\"tag\":\"chart\"}]}}"}`
	const rich = `{"body":{"elements":[{"tag":"markdown","content":"rich text"}]}}`
	const simple = `{"title":"Report","elements":[[{"tag":"text","text":"body"}]]}`
	for _, tc := range []struct {
		name, raw, id, kind, content string
		code                         int
		want                         string
		calls                        int32
	}{
		{"fallback", empty, "om_card", "interactive", simple, 0, "Report\nbody", 2},
		{"rich", rich, "om_card", "interactive", simple, 0, "rich text", 1},
		{"mismatched_id", empty, "om_other", "interactive", simple, 0, placeholder, 2},
		{"mismatched_type", empty, "om_card", "text", simple, 0, placeholder, 2},
		{"api_error", empty, "om_card", "interactive", simple, 999, placeholder, 2},
		{"unreadable", empty, "om_card", "interactive", empty, 0, placeholder, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/open-apis/auth/v3/tenant_access_token/internal":
					_, _ = w.Write([]byte(`{"code":0,"expire":7200,"tenant_access_token":"test-token"}`))
				case "/open-apis/im/v1/messages/om_card":
					id, kind, body, code := tc.id, tc.kind, tc.content, tc.code
					if calls.Add(1) == 1 {
						if r.URL.Query().Get("card_msg_content_type") != "raw_card_content" {
							t.Error("missing raw request")
						}
						id, kind, body, code = "om_card", "interactive", tc.raw, 0
					} else if r.URL.Query().Has("card_msg_content_type") {
						t.Error("expected default representation")
					}
					item := map[string]any{"message_id": id, "msg_type": kind, "body": map[string]string{"content": body}}
					_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "data": map[string]any{"items": []any{item}}})
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			p := &Platform{client: lark.NewClient("cli_card_fallback", "test-secret", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))}
			msg := p.fetchSingleMessage(context.Background(), "om_card")
			if msg == nil || msg.text != tc.want || calls.Load() != tc.calls {
				t.Fatalf("got %+v in %d requests; want %q in %d", msg, calls.Load(), tc.want, tc.calls)
			}
		})
	}
}
