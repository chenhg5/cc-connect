package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestSendWithMessageID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		incomingID string
		id         string
		provider   string
		retry      bool
	}{
		{"reply", "om_input", "om_reply", "/reply", false},
		{"reply missing ID", "om_input", "", "/reply", false},
		{"create", "", "om_create", "/open-apis/im/v1/messages", false},
		{"missing ID", "", "", "/open-apis/im/v1/messages", false},
		{"retry", "om_input", "om_retry", "/reply", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			var replyUUID atomic.Pointer[string]
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
					writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "test-token"})
					return
				}
				if !strings.HasSuffix(r.URL.Path, tc.provider) {
					t.Errorf("unexpected send route %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if tc.incomingID != "" {
					var body struct {
						UUID string `json:"uuid"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UUID == "" {
						t.Errorf("missing reply UUID: %v", err)
					}
					if first := replyUUID.Swap(&body.UUID); first != nil && *first != body.UUID {
						t.Error("reply retry changed UUID")
					}
				}
				if sends.Add(1) == 1 && tc.retry {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Errorf("hijack synthetic connection: %v", err)
						return
					}
					_ = conn.Close()
					return
				}
				response := map[string]any{"code": 0}
				if tc.id != "" {
					response["data"] = map[string]string{"message_id": tc.id}
				}
				writeJSON(t, w, response)
			}))
			defer srv.Close()
			client := lark.NewClient("cli_synthetic_delivery", "test-secret",
				lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))
			p := &Platform{platformName: "feishu", client: client}
			rc := replyContext{messageID: tc.incomingID, chatID: "oc_test"}
			got, err := p.SendWithMessageID(context.Background(), rc, "hello")
			wantSends := int32(1)
			if tc.retry {
				wantSends++
			}
			if err != nil || got != tc.id || sends.Load() != wantSends {
				t.Fatalf("SendWithMessageID = %q, %v, %d sends; want %q, nil, %d", got, err, sends.Load(), tc.id, wantSends)
			}
		})
	}
}
