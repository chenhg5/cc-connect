package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Process title: "过程消息" (the caller supplies the title; never hardcoded).
const testProcessTitle = "\u8fc7\u7a0b\u6d88\u606f"

const testSmallBudget = 700

// TestProcessMessageSplitByByteBudget_Lossless is the executable "nothing is
// dropped" check: flattening the batches must reproduce the original entries.
// Entries include multibyte UTF-8, JSON-sensitive characters and newlines.
func TestProcessMessageSplitByByteBudget_Lossless(t *testing.T) {
	p := &Platform{}
	entries := []string{
		"short plain text",
		"\u4e2d\u6587\u5185\u5bb9 <tag> & \"quoted\" \\slash\nnext line",
		strings.Repeat("\u4e2d", 120),
		"**bold** and `code` and [link](https://example.com/a?x=1&y=2)",
		strings.Repeat("x", 400),
		"last entry <script>alert(1)</script>",
	}

	batches := p.splitByByteBudget(entries, testSmallBudget)
	if len(batches) < 2 {
		t.Fatalf("expected multiple batches, got %d", len(batches))
	}
	var got []string
	for _, b := range batches {
		if len(b) == 0 {
			t.Fatal("empty batch produced")
		}
		got = append(got, b...)
	}
	if !reflect.DeepEqual(got, entries) {
		t.Fatalf("split is not lossless: got %d entries, want %d", len(got), len(entries))
	}
}

// TestProcessMessageSplitByByteBudget_CardJSONWithinBudget checks the real
// rendered card, not just an estimate: every batch must serialize under the
// same maxRichCardJSONBytes guard the Feishu adapter already uses.
func TestProcessMessageSplitByByteBudget_CardJSONWithinBudget(t *testing.T) {
	p := &Platform{}
	entries := make([]string, 0, 60)
	for i := 0; i < 60; i++ {
		entries = append(entries, strings.Repeat("\u4e2d\u6587<&>\"\n", 30))
	}

	batches := p.splitByByteBudget(entries, maxRichCardJSONBytes)
	n := len(batches)
	if n < 2 {
		t.Fatalf("expected multiple batches, got %d", n)
	}
	for i, batch := range batches {
		cardJSON := buildProcessCardJSON(batch, testProcessTitle, testProcessTitle, i+1, n)
		if len(cardJSON) > maxRichCardJSONBytes {
			t.Fatalf("batch %d/%d card JSON = %d bytes, budget = %d", i+1, n, len(cardJSON), maxRichCardJSONBytes)
		}
	}
}

