package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type unsolicitedProgressTestPlatform struct {
	stubPlatformEngine
	mu          sync.Mutex
	starts      []string
	updates     []string
	footers     []string
	handles     []any
	deleted     []any
	nextID      int
	startFn     func(context.Context, any, string) (any, error)
	updateFn    func(context.Context) error
	updateMsgFn func(context.Context, any, string) error
	splitFn     func(string) []string
}

func (p *unsolicitedProgressTestPlatform) BuildRichCard(status CardStatus, _ string, steps []ToolStep, markdown string, streaming bool, statusFooter string) string {
	p.mu.Lock()
	p.footers = append(p.footers, statusFooter)
	p.mu.Unlock()
	return fmt.Sprintf("status=%s streaming=%t steps=%d body=%q footer=%q", status, streaming, len(steps), markdown, statusFooter)
}

func (p *unsolicitedProgressTestPlatform) ProgressUpdateInterval() time.Duration {
	return time.Nanosecond
}

func (p *unsolicitedProgressTestPlatform) SplitMarkdownByTables(md string) []string {
	if p.splitFn != nil {
		return p.splitFn(md)
	}
	return []string{md}
}

func (p *unsolicitedProgressTestPlatform) DeletePreviewMessage(_ context.Context, handle any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = append(p.deleted, handle)
	return nil
}

func (p *unsolicitedProgressTestPlatform) SendPreviewStart(ctx context.Context, replyCtx any, content string) (any, error) {
	if p.startFn != nil {
		return p.startFn(ctx, replyCtx, content)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts = append(p.starts, content)
	p.nextID++
	return fmt.Sprintf("card-%d", p.nextID), nil
}

func (p *unsolicitedProgressTestPlatform) UpdateMessage(ctx context.Context, handle any, content string) error {
	if p.updateMsgFn != nil {
		if err := p.updateMsgFn(ctx, handle, content); err != nil {
			return err
		}
	} else if p.updateFn != nil {
		if err := p.updateFn(ctx); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updates = append(p.updates, content)
	p.handles = append(p.handles, handle)
	return nil
}

func (p *unsolicitedProgressTestPlatform) snapshotCards() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	starts := append([]string(nil), p.starts...)
	updates := append([]string(nil), p.updates...)
	return starts, updates
}

func (p *unsolicitedProgressTestPlatform) snapshotHandles() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]any(nil), p.handles...)
}

func (p *unsolicitedProgressTestPlatform) snapshotDeleted() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]any(nil), p.deleted...)
}

func newUnsolicitedProgressTestReader(t *testing.T, mode string) (*Engine, *unsolicitedProgressTestPlatform, *controllableAgentSession, *interactiveState) {
	t.Helper()
	return newUnsolicitedProgressTestReaderWithSetup(t, mode, nil)
}

func newUnsolicitedProgressTestReaderWithSetup(t *testing.T, mode string, setup func(*Engine, *unsolicitedProgressTestPlatform, *controllableAgentSession, *interactiveState)) (*Engine, *unsolicitedProgressTestPlatform, *controllableAgentSession, *interactiveState) {
	t.Helper()
	p := &unsolicitedProgressTestPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{
		Mode:             mode,
		CardMode:         "rich",
		ThinkingMessages: true,
		ThinkingMaxLen:   300,
		ToolMessages:     true,
		ToolMaxLen:       500,
	})
	sessionKey := "feishu:unsolicited-progress:" + strings.ReplaceAll(t.Name(), "/", "-")
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("unsolicited-progress")
	state := &interactiveState{
		agentSession: agentSession,
		platform:     p,
		replyCtx:     "ctx",
	}
	if setup != nil {
		setup(e, p, agentSession, state)
	}
	e.interactiveMu.Lock()
	e.interactiveStates[sessionKey] = state
	e.interactiveMu.Unlock()
	e.startUnsolicitedReader(state, session, e.sessions, sessionKey, "")
	t.Cleanup(func() { e.stopUnsolicitedReader(state) })
	return e, p, agentSession, state
}

