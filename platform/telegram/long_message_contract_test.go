package telegram

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
	tgbot "github.com/go-telegram/bot"
)

func TestLongMessageFallbackPreservesContentAndRouting(t *testing.T) {
	for _, operation := range []string{"reply", "send", "buttons"} {
		for _, order := range []string{"length_first", "parse_then_length"} {
			for _, chunkMode := range []string{"html", "plain"} {
				t.Run(operation+"/"+order+"/"+chunkMode, func(t *testing.T) {
					content := strings.Repeat("界😀<&>x", 1700)
					fixture := newLongMessageFixture(t, operation, order, chunkMode, false)
					if err := fixture.deliver(operation, content); err != nil {
						t.Fatal(err)
					}
					messages := fixture.messages()
					if len(messages) < 2 {
						t.Fatalf("delivered %d messages, want multiple", len(messages))
					}
					var restored strings.Builder
					for _, message := range messages {
						visible := message.text
						if message.mode == "HTML" {
							visible = html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(visible, ""))
						}
						if !utf8.ValidString(visible) || utf8.RuneCountInString(visible) > telegramMaxMessageLen {
							t.Fatalf("invalid or oversized visible chunk: %d runes", utf8.RuneCountInString(visible))
						}
						restored.WriteString(visible)
					}
					if got := restored.String(); got != content {
						t.Fatalf("content changed across chunks: got %d runes, want %d; escaped HTML leaked=%v", utf8.RuneCountInString(got), utf8.RuneCountInString(content), strings.Contains(got, "&lt;"))
					}
				})
			}
		}
	}
}

func TestLongMessageFailureStopsAfterDeliveredPrefix(t *testing.T) {
	for _, operation := range []string{"reply", "send", "buttons"} {
		t.Run(operation, func(t *testing.T) {
			fixture := newLongMessageFixture(t, operation, "length_first", "html", true)
			err := fixture.deliver(operation, strings.Repeat("payload界", 2000))
			if err == nil || !strings.Contains(err.Error(), "blocked second chunk") {
				t.Fatalf("error=%v", err)
			}
			if got := len(fixture.messages()); got != 1 {
				t.Fatalf("delivered %d chunks after failure, want only the prefix", got)
			}
			if got := fixture.chunkCalls(); got != 2 {
				t.Fatalf("made %d chunk attempts, want one delivery and one failure", got)
			}
		})
	}
}

func TestLongMessagePreservesWhitespaceAtChunkBoundary(t *testing.T) {
	for _, operation := range []string{"reply", "send", "buttons"} {
		t.Run(operation, func(t *testing.T) {
			content := strings.Repeat("x", 4095) + " " + strings.Repeat("y", 4095) + " " + strings.Repeat("z", 20)
			fixture := newLongMessageFixture(t, operation, "length_first", "html", false)
			if err := fixture.deliver(operation, content); err != nil {
				t.Fatal(err)
			}
			var restored strings.Builder
			for _, message := range fixture.messages() {
				restored.WriteString(html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(message.text, "")))
			}
			if restored.String() != content {
				t.Fatal("whitespace at a fragment boundary was lost")
			}
		})
	}
}

func TestLongMessageDoesNotReinterpretMidlineMarkdown(t *testing.T) {
	for _, operation := range []string{"reply", "send", "buttons"} {
		for _, marker := range []string{"# literal <tag> & ", "- literal <tag> & "} {
			t.Run(operation+"/"+marker[:1], func(t *testing.T) {
				content := strings.Repeat("x", telegramMaxMessageLen) + marker + strings.Repeat("z", telegramMaxMessageLen)
				fixture := newLongMessageFixture(t, operation, "length_first", "html", false)
				if err := fixture.deliver(operation, content); err != nil {
					t.Fatal(err)
				}
				var restored strings.Builder
				for _, message := range fixture.messages() {
					restored.WriteString(html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(message.text, "")))
				}
				if restored.String() != content {
					t.Fatal("mid-line literal became Markdown after splitting")
				}
			})
		}
	}
}

func TestLongCodeFallbackPreservesLiteralOperators(t *testing.T) {
	for _, operation := range []string{"reply", "send", "buttons"} {
		for _, mode := range []string{"html", "plain", "length_rejected"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				const count = 260
				content := "```python3\n" + strings.Repeat("fn(*args, **kwargs) # <tag> & a*b*c\n", count) + "```"
				fixture := newLongMessageFixture(t, operation, "length_first", mode, false)
				if err := fixture.deliver(operation, content); err != nil {
					t.Fatal(err)
				}
				messages := fixture.messages()
				if len(messages) < 2 {
					t.Fatalf("delivered %d messages, want multiple", len(messages))
				}
				var restored strings.Builder
				for _, message := range messages {
					text := message.text
					if message.mode == "HTML" {
						text = html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(text, ""))
					}
					if strings.Contains(text, "&lt;") || strings.Contains(text, "<pre>") {
						t.Error("transport markup leaked into code")
					}
					restored.WriteString(text)
				}
				for _, literal := range []string{"fn(*args, **kwargs)", "# <tag> & a*b*c"} {
					if got := strings.Count(restored.String(), literal); got != count {
						t.Errorf("literal %q survived %d times, want %d", literal, got, count)
					}
				}
			})
		}
	}
}

