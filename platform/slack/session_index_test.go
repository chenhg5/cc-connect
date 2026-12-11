package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/slack-go/slack"
)

func TestSyncSessionIndex_DisabledByDefault(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	p := &Platform{client: slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))}
	p.SyncSessionIndex(context.Background(), []core.ThreadSessionEntry{
		{SessionKey: "slack:C1:t:1700.1", AgentSessionID: "abcd1234", UpdatedAt: time.Now()},
	}, map[string]string{}, nil)
	if called {
		t.Fatal("expected SyncSessionIndex to be a no-op when pin_session_index is disabled")
	}
}

func TestSyncSessionIndex_PostPinAndInPlaceUpdate(t *testing.T) {
	var (
		mu          sync.Mutex
		postedTexts []string
		postedAtts  []string
		updated     []string
		updatedAtts []string
		pinned      []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.history":
			ts := r.FormValue("latest")
			text := "<@UBOT> /switch 14"
			if ts == "1700.002" {
				text = "<@UBOT> /switch 6"
			} else if ts == "1700.003" {
				text = "<@UBOT> /switch 10"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"messages": []map[string]any{
					{"ts": ts, "text": text},
				},
			})
		case "/chat.getPermalink":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":        true,
				"permalink": "https://example.slack.com/archives/C1/p" + strings.ReplaceAll(r.FormValue("message_ts"), ".", ""),
			})
		case "/pins.list":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}})
		case "/chat.postMessage":
			mu.Lock()
			postedTexts = append(postedTexts, r.FormValue("text"))
			postedAtts = append(postedAtts, r.FormValue("attachments"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.999"})
		case "/chat.update":
			mu.Lock()
			updated = append(updated, r.FormValue("text"))
			updatedAtts = append(updatedAtts, r.FormValue("attachments"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": r.FormValue("ts"), "text": r.FormValue("text")})
		case "/pins.add":
			mu.Lock()
			pinned = append(pinned, r.FormValue("channel")+":"+r.FormValue("timestamp"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			t.Fatalf("unexpected Slack API path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		client:          slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/")),
		botUserID:       "UBOT",
		pinSessionIndex: true,
	}

	saved := map[string]string{}
	savePinned := func(ch, ts string) { saved[ch] = ts }
	now := time.Now()
	entries := []core.ThreadSessionEntry{
		{
			SessionKey:      "slack:C1:t:1700.001",
			AgentSessionID:  "6f03e0fc-9999-4e87-a13a-534d92e2e9cc",
			Name:            "Slack Remote Control",
			Model:           "gemini-4-neon",
			ReasoningEffort: "xhigh",
			WorkDir:         "/workspace/app",
			UpdatedAt:       now,
		},
		{
			SessionKey:      "slack:C1:t:1700.002",
			AgentSessionID:  "5b09f4e3-3842-4555-b42a-620090d615dc",
			Name:            "SimReady Assets",
			Model:           "gemini-4-carbon",
			ReasoningEffort: "high",
			WorkDir:         "/workspace/sim",
			UpdatedAt:       now.Add(-time.Minute),
		},
	}

	p.SyncSessionIndex(context.Background(), entries, saved, savePinned)
	if saved["C1"] != "1700.999" {
		t.Fatalf("saved pinned ts = %q, want 1700.999", saved["C1"])
	}
	if len(postedTexts) != 1 || len(pinned) != 1 || pinned[0] != "C1:1700.999" {
		t.Fatalf("posts=%d pins=%v, want 1 post + 1 pin", len(postedTexts), pinned)
	}
	body := postedTexts[0] + "\n" + postedAtts[0]
	for _, want := range []string{"📌 *Active Sessions* (2)", "/switch 14", "Slack Remote Control", "6f03e0fc", "gemini-4-neon (xhigh)", "/switch 6", "5b09f4e3", "https://example.slack.com/archives/C1/p1700001"} {
		if !strings.Contains(body, want) {
			t.Fatalf("index payload missing %q:\n%s", want, body)
		}
	}

	// Unchanged sync is a no-op.
	p.SyncSessionIndex(context.Background(), entries, saved, savePinned)
	if len(postedTexts) != 1 || len(updated) != 0 {
		t.Fatalf("unchanged sync should be no-op: posts=%d updates=%d", len(postedTexts), len(updated))
	}

	// Adding a 3rd thread + metadata change updates jump cards in place.
	entries[0].Name = "Renamed Session"
	entries[0].Model = "gemini-4-pro"
	entries = append(entries, core.ThreadSessionEntry{
		SessionKey:      "slack:C1:t:1700.003",
		AgentSessionID:  "860f592d-1111-2222-3333-444455556666",
		Name:            "New Thread",
		Model:           "gemini-4-neon",
		ReasoningEffort: "xhigh",
		WorkDir:         "/workspace/new",
		UpdatedAt:       now.Add(time.Minute),
	})
	p.SyncSessionIndex(context.Background(), entries, saved, savePinned)
	if len(postedTexts) != 1 || len(updated) != 1 {
		t.Fatalf("expected 1 in-place update, got posts=%d updates=%d", len(postedTexts), len(updated))
	}
	var cards []slack.Attachment
	if err := json.Unmarshal([]byte(updatedAtts[0]), &cards); err != nil {
		t.Fatalf("unmarshal updated attachments: %v", err)
	}
	if len(cards) != 3 {
		t.Fatalf("updated attachment cards = %d, want 3", len(cards))
	}
	if !strings.Contains(cards[0].Text, "/switch 10") || !strings.Contains(updatedAtts[0], "Renamed Session") || !strings.Contains(updatedAtts[0], "gemini-4-pro (xhigh)") {
		t.Fatalf("updated cards missing new thread or metadata:\n%s", updatedAtts[0])
	}
}

func TestSyncSessionIndex_AdoptsExistingPin(t *testing.T) {
	var (
		postCalls   int
		updateCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.history":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{{"ts": "1700.1", "text": "<@UBOT> /switch 3"}}})
		case "/chat.getPermalink":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "permalink": "https://example.slack.com/archives/C2/p17001"})
		case "/pins.list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"items": []map[string]any{
					{
						"type": "message",
						"message": map[string]any{
							"ts":   "1700.555",
							"user": "UBOT",
							"text": "📌 *Active Sessions* (1)\nold",
						},
					},
				},
			})
		case "/chat.update":
			updateCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C2", "ts": r.FormValue("ts")})
		case "/chat.postMessage":
			postCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C2", "ts": "1700.888"})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{client: slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/")), botUserID: "UBOT", pinSessionIndex: true}
	saved := map[string]string{}
	p.SyncSessionIndex(context.Background(), []core.ThreadSessionEntry{
		{SessionKey: "slack:C2:t:1700.1", AgentSessionID: "aaaa1111bbbb2222", Name: "Adopted", UpdatedAt: time.Now()},
	}, saved, func(ch, ts string) { saved[ch] = ts })

	if saved["C2"] != "1700.555" || postCalls != 0 || updateCalls != 1 {
		t.Fatalf("expected pin adoption without new post: saved=%v posts=%d updates=%d", saved, postCalls, updateCalls)
	}
}