func waitForUnsolicitedProgress(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for unsolicited progress state")
}

func TestUnsolicitedProgress_PlainTextDoesNotCreateCard(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventText, Content: "background report"}
	agentSession.events <- Event{Type: EventResult, Content: "background report", Done: true}

	waitForUnsolicitedProgress(t, func() bool { return len(p.getSent()) == 1 })
	starts, updates := p.snapshotCards()
	if len(starts) != 0 || len(updates) != 0 {
		t.Fatalf("plain text should not create a progress card: starts=%v updates=%v", starts, updates)
	}
	if got := p.getSent(); len(got) != 1 || got[0] != "background report" {
		t.Fatalf("sent = %v, want the plain background reply", got)
	}
}

func TestUnsolicitedProgress_ToolTurnCreatesUpdatesAndFinalizesOnce(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventThinking, Content: "checking the workspace"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "go test ./core"}
	agentSession.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok", ToolStatus: "completed"}
	agentSession.events <- Event{Type: EventResult, Content: "background work complete", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=done")
	})
	starts, updates := p.snapshotCards()
	if len(starts) != 1 {
		t.Fatalf("starts = %v, want one progress card", starts)
	}
	if len(updates) < 2 {
		t.Fatalf("updates = %v, want progress and final updates", updates)
	}
	final := updates[len(updates)-1]
	if !strings.Contains(final, `body="background work complete"`) {
		t.Fatalf("final card = %q, want final body", final)
	}
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "background work complete") {
			t.Fatalf("final body was duplicated outside the card: %v", p.getSent())
		}
	}
}

func TestUnsolicitedProgress_NoReplyFinalizesWithoutLeakingMarker(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "true"}
	agentSession.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok", ToolStatus: "completed"}
	agentSession.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=done")
	})
	_, updates := p.snapshotCards()
	final := updates[len(updates)-1]
	if strings.Contains(final, "NO_REPLY") {
		t.Fatalf("final card leaked the silent marker: %q", final)
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("silent background turn sent messages: %v", sent)
	}
}

func TestUnsolicitedProgress_EmptyResultFinalizesActiveCard(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "true"}
	agentSession.events <- Event{Type: EventResult, Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=done")
	})
	_, updates := p.snapshotCards()
	if final := updates[len(updates)-1]; !strings.Contains(final, `body=""`) {
		t.Fatalf("final card = %q, want an empty body", final)
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("empty background turn sent messages: %v", sent)
	}
}

func TestUnsolicitedProgress_ConsecutiveTurnsUseFreshCardState(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "first"}
	agentSession.events <- Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "first ok", ToolStatus: "completed"}
	agentSession.events <- Event{Type: EventResult, Content: "first complete", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], `body="first complete"`)
	})
	_, firstUpdates := p.snapshotCards()
	firstUpdateCount := len(firstUpdates)

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Read", ToolInput: "second"}
	agentSession.events <- Event{Type: EventToolResult, ToolName: "Read", ToolResult: "second ok", ToolStatus: "completed"}
	agentSession.events <- Event{Type: EventResult, Content: "second complete", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		starts, updates := p.snapshotCards()
		return len(starts) == 2 && len(updates) > firstUpdateCount &&
			strings.Contains(updates[len(updates)-1], `body="second complete"`)
	})
	starts, updates := p.snapshotCards()
	handles := p.snapshotHandles()
	if len(handles) != len(updates) {
		t.Fatalf("handles = %v, updates = %v", handles, updates)
	}
	if !strings.Contains(starts[0], "steps=1") || !strings.Contains(starts[1], "steps=1") {
		t.Fatalf("tool steps leaked across turns: starts=%v", starts)
	}
	for i := firstUpdateCount; i < len(updates); i++ {
		if handles[i] != "card-2" {
			t.Fatalf("second turn updated old card: update %d handle=%v content=%q", i, handles[i], updates[i])
		}
	}
	if final := updates[len(updates)-1]; !strings.Contains(final, "status=done") || !strings.Contains(final, "steps=1") {
		t.Fatalf("second final card = %q, want done with only its own step", final)
	}
}

