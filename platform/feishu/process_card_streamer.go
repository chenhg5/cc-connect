package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/chenhg5/cc-connect/core"
)

// processCardStreamer implements core.ProcessCardStreamer for Feishu. It owns
// one or more live card entities for a turn: a card is sealed and a new one
// started when the rendered JSON approaches Feishu's 30KB limit. Numbering,
// byte budgeting and sealing are internal — the engine only sees Start/Append/
// Finish. It is deliberately separate from the thinking-card streaming path.
type processCardStreamer struct {
	platform   *Platform
	createFn   func(ctx context.Context, cardJSON string) (*feishuPreviewHandle, error)
	updateFn   func(ctx context.Context, handle *feishuPreviewHandle, cardJSON string) error
	sendFn     func(ctx context.Context, rc replyContext, cardJSON string) error
	mu         sync.Mutex
	rc         replyContext
	turnID     string
	title      string
	panelTitle string
	cards      []*liveProcessCard
	stopped    bool
}

type liveProcessCard struct {
	handle  *feishuPreviewHandle
	entries []string
	index   int // 1-based sequence number
}

// processCardSeams injects the cardkit/IM calls so streamer tests never touch
// the network. Production wires these to the Platform's real methods.
type processCardSeams struct {
	create func(ctx context.Context, cardJSON string) (*feishuPreviewHandle, error)
	update func(ctx context.Context, handle *feishuPreviewHandle, cardJSON string) error
	send   func(ctx context.Context, rc replyContext, content string) error
}

var _ core.ProcessCardStreamer = (*processCardStreamer)(nil)

// ProcessCardStreamer is the capability probe (core.ProcessCardStarter) on
// the Feishu platform. It returns a fresh streamer per call; the engine calls
// it once per turn.
func (p *Platform) ProcessCardStreamer() core.ProcessCardStreamer {
	return &processCardStreamer{
		platform: p,
		createFn: func(ctx context.Context, cardJSON string) (*feishuPreviewHandle, error) {
			id, err := p.createCardEntity(ctx, cardJSON)
			if err != nil {
				return nil, err
			}
			return &feishuPreviewHandle{cardID: id}, nil
		},
		updateFn: func(ctx context.Context, h *feishuPreviewHandle, cardJSON string) error {
			return p.updateCardEntity(ctx, h, cardJSON)
		},
		sendFn: p.sendProcessCard,
	}
}

func newProcessCardStreamerWithSeams(s *processCardSeams) *processCardStreamer {
	return &processCardStreamer{
		createFn: s.create,
		updateFn: s.update,
		sendFn: func(ctx context.Context, rc replyContext, content string) error {
			if s.send != nil {
				return s.send(ctx, rc, content)
			}
			return nil
		},
	}
}

