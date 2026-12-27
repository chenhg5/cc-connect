package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	slackapi "github.com/slack-go/slack"
)

// Expected payloads are independent of both the renderer and the splitter.
func TestSlackLongDeliveryContract(t *testing.T) {
	code := strings.Repeat("x", 80000) + "*[]_\t  "
	for _, operation := range []string{"reply", "send"} {
		for _, thread := range []string{"", "1700000000.000123"} {
			for _, fixture := range []struct {
				name, input string
				want        []string
			}{
				{"short_rendering", "# Topic\n**bold** [label](https://example.invalid/r?a=1&b=2) `*code*`", []string{"*Topic*\n*bold* <https://example.invalid/r?a=1&b=2|label> `*code*`"}},
				{"below_limit", strings.Repeat("a", 39999), []string{strings.Repeat("a", 39999)}},
				{"at_limit", strings.Repeat("a", 40000), []string{strings.Repeat("a", 40000)}},
				{"above_limit", strings.Repeat("a", 40001), []string{strings.Repeat("a", 40000), "a"}},
				{"three_chunks", strings.Repeat("a", 40000) + strings.Repeat("b", 40000) + "TAIL", []string{strings.Repeat("a", 40000), strings.Repeat("b", 40000), "TAIL"}},
				{"unicode", strings.Repeat("你😀", 20001), []string{strings.Repeat("你😀", 20000), "你😀"}},
				{"line_boundary", strings.Repeat("p", 39999) + "\nend", []string{strings.Repeat("p", 39999) + "\n", "end"}},
				{"fenced_code", "```sh\n" + code + "\n```", []string{"```sh\n" + code[:39990] + "\n```", "```sh\n" + code[39990:79980] + "\n```", "```sh\n" + code[79980:] + "\n```"}},
				{"native_link_boundary", strings.Repeat("p", 39995) + "[label](https://example.invalid/r?a=1&b=2)TAIL", []string{strings.Repeat("p", 39995), "<https://example.invalid/r?a=1&b=2|label>TAIL"}},
				{"inline_code_boundary", strings.Repeat("p", 39995) + "`*a [link](x)*`TAIL", []string{strings.Repeat("p", 39995), "`*a [link](x)*`TAIL"}},
				{"unclosed_code", "```sh\n" + code, []string{"```sh\n" + code[:39990] + "\n```", "```sh\n" + code[39990:79980] + "\n```", "```sh\n" + code[79980:] + "\n```"}},
				{"blank_transport_unicode", strings.Repeat("　", 40000) + "end", []string{"end"}},
				{"all_blank", strings.Repeat(" ", 80000), nil},
				{"indented_closing_code", "```sh\n" + code + "\n\t```", []string{"```sh\n" + code[:39990] + "\n```", "```sh\n" + code[39990:79980] + "\n```", "```sh\n" + code[79980:] + "\n\t```"}},
				{"blank_transport", strings.Repeat(" ", 40000) + "end", []string{"end"}},
				{"blank_code", "```\n" + strings.Repeat(" ", 80000) + "\n```", []string{"```\n" + strings.Repeat(" ", 39992) + "\n```", "```\n" + strings.Repeat(" ", 39992) + "\n```", "```\n" + strings.Repeat(" ", 16) + "\n```"}},
				{"long_inline_code", "`" + strings.Repeat("x", 80000) + "`", []string{"```\n" + strings.Repeat("x", 39992) + "\n```", "```\n" + strings.Repeat("x", 39992) + "\n```", "```\n" + strings.Repeat("x", 16) + "\n```"}},
			} {
				t.Run(fmt.Sprintf("%s/thread_%t/%s", operation, thread != "", fixture.name), func(t *testing.T) {
					f := newSlackLongEndpoint(t, 0, "")
					if err := f.call(context.Background(), operation, thread, fixture.input); err != nil {
						t.Fatal(err)
					}
					f.assertMessages(t, thread, fixture.want)
					if got := int(f.attempts.Load()); got != len(fixture.want) {
						t.Fatalf("transport attempts=%d want=%d", got, len(fixture.want))
					}
				})
			}
		}
	}
}

