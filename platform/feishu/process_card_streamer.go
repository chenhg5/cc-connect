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
// byte budgeting and sealing are internal — the engine only sees
// Start/Append/Reset/Finish. It is deliberately separate from the thinking-card
// streaming path.
type processCardStreamer struct {
	platform   *Platform
	createFn   func(ctx context.Context, cardJSON string) (*feishuPreviewHandle, error)
	updateFn   func(ctx context.Context, handle *feishuPreviewHandle, cardJSON string) error
	sendFn     func(ctx context.Context, rc replyContext, content string) (string, error)
	deleteFn   func(ctx context.Context, messageID string) error
	mu         sync.Mutex
	rc         replyContext
	ctx        context.Context
	turnID     string
	title      string
	panelTitle string
	labels     core.ProcessCardLabels
	cards      []*liveProcessCard
	stopped    bool
}

type liveProcessCard struct {
	handle    *feishuPreviewHandle
	messageID string // message carrying the card entity reference (for deletion)
	entries   []string
	index     int // 1-based sequence number
}

// processCardSeams injects the cardkit/IM calls so streamer tests never touch
// the network. Production wires these to the Platform's real methods.
type processCardSeams struct {
	create func(ctx context.Context, cardJSON string) (*feishuPreviewHandle, error)
	update func(ctx context.Context, handle *feishuPreviewHandle, cardJSON string) error
	send   func(ctx context.Context, rc replyContext, content string) (string, error)
	delete func(ctx context.Context, messageID string) error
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
		sendFn:   p.sendProcessCardMessage,
		deleteFn: p.deleteMessageByID,
	}
}

func newProcessCardStreamerWithSeams(s *processCardSeams) *processCardStreamer {
	return &processCardStreamer{
		createFn: s.create,
		updateFn: s.update,
		sendFn: func(ctx context.Context, rc replyContext, content string) (string, error) {
			if s.send != nil {
				return s.send(ctx, rc, content)
			}
			return "", nil
		},
		deleteFn: s.delete,
	}
}