func (s *processCardStreamer) Start(ctx context.Context, replyCtx any, turnID, title, panelTitle string) error {
	rc, ok := replyCtx.(replyContext)
	if !ok {
		return fmt.Errorf("feishu: ProcessCardStreamer.Start: invalid reply context type %T", replyCtx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rc = rc
	s.turnID = turnID
	s.title = title
	s.panelTitle = panelTitle
	s.stopped = false
	return s.openCard(ctx)
}

// openCard creates a new card entity and sends a message that REFERENCES it
// ({"type":"card","data":{"card_id":...}}). Sending the inline card JSON would
// detach the message from the entity, making every later updateCardEntity
// invisible — this is the cardkit-v1 two-step flow used by SendPreviewStart.
// Caller holds s.mu.
func (s *processCardStreamer) openCard(ctx context.Context) error {
	cardJSON := s.renderCard(nil, cardStateWorking, 1)
	handle, err := s.createFn(ctx, cardJSON)
	if err != nil {
		return fmt.Errorf("feishu: process card create: %w", err)
	}
	ref := fmt.Sprintf(`{"type":"card","data":{"card_id":"%s"}}`, handle.cardID)
	if err := s.sendFn(ctx, s.rc, ref); err != nil {
		return fmt.Errorf("feishu: process card send: %w", err)
	}
	s.cards = append(s.cards, &liveProcessCard{
		handle:  handle,
		entries: nil,
		index:   len(s.cards) + 1,
	})
	if s.platform != nil && s.turnID != "" {
		s.platform.processCardStreamers.Store(s.turnID, s)
	}
	return nil
}

func (s *processCardStreamer) Append(ctx context.Context, segment string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || len(s.cards) == 0 {
		return nil
	}
	cur := s.cards[len(s.cards)-1]
	cur.entries = append(cur.entries, segment)
	// If the card would exceed the budget, seal it and open a fresh one.
	if len(s.renderCard(cur.entries, cardStateWorking, cur.index)) > maxRichCardJSONBytes-len(segment)-512 {
		if err := s.updateCard(ctx, cur, cardStateWorking); err != nil {
			return err
		}
		if err := s.openCard(ctx); err != nil {
			return err
		}
		return nil
	}
	return s.updateCard(ctx, cur, cardStateWorking)
}

func (s *processCardStreamer) Finish(ctx context.Context, reason core.FinishReason) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.platform != nil && s.turnID != "" {
		s.platform.processCardStreamers.Delete(s.turnID)
	}
	if len(s.cards) == 0 {
		return nil
	}
	state := cardStateFromReason(reason)
	var lastErr error
	for _, c := range s.cards {
		if err := s.updateCard(ctx, c, state); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

func (s *processCardStreamer) updateCard(ctx context.Context, c *liveProcessCard, state cardState) error {
	cardJSON := s.renderCard(c.entries, state, c.index)
	if err := s.updateFn(ctx, c.handle, cardJSON); err != nil {
		slog.Warn("feishu: process card update failed", "error", err, "index", c.index)
		return err
	}
	return nil
}

// markStopped is called by the stop-button callback to prevent further appends.
func (s *processCardStreamer) markStopped() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

type cardState int

const (
	cardStateWorking cardState = iota
	cardStateCompleted
	cardStateStopped
	cardStateFailed
	cardStateSilent
)

func cardStateFromReason(r core.FinishReason) cardState {
	switch r {
	case core.FinishStopped:
		return cardStateStopped
	case core.FinishFailed:
		return cardStateFailed
	case core.FinishSilent:
		return cardStateSilent
	default:
		return cardStateCompleted
	}
}

func cardTemplate(state cardState) (template string, suffix string) {
	switch state {
	case cardStateStopped:
		return "orange", " · 已停止"
	case cardStateFailed:
		return "red", " · 已失败"
	case cardStateSilent:
		return "grey", " · 已结束（无答复）"
	case cardStateCompleted:
		return "green", " · 已完成"
	default:
		return "blue", " · 进行中"
	}
}

// renderCard builds the live card JSON: a colored header with the sequence
// number, a collapsible panel of segmented entries, and a stop button whose
// value carries session_key + turn_id. The button is disabled in final states.
func (s *processCardStreamer) renderCard(entries []string, state cardState, index int) string {
	elements := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		elements = append(elements, processEntryElement(e))
	}
	template, suffix := cardTemplate(state)
	baseTitle := stripProcessStatusSuffix(s.title)
	panelElements := []map[string]any{buildRichPanel(fmt.Sprintf("%s (%d)", s.panelTitle, len(entries)), elements)}
	// Stop button lives at the card body level, below the panel.
	panelElements = append(panelElements, s.stopButton(state))
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"width_mode": "fill"},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": fmt.Sprintf("%s%s %d", baseTitle, suffix, index)},
			"template": template,
		},
		"body": map[string]any{"elements": panelElements},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

func (s *processCardStreamer) stopButton(state cardState) map[string]any {
	disabled := state != cardStateWorking
	val := map[string]string{
		"action":      "cmd:/stop",
		"session_key": s.rc.sessionKey,
		"turn_id":     s.turnID,
	}
	btn := map[string]any{
		"tag":   "button",
		"text":  plainText("停止 / Stop"),
		"type":  "danger",
		"name":  "process_card_stop",
		"value": val,
	}
	if disabled {
		btn["disabled"] = true
	}
	return map[string]any{
		"tag":              "column_set",
		"horizontal_align": "left",
		"columns": []map[string]any{
			{
				"tag":      "column",
				"width":    "auto",
				"elements": []map[string]any{btn},
			},
		},
	}
}

// stripProcessStatusSuffix removes the engine-supplied "· Completed"/"· 已完成"
// suffix so the live card can append its own state suffix without duplication.
func stripProcessStatusSuffix(title string) string {
	for _, suffix := range []string{" · Completed", " · 已完成", " · Failed", " · 失败"} {
		if strings.HasSuffix(title, suffix) {
			return strings.TrimSuffix(title, suffix)
		}
	}
	return title
}