// TestProcessMessageWriteProcessMessages_TitlesAndStructure drives the writer
// through injected send seams and asserts what a user sees: the same title on
// every card (no sequence number), a collapsed panel per card, and all entries
// present exactly once.
func TestProcessMessageWriteProcessMessages_TitlesAndStructure(t *testing.T) {
	p := &Platform{}
	entries := []string{
		"first <b>rich</b> line",
		strings.Repeat("\u4e2d", 200),
		"third plain line",
		strings.Repeat("y", 900),
	}

	var titles []string
	var sentCards []string
	sendCard := func(_ context.Context, _ replyContext, cardJSON string) error {
		sentCards = append(sentCards, cardJSON)
		var card struct {
			Header struct {
				Title struct {
					Tag     string `json:"tag"`
					Content string `json:"content"`
				} `json:"title"`
				Template string `json:"template"`
			} `json:"header"`
		}
		if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
			return err
		}
		titles = append(titles, card.Header.Title.Content)
		if card.Header.Title.Tag != "plain_text" {
			t.Errorf("header title tag = %q, want plain_text", card.Header.Title.Tag)
		}
		return nil
	}
	sendPlain := func(context.Context, replyContext, string) error {
		t.Fatal("unexpected plain-message fallback")
		return nil
	}

	rc := replyContext{chatID: "oc_chat"}
	batches := p.splitByByteBudget(entries, testSmallBudget)
	if err := p.writeProcessBatches(context.Background(), rc, batches, testProcessTitle, testProcessTitle, sendCard, sendPlain); err != nil {
		t.Fatalf("writeProcessBatches: %v", err)
	}

	n := len(sentCards)
	if n < 2 {
		t.Fatalf("expected multiple cards, got %d", n)
	}
	for i, title := range titles {
		if title != testProcessTitle {
			t.Errorf("card %d title = %q, want %q (no sequence number)", i+1, title, testProcessTitle)
		}
	}

	var collected []string
	for i, cardJSON := range sentCards {
		var card struct {
			Schema string `json:"schema"`
			Header struct {
				Title struct {
					Tag     string `json:"tag"`
					Content string `json:"content"`
				} `json:"title"`
				Template string `json:"template"`
			} `json:"header"`
			Body struct {
				Elements []struct {
					Tag      string `json:"tag"`
					Expanded bool   `json:"expanded"`
					Header   struct {
						Title struct {
							Tag     string `json:"tag"`
							Content string `json:"content"`
						} `json:"title"`
					} `json:"header"`
					Elements []struct {
						Tag     string `json:"tag"`
						Content string `json:"content"`
						Icon    struct {
							Tag   string `json:"tag"`
							Token string `json:"token"`
						} `json:"icon"`
						Text struct {
							Tag     string `json:"tag"`
							Content string `json:"content"`
						} `json:"text"`
					} `json:"elements"`
				} `json:"elements"`
			} `json:"body"`
		}
		if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
			t.Fatalf("card %d unmarshal: %v", i+1, err)
		}
		if card.Schema != "2.0" {
			t.Errorf("card %d schema = %q, want 2.0", i+1, card.Schema)
		}
		if card.Header.Template != "green" {
			t.Errorf("card %d header template = %q, want green (completed state)", i+1, card.Header.Template)
		}
		if len(card.Body.Elements) != 1 {
			t.Fatalf("card %d body elements = %d, want 1", i+1, len(card.Body.Elements))
		}
		panel := card.Body.Elements[0]
		if panel.Tag != "collapsible_panel" || panel.Expanded {
			t.Errorf("card %d panel tag=%q expanded=%v, want collapsible_panel expanded=false", i+1, panel.Tag, panel.Expanded)
		}
		wantPanelTitle := testProcessTitle + " (" + strconv.Itoa(len(panel.Elements)) + ")"
		if panel.Header.Title.Content != wantPanelTitle {
			t.Errorf("card %d panel header = %q, want %q (expand hint)", i+1, panel.Header.Title.Content, wantPanelTitle)
		}
		for _, el := range panel.Elements {
			if el.Tag != "div" {
				t.Errorf("card %d element tag = %q, want div (segmented like thinking card)", i+1, el.Tag)
			}
			if el.Icon.Tag != "standard_icon" || el.Icon.Token == "" {
				t.Errorf("card %d element icon = %+v, want standard_icon with token (working icon)", i+1, el.Icon)
			}
			collected = append(collected, el.Text.Content)
		}
	}

	// Content goes through the same card sanitizer in production and in the
	// renderer, so compare against the sanitized originals.
	for i, entry := range entries {
		if i >= len(collected) {
			t.Fatalf("lost entry %d: only %d markdown elements", i+1, len(collected))
		}
		if collected[i] != sanitizeCardMarkdownForCard(entry) {
			t.Errorf("entry %d content mismatch", i+1)
		}
	}
	if len(collected) != len(entries) {
		t.Fatalf("collected %d entries, want %d", len(collected), len(entries))
	}
}

// TestProcessMessageWriteProcessMessages_FallbackSendsOriginalText injects a
// deterministic card failure and asserts the failed batch is delivered as a
// plain message with the original text, so nothing is lost.
func TestProcessMessageWriteProcessMessages_FallbackSendsOriginalText(t *testing.T) {
	p := &Platform{}
	entries := []string{"alpha entry", "beta <b>rich</b> entry", "gamma entry"}
	// One batch per entry makes the failed batch unambiguous.
	batches := [][]string{{entries[0]}, {entries[1]}, {entries[2]}}

	fail := errors.New("deterministic card failure")
	sendCard := func(_ context.Context, _ replyContext, _ string) error {
		return fail
	}
	var plain []string
	sendPlain := func(_ context.Context, _ replyContext, text string) error {
		plain = append(plain, text)
		return nil
	}

	rc := replyContext{chatID: "oc_chat"}
	if err := p.writeProcessBatches(context.Background(), rc, batches, testProcessTitle, testProcessTitle, sendCard, sendPlain); err != nil {
		t.Fatalf("degradation should deliver all content: %v", err)
	}
	if len(plain) != len(entries) {
		t.Fatalf("plain fallback called %d times, want %d", len(plain), len(entries))
	}
	for i, entry := range entries {
		if plain[i] != entry {
			t.Errorf("plain fallback %d = %q, want original %q", i+1, plain[i], entry)
		}
	}
}

// TestProcessMessageSendProcessPlainUsesSend confirms the production fallback
// seam really goes through Platform.Send (which validates the reply context).
func TestProcessMessageSendProcessPlainUsesSend(t *testing.T) {
	p := &Platform{}
	if err := p.sendProcessPlain(context.Background(), replyContext{}, "text"); err == nil {
		t.Fatal("sendProcessPlain must delegate to Send, which rejects an empty chatID")
	}
}
