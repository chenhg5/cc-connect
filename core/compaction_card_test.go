package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

var errCardSendFailed = errors.New("simulated card send failure")

// usageSession wraps queuingAgentSession with a fixed context usage so the
// compress flow can capture a non-zero "before" token count.
type usageSession struct {
	*queuingAgentSession
	usage *ContextUsage
}

func (s *usageSession) GetContextUsage() *ContextUsage { return s.usage }

func newCompactionTestState(p Platform, sess AgentSession) (*Engine, string) {
	agent := &stubCompressorAgent{cmd: "/compact"}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: sess,
		platform:     p,
		replyCtx:     "ctx",
	}
	e.interactiveMu.Unlock()
	return e, key
}

func waitForSendCall(t *testing.T, sess *queuingAgentSession) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		sess.sendMu.Lock()
		n := len(sess.sendCalls)
		sess.sendMu.Unlock()
		if n > 0 {
			return
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for compress Send call")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func findPanel(card *Card) *CardCollapsible {
	for _, elem := range card.Elements {
		if c, ok := elem.(CardCollapsible); ok {
			return &c
		}
	}
	return nil
}

func panelBody(panel *CardCollapsible) string {
	body := ""
	for _, el := range panel.Elements {
		if md, ok := el.(CardMarkdown); ok {
			body += md.Content
		}
	}
	return body
}

// The compress-turn summary must render as a collapsible card on
// card-capable platforms, never leak as plain text.
func TestCmdCompress_SummaryText_RendersCollapseCard(t *testing.T) {
	sess := newQueuingSession("compress-card")
	p := &stubCardPlatform{}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)

	e.cmdCompress(p, &Message{SessionKey: key, Content: "/compress", ReplyCtx: "ctx"})
	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "SUMMARY-BODY-MARKER", Done: false}
	// The agent's live usage now reflects the post-compression context; the
	// result event's usage is the turn-wide aggregate (tens of millions on
	// long compress turns) and must NOT leak into the title.
	wrapped.usage = &ContextUsage{UsedTokens: 45000}
	sess.events <- Event{
		Type: EventResult, Content: "", Done: true,
		InputTokens: 28000000, CacheReadInputTokens: 90000000,
	}

	deadline := time.After(3 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.sentCards)
		p.mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for compaction card, sent = %v", p.getSent())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	p.mu.Lock()
	card := p.sentCards[len(p.sentCards)-1]
	p.mu.Unlock()
	panel := findPanel(card)
	if panel == nil {
		t.Fatalf("expected CardCollapsible element, got %+v", card.Elements)
	}
	// The "after" size must be the agent's live per-call context (45000 ≈
	// "45.0k"), never the result event's aggregate ("28.0M"/"118.0M").
	if !strings.Contains(panel.Title, "128.0k → 45.0k") {
		t.Errorf("panel title token delta wrong (want live usage as after): %q", panel.Title)
	}
	if strings.Contains(panel.Title, "28.0M") || strings.Contains(panel.Title, "118.0M") {
		t.Errorf("aggregate usage leaked into title: %q", panel.Title)
	}
	if !strings.Contains(panelBody(panel), "SUMMARY-BODY-MARKER") {
		t.Errorf("panel body missing summary text: %q", panelBody(panel))
	}
	for _, s := range p.getSent() {
		if strings.Contains(s, "SUMMARY-BODY-MARKER") {
			t.Errorf("summary text leaked as plain message: %v", p.getSent())
		}
	}
}

