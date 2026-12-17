package dingtalk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Exercise the public adapter and its serialized payload: extra trailing spaces
// can turn a copied shell here-document terminator into a different program.
func TestOutboundMarkdownPreservesCodeWhitespace(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"shell_heredoc", "```sh\ncat <<'EOF'\n  * [literal] **keep**\nEOF\n```", "```sh\ncat <<'EOF'\n  * [literal] **keep**\nEOF\n```"},
		{"closing_fence_indent", "  ```go\n  result := a * b * c\n  ```", "  ```go\n  result := a * b * c\n  ```"},
		{"unfinished_code", "```text\n  first\nsecond", "```text\n  first\nsecond"},
		{"prose_around_code", "before\n```sh\necho hi\n```\nafter\nlast", "before\n```sh\necho hi\n```\nafter  \nlast"},
		{"prose_still_adapted", "  first\nsecond\n\nthird", strings.Repeat("\u00a0", 2) + "first  \nsecond\n\nthird"},
	} {
		for _, operation := range []string{"reply", "send"} {
			t.Run(tc.name+"/"+operation, func(t *testing.T) {
				payloads := make(chan string, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/session" {
						t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected route", 400)
						return
					}
					var payload struct {
						Type     string `json:"msgtype"`
						Markdown struct {
							Text string `json:"text"`
						} `json:"markdown"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Error(err)
						http.Error(w, "bad JSON", 400)
						return
					}
					if payload.Type != "markdown" {
						t.Errorf("message type=%q", payload.Type)
					}
					payloads <- payload.Markdown.Text
					_, _ = w.Write([]byte(`{"errcode":0}`))
				}))
				defer server.Close()
				p := &Platform{}
				rc := replyContext{sessionWebhook: server.URL + "/session"}
				var err error
				if operation == "reply" {
					err = p.Reply(context.Background(), rc, tc.input)
				} else {
					err = p.Send(context.Background(), rc, tc.input)
				}
				if err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-payloads:
					if got != tc.want {
						t.Fatalf("outbound body changed:\n got %q\nwant %q", got, tc.want)
					}
				default:
					t.Fatal("missing request")
				}
				if len(payloads) != 0 {
					t.Fatal("duplicate request")
				}
			})
		}
	}
}