func TestUnsolicitedProgress_ChannelCloseFinalizesActiveCard(t *testing.T) {
	e, p, agentSession, state := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "sleep 30"}
	waitForUnsolicitedProgress(t, func() bool {
		starts, _ := p.snapshotCards()
		return len(starts) == 1
	})
	close(agentSession.events)

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=error")
	})
	e.interactiveMu.Lock()
	for key, current := range e.interactiveStates {
		if current == state {
			delete(e.interactiveStates, key)
		}
	}
	e.interactiveMu.Unlock()
}

func TestUnsolicitedProgress_ErrorDeliversPartialTextOnlyInCard(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "false"}
	agentSession.events <- Event{Type: EventText, Content: "partial background answer"}
	agentSession.events <- Event{Type: EventError, Error: errors.New("boom")}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=error")
	})
	_, updates := p.snapshotCards()
	if final := updates[len(updates)-1]; !strings.Contains(final, `body="partial background answer"`) {
		t.Fatalf("error card = %q, want partial body", final)
	}
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "partial background answer") {
			t.Fatalf("partial body was duplicated outside the card: %v", p.getSent())
		}
	}
}

func TestUnsolicitedProgress_ErrorDoesNotLeakNoReply(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "false"}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventError, Error: errors.New("boom")}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=error")
	})
	_, updates := p.snapshotCards()
	if final := updates[len(updates)-1]; strings.Contains(final, "NO_REPLY") {
		t.Fatalf("error card leaked the silent marker: %q", final)
	}
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "NO_REPLY") {
			t.Fatalf("error path leaked the silent marker: %v", p.getSent())
		}
	}
}

func TestUnsolicitedProgress_CancelFinalizesActiveCard(t *testing.T) {
	e, p, agentSession, state := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "sleep 30"}
	waitForUnsolicitedProgress(t, func() bool {
		starts, _ := p.snapshotCards()
		return len(starts) == 1
	})
	e.stopUnsolicitedReader(state)
	_, updates := p.snapshotCards()
	if len(updates) == 0 || !strings.Contains(updates[len(updates)-1], "status=done") {
		t.Fatalf("cancelled progress card was not finalized: %v", updates)
	}
}

func TestUnsolicitedProgress_CancelDoesNotFuseNoReplyIntoPartialText(t *testing.T) {
	e, p, agentSession, state := newUnsolicitedProgressTestReader(t, "full")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "sleep 30"}
	agentSession.events <- Event{Type: EventText, Content: "background report"}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	waitForUnsolicitedProgress(t, func() bool {
		starts, _ := p.snapshotCards()
		return len(starts) == 1
	})

	e.stopUnsolicitedReader(state)
	_, updates := p.snapshotCards()
	if len(updates) == 0 {
		t.Fatal("cancelled progress card was not finalized")
	}
	final := updates[len(updates)-1]
	if !strings.Contains(final, `body="background report"`) || strings.Contains(final, "NO_REPLY") {
		t.Fatalf("cancel final card = %q, want report without silent marker", final)
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("card-backed partial flush sent duplicate messages: %v", sent)
	}
}

func TestUnsolicitedProgress_CancelFallsBackWhenFinalUpdateFails(t *testing.T) {
	e, p, agentSession, state := newUnsolicitedProgressTestReader(t, "full")
	p.updateFn = func(context.Context) error { return errors.New("patch failed") }
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "sleep 30"}
	agentSession.events <- Event{Type: EventText, Content: "partial background answer"}
	waitForUnsolicitedProgress(t, func() bool {
		starts, _ := p.snapshotCards()
		return len(starts) == 1
	})

	e.stopUnsolicitedReader(state)
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "partial background answer" {
		t.Fatalf("sent = %v, want one fallback copy of the partial answer", sent)
	}
}

