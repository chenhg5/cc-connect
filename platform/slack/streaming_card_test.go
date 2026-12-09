package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

// TestStreamingCard_FinalizeContinuesInPlaceOnOversize verifies that when a
// streaming reply grows past slackUpdateMaxText, Finalize edits the existing
// card in place with chunk 0 and posts ONLY the overflow continuation chunks
// below (no duplicate full-text message), including multi-byte CJK payloads.
func TestStreamingCard_FinalizeContinuesInPlaceOnOversize(t *testing.T) {
	var (
		postCalls   int32
		updateCalls int32
		updatedText string
		tailPosts   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		switch r.URL.Path {
		case "/chat.postMessage":
			n := atomic.AddInt32(&postCalls, 1)
			if n > 1 {
				tailPosts = append(tailPosts, r.FormValue("text"))
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"channel": "C1",
				"ts":      "1700000000.0001",
			})
		case "/chat.update":
			atomic.AddInt32(&updateCalls, 1)
			updatedText = r.FormValue("text")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"channel": "C1",
				"ts":      "1700000000.0001",
				"text":    updatedText,
			})
		default:
			t.Fatalf("unexpected slack API path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1"}

	if err := card.Update(context.Background(), "hello"); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Fatalf("postMessage calls after first update = %d, want 1", got)
	}

	huge := strings.Repeat("a", slackUpdateMaxText+1024)
	if err := card.Finalize(context.Background(), huge); err != nil {
		t.Fatalf("Finalize (oversized): %v", err)
	}
	if got := atomic.LoadInt32(&updateCalls); got != 1 {
		t.Fatalf("chat.update calls = %d, want 1 (chunk 0 edited in place)", got)
	}
	if len(updatedText) > slackUpdateMaxText {
		t.Fatalf("chunk 0 len=%d exceeds slackUpdateMaxText=%d", len(updatedText), slackUpdateMaxText)
	}
	if len(tailPosts) != 1 {
		t.Fatalf("tail postMessage count = %d, want 1", len(tailPosts))
	}
	if combined := updatedText + tailPosts[0]; combined != huge {
		t.Fatalf("combined len=%d, want %d (no duplicate or lost content)", len(combined), len(huge))
	}
	if card.failed {
		t.Fatal("card marked failed despite successful chunked finalize")
	}

	// Multi-byte CJK (>3500 UTF-8 bytes, <3500 runes) must also split by byte
	// budget so chunk 0 fits chat.update and only the tail is posted below.
	atomic.StoreInt32(&postCalls, 0)
	atomic.StoreInt32(&updateCalls, 0)
	updatedText = ""
	tailPosts = nil
	cjkCard := &slackStreamingCard{client: client, channel: "C1"}
	if err := cjkCard.Update(context.Background(), "预览"); err != nil {
		t.Fatalf("CJK first Update: %v", err)
	}
	var lines []string
	for i := 0; i < 45; i++ {
		lines = append(lines, "这是中文测试行用于验证三字节多字节字符分片不会重复发送正文内容。")
	}
	longCJK := strings.Join(lines, "\n")
	if err := cjkCard.Finalize(context.Background(), longCJK); err != nil {
		t.Fatalf("CJK Finalize: %v", err)
	}
	if len(updatedText) > slackUpdateMaxText || len(tailPosts) == 0 {
		t.Fatalf("CJK chunked finalize invalid: chunk0_len=%d tail_count=%d", len(updatedText), len(tailPosts))
	}
	reassembled := updatedText + "\n" + strings.Join(tailPosts, "\n")
	if reassembled != longCJK {
		t.Fatalf("CJK reassembled mismatch: got len=%d want len=%d", len(reassembled), len(longCJK))
	}
}

// TestStreamingCard_FinalizeDeletesOldCardWhenUpdateFails ensures that if
// chat.update still fails during oversize continuation, Finalize posts the
// chunked reply fresh and deletes the superseded card to avoid duplicate text.
func TestStreamingCard_FinalizeDeletesOldCardWhenUpdateFails(t *testing.T) {
	var (
		postCalls   int32
		deleteCalls int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			atomic.AddInt32(&postCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700000000.0001"})
		case "/chat.update":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "msg_too_long"})
		case "/chat.delete":
			atomic.AddInt32(&deleteCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700000000.0001"})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	card := &slackStreamingCard{client: client, channel: "C1"}
	if err := card.Update(context.Background(), "partial"); err != nil {
		t.Fatalf("Update: %v", err)
	}
	huge := strings.Repeat("x", slackUpdateMaxText+500)
	if err := card.Finalize(context.Background(), huge); err != nil {
		t.Fatalf("Finalize fallback: %v", err)
	}
	if got := atomic.LoadInt32(&deleteCalls); got != 1 {
		t.Fatalf("chat.delete calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&postCalls); got < 3 {
		t.Fatalf("postMessage calls = %d, want >= 3 (initial + 2 fresh chunks)", got)
	}
}

// TestSplitSlackChunks_MixedCJKAndASCIIEnforcesByteLimit verifies that even
// when a message starts with dense 3-byte CJK (and 4-byte emoji) followed by a
// long ASCII tail (skewing the average bytes-per-rune ratio), EVERY emitted
// chunk strictly respects maxBytes, remains valid UTF-8, and preserves balanced
// code fences across chunk splits.
func TestSplitSlackChunks_MixedCJKAndASCIIEnforcesByteLimit(t *testing.T) {
	const budget = 3500

	var b strings.Builder
	b.WriteString("```go\n")
	// ~3900 bytes of dense 3-byte CJK + 4-byte emoji (only ~1300 runes)
	for i := 0; i < 42; i++ {
		b.WriteString("// 密集中文注释测试字节上限不会被后半段纯英文拉偏🎉\n")
	}
	// ~5000 bytes of pure 1-byte ASCII so the overall average bytes/rune is low (~1.4)
	for i := 0; i < 100; i++ {
		b.WriteString("fmt.Println(\"ascii line to skew bytes per rune\")\n")
	}
	b.WriteString("```\n")
	// Also append a single over-long CJK line with no newlines to test mid-line UTF-8 slicing.
	b.WriteString(strings.Repeat("汉", 1400))

	chunks := splitSlackChunks(b.String(), budget)
	if len(chunks) < 4 {
		t.Fatalf("expected >= 4 chunks for ~13KB mixed payload, got %d", len(chunks))
	}
	for i, ch := range chunks {
		if len(ch) > budget {
			t.Fatalf("chunk[%d] byte len = %d exceeds budget %d", i, len(ch), budget)
		}
		if !utf8.ValidString(ch) {
			t.Fatalf("chunk[%d] contains invalid UTF-8", i)
		}
		// Every chunk that opens or continues a code block must have balanced fences.
		fences := 0
		for _, ln := range strings.Split(ch, "\n") {
			if strings.HasPrefix(strings.TrimSpace(ln), "```") {
				fences++
			}
		}
		if fences%2 != 0 {
			t.Fatalf("chunk[%d] has unbalanced code fences (%d):\n%s", i, fences, ch)
		}
	}
	if !strings.HasPrefix(chunks[0], "```go\n") || !strings.HasSuffix(chunks[0], "\n```") {
		t.Fatalf("chunk[0] lost code fence wrapping")
	}
	if !strings.HasPrefix(chunks[1], "```go\n") {
		t.Fatalf("chunk[1] did not reopen ```go fence: %q", chunks[1][:min(30, len(chunks[1]))])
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