func TestSlackLongFailureStopsPrefixContract(t *testing.T) {
	for _, operation := range []string{"reply", "send"} {
		for _, thread := range []string{"", "1700000000.000123"} {
			for _, mode := range []string{"api", "http", "rate", "transport"} {
				for _, failAt := range []int{1, 2} {
					t.Run(fmt.Sprintf("%s/thread_%t/%s/at_%d", operation, thread != "", mode, failAt), func(t *testing.T) {
						f := newSlackLongEndpoint(t, failAt, mode)
						err := f.call(context.Background(), operation, thread, strings.Repeat("a", 40000)+strings.Repeat("b", 40000)+"TAIL")
						if err == nil {
							t.Fatal("failure was swallowed")
						}
						if mode == "rate" {
							var limited *slackapi.RateLimitedError
							if !errors.As(err, &limited) || limited.RetryAfter != 11*time.Second {
								t.Fatalf("rate-limit details lost: %v", err)
							}
						}
						if mode == "http" {
							var status slackapi.StatusCodeError
							if !errors.As(err, &status) || status.Code != http.StatusServiceUnavailable {
								t.Fatalf("HTTP status identity lost: %v", err)
							}
						}
						if mode == "transport" && !errors.Is(err, errSlackLongTransportFailure) {
							t.Fatalf("transport error identity lost: %v", err)
						}
						if mode == "api" && !strings.Contains(err.Error(), "channel_not_found") {
							t.Fatalf("API rejection lost: %v", err)
						}
						if f.attempts.Load() != int32(failAt) {
							t.Fatalf("retried prefix or sent later chunk: attempts=%d want=%d", f.attempts.Load(), failAt)
						}
						wire := failAt
						if mode == "transport" {
							wire--
						}
						want := make([]string, wire)
						for i := range want {
							want[i] = strings.Repeat(string(rune('a'+i)), 40000)
						}
						f.assertMessages(t, thread, want)
					})
				}
			}
		}
	}
}

func TestSlackLongCancellationContract(t *testing.T) {
	for _, operation := range []string{"reply", "send"} {
		for _, thread := range []string{"", "1700000000.000123"} {
			for _, phase := range []string{"before", "between", "during", "complete"} {
				t.Run(fmt.Sprintf("%s/thread_%t/%s", operation, thread != "", phase), func(t *testing.T) {
					f := newSlackLongEndpoint(t, 0, "")
					ctx, cancel := context.WithCancel(context.Background())
					t.Cleanup(cancel)
					entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
					var once sync.Once
					unblock := func() { once.Do(func() { close(release) }) }
					f.afterResponse = func(r *http.Request, resp *http.Response) (*http.Response, error) {
						if f.attempts.Load() != 1 {
							return resp, nil
						}
						if phase == "between" {
							body, err := io.ReadAll(resp.Body)
							_ = resp.Body.Close()
							if err != nil {
								return nil, err
							}
							resp.Body = io.NopCloser(bytes.NewReader(body))
							cancel() // SDK can still parse success; next chunk must not start.
							return resp, nil
						}
						if phase == "during" || phase == "complete" {
							close(entered)
							select {
							case <-r.Context().Done():
								_ = resp.Body.Close()
								return nil, r.Context().Err()
							case <-release:
							}
						}
						return resp, nil
					}
					if phase == "before" {
						cancel()
					}
					finished := make(chan struct{})
					go func() {
						defer close(finished)
						done <- f.call(ctx, operation, thread, strings.Repeat("a", 40000)+strings.Repeat("b", 40000)+"TAIL")
					}()
					t.Cleanup(func() { cancel(); unblock(); waitSlackLongBoundary(t, finished) })
					if phase == "during" || phase == "complete" {
						waitSlackLongBoundary(t, entered)
						if phase == "during" {
							cancel()
						} else {
							unblock()
						}
					}
					waitSlackLongBoundary(t, finished)
					err := <-done
					var want []string
					switch phase {
					case "complete":
						if err != nil {
							t.Fatal(err)
						}
						want = []string{strings.Repeat("a", 40000), strings.Repeat("b", 40000), "TAIL"}
					case "before":
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("cancellation lost: %v", err)
						}
					default:
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("cancellation lost: %v", err)
						}
						want = []string{strings.Repeat("a", 40000)}
					}
					f.assertMessages(t, thread, want)
					if f.attempts.Load() != int32(len(want)) {
						t.Fatalf("canceled operation retried: attempts=%d want=%d", f.attempts.Load(), len(want))
					}
				})
			}
		}
	}
}