func TestUnsolicitedProgress_UpdateTimeoutKeepsStopBounded(t *testing.T) {
	e, p, agentSession, state := newUnsolicitedProgressTestReader(t, "full")
	updateStarted := make(chan struct{})
	p.updateFn = func(ctx context.Context) error {
		close(updateStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "sleep 30"}
	waitForUnsolicitedProgress(t, func() bool {
		starts, _ := p.snapshotCards()
		return len(starts) == 1
	})

	start := time.Now()
	e.stopUnsolicitedReader(state)
	elapsed := time.Since(start)
	if elapsed >= unsolicitedReaderStopTimeout {
		t.Fatalf("stopUnsolicitedReader took %v, want less than %v", elapsed, unsolicitedReaderStopTimeout)
	}
	select {
	case <-updateStarted:
	default:
		t.Fatal("final update was not attempted")
	}
}

func TestUnsolicitedProgress_FinalModeDisablesCard(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "final")
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "echo done"}
	agentSession.events <- Event{Type: EventResult, Content: "final only", Done: true}

	waitForUnsolicitedProgress(t, func() bool { return len(p.getSent()) == 1 })
	starts, updates := p.snapshotCards()
	if len(starts) != 0 || len(updates) != 0 {
		t.Fatalf("final mode should disable progress cards: starts=%v updates=%v", starts, updates)
	}
	if got := p.getSent(); len(got) != 1 || got[0] != "final only" {
		t.Fatalf("sent = %v, want only the final reply", got)
	}
}

func TestUnsolicitedProgress_QuietModeDisablesCard(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "quiet")
	agentSession.events <- Event{Type: EventThinking, Content: "hidden thinking"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "echo done"}
	agentSession.events <- Event{Type: EventResult, Content: "quiet reply", Done: true}

	waitForUnsolicitedProgress(t, func() bool { return len(p.getSent()) == 1 })
	starts, updates := p.snapshotCards()
	if len(starts) != 0 || len(updates) != 0 {
		t.Fatalf("quiet mode should disable progress cards: starts=%v updates=%v", starts, updates)
	}
	if got := p.getSent(); len(got) != 1 || got[0] != "quiet reply" {
		t.Fatalf("sent = %v, want only the final reply", got)
	}
}

func TestUnsolicitedProgress_StripsAgentFooterAndSelfReportedCtx(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReaderWithSetup(t, "full", func(e *Engine, _ *unsolicitedProgressTestPlatform, _ *controllableAgentSession, _ *interactiveState) {
		e.SetDisplayConfig(DisplayCfg{
			Mode:             "full",
			CardMode:         "rich",
			ThinkingMessages: true,
			ThinkingMaxLen:   300,
			ToolMessages:     true,
			ToolMaxLen:       500,
			HideAgentFooter:  true,
		})
	})

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "go test ./core"}
	agentSession.events <- Event{Type: EventResult, Content: "background task finished\n\n*claude-opus-4-8[1m] · out 100 · in 50 cw 0 cr 1k · ctx 10%*\n[ctx: ~42%]", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=done")
	})
	_, updates := p.snapshotCards()
	final := updates[len(updates)-1]
	if !strings.Contains(final, `body="background task finished"`) {
		t.Fatalf("final card = %q, want cleaned body without agent footer or ctx marker", final)
	}
	if strings.Contains(final, "claude-opus-4-8") || strings.Contains(final, "[ctx: ~42%]") {
		t.Fatalf("final card leaked agent metadata: %q", final)
	}
}

func TestUnsolicitedProgress_SplitsOverflowTablesIntoExtraCards(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	p.splitFn = func(md string) []string {
		return []string{"part one", "| a | b |\n|---|---|\n| 1 | 2 |"}
	}

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "report"}
	agentSession.events <- Event{Type: EventResult, Content: "part one\n\n| a | b |\n|---|---|\n| 1 | 2 |", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=done") && len(p.getSent()) == 1
	})
	_, updates := p.snapshotCards()
	final := updates[len(updates)-1]
	if !strings.Contains(final, `steps=1 body="part one"`) {
		t.Fatalf("main final card = %q, want steps=1 and first split part", final)
	}
	sent := p.getSent()
	if len(sent) != 1 || !strings.Contains(sent[0], `status=done streaming=false steps=0 body="| a | b |\n|---|---|\n| 1 | 2 |"`) {
		t.Fatalf("overflow sent = %v, want one step-less done overflow rich card", sent)
	}
}

