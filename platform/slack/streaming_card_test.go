package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

// TestStreamingCard_FinalizeFallsBackToFreshPostOnOversize covers the
// `msg_too_long` regression observed during v1.4.0-beta.1 QA: when an agent
// reply grew past Slack's chat.update text limit (~4000 bytes), Finalize
// failed with msg_too_long and the engine had to send a duplicate fallback
// message. After the fix, Finalize detects the overflow up-front and posts
// the full reply as a fresh message via chat.postMessage (which has a much
// larger 40k limit), so the engine sees success and no duplicate is sent.
func TestStreamingCard_FinalizeFallsBackToFreshPostOnOversize(t *testing.T) {
	var (
		postCalls   int32
		updateCalls int32
		lastPosted  string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat.postMessage":
			atomic.AddInt32(&postCalls, 1)
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			lastPosted = r.FormValue("text")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"channel": "C1",
				"ts":      "1700000000.0001",
			})
		case "/chat.update":
			atomic.AddInt32(&updateCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"channel": "C1",
				"ts":      "1700000000.0001",
				"text":    "edited",
			})
		default:
			t.Fatalf("unexpected slack API path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1"}

	// First (short) update posts the card via chat.postMessage.
	if err := card.Update(context.Background(), "hello"); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Fatalf("postMessage calls after first update = %d, want 1", got)
	}
	if card.ts == "" {
		t.Fatal("card.ts not set after first post")
	}

	// Oversized reply: bigger than slackUpdateMaxText. Finalize must NOT
	// hit chat.update (would 413 with msg_too_long); it should fall back
	// to a fresh postMessage with the full content.
	huge := strings.Repeat("a", slackUpdateMaxText+1024)
	if err := card.Finalize(context.Background(), huge); err != nil {
		t.Fatalf("Finalize (oversized): %v", err)
	}
	if got := atomic.LoadInt32(&updateCalls); got != 0 {
		t.Fatalf("chat.update calls = %d, want 0 (oversized payload should NOT touch chat.update)", got)
	}
	if got := atomic.LoadInt32(&postCalls); got != 2 {
		t.Fatalf("postMessage calls after oversized finalize = %d, want 2 (initial + fallback)", got)
	}
	if !strings.HasPrefix(lastPosted, "aaaa") || len(lastPosted) < len(huge) {
		t.Fatalf("oversized fallback postMessage text len=%d, want >= %d and prefixed with payload", len(lastPosted), len(huge))
	}
	if card.failed {
		t.Fatal("card marked failed despite successful oversized fallback")
	}
}

// TestStreamingCard_UpdateSkipsOversizedPayload ensures that once the rendered
// content crosses the chat.update size cap, subsequent Update() ticks become
// silent no-ops (the engine sees success, the partial card stays on the prior
// snapshot, and Finalize handles the full payload via postFresh).
func TestStreamingCard_UpdateSkipsOversizedPayload(t *testing.T) {
	var (
		postCalls   int32
		updateCalls int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat.postMessage":
			atomic.AddInt32(&postCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700000000.0001"})
		case "/chat.update":
			atomic.AddInt32(&updateCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700000000.0001", "text": "edited"})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1"}

	// First post — sets card.ts and bypasses the throttle.
	if err := card.Update(context.Background(), "hi"); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Fatalf("postMessage calls = %d, want 1", got)
	}

	// Drop the throttle so the next Update() is admissible, then feed it an
	// oversized payload — Update must silently skip without touching
	// chat.update.
	card.lastUpdate = card.lastUpdate.Add(-2 * cardUpdateMinInterval)
	huge := strings.Repeat("b", slackUpdateMaxText+100)
	if err := card.Update(context.Background(), huge); err != nil {
		t.Fatalf("oversized Update: %v", err)
	}
	if got := atomic.LoadInt32(&updateCalls); got != 0 {
		t.Fatalf("chat.update calls after oversized Update = %d, want 0 (silent skip)", got)
	}
}

func TestStreamingCard_TrailingFlushDeliversThrottledTail(t *testing.T) {
	var (
		mu      sync.Mutex
		updates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.1"})
		case "/chat.update":
			mu.Lock()
			updates = append(updates, r.FormValue("text"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.1", "text": r.FormValue("text")})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1", updateInterval: 40 * time.Millisecond}

	if err := card.Update(context.Background(), "first chunk"); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	if err := card.Update(context.Background(), "first chunk + middle"); err != nil {
		t.Fatalf("second Update: %v", err)
	}
	if err := card.Update(context.Background(), "first chunk + middle + tail"); err != nil {
		t.Fatalf("third Update: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(updates)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	got := append([]string(nil), updates...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "first chunk + middle + tail" {
		t.Fatalf("trailing chat.update calls = %#v, want single coalesced tail update", got)
	}
}

func TestStreamingCard_FinalizeCancelsTrailingFlush(t *testing.T) {
	var (
		mu      sync.Mutex
		updates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.2"})
		case "/chat.update":
			mu.Lock()
			updates = append(updates, r.FormValue("text"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.2", "text": r.FormValue("text")})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1", updateInterval: 60 * time.Millisecond}

	_ = card.Update(context.Background(), "initial")
	_ = card.Update(context.Background(), "stale buffered update")
	if err := card.Finalize(context.Background(), "final answer"); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	time.Sleep(140 * time.Millisecond)

	mu.Lock()
	got := append([]string(nil), updates...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "final answer" {
		t.Fatalf("chat.update calls after Finalize = %#v, want only [\"final answer\"]", got)
	}
}

func TestStreamingCard_TrailingFlushSkipsCanceledContext(t *testing.T) {
	var updateCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.3"})
		case "/chat.update":
			atomic.AddInt32(&updateCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.3", "text": "x"})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1", updateInterval: 50 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	_ = card.Update(ctx, "initial")
	_ = card.Update(ctx, "buffered before cancel")
	cancel()

	time.Sleep(120 * time.Millisecond)
	if got := atomic.LoadInt32(&updateCalls); got != 0 {
		t.Fatalf("chat.update calls after context cancel = %d, want 0", got)
	}
}

func TestStreamingCard_ImmediateUpdateCancelsPendingTimer(t *testing.T) {
	var (
		mu      sync.Mutex
		updates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.4"})
		case "/chat.update":
			mu.Lock()
			updates = append(updates, r.FormValue("text"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.4", "text": r.FormValue("text")})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1", updateInterval: 80 * time.Millisecond}

	_ = card.Update(context.Background(), "initial")
	_ = card.Update(context.Background(), "buffered")

	// Simulate the throttle window expiring so the next Update flushes synchronously
	// and must cancel the armed timer instead of issuing a second chat.update.
	card.mu.Lock()
	card.lastUpdate = card.lastUpdate.Add(-2 * card.updateInterval)
	card.mu.Unlock()

	_ = card.Update(context.Background(), "fresh immediate")
	time.Sleep(160 * time.Millisecond)

	mu.Lock()
	got := append([]string(nil), updates...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "fresh immediate" {
		t.Fatalf("chat.update calls = %#v, want only [\"fresh immediate\"]", got)
	}
}
