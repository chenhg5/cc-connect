package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

var _ core.ProcessMessageWriter = (*Platform)(nil)

// processCardOverheadReserve covers the card scaffolding (schema, config,
// card header with the caller-supplied title, panel chrome) so that the
// budget handed to splitByByteBudget is mostly available for entry text.
// The rendered size is verified again by fitProcessBatches, so an unusually
// long title cannot push a card past the Feishu limit.
const processCardOverheadReserve = 1024

// sendProcessCardFunc and sendProcessPlainFunc are private seams: production
// code sends cards via the existing reply/create paths and falls back to
// Platform.Send, while tests inject deterministic senders.
type sendProcessCardFunc func(ctx context.Context, rc replyContext, cardJSON string) error
type sendProcessPlainFunc func(ctx context.Context, rc replyContext, text string) error

// WriteProcessMessages renders a turn's intermediate messages as collapsed
// cards. Batches are sized before any send so the i/N title is correct on the
// first send and no card can exceed Feishu's 30KB limit. A card that fails to
// send is degraded to an ordinary text message carrying the original text.
func (p *Platform) WriteProcessMessages(ctx context.Context, replyCtx any, entries []string, title, panelTitle string) error {
	rc, ok := replyCtx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: WriteProcessMessages: invalid reply context type %T", p.tag(), replyCtx)
	}
	batches := p.fitProcessBatches(entries, title, panelTitle, maxRichCardJSONBytes)
	return p.writeProcessBatches(ctx, rc, batches, title, panelTitle, p.sendProcessCard, p.sendProcessPlain)
}

// writeProcessBatches sends each pre-split batch as one card and degrades a
// failed card to plain text, preserving every entry.
func (p *Platform) writeProcessBatches(ctx context.Context, rc replyContext, batches [][]string, title, panelTitle string, sendCard sendProcessCardFunc, sendPlain sendProcessPlainFunc) error {
	n := len(batches)
	for i, batch := range batches {
		if len(batch) == 0 {
			continue
		}
		cardJSON := buildProcessCardJSON(batch, title, panelTitle, i+1, n)
		if err := sendCard(ctx, rc, cardJSON); err != nil {
			slog.Warn("feishu: process message card failed, falling back to plain message",
				"batch", i+1, "total", n, "error", err)
			if plainErr := sendPlain(ctx, rc, strings.Join(batch, "\n")); plainErr != nil {
				return fmt.Errorf("%s: process message batch %d/%d plain fallback: %w (card error: %v)", p.tag(), i+1, n, plainErr, err)
			}
		}
	}
	return nil
}

func (p *Platform) sendProcessCard(ctx context.Context, rc replyContext, cardJSON string) error {
	if p.shouldUseThreadOrReplyAPI(rc) {
		return p.replyMessage(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
	}
	return p.sendNewMessageToChat(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
}

func (p *Platform) sendProcessPlain(ctx context.Context, rc replyContext, text string) error {
	return p.Send(ctx, rc, text)
}

// buildProcessCardJSON renders one batch: a schema 2.0 card whose header
// carries "title i" (sequential number only; the total is not meaningful to
// the reader) as plain_text and whose body holds a single collapsed panel with
// one markdown element per entry. The panel header shows the entry count so a
// collapsed card still advertises that it can be expanded.
func buildProcessCardJSON(entries []string, title, panelTitle string, index, total int) string {
	// Each entry is its own segmented row with a "working" icon, mirroring the
	// thinking card's per-entry layout so a reader can scan distinct steps.
	// Original text (sanitized for the card) is kept verbatim — no inlineCodeText,
	// which would strip markdown the user may need.
	elements := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		elements = append(elements, processEntryElement(entry))
	}
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"width_mode": "fill"},
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": fmt.Sprintf("%s %d", title, index),
			},
			"template": "green", // process cards are emitted after the turn completes
		},
		"body": map[string]any{"elements": []map[string]any{buildRichPanel(fmt.Sprintf("%s (%d)", panelTitle, len(entries)), elements)}},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

// processEntryElement renders one intermediate message as a segmented row with
// a "working" icon, mirroring the thinking card. Shared by the card renderer
// and the byte-budget splitter so cost estimates match the real card size.
func processEntryElement(entry string) map[string]any {
	return map[string]any{
		"tag":  "div",
		"icon": map[string]any{"tag": "standard_icon", "token": reasoningToolIcon},
		"text": map[string]any{
			"tag":     "lark_md",
			"content": sanitizeCardMarkdownForCard(entry),
		},
	}
}

// splitByByteBudget greedily groups whole entries so that each batch's
// rendered card stays within budget. Costs are measured on the actual JSON
// element (including UTF-8 and escaping), and the original strings are kept
// so flattening the result always reproduces the input.
func (p *Platform) splitByByteBudget(entries []string, budget int) [][]string {
	if len(entries) == 0 {
		return nil
	}
	usable := budget - processCardOverheadReserve
	if usable < 64 {
		usable = 64
	}
	var batches [][]string
	var current []string
	used := 0
	for _, entry := range entries {
		b, err := json.Marshal(processEntryElement(entry))
		cost := len(b)
		if err != nil {
			// json.Marshal of strings cannot fail, but stay conservative.
			cost = len(entry)*6 + 64
		}
		cost++ // separator byte between elements
		if len(current) > 0 && used+cost > usable {
			batches = append(batches, current)
			current, used = nil, 0
		}
		current = append(current, entry)
		used += cost
	}
	if len(current) > 0 {
		batches = append(batches, current)
	}
	return batches
}

// fitProcessBatches re-checks the real rendered card size after splitting;
// if a caller-supplied title makes a card overflow, re-split with a tighter
// budget and recompute N. Bail out if the batch count cannot increase (a
// single entry is atomic and cannot be subdivided).
func (p *Platform) fitProcessBatches(entries []string, title, panelTitle string, budget int) [][]string {
	batches := p.splitByByteBudget(entries, budget)
	for attempt := 0; attempt < 8; attempt++ {
		n := len(batches)
		overflow := 0
		for i, batch := range batches {
			if need := len(buildProcessCardJSON(batch, title, panelTitle, i+1, n)); need > budget && need-budget > overflow {
				overflow = need - budget
			}
		}
		if overflow == 0 {
			return batches
		}
		candidate := p.splitByByteBudget(entries, budget-overflow-64)
		if len(candidate) <= n {
			return batches
		}
		batches = candidate
	}
	return batches
}