func TestUnsolicitedProgress_CancelAbortsSlowCardCreateImmediately(t *testing.T) {
	e, p, agentSession, state := newUnsolicitedProgressTestReader(t, "full")
	createEntered := make(chan struct{})
	p.startFn = func(ctx context.Context, _ any, _ string) (any, error) {
		close(createEntered)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "slow"}
	select {
	case <-createEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendPreviewStart")
	}

	start := time.Now()
	e.stopUnsolicitedReader(state)
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("stopUnsolicitedReader took %v while SendPreviewStart was in flight, want prompt ctx cancellation", elapsed)
	}
	starts, updates := p.snapshotCards()
	if len(starts) != 0 || len(updates) != 0 {
		t.Fatalf("cancelled create should not leave or finalize an orphan card: starts=%v updates=%v", starts, updates)
	}
}

func TestUnsolicitedProgress_UsesStateAgentForRichFooter(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReaderWithSetup(t, "full", func(e *Engine, _ *unsolicitedProgressTestPlatform, as *controllableAgentSession, state *interactiveState) {
		e.SetReplyFooterEnabled(true)
		e.SetShowContextIndicator(true)
		as.contextUsage = &ContextUsage{
			UsedTokens:               50_000,
			ContextWindow:            200_000,
			InputTokens:              1_000,
			CachedInputTokens:        40_000,
			CacheCreationInputTokens: 9_000,
			OutputTokens:             500,
		}
		state.agent = &stubModelModeAgent{model: "state-override-model"}
	})

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "check"}
	agentSession.events <- Event{Type: EventResult, Content: "all good", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && strings.Contains(updates[len(updates)-1], "status=done")
	})
	_, updates := p.snapshotCards()
	final := updates[len(updates)-1]
	if !strings.Contains(final, "state-override-model") {
		t.Fatalf("final card = %q, want state.agent model in rich status footer", final)
	}
}

func TestUnsolicitedProgress_FinalUpdateFailureSettlesCardAndFallsBack(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	p.updateMsgFn = func(_ context.Context, _ any, content string) error {
		if strings.Contains(content, `body="oversized final answer"`) {
			return errors.New("card too large")
		}
		return nil
	}

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "generate"}
	agentSession.events <- Event{Type: EventResult, Content: "oversized final answer", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		_, updates := p.snapshotCards()
		return len(updates) > 0 && len(p.getSent()) == 1
	})
	_, updates := p.snapshotCards()
	settled := updates[len(updates)-1]
	if !strings.Contains(settled, `status=done streaming=false steps=1 body=""`) {
		t.Fatalf("settled card = %q, want empty-body done card so spinner does not stick", settled)
	}
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "oversized final answer" {
		t.Fatalf("fallback sent = %v, want plain final body", sent)
	}
}

func TestUnsolicitedProgress_FinalUpdateFailureDeletesCardWhenSettlementFails(t *testing.T) {
	_, p, agentSession, _ := newUnsolicitedProgressTestReader(t, "full")
	p.updateMsgFn = func(_ context.Context, _ any, content string) error {
		if strings.Contains(content, "status=done") {
			return errors.New("terminal update unavailable")
		}
		return nil
	}

	agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "generate"}
	agentSession.events <- Event{Type: EventResult, Content: "oversized final answer", Done: true}

	waitForUnsolicitedProgress(t, func() bool {
		return len(p.snapshotDeleted()) == 1 && len(p.getSent()) == 1
	})
	if deleted := p.snapshotDeleted(); len(deleted) != 1 || deleted[0] != "card-1" {
		t.Fatalf("deleted cards = %v, want the stale progress card", deleted)
	}
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "oversized final answer" {
		t.Fatalf("fallback sent = %v, want plain final body", sent)
	}
}