type longWireMessage struct{ text, mode string }
type longMessageFixture struct {
	platform      *Platform
	mu            sync.Mutex
	delivered     []longWireMessage
	chunkAttempts int
}

// Only the external native endpoint is rejected. The fallback uses the real
// bot SDK and the public operation, with every attempt inspected at HTTP.
func newLongMessageFixture(t *testing.T, operation, order, chunkMode string, failSecond bool) *longMessageFixture {
	t.Helper()
	f := &longMessageFixture{}
	initialAttempt := 0
	chunking := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fail := func(description string) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": description})
		}
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method %s", r.Method)
			fail("unexpected method")
			return
		}
		if r.URL.Path == "/botfixture-only/sendRichMessage" {
			var payload sendRichMessageParams
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				fail("bad JSON")
				return
			}
			if fmt.Sprint(payload.ChatID) != "1234" || payload.MessageThreadID != 55 {
				t.Error("native destination changed")
			}
			if operation == "reply" {
				if payload.ReplyParameters == nil || payload.ReplyParameters.MessageID != 42 {
					t.Error("lost native reply target")
				}
			} else if payload.ReplyParameters != nil {
				t.Error("native Send became a reply")
			}
			fail("unknown method")
			return
		}
		if r.URL.Path != "/botfixture-only/sendMessage" {
			t.Errorf("unexpected route %s", r.URL.Path)
			fail("unexpected route")
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			fail("bad form")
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
			t.Error("fallback destination changed")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		first := len(f.delivered) == 0
		target := r.FormValue("reply_parameters")
		if operation == "reply" && first {
			var reply struct {
				MessageID int `json:"message_id"`
			}
			if err := json.Unmarshal([]byte(target), &reply); err != nil || reply.MessageID != 42 {
				t.Error("lost first-chunk reply target")
			}
		} else if target != "" {
			t.Errorf("%s unexpectedly replies after %d deliveries: %s", operation, len(f.delivered), target)
		}
		markup := r.FormValue("reply_markup")
		if operation == "buttons" && first {
			var keyboard struct {
				InlineKeyboard [][]struct {
					Text string `json:"text"`
					Data string `json:"callback_data"`
				} `json:"inline_keyboard"`
			}
			if err := json.Unmarshal([]byte(markup), &keyboard); err != nil || len(keyboard.InlineKeyboard) != 1 || len(keyboard.InlineKeyboard[0]) != 1 || keyboard.InlineKeyboard[0][0].Data != "cmd:/history stable" {
				t.Errorf("button target changed: %s", markup)
			}
		} else if markup != "" {
			t.Error("keyboard repeated on a later chunk or added to a plain operation")
		}
		if !chunking {
			initialAttempt++
			if order == "parse_then_length" && initialAttempt == 1 {
				fail("Bad Request: can't parse entities")
				return
			}
			chunking = true
			fail("Bad Request: message is too long")
			return
		}
		f.chunkAttempts++
		if failSecond && len(f.delivered) == 1 {
			fail("blocked second chunk")
			return
		}
		mode := r.FormValue("parse_mode")
		if mode == "HTML" && !validLongFixtureHTML(r.FormValue("text")) {
			fail("Bad Request: can't parse entities")
			return
		}
		if chunkMode == "plain" && mode == "HTML" {
			fail("Bad Request: can't parse entities")
			return
		}
		if chunkMode == "length_rejected" && mode == "HTML" {
			fail("Bad Request: message is too long")
			return
		}
		if chunkMode == "html" && mode != "HTML" {
			t.Error("HTML-capable chunk path degraded unnecessarily")
		}
		f.delivered = append(f.delivered, longWireMessage{text: r.FormValue("text"), mode: mode})
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99,"chat":{"id":1234,"type":"private"}}}`))
	}))
	t.Cleanup(server.Close)
	bot, err := tgbot.New("fixture-only", tgbot.WithSkipGetMe(), tgbot.WithServerURL(server.URL), tgbot.WithHTTPClient(2*time.Second, server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	f.platform = &Platform{token: "fixture-only", bot: bot, httpClient: &http.Client{Timeout: 2 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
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
	return f
}

// The fixture uses Telegram's boolean blockquote attribute, then checks tag
// balance with the standard XML parser. No production formatter computes the
// expected content or decides whether a broken chunk should be accepted.
func validLongFixtureHTML(text string) bool {
	text = strings.ReplaceAll(text, "<blockquote expandable>", `<blockquote expandable="true">`)
	decoder := xml.NewDecoder(strings.NewReader("<root>" + text + "</root>"))
	for {
		_, err := decoder.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
	}
}
func (f *longMessageFixture) deliver(operation, content string) error {
	rc := replyContext{chatID: 1234, threadID: 55, messageID: 42}
	switch operation {
	case "reply":
		return f.platform.Reply(context.Background(), rc, content)
	case "send":
		return f.platform.Send(context.Background(), rc, content)
	default:
		return f.platform.SendWithButtons(context.Background(), rc, content, [][]core.ButtonOption{{{Text: "History", Data: "cmd:/history stable"}}})
	}
}
func (f *longMessageFixture) messages() []longWireMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]longWireMessage(nil), f.delivered...)
}

func (f *longMessageFixture) chunkCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chunkAttempts
}