// When the card send fails (e.g. Feishu 230099), the summary must fall back
// to plain text instead of being dropped silently.
func TestDeliverCompressResult_CardSendFailure_FallsBackToPlainText(t *testing.T) {
	sess := newQueuingSession("compress-fallback")
	p := &stubCardPlatform{cardErr: errCardSendFailed}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)

	e.cmdCompress(p, &Message{SessionKey: key, Content: "/compress", ReplyCtx: "ctx"})
	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "FALLBACK-SUMMARY", Done: false}
	sess.events <- Event{Type: EventResult, Content: "", Done: true, InputTokens: 45000}

	deadline := time.After(3 * time.Second)
	for {
		found := false
		for _, s := range p.getSent() {
			if strings.Contains(s, "FALLBACK-SUMMARY") {
				found = true
			}
		}
		if found {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("no plain-text fallback after card failure, sent = %v", p.getSent())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// Non-card platforms keep the historical raw-text behavior.
func TestCmdCompress_PlainPlatform_KeepsRawText(t *testing.T) {
	sess := newQueuingSession("compress-plain")
	p := &stubPlatformEngine{n: "test"}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)

	e.cmdCompress(p, &Message{SessionKey: key, Content: "/compress", ReplyCtx: "ctx"})
	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "RAW-SUMMARY", Done: false}
	sess.events <- Event{Type: EventResult, Content: "", Done: true, InputTokens: 45000}

	deadline := time.After(3 * time.Second)
	for {
		found := false
		for _, s := range p.getSent() {
			if strings.Contains(s, "RAW-SUMMARY") {
				found = true
			}
		}
		if found {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for raw summary text, sent = %v", p.getSent())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// A mid-turn compaction marker must not leak into the NEXT turn: after an
// abnormal turn end (stop/error/timeout skip the terminal reset), the
// turn-start reset must clear it so no spurious card appears.
func TestNormalTurn_CompactionMarker_DoesNotLeakToNextTurn(t *testing.T) {
	plat := &stubCardPlatform{}
	agent := &cujAgent{compressCmd: "/compact"}
	e := NewEngine("test", agent, []Platform{plat}, "", LangEnglish)

	send := func(content, msgID string) {
		e.ReceiveMessage(plat, &Message{
			SessionKey: "test:alice", Platform: "test",
			MessageID: msgID, UserID: "alice", UserName: "alice",
			Content: content, ReplyCtx: "ctx-alice",
		})
	}

	// 1. Normal turn completes.
	send("hello", "msg-n1")
	waitForCond(t, 3*time.Second, func() bool {
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return len(agent.sessions) > 0
	})
	waitForCond(t, 3*time.Second, func() bool { return len(plat.getSent()) > 0 })

	// 2. Simulate a compaction marker left over from a turn that ended
	// abnormally (stop/error/timeout skip the terminal reset).
	e.interactiveMu.Lock()
	st := e.interactiveStates["test:alice"]
	e.interactiveMu.Unlock()
	if st == nil {
		t.Fatal("no interactive state after first turn")
	}
	st.mu.Lock()
	st.sawCompaction = true
	st.compactionBeforeTokens = 128000
	st.mu.Unlock()

	// 3. The next normal turn must NOT produce a spurious compaction card.
	send("hello again", "msg-n2")
	waitForCond(t, 3*time.Second, func() bool { return len(plat.getSent()) >= 2 })
	if len(plat.sentCards) > 0 {
		t.Errorf("spurious compaction card leaked into the next turn: %+v", plat.sentCards)
	}
}

// Engine-internal auto compress shows the collapsible card WITH the summary
// body when the agent streams one (review decision #2: keep compaction
// visible), and stays silent on plain platforms.
func TestRunCompress_AutoWithSummary_SendsCardWithBody(t *testing.T) {
	sess := newQueuingSession("compress-auto")
	p := &stubCardPlatform{}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)
	state := e.interactiveStates[key]
	sessions := NewSessionManager("")
	session := sessions.GetOrCreateActive(key)
	lockGen, locked := session.TryLock()
	if !locked {
		t.Fatal("session busy")
	}

	// Script the compress turn and run it like the engine does (in a
	// goroutine) — calling runCompress synchronously deadlocks: it waits
	// for events that the test can only inject after Send.
	// Run like the engine does (goroutine): runCompress blocks reading
	// events, so the test injects them after Send from this goroutine.
	go e.runCompress(state, session, sessions, key, p, "ctx", true, lockGen, nil, "", "")

	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "AUTO-SUMMARY", Done: false}
	wrapped.usage = &ContextUsage{UsedTokens: 45000}
	sess.events <- Event{
		Type: EventResult, Content: "", Done: true,
		InputTokens: 28000000, CacheReadInputTokens: 90000000,
	}

	deadline := time.After(3 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.sentCards)
		p.mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for auto compress card, sent = %v", p.getSent())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	p.mu.Lock()
	card := p.sentCards[len(p.sentCards)-1]
	p.mu.Unlock()
	panel := findPanel(card)
	if panel == nil {
		t.Fatalf("expected CardCollapsible, got %+v", card.Elements)
	}
	if !strings.Contains(panel.Title, "45.0k") {
		t.Errorf("auto card title must use live usage as after: %q", panel.Title)
	}
	if strings.Contains(panel.Title, "118.0M") {
		t.Errorf("aggregate usage leaked into auto card title: %q", panel.Title)
	}
	if !strings.Contains(panelBody(panel), "AUTO-SUMMARY") {
		t.Errorf("auto card body missing summary: %q", panelBody(panel))
	}
}

// The summary body must fit the platform card JSON budget AFTER JSON
// escaping (production hit Feishu 230099 when an 18k-rune cap ignored
// escaping inflation).
// Huge mixed body must be split into multiple cards with zero loss: each
// card's JSON-escaped body fits the budget, titles are numbered (i/n), the
// first title carries the token delta, and concatenation restores the body.
func TestBuildCompactionCards_SplitsAndPreservesBody(t *testing.T) {
	e := NewEngine("test", &stubCompressorAgent{cmd: "/compact"}, []Platform{&stubPlatformEngine{n: "t"}}, "", LangEnglish)

	body := strings.Repeat("A", 30000) + strings.Repeat("\n", 9000) + strings.Repeat("上下文摘要", 9000)
	cards := e.buildCompactionCards(128000, 45000, body)
	if len(cards) < 2 {
		t.Fatalf("expected body to split into multiple cards, got %d", len(cards))
	}
	joined := ""
	for i, card := range cards {
		panel := findPanel(card)
		if panel == nil {
			t.Fatalf("card %d: no collapsible panel", i)
		}
		b, err := json.Marshal(panel.Elements[0])
		if err != nil {
			t.Fatalf("card %d: marshal: %v", i, err)
		}
		if len(b) > compactionBodyJSONBudget {
			t.Errorf("card %d: marshaled body = %d bytes, want <= %d", i, len(b), compactionBodyJSONBudget)
		}
		if !strings.Contains(panel.Title, "("+fmt.Sprintf("%d/%d", i+1, len(cards))+")") {
			t.Errorf("card %d: title missing sequence number: %q", i, panel.Title)
		}
		if i == 0 && !strings.Contains(panel.Title, "128.0k → 45.0k") {
			t.Errorf("card 0: title missing token delta: %q", panel.Title)
		}
		joined += panelBody(panel)
	}
	if joined != body {
		t.Errorf("split lost content: joined %d runes, want %d", len([]rune(joined)), len([]rune(body)))
	}
}

func TestBuildCompactionCards_SmallBodySingleCard(t *testing.T) {
	e := NewEngine("test", &stubCompressorAgent{cmd: "/compact"}, []Platform{&stubPlatformEngine{n: "t"}}, "", LangEnglish)
	cards := e.buildCompactionCards(128000, 45000, "small summary")
	if len(cards) != 1 {
		t.Fatalf("got %d cards, want 1", len(cards))
	}
	panel := findPanel(cards[0])
	if panel == nil {
		t.Fatal("no collapsible panel")
	}
	if !strings.Contains(panel.Title, "128.0k → 45.0k") {
		t.Errorf("title missing token delta: %q", panel.Title)
	}
	if strings.Contains(panel.Title, "(1/1)") {
		t.Errorf("single card should not carry sequence number: %q", panel.Title)
	}
	if !strings.Contains(panelBody(panel), "small summary") {
		t.Errorf("body missing: %q", panelBody(panel))
	}
}

// Sequential delivery: split cards arrive in order, PART-A before PART-B.
func TestDeliverCompressResult_SendsAllCardsInOrder(t *testing.T) {
	sess := newQueuingSession("compress-split")
	p := &stubCardPlatform{}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)

	e.cmdCompress(p, &Message{SessionKey: key, Content: "/compress", ReplyCtx: "ctx"})
	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "PART-A" + strings.Repeat("x", 15000), Done: false}
	sess.events <- Event{Type: EventText, Content: "PART-B" + strings.Repeat("y", 15000), Done: false}
	sess.events <- Event{Type: EventResult, Content: "", Done: true, InputTokens: 45000}

	deadline := time.After(5 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.sentCards)
		p.mu.Unlock()
		if n >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for split cards, got %d", n)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	p.mu.Lock()
	cards := p.sentCards
	p.mu.Unlock()
	bodies := make([]string, 0, len(cards))
	for _, c := range cards {
		panel := findPanel(c)
		if panel == nil {
			t.Fatalf("non-collapsible card in split output")
		}
		bodies = append(bodies, panelBody(panel))
	}
	all := strings.Join(bodies, "")
	idxA := strings.Index(all, "PART-A")
	idxB := strings.Index(all, "PART-B")
	if idxA < 0 || idxB < 0 || idxA > idxB {
		t.Errorf("cards out of order or missing: A@%d B@%d", idxA, idxB)
	}
}

