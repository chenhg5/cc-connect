package slack

import (
	"context"
	"encoding/json"
	"math"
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

func TestParseStreamingCardDebounce(t *testing.T) {
	valid := []struct {
		in   any
		want time.Duration
	}{
		{nil, 0},
		{"", 0},
		{"0", 0},
		{"0s", 0},
		{"1.2s", 1200 * time.Millisecond},
		{"500ms", 500 * time.Millisecond},
		{0, 0},
		{2, 2 * time.Second},
		{int64(3), 3 * time.Second},
		{1.5, 1500 * time.Millisecond},
	}
	for _, tc := range valid {
		got, err := parseStreamingCardDebounce(tc.in)
		if err != nil {
			t.Fatalf("parseStreamingCardDebounce(%#v) unexpected err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("parseStreamingCardDebounce(%#v) = %v, want %v", tc.in, got, tc.want)
		}
	}

	invalid := []any{"-1s", "bogus", -1, int64(-2), -0.5, math.NaN(), math.Inf(1), true}
	for _, in := range invalid {
		if _, err := parseStreamingCardDebounce(in); err == nil {
			t.Fatalf("parseStreamingCardDebounce(%#v) expected error, got nil", in)
		}
	}
}

func TestStreamingCard_DebounceEmitsCompleteParagraphOnPause(t *testing.T) {
	var (
		mu      sync.Mutex
		posts   []string
		updates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			mu.Lock()
			posts = append(posts, r.FormValue("text"))
			mu.Unlock()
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

	p := &Platform{client: slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/")), streamingCardDebounce: 50 * time.Millisecond}
	sc, err := p.CreateStreamingCard(context.Background(), replyContext{channel: "C1", timestamp: "1700.0"})
	if err != nil {
		t.Fatalf("CreateStreamingCard: %v", err)
	}

	_ = sc.Update(context.Background(), "part 1")
	time.Sleep(20 * time.Millisecond)
	_ = sc.Update(context.Background(), "part 1 + part 2")
	time.Sleep(20 * time.Millisecond)
	_ = sc.Update(context.Background(), "part 1 + part 2 + part 3")

	mu.Lock()
	early := len(posts)
	mu.Unlock()
	if early != 0 {
		t.Fatalf("premature postMessage calls during active stream = %d, want 0", early)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(posts)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Finalizing with the same content must not post or edit again.
	if err := sc.Finalize(context.Background(), "part 1 + part 2 + part 3"); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	mu.Lock()
	gotPosts := append([]string(nil), posts...)
	gotUpdates := append([]string(nil), updates...)
	mu.Unlock()
	if len(gotPosts) != 1 || gotPosts[0] != "part 1 + part 2 + part 3" || len(gotUpdates) != 0 {
		t.Fatalf("posts=%#v updates=%#v, want single coalesced post and 0 updates", gotPosts, gotUpdates)
	}
}

func TestStreamingCard_DebounceCanceledByFinalizeAndContext(t *testing.T) {
	var (
		mu      sync.Mutex
		posts   []string
		updates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			mu.Lock()
			posts = append(posts, r.FormValue("text"))
			mu.Unlock()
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

	// Case 1: Finalize cancels armed debounce and posts final text once.
	c1 := &slackStreamingCard{client: client, channel: "C1", debounce: 60 * time.Millisecond}
	_ = c1.Update(context.Background(), "partial")
	if err := c1.Finalize(context.Background(), "final"); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	time.Sleep(130 * time.Millisecond)

	mu.Lock()
	gotPosts := append([]string(nil), posts...)
	gotUpdates := append([]string(nil), updates...)
	posts, updates = nil, nil
	mu.Unlock()
	if len(gotPosts) != 1 || gotPosts[0] != "final" || len(gotUpdates) != 0 {
		t.Fatalf("Finalize case: posts=%#v updates=%#v, want single post [\"final\"]", gotPosts, gotUpdates)
	}

	// Case 2: Canceled context skips deferred flush.
	c2 := &slackStreamingCard{client: client, channel: "C1", debounce: 40 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	_ = c2.Update(ctx, "should not post")
	cancel()
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	gotPosts = append([]string(nil), posts...)
	mu.Unlock()
	if len(gotPosts) != 0 {
		t.Fatalf("canceled ctx case: posts=%#v, want 0", gotPosts)
	}
}