func TestSlackLongInvalidContextAndOversizedReference(t *testing.T) {
	for _, operation := range []string{"reply", "send"} {
		for _, invalid := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/invalid_context_%t", operation, invalid), func(t *testing.T) {
				f := newSlackLongEndpoint(t, 0, "")
				var rc any = replyContext{channel: "C-long"}
				body := "prefix<https://example.invalid/" + strings.Repeat("p", 40000) + "|target>suffix"
				if invalid {
					rc = "invalid"
				}
				var err error
				if operation == "reply" {
					err = f.platform.Reply(context.Background(), rc, body)
				} else {
					err = f.platform.Send(context.Background(), rc, body)
				}
				if err == nil || f.attempts.Load() != 0 || len(f.snapshot()) != 0 {
					t.Fatalf("invalid operation sent a prefix: err=%v attempts=%d", err, f.attempts.Load())
				}
			})
		}
	}
}

var errSlackLongTransportFailure = errors.New("fixture transport failure")

type slackLongEndpoint struct {
	platform      *Platform
	mu            sync.Mutex
	requests      []url.Values
	attempts      atomic.Int32
	afterResponse func(*http.Request, *http.Response) (*http.Response, error)
}

func newSlackLongEndpoint(t *testing.T, failAt int, mode string) *slackLongEndpoint {
	t.Helper()
	f := &slackLongEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/chat.postMessage" {
			t.Errorf("unexpected Slack request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "not allowed", http.StatusForbidden)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, r.PostForm)
		n := len(f.requests)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == failAt {
			switch mode {
			case "api":
				_, _ = io.WriteString(w, `{"ok":false,"error":"channel_not_found"}`)
				return
			case "http":
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			case "rate":
				w.Header().Set("Retry-After", "11")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": r.PostForm.Get("channel"), "ts": fmt.Sprintf("1700000000.%06d", n)})
	}))
	t.Cleanup(server.Close)
	allowed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: slackLongRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != allowed.Scheme || r.URL.Host != allowed.Host || r.URL.Path != "/api/chat.postMessage" || r.Method != http.MethodPost {
			return nil, errors.New("fixture refused non-loopback or unexpected request")
		}
		n := f.attempts.Add(1)
		if mode == "transport" && int(n) == failAt {
			return nil, errSlackLongTransportFailure
		}
		resp, err := transport.RoundTrip(r)
		if err == nil && f.afterResponse != nil {
			return f.afterResponse(r, resp)
		}
		return resp, err
	}), Timeout: 10 * time.Second}
	f.platform = &Platform{client: slackapi.New("xoxb-fixture", slackapi.OptionAPIURL(server.URL+"/api/"), slackapi.OptionHTTPClient(client))}
	return f
}

func (f *slackLongEndpoint) call(ctx context.Context, operation, thread, content string) error {
	rc := replyContext{channel: "C-long", timestamp: thread}
	if operation == "reply" {
		return f.platform.Reply(ctx, rc, content)
	}
	return f.platform.Send(ctx, rc, content)
}

func (f *slackLongEndpoint) snapshot() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.requests...)
}

func (f *slackLongEndpoint) assertMessages(t *testing.T, thread string, want []string) {
	t.Helper()
	requests := f.snapshot()
	got := make([]string, 0, len(requests))
	for _, r := range requests {
		if r.Get("channel") != "C-long" || r.Get("thread_ts") != thread {
			t.Fatalf("channel/thread changed: channel=%q thread=%q", r.Get("channel"), r.Get("thread_ts"))
		}
		text := r.Get("text")
		if !utf8.ValidString(text) || utf8.RuneCountInString(text) > 40000 {
			t.Fatalf("unsafe payload: valid=%v runes=%d", utf8.ValidString(text), utf8.RuneCountInString(text))
		}
		got = append(got, text)
	}
	if len(want) == 0 {
		want = []string{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ordered payloads differ: got lengths=%v want lengths=%v", slackLongLengths(got), slackLongLengths(want))
	}
}

func slackLongLengths(items []string) []int {
	var lengths []int
	for _, s := range items {
		lengths = append(lengths, utf8.RuneCountInString(s))
	}
	return lengths
}

type slackLongRoundTrip func(*http.Request) (*http.Response, error)

func (f slackLongRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func waitSlackLongBoundary(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("Slack operation did not reach controlled boundary")
	}
}