func (s *processCardStreamer) Start(ctx context.Context, replyCtx any, turnID, title, panelTitle string, labels core.ProcessCardLabels) error {
	rc, ok := replyCtx.(replyContext)
	if !ok {
		return fmt.Errorf("feishu: ProcessCardStreamer.Start: invalid reply context type %T", replyCtx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = ctx
	s.rc = rc
	s.turnID = turnID
	s.title = title
	s.panelTitle = panelTitle
	s.labels = labels
	s.stopped = false
	return s.openCard(ctx)
}

// openCard creates a new card entity and sends a message that REFERENCES it
// ({"type":"card","data":{"card_id":...}}). Sending the inline card JSON would
// detach the message from the entity, making every later updateCardEntity
// invisible — this is the cardkit-v1 two-step flow used by SendPreviewStart.
// Caller holds s.mu.
func (s *processCardStreamer) openCard(ctx context.Context) error {
	index := len(s.cards) + 1
	cardJSON := s.renderCard(nil, cardStateWorking, true)
	handle, err := s.createFn(ctx, cardJSON)
	if err != nil {
		return fmt.Errorf("feishu: process card create: %w", err)
	}
	ref := fmt.Sprintf(`{"type":"card","data":{"card_id":"%s"}}`, handle.cardID)
	messageID, err := s.sendFn(ctx, s.rc, ref)
	if err != nil {
		return fmt.Errorf("feishu: process card send: %w", err)
	}
	s.cards = append(s.cards, &liveProcessCard{
		handle:    handle,
		messageID: messageID,
		entries:   nil,
		index:     index,
	})
	if s.platform != nil && s.turnID != "" {
		s.platform.processCardStreamers.Store(s.turnID, s)
	}
	return nil
}

// processCardBudget leaves headroom for the final :DONE: marker and other
// terminal-state differences between the working and finished card JSON.
const processCardBudget = maxRichCardJSONBytes - 512

func (s *processCardStreamer) Append(ctx context.Context, segment string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || len(s.cards) == 0 {
		return nil
	}
	// A single segment can exceed the card budget (and JSON escaping can grow
	// it further). Split against the FINAL serialized card so every update fits
	// and no text is dropped, on both the first-entry and overflow paths.
	for _, chunk := range s.splitSegment(segment) {
		if err := s.appendChunk(ctx, chunk); err != nil {
			return err
		}
	}
	return nil
}

// splitSegment cuts segment into pieces that each render to <= processCardBudget
// as a single entry. Binary search keeps this O(n log n) on the final JSON size.
// Caller holds s.mu.
func (s *processCardStreamer) splitSegment(segment string) []string {
	if len(s.renderCard([]string{segment}, cardStateWorking, true)) <= processCardBudget {
		return []string{segment}
	}
	runes := []rune(segment)
	var chunks []string
	for len(runes) > 0 {
		lo, hi := 1, len(runes)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if len(s.renderCard([]string{string(runes[:mid])}, cardStateWorking, true)) <= processCardBudget {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		chunks = append(chunks, string(runes[:lo]))
		runes = runes[lo:]
	}
	return chunks
}

// appendChunk appends one budget-safe chunk, sealing the current card without
// the chunk and opening a fresh one when needed. Caller holds s.mu.
func (s *processCardStreamer) appendChunk(ctx context.Context, chunk string) error {
	cur := s.cards[len(s.cards)-1]
	candidate := make([]string, len(cur.entries)+1)
	copy(candidate, cur.entries)
	candidate[len(cur.entries)] = chunk
	if len(cur.entries) > 0 && len(s.renderCard(candidate, cardStateWorking, true)) > processCardBudget {
		if err := s.updateCard(ctx, cur, cardStateWorking); err != nil {
			return err
		}
		if err := s.openCard(ctx); err != nil {
			return err
		}
		cur = s.cards[len(s.cards)-1]
		candidate = []string{chunk}
	}
	cur.entries = candidate
	return s.updateCard(ctx, cur, cardStateWorking)
}

// Reset drops already-appended segments from the live card(s) while keeping
// the cards and their fixed first entry in place.
func (s *processCardStreamer) Reset(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || len(s.cards) == 0 {
		return nil
	}
	var lastErr error
	for _, c := range s.cards {
		c.entries = nil
		if err := s.updateCard(ctx, c, cardStateWorking); err != nil {
			lastErr = err
		}
	}
	return lastErr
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
	if reason == core.FinishSilent {
		// A silent (NO_REPLY) turn must not leave a visible card behind.
		var lastErr error
		for _, c := range s.cards {
			if s.deleteFn != nil && c.messageID != "" {
				if err := s.deleteFn(ctx, c.messageID); err != nil {
					slog.Warn("feishu: delete silent process card failed", "error", err, "index", c.index)
					if uerr := s.updateCard(ctx, c, cardStateSilent); uerr != nil {
						lastErr = uerr
					}
				}
				continue
			}
			if err := s.updateCard(ctx, c, cardStateSilent); err != nil {
				lastErr = err
			}
		}
		return lastErr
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
	isLast := len(s.cards) > 0 && c == s.cards[len(s.cards)-1]
	cardJSON := s.renderCard(c.entries, state, isLast)
	if err := s.updateFn(ctx, c.handle, cardJSON); err != nil {
		slog.Warn("feishu: process card update failed", "error", err, "index", c.index)
		return err
	}
	return nil
}

// markStopped is called by the stop-button callback to prevent further appends
// and to immediately flip the card to its stopped look (disabled button).
func (s *processCardStreamer) markStopped() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	if len(s.cards) == 0 {
		return
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	cur := s.cards[len(s.cards)-1]
	if err := s.updateCard(ctx, cur, cardStateStopped); err != nil {
		slog.Warn("feishu: process card stop update failed", "error", err, "index", cur.index)
	}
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

func cardTemplate(state cardState) string {
	switch state {
	case cardStateStopped:
		return "orange"
	case cardStateFailed:
		return "red"
	case cardStateSilent:
		return "grey"
	case cardStateCompleted:
		return "green"
	default:
		return "blue"
	}
}

func (s *processCardStreamer) labelForState(state cardState) string {
	var label, fallback string
	switch state {
	case cardStateCompleted:
		label, fallback = s.labels.Completed, "Completed"
	case cardStateStopped:
		label, fallback = s.labels.Stopped, "Stopped"
	case cardStateFailed:
		label, fallback = s.labels.Failed, "Failed"
	case cardStateSilent:
		label, fallback = s.labels.Silent, "Ended (no reply)"
	default:
		label, fallback = s.labels.Running, "In progress"
	}
	if strings.TrimSpace(label) == "" {
		return fallback
	}
	return label
}

// firstRowLabelForState returns the collapsible panel's fixed first-row
// content. Feishu renders native emoji expressions for the working/completed
// states (:Typing: / :DONE:) while the header title keeps its localized text
// label from labelForState; other terminal states keep their text label.
//
// A completed card that has process entries keeps the Typing row it started
// with (the caller appends DONE after the last entry instead); a completed
// single-row card swaps Typing for DONE.
func (s *processCardStreamer) firstRowLabelForState(state cardState, hasEntries bool) string {
	switch state {
	case cardStateWorking:
		return ":Typing:"
	case cardStateCompleted:
		if hasEntries {
			return ":Typing:"
		}
		return ":DONE:"
	}
	return s.labelForState(state)
}

func (s *processCardStreamer) stopButtonText() string {
	if text := strings.TrimSpace(s.labels.StopButton); text != "" {
		return text
	}
	return "Stop"
}

// renderCard builds the live card JSON: a colored header with the localized
// status label, a collapsible panel whose fixed first row is the status (the
// working/completed states use Feishu emoji expressions, others use their
// localized label), the appended entries, and a stop button whose value
// carries session_key + turn_id. The button is disabled in final states.
//
// When a completed card carries process entries, its Typing first row stays
// intact and DONE is appended after the entries; the DONE marker is only
// appended on the final card so sealed earlier cards do not gain a fake tail.
func (s *processCardStreamer) renderCard(entries []string, state cardState, isLast bool) string {
	label := s.labelForState(state)
	elements := make([]map[string]any, 0, len(entries)+2)
	elements = append(elements, processEntryElement(s.firstRowLabelForState(state, len(entries) > 0)))
	for _, e := range entries {
		elements = append(elements, processEntryElement(e))
	}
	if state == cardStateCompleted && len(entries) > 0 && isLast {
		elements = append(elements, processEntryElement(":DONE:"))
	}
	baseTitle := stripProcessStatusSuffix(s.title)
	panelElements := []map[string]any{buildRichPanel(fmt.Sprintf("%s (%d)", s.panelTitle, len(elements)), elements)}
	// Stop button lives at the card body level, below the panel.
	panelElements = append(panelElements, s.stopButton(state))
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"width_mode": "fill"},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": fmt.Sprintf("%s · %s", baseTitle, label)},
			"template": cardTemplate(state),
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
		"text":  plainText(s.stopButtonText()),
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
// suffix so the live card can append its own localized status label without
// duplication.
func stripProcessStatusSuffix(title string) string {
	for _, suffix := range []string{" · Completed", " · 已完成", " · Failed", " · 失败"} {
		if strings.HasSuffix(title, suffix) {
			return strings.TrimSuffix(title, suffix)
		}
	}
	return title
}
