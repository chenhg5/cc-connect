package weixin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// Expected logical content is built independently from source literals. These
// contracts reach public Reply/Send and the actual ilink JSON boundary; they do
// not call the production splitter to calculate expected payloads.
func TestLongDeliveryContentContract(t *testing.T) {
	type fixture struct {
		name, body, logical, join string
		code                      bool
		minimum                   int
	}
	var fixtures []fixture
	for _, n := range []int{3799, 3800, 3801} {
		body := strings.Repeat("甲", n-2) + "🚀 "
		if n > 3800 {
			body = strings.Repeat("甲", n-1) + "🚀"
		}
		minimum := 1
		if n > 3800 {
			minimum = 2
		}
		fixtures = append(fixtures, fixture{name: fmt.Sprintf("boundary_%d", n), body: body, logical: body, minimum: minimum})
	}
	// The gateway cannot carry a standalone blank text item. Ordinary blank
	// fragments are omitted; spaces in meaningful fragments remain exact.
	tail := strings.Repeat("甲", 3799) + "🚀"
	fixtures = append(fixtures, fixture{name: "blank_tail_not_a_delivery_error", body: tail + " ", logical: tail, minimum: 1})
	parts := longDeliveryParts()
	fixtures = append(fixtures, fixture{name: "blank_middle_not_a_delivery_error", body: parts[0] + "\n" + strings.Repeat(" ", 3800) + "\n" + parts[2], logical: parts[0] + "\n" + parts[2], join: "\n", minimum: 2})
	prose := strings.Join(parts, "\n")
	fixtures = append(fixtures, fixture{name: "unicode_lines_cached_context", body: prose, logical: prose, join: "\n", minimum: 3})
	var code []string
	for i := 0; i < 200; i++ {
		code = append(code, fmt.Sprintf("    row_%03d = f(*args, **kwargs) * a*b*c <tag>&  ", i))
	}
	logical := strings.Join(code, "\n")
	fixtures = append(fixtures, fixture{name: "code_whitespace_and_operators", body: "```python3\n" + logical + "\n```", logical: logical, join: "\n", code: true, minimum: 2})
	blankCode := "    start = f(*args, **kwargs)" + strings.Repeat("x", 2000) + "\n" + strings.Repeat(" ", 3000) + "\n    end = a*b*c" + strings.Repeat("y", 2000)
	fixtures = append(fixtures, fixture{name: "blank_code_fragment_is_preserved", body: "```python3\n" + blankCode + "\n```", logical: blankCode, join: "\n", code: true, minimum: 3})
	for _, route := range []string{"reply", "send_inbound", "send_push"} {
		for _, fixture := range fixtures {
			t.Run(route+"/"+fixture.name, func(t *testing.T) {
				f := newLongDeliveryEndpoint(t, "", nil)
				rc := f.replyContext(route)
				if strings.Contains(fixture.name, "cached_context") {
					rc.contextToken = ""
				}
				if err := sendLongDelivery(context.Background(), f.platform, rc, route, fixture.body); err != nil {
					t.Fatal(err)
				}
				requests := f.snapshot()
				if len(requests) < fixture.minimum {
					t.Fatalf("requests=%d, want at least %d", len(requests), fixture.minimum)
				}
				if strings.HasPrefix(fixture.name, "boundary_") && utf8.RuneCountInString(fixture.body) <= 3800 && len(requests) != 1 {
					t.Fatal("short message was split unnecessarily")
				}
				var fragments []string
				for _, req := range requests {
					text := checkLongDeliveryEnvelope(t, req)
					if fixture.code {
						text = unwrapLongDeliveryCode(t, text)
					}
					fragments = append(fragments, text)
				}
				checkLongDeliveryIDs(t, requests)
				if got := strings.Join(fragments, fixture.join); got != fixture.logical {
					t.Fatalf("logical content changed (got %d runes, want %d)", utf8.RuneCountInString(got), utf8.RuneCountInString(fixture.logical))
				}
				if route == "send_push" {
					// Several chunks consume one logical push. A second public
					// Send must fail without making another HTTP request.
					if err := f.platform.Send(context.Background(), rc, "next push"); err == nil {
						t.Fatal("push quota was not retained")
					}
					if len(f.snapshot()) != len(requests) {
						t.Fatal("exhausted push quota reached HTTP")
					}
				}
			})
		}
	}
}

func TestLongDeliveryPartialFailureContract(t *testing.T) {
	parts := longDeliveryParts()
	for _, route := range []string{"reply", "send_inbound", "send_push"} {
		for _, failure := range []string{"generic", "throttle"} {
			t.Run(route+"/"+failure, func(t *testing.T) {
				f := newLongDeliveryEndpoint(t, failure, nil)
				err := sendLongDelivery(context.Background(), f.platform, f.replyContext(route), route, strings.Join(parts, "\n"))
				if err == nil || !strings.Contains(err.Error(), "2/3") {
					t.Fatalf("missing partial delivery error: %v", err)
				}
				requests := f.snapshot()
				wantCount := 3 // accepted chunk, rejected chunk, one warning
				if failure == "throttle" {
					wantCount = 2
				}
				if len(requests) != wantCount {
					t.Fatalf("requests=%d, want %d; accepted prefix must not replay", len(requests), wantCount)
				}
				for i, req := range requests {
					text := checkLongDeliveryEnvelope(t, req)
					if i < 2 && text != parts[i] {
						t.Fatalf("chunk %d changed or replayed", i+1)
					}
					if i == 2 && (!strings.Contains(text, "⚠️") || text == parts[0] || text == parts[2]) {
						t.Fatal("expected one incomplete-delivery warning, not a replay or suffix")
					}
				}
				if failure == "throttle" && !strings.Contains(err.Error(), "ret=-2") {
					t.Fatalf("lost throttle cause: %v", err)
				}
				checkLongDeliveryIDs(t, requests)
			})
		}
	}
}