func waitForCond(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if cond() {
			return
		}
		select {
		case <-deadline:
			return
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// failAfterCardPlatform fails the Nth+1 SendCard call onward, simulating a
// mid-sequence card failure (e.g. Feishu 230099 on an oversized later card).
type failAfterCardPlatform struct {
	stubCardPlatform
	failAfter int
	mu        sync.Mutex // guards calls: SendCard runs on the engine goroutine
	calls     int
}

func (p *failAfterCardPlatform) SendCard(ctx context.Context, rc any, card *Card) error {
	p.mu.Lock()
	p.calls++
	fail := p.calls > p.failAfter
	p.mu.Unlock()
	if fail {
		return errors.New("simulated mid-sequence card failure")
	}
	return p.stubCardPlatform.SendCard(ctx, rc, card)
}

func (p *failAfterCardPlatform) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Auto partial failure: cards sent before the failure stay delivered, the
// remainder is dropped silently (no text fallback for auto).
func TestDeliverCompressResult_AutoPartialFailure_StopsSilently(t *testing.T) {
	sess := newQueuingSession("compress-auto-partial")
	p := &failAfterCardPlatform{failAfter: 1}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)
	state := e.interactiveStates[key]
	sessions := NewSessionManager("")
	session := sessions.GetOrCreateActive(key)
	lockGen, locked := session.TryLock()
	if !locked {
		t.Fatal("session busy")
	}

	go e.runCompress(state, session, sessions, key, p, "ctx", true, lockGen, nil, "", "")
	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "AUTOCHUNK-A" + strings.Repeat("x", 15000), Done: false}
	sess.events <- Event{Type: EventText, Content: "AUTOCHUNK-B" + strings.Repeat("y", 15000), Done: false}
	sess.events <- Event{Type: EventResult, Content: "", Done: true, InputTokens: 45000}

	waitForCond(t, 3*time.Second, func() bool { return p.callCount() >= 2 })
	time.Sleep(50 * time.Millisecond) // allow any (unexpected) fallback sends to land

	p.mu.Lock()
	n := len(p.sentCards)
	p.mu.Unlock()
	if n != 1 {
		t.Errorf("sent %d cards before failure, want 1", n)
	}
	for _, s := range p.getSent() {
		if strings.Contains(s, "AUTOCHUNK") {
			t.Errorf("auto fallback leaked remainder text: %v", p.getSent())
		}
	}
}

