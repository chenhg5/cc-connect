package dingtalk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/chenhg5/cc-connect/internal/testutil/imfixture"
)

func TestSharedMessageContract(t *testing.T) {
	for _, fixture := range imfixture.Cases() {
		for _, operation := range []string{"reply", "send"} {
			t.Run(fixture.Name+"/"+operation, func(t *testing.T) {
				type message struct {
					Type     string `json:"msgtype"`
					Markdown struct {
						Title string `json:"title"`
						Text  string `json:"text"`
					} `json:"markdown"`
				}
				requests := make(chan message, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/session" {
						t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected route", 400)
						return
					}
					var payload message
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Error(err)
						http.Error(w, "invalid JSON", 400)
						return
					}
					requests <- payload
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"errcode":0}`))
				}))
				defer server.Close()
				p := &Platform{}
				rc := replyContext{sessionWebhook: server.URL + "/session"}
				var err error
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
					if payload.Type != "markdown" || payload.Markdown.Title == "" {
						t.Fatalf("invalid markdown envelope: %+v", payload)
					}
					fixture.Check(t, payload.Markdown.Text, payload.Markdown.Text)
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
