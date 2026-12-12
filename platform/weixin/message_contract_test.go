package weixin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/chenhg5/cc-connect/internal/testutil/imfixture"
)

// This checks content preservation through the real ilink payload. It does not
// assert that Markdown is hidden; that separate rendering fix is tracked by #2217.
func TestSharedMessageContract(t *testing.T) {
	for _, fixture := range imfixture.Cases() {
		for _, operation := range []string{"reply", "send"} {
			t.Run(fixture.Name+"/"+operation, func(t *testing.T) {
				requests := make(chan sendMessageReq, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/ilink/bot/sendmessage" {
						t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected route", 400)
						return
					}
					var payload sendMessageReq
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Error(err)
						http.Error(w, "invalid JSON", 400)
						return
					}
					requests <- payload
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"ret":0}`))
				}))
				defer server.Close()
				platform, err := New(map[string]any{"token": "fixture-only", "base_url": server.URL})
				if err != nil {
					t.Fatal(err)
				}
				p := platform.(*Platform)
				rc := &replyContext{peerUserID: "fixture-peer", contextToken: "fixture-context"}
				if operation == "reply" {
					err = p.Reply(context.Background(), rc, fixture.Body)
				} else {
					err = p.Send(context.Background(), rc, fixture.Body)
				}
				if err != nil {
					t.Fatal(err)
				}
				select {
				case payload := <-requests:
					if payload.Msg.ToUserID != "fixture-peer" || payload.Msg.ContextToken != "fixture-context" {
						t.Fatalf("wrong destination/context: %+v", payload.Msg)
					}
					if len(payload.Msg.ItemList) != 1 || payload.Msg.ItemList[0].TextItem == nil {
						t.Fatalf("expected one text item: %+v", payload.Msg.ItemList)
					}
					body := payload.Msg.ItemList[0].TextItem.Text
					fixture.Check(t, body, body)
				default:
					t.Fatal("no outbound request")
				}
				if len(requests) != 0 {
					t.Fatal("duplicate outbound request")
				}
			})
		}
	}
}