// Explicit partial failure: the unsent remainder (and only it) degrades to
// plain text — no duplication of already-delivered cards.
func TestDeliverCompressResult_ExplicitPartialFailure_SendsRemainderOnly(t *testing.T) {
	sess := newQueuingSession("compress-explicit-partial")
	p := &failAfterCardPlatform{failAfter: 1}
	wrapped := &usageSession{queuingAgentSession: sess, usage: &ContextUsage{UsedTokens: 128000}}
	e, key := newCompactionTestState(p, wrapped)

	e.cmdCompress(p, &Message{SessionKey: key, Content: "/compress", ReplyCtx: "ctx"})
	waitForSendCall(t, sess)
	sess.events <- Event{Type: EventText, Content: "EXPL-A" + strings.Repeat("x", 15000), Done: false}
	sess.events <- Event{Type: EventText, Content: "EXPL-B" + strings.Repeat("y", 15000), Done: false}
	sess.events <- Event{Type: EventResult, Content: "", Done: true, InputTokens: 45000}

	waitForCond(t, 5*time.Second, func() bool { return p.callCount() >= 2 })

	p.mu.Lock()
	n := len(p.sentCards)
	p.mu.Unlock()
	if n != 1 {
		t.Errorf("sent %d cards before failure, want 1", n)
	}
	// The split boundary fell inside the y-run: card 0 already carried both
	// EXPL markers, so the fallback text must be exactly the y-tail — no
	// duplication of the delivered card's content, no loss of the tail.
	fallback := p.getSent()[len(p.getSent())-1]
	if fallback == "" {
		t.Fatal("empty fallback text")
	}
	if strings.Contains(fallback, "EXPL") {
		t.Errorf("fallback duplicates card 0 content: %q[:80]", fallback[:min(80, len(fallback))])
	}
	if !strings.Contains(fallback, "yy") {
		t.Errorf("fallback missing the unsent y-tail: %q[:80]", fallback[:min(80, len(fallback))])
	}
}
