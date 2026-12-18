package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/internal/testutil/imfixture"
	tgbot "github.com/go-telegram/bot"
)

// The native request and the real bot SDK fallback both reach the local server.
// Rich-API rejection and HTML rejection exercise the public Send/Reply paths,
// rather than re-running a formatter to calculate expected output.
func TestSharedMessageContract(t *testing.T) {
	for _, fixture := range imfixture.Cases() {
		for _, path := range []string{"rich", "html_fallback", "plain_fallback"} {
			for _, operation := range []string{"reply", "send"} {
				t.Run(fixture.Name+"/"+path+"/"+operation, func(t *testing.T) {
					type sent struct{ body, mode string }
					requests := make(chan sent, 4)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if r.Method != http.MethodPost {
							t.Errorf("unexpected method %s", r.Method)
							http.Error(w, "unexpected method", 400)
							return
						}
						switch r.URL.Path {
						case "/botfixture-only/sendRichMessage":
							var payload sendRichMessageParams
							if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
								t.Error(err)
								http.Error(w, "bad JSON", 400)
								return
							}
							if fmt.Sprint(payload.ChatID) != "1234" || payload.MessageThreadID != 55 {
								t.Errorf("wrong rich destination: %+v", payload)
							}
							if operation == "reply" {
								if payload.ReplyParameters == nil || payload.ReplyParameters.MessageID != 42 {
									t.Error("lost reply target")
								}
							} else if payload.ReplyParameters != nil {
								t.Error("Send became a reply")
							}
							requests <- sent{body: payload.RichMessage.Markdown, mode: "rich"}
							if path != "rich" {
								w.WriteHeader(404)
								_, _ = w.Write([]byte(`{"ok":false,"error_code":404,"description":"unknown method"}`))
								return
							}
						case "/botfixture-only/sendMessage":
							if err := r.ParseMultipartForm(1 << 20); err != nil {
								t.Error(err)
								http.Error(w, "bad form", 400)
								return
							}
							if r.MultipartForm != nil {
								defer func() {
									if err := r.MultipartForm.RemoveAll(); err != nil {
										t.Error(err)
									}
								}()
							}
							if r.FormValue("chat_id") != "1234" || r.FormValue("message_thread_id") != "55" {
								t.Errorf("wrong fallback destination: %v", r.Form)
							}
							var reply struct {
								MessageID int `json:"message_id"`
							}
							if operation == "reply" {
								if err := json.Unmarshal([]byte(r.FormValue("reply_parameters")), &reply); err != nil || reply.MessageID != 42 {
									t.Error("lost fallback reply target")
								}
							} else if r.FormValue("reply_parameters") != "" {
								t.Error("fallback Send became a reply")
							}
							mode := r.FormValue("parse_mode")
							requests <- sent{body: r.FormValue("text"), mode: mode}
							if path == "plain_fallback" && mode == "HTML" {
								w.WriteHeader(400)
								_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`))
								return
							}
						default:
							t.Errorf("unexpected route %s", r.URL.Path)
							http.Error(w, "unexpected route", 400)
							return
						}
						_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99,"chat":{"id":1234,"type":"private"}}}`))
					}))
					defer server.Close()
					bot, err := tgbot.New("fixture-only", tgbot.WithSkipGetMe(), tgbot.WithServerURL(server.URL), tgbot.WithHTTPClient(2*time.Second, server.Client()))
					if err != nil {
						t.Fatal(err)
					}
					target, err := url.Parse(server.URL)
					if err != nil {
						t.Fatal(err)
					}
					transport := server.Client().Transport
					p := &Platform{token: "fixture-only", bot: bot, httpClient: &http.Client{Timeout: 2 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host != "api.telegram.org" {
							return nil, fmt.Errorf("unexpected native host %q", r.URL.Host)
						}
						copyRequest := r.Clone(r.Context())
						copyURL := *r.URL
						copyRequest.URL = &copyURL
						copyRequest.URL.Scheme = target.Scheme
						copyRequest.URL.Host = target.Host
						return transport.RoundTrip(copyRequest)
					})}}
					rc := replyContext{chatID: 1234, threadID: 55, messageID: 42}
					if operation == "reply" {
						err = p.Reply(context.Background(), rc, fixture.Body)
					} else {
						err = p.Send(context.Background(), rc, fixture.Body)
					}
					if err != nil {
						t.Fatal(err)
					}
					wantCalls := map[string]int{"rich": 1, "html_fallback": 2, "plain_fallback": 3}[path]
					if len(requests) != wantCalls {
						t.Fatalf("requests=%d, want %d", len(requests), wantCalls)
					}
					var final sent
					for range wantCalls {
						final = <-requests
					}
					expectedMode := map[string]string{"rich": "rich", "html_fallback": "HTML", "plain_fallback": ""}[path]
					if final.mode != expectedMode {
						t.Fatalf("final mode=%q, want %q", final.mode, expectedMode)
					}
					visible := final.body
					if final.mode == "HTML" {
						visible = html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(visible, ""))
						if fixture.Code != nil {
							var code []string
							for _, match := range regexp.MustCompile(`(?s)<code(?:\s[^>]*)?>(.*?)</code>`).FindAllStringSubmatch(final.body, -1) {
								code = append(code, html.UnescapeString(match[1]))
							}
							if !slices.Equal(code, fixture.Code) {
								t.Errorf("literal code changed or fence language leaked: got %q, want %q", code, fixture.Code)
							}
						}
					}
					fixture.Check(t, visible, html.UnescapeString(final.body))
					if path == "plain_fallback" && final.body != fixture.Body {
						t.Error("plain fallback lost original content")
					}
				})
			}
		}
	}
}