func TestFormatSlackSessionIndex_StaysWithinByteBudget(t *testing.T) {
	var entries []core.ThreadSessionEntry
	var metas []slackThreadMeta
	now := time.Now()
	for i := 0; i < 60; i++ {
		entries = append(entries, core.ThreadSessionEntry{
			SessionKey:      fmt.Sprintf("slack:C1:t:1700.%03d", i),
			AgentSessionID:  fmt.Sprintf("deadbeef%04d-1234-5678", i),
			Name:            "中文长会话标题验证字节预算不会超过Slack上限",
			Model:           "gemini-4-neon",
			ReasoningEffort: "xhigh",
			WorkDir:         "/Users/tester/workspace/project",
			UpdatedAt:       now.Add(-time.Duration(i) * time.Minute),
		})
		metas = append(metas, slackThreadMeta{
			trigger:   fmt.Sprintf("/switch %d", i+1),
			permalink: fmt.Sprintf("https://example.slack.com/archives/C1/p1700%03d", i),
		})
	}

	header, atts, sig := buildSlackSessionIndex(entries, metas, "/Users/tester")
	if len(atts) == 0 || len(atts) > sessionIndexMaxCards {
		t.Fatalf("cards=%d, want 1..%d", len(atts), sessionIndexMaxCards)
	}
	if len(sig) > sessionIndexMaxBytes+256 {
		t.Fatalf("rendered index sig len=%d exceeds budget", len(sig))
	}
	if !strings.Contains(header, "older thread(s)") {
		t.Fatalf("expected truncation note in header when exceeding budget:\n%s", header)
	}
}

func TestSyncSessionIndex_RetriesPinOnExistingCard(t *testing.T) {
	var (
		postCalls   int
		updateCalls int
		pinCalls    int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.history":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{{"ts": "1700.1", "text": "<@UBOT> /switch 1"}}})
		case "/chat.getPermalink":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "permalink": "https://example.slack.com/archives/C1/p17001"})
		case "/chat.update":
			updateCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": r.FormValue("ts")})
		case "/pins.add":
			pinCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/chat.postMessage":
			postCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.999"})
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{client: slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/")), botUserID: "UBOT", pinSessionIndex: true}
	saved := map[string]string{"C1": "1700.777"}
	entries := []core.ThreadSessionEntry{
		{SessionKey: "slack:C1:t:1700.1", AgentSessionID: "abcd1234", Name: "Existing", UpdatedAt: time.Now()},
	}
	p.SyncSessionIndex(context.Background(), entries, saved, func(ch, ts string) { saved[ch] = ts })
	if postCalls != 0 || updateCalls != 1 || pinCalls != 1 {
		t.Fatalf("after restart with saved ts: posts=%d updates=%d pins=%d, want 0/1/1", postCalls, updateCalls, pinCalls)
	}

	// Subsequent update in the same process should not re-call pins.add.
	entries[0].Name = "Updated"
	p.SyncSessionIndex(context.Background(), entries, saved, func(ch, ts string) { saved[ch] = ts })
	if updateCalls != 2 || pinCalls != 1 {
		t.Fatalf("second update should skip pins.add: updates=%d pins=%d, want 2/1", updateCalls, pinCalls)
	}
}