func TestLongDeliveryCancellationContract(t *testing.T) {
	parts := longDeliveryParts()
	for _, route := range []string{"reply", "send_inbound", "send_push"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// API post closes the fully-read first response before returning.
			// Cancelling there selects a precise between-chunk boundary, with
			// no scheduler sleeps or cancellation during the first send.
			f := newLongDeliveryEndpoint(t, "", cancel)
			err := sendLongDelivery(ctx, f.platform, f.replyContext(route), route, strings.Join(parts, "\n"))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v, want cancellation", err)
			}
			requests := f.snapshot()
			if len(requests) != 1 || checkLongDeliveryEnvelope(t, requests[0]) != parts[0] {
				t.Fatal("cancellation sent a suffix, notice, or repeated prefix")
			}
		})
	}
}

func longDeliveryParts() []string {
	return []string{"FIRST " + strings.Repeat("甲🚀", 1400), "SECOND " + strings.Repeat("乙🧪", 1400), "THIRD " + strings.Repeat("丙📜", 1400)}
}

func sendLongDelivery(ctx context.Context, p *Platform, rc *replyContext, route, body string) error {
	if route == "reply" {
		return p.Reply(ctx, rc, body)
	}
	return p.Send(ctx, rc, body)
}

func checkLongDeliveryEnvelope(t *testing.T, req sendMessageReq) string {
	t.Helper()
	if req.Msg.ToUserID != "fixture-peer" || req.Msg.ContextToken != "fixture-context" || req.Msg.FromUserID != "" || req.Msg.MessageType != 2 || req.Msg.MessageState != 2 {
		t.Fatalf("wrong outbound envelope: %+v", req.Msg)
	}
	if len(req.Msg.ItemList) != 1 || req.Msg.ItemList[0].Type != 1 || req.Msg.ItemList[0].TextItem == nil {
		t.Fatal("expected one text item")
	}
	text := req.Msg.ItemList[0].TextItem.Text
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > 3800 || text == "" {
		t.Fatal("empty, invalid, or over-budget fragment")
	}
	return text
}

func checkLongDeliveryIDs(t *testing.T, requests []sendMessageReq) {
	t.Helper()
	seen := make(map[string]bool)
	for _, req := range requests {
		id := req.Msg.ClientID
		if !strings.HasPrefix(id, "cc-") || seen[id] {
			t.Fatal("missing or reused per-request client ID")
		}
		seen[id] = true
	}
}

func unwrapLongDeliveryCode(t *testing.T, text string) string {
	t.Helper()
	lines := strings.Split(text, "\n")
	if lines[0] == "```python3" {
		if len(lines) < 3 || lines[len(lines)-1] != "```" {
			t.Fatal("unbalanced transport code fence")
		}
		return strings.Join(lines[1:len(lines)-1], "\n")
	}
	// Plain code is also valid: these tests preserve source content without
	// requiring raw Markdown presentation, which is separately tracked.
	if strings.Contains(text, "```") {
		t.Fatal("partial or altered transport fence")
	}
	return text
}

type longDeliveryEndpoint struct {
	platform *Platform
	mu       sync.Mutex
	requests []sendMessageReq
}

func (f *longDeliveryEndpoint) snapshot() []sendMessageReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sendMessageReq(nil), f.requests...)
}
func (f *longDeliveryEndpoint) replyContext(route string) *replyContext {
	if route != "send_push" {
		f.platform.sendQuotaTimes = []time.Time{time.Now()}
	}
	return &replyContext{peerUserID: "fixture-peer", contextToken: "fixture-context", inbound: route == "send_inbound"}
}

type longDeliveryClosingBody struct {
	io.ReadCloser
	afterClose func()
}

func (b *longDeliveryClosingBody) Close() error {
	err := b.ReadCloser.Close()
	b.afterClose()
	return err
}

func newLongDeliveryEndpoint(t *testing.T, failure string, afterFirstClose func()) *longDeliveryEndpoint {
	t.Helper()
	f := &longDeliveryEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/ilink/bot/sendmessage" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected route", 400)
			return
		}
		var req sendMessageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "invalid JSON", 400)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		index := len(f.requests)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if index == 2 && failure == "generic" {
			_, _ = w.Write([]byte(`{"ret":1234,"errmsg":"fixture chunk failure"}`))
			return
		}
		if index == 2 && failure == "throttle" {
			_, _ = w.Write([]byte(`{"ret":-2,"errmsg":"prepare failed"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ret":0}`))
	}))
	t.Cleanup(server.Close)
	t.Cleanup(server.Client().CloseIdleConnections)
	platform, err := New(map[string]any{"token": "fixture-only", "base_url": server.URL, "burst_limit": 1, "burst_window_secs": 3600, "allow_from": "fixture-peer"})
	if err != nil {
		t.Fatal(err)
	}
	f.platform = platform.(*Platform)
	f.platform.setContextToken("decoy-peer", "wrong-context")
	f.platform.setContextToken("fixture-peer", "fixture-context")
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	var closeOnce sync.Once
	f.platform.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != target.Scheme || r.URL.Host != target.Host {
			return nil, fmt.Errorf("unexpected ilink destination")
		}
		response, err := transport.RoundTrip(r)
		if response != nil && afterFirstClose != nil {
			response.Body = &longDeliveryClosingBody{ReadCloser: response.Body, afterClose: func() { closeOnce.Do(afterFirstClose) }}
		}
		return response, err
	})
	return f
}
