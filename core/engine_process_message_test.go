package core

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// processMessageTestPlatform is a platform that implements ProcessMessageWriter
// and also supports streaming previews via MessageUpdater / PreviewStarter.
type processMessageTestPlatform struct {
	stubCompactProgressPlatform
	writer stubProcessMessageWriter
}

func (p *processMessageTestPlatform) WriteProcessMessages(ctx context.Context, replyCtx any, entries []string, title, panelTitle string) error {
	return p.writer.WriteProcessMessages(ctx, replyCtx, entries, title, panelTitle)
}

func newProcessMessageTestPlatform() *processMessageTestPlatform {
	return &processMessageTestPlatform{
		stubCompactProgressPlatform: stubCompactProgressPlatform{
			stubPlatformEngine: stubPlatformEngine{n: "feishu"},
			style:              "legacy",
		},
	}
}

func runProcessMessageTurn(t *testing.T, p Platform, events []Event) ([]string, []string) {
	t.Helper()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy",
		ThinkingMessages: true, ThinkingMaxLen: 300,
		ToolMessages: true, ToolMaxLen: 500,
	})
	sessionKey := p.Name() + ":user1"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-1"}
	e.interactiveStates[sessionKey] = state
	for _, evt := range events {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)
	if fpm, ok := p.(*processMessageTestPlatform); ok {
		return pSent(p), fpm.writerCalls()
	}
	return pSent(p), nil
}

func pSent(p Platform) []string {
	if sp, ok := p.(*processMessageTestPlatform); ok {
		return sp.getSent()
	}
	return p.(*stubPlatformEngine).getSent()
}

// visibleText includes messages delivered through streaming preview updates,
// which do not go through Platform.Send.
func visibleText(p Platform) string {
	parts := pSent(p)
	if sp, ok := p.(*processMessageTestPlatform); ok {
		parts = append(parts, sp.getPreviewStarts()...)
		parts = append(parts, sp.getPreviewEdits()...)
	}
	return strings.Join(parts, "\n")
}

func (p *processMessageTestPlatform) writerCalls() []string {
	out := make([]string, 0, len(p.writer.calls))
	for _, call := range p.writer.calls {
		out = append(out, strings.Join(call.entries, "|")+"#"+call.title)
	}
	return out
}

func processMessageEvents(result string) []Event {
	return []Event{
		{Type: EventText, Content: "step one"},
		{Type: EventThinking, Content: "thinking 1"},
		{Type: EventText, Content: "step two"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "echo hi"},
		{Type: EventText, Content: "step three"},
		{Type: EventToolUse, ToolName: "Echo", ToolInput: "x"},
		{Type: EventResult, Content: result, Done: true},
	}
}

func prefixedProcessMessageEvents(prefix string) []Event {
	return []Event{
		{Type: EventText, Content: prefix + "-a"},
		{Type: EventThinking, Content: prefix + "-think"},
		{Type: EventText, Content: prefix + "-b"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: prefix + "-cmd"},
		{Type: EventText, Content: prefix + "-c"},
		{Type: EventToolUse, ToolName: "Echo", ToolInput: prefix + "-echo"},
		{Type: EventResult, Content: prefix + "-final", Done: true},
	}
}

// queuedProcessMessageSession injects the next turn's events from inside Send,
// which is exactly when the engine starts a queued turn. Injecting here avoids
// the drainEvents() sweep that runs immediately before Send would otherwise
// discard them.
type queuedProcessMessageSession struct {
	controllableAgentSession
	sendMu    sync.Mutex
	sendCount int
	second    []Event
}

func (s *queuedProcessMessageSession) Send(_ string, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	s.sendMu.Lock()
	s.sendCount++
	first := s.sendCount == 1
	s.sendMu.Unlock()
	if first {
		for _, evt := range s.second {
			s.events <- evt
		}
	}
	return nil
}

func (s *queuedProcessMessageSession) sends() int {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.sendCount
}

// Baseline: with the switch off, a writer-capable platform must keep the old
// behavior and never hand anything to ProcessMessageWriter.
func TestProcessMessage_SwitchOffKeepsDefaultBehavior(t *testing.T) {
	p := newProcessMessageTestPlatform()
	sent, writes := runProcessMessageTurn(t, p, processMessageEvents("step three"))
	if len(writes) != 0 {
		t.Fatalf("writes with switch off = %#v, want none", writes)
	}
	joined := visibleText(p)
	for _, want := range []string{"step one", "thinking 1", "step two", "step three"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("default behavior lost %q in visible=%q sent=%#v", want, joined, sent)
		}
	}
}

// With the switch on, intermediate text is collected once, no preview is
// started, and the final answer carries only the final segment (Q1 + Q2).
func TestProcessMessage_SwitchOnCollectsAndSuppressesPreview(t *testing.T) {
	p := newProcessMessageTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy",
		ThinkingMessages: true, ThinkingMaxLen: 300,
		ToolMessages: true, ToolMaxLen: 500,
	})
	e.SetProcessMessages(true)
	sessionKey := "feishu:user2"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-1"}
	e.interactiveStates[sessionKey] = state
	for _, evt := range processMessageEvents("step three") {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)

	wantTitle := e.processMessageAgentTitle()
	if len(p.writer.calls) != 1 {
		t.Fatalf("writer calls = %d, want 1: %#v", len(p.writer.calls), p.writer.calls)
	}
	call := p.writer.calls[0]
	wantEntries := []string{"step one", "step two", "step three"}
	if len(call.entries) != len(wantEntries) {
		t.Fatalf("entries = %#v, want %#v", call.entries, wantEntries)
	}
	for i := range wantEntries {
		if call.entries[i] != wantEntries[i] {
			t.Fatalf("entries[%d] = %q, want %q", i, call.entries[i], wantEntries[i])
		}
	}
	if call.title != wantTitle {
		t.Fatalf("title = %q, want %q", call.title, wantTitle)
	}
	if starts := p.getPreviewStarts(); len(starts) != 0 {
		t.Fatalf("SendPreviewStart calls = %d, want 0: %#v", len(starts), starts)
	}
	for _, sent := range p.getSent() {
		for _, intermediate := range []string{"step one", "step two"} {
			if strings.Contains(sent, intermediate) {
				t.Fatalf("final delivery leaked intermediate %q: %q", intermediate, sent)
			}
		}
	}
	foundFinal := false
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "step three") {
			foundFinal = true
		}
	}
	if !foundFinal {
		t.Fatalf("final segment missing from sent=%#v", p.getSent())
	}
}

// Silent turns must never write folded cards.
func TestProcessMessage_SilentTurnAborts(t *testing.T) {
	p := newProcessMessageTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy",
		ThinkingMessages: true, ToolMessages: true,
	})
	e.SetProcessMessages(true)
	sessionKey := "feishu:user3"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-1"}
	e.interactiveStates[sessionKey] = state
	agentSession.events <- Event{Type: EventText, Content: "narration"}
	agentSession.events <- Event{Type: EventThinking, Content: "thinking 1"}
	agentSession.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)

	if len(p.writer.calls) != 0 {
		t.Fatalf("writer calls on silent turn = %d, want 0: %#v", len(p.writer.calls), p.writer.calls)
	}
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "narration") {
			t.Fatalf("silent turn leaked narration: %q", sent)
		}
	}
}

// A platform without the capability keeps the original path even when enabled.
func TestProcessMessage_NoWriterCapabilityFallsBack(t *testing.T) {
	p := &stubPlatformEngine{n: "telegram"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetProcessMessages(true)
	sessionKey := "telegram:user1"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-1"}
	e.interactiveStates[sessionKey] = state
	for _, evt := range processMessageEvents("step three") {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)
	joined := visibleText(p)
	for _, want := range []string{"step one", "step two", "step three"} {
		if n := strings.Count(joined, want); n != 1 {
			t.Fatalf("no-writer fallback delivered %q %d times, want once: %q", want, n, joined)
		}
	}
}

// Gap 3: a queued turn is a separate processInteractiveEvents loop iteration
// with its own collector and collectedStart cursor. Entries from turn 1 must
// not leak into turn 2's card (and vice versa), and each card keeps its own
// reply context and title.
func TestProcessMessage_QueuedTurnsDoNotCrossContaminate(t *testing.T) {
	p := newProcessMessageTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy",
		ThinkingMessages: true, ThinkingMaxLen: 300,
		ToolMessages: true, ToolMaxLen: 500,
	})
	e.SetProcessMessages(true)

	sessionKey := "feishu:queued-user"
	session := e.sessions.GetOrCreateActive(sessionKey)
	as := &queuedProcessMessageSession{
		controllableAgentSession: controllableAgentSession{
			sessionID: "s1",
			alive:     true,
			events:    make(chan Event, 16),
			closed:    make(chan struct{}),
		},
		second: prefixedProcessMessageEvents("turn2"),
	}
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx-1"}
	e.interactiveStates[sessionKey] = state
	state.pendingMessages = []queuedMessage{{
		platform: p, replyCtx: "ctx-2", content: "second question",
	}}
	for _, evt := range prefixedProcessMessageEvents("turn1") {
		as.events <- evt
	}

	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)

	if got := as.sends(); got != 1 {
		t.Fatalf("queued-turn Send calls = %d, want 1", got)
	}
	wantTitle := e.processMessageAgentTitle()
	if len(p.writer.calls) != 2 {
		t.Fatalf("writer calls = %d, want 2: %#v", len(p.writer.calls), p.writer.calls)
	}
	wantFirst := []string{"turn1-a", "turn1-b", "turn1-c"}
	wantSecond := []string{"turn2-a", "turn2-b", "turn2-c"}
	if !reflect.DeepEqual(p.writer.calls[0].entries, wantFirst) {
		t.Fatalf("turn1 entries = %#v, want %#v", p.writer.calls[0].entries, wantFirst)
	}
	if !reflect.DeepEqual(p.writer.calls[1].entries, wantSecond) {
		t.Fatalf("turn2 entries = %#v, want %#v (collector state leaked across turns)", p.writer.calls[1].entries, wantSecond)
	}
	if p.writer.calls[0].title != wantTitle || p.writer.calls[1].title != wantTitle {
		t.Fatalf("titles = %q, %q; want both %q", p.writer.calls[0].title, p.writer.calls[1].title, wantTitle)
	}
	if p.writer.calls[0].replyCtx != "ctx-1" || p.writer.calls[1].replyCtx != "ctx-2" {
		t.Fatalf("reply contexts = %v, %v; want ctx-1, ctx-2", p.writer.calls[0].replyCtx, p.writer.calls[1].replyCtx)
	}
}

// Gap 3 (minimum fallback): two consecutive processInteractiveEvents calls on
// distinct interactive states must not share collected state.
func TestProcessMessage_ConsecutiveTurnsDoNotShareCollectorState(t *testing.T) {
	p := newProcessMessageTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy",
		ThinkingMessages: true, ThinkingMaxLen: 300,
		ToolMessages: true, ToolMaxLen: 500,
	})
	e.SetProcessMessages(true)

	for i, tc := range []struct {
		sessionKey string
		prefix     string
	}{
		{"feishu:turn-a", "roundA"},
		{"feishu:turn-b", "roundB"},
	} {
		session := e.sessions.GetOrCreateActive(tc.sessionKey)
		agentSession := newControllableSession("s" + string(rune('1'+i)))
		state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-" + tc.prefix}
		e.interactiveStates[tc.sessionKey] = state
		for _, evt := range prefixedProcessMessageEvents(tc.prefix) {
			agentSession.events <- evt
		}
		e.processInteractiveEvents(state, session, e.sessions, tc.sessionKey, "m"+tc.prefix, time.Now(), nil, nil, state.replyCtx, 0)
	}

	if len(p.writer.calls) != 2 {
		t.Fatalf("writer calls = %d, want 2: %#v", len(p.writer.calls), p.writer.calls)
	}
	wantFirst := []string{"roundA-a", "roundA-b", "roundA-c"}
	wantSecond := []string{"roundB-a", "roundB-b", "roundB-c"}
	if !reflect.DeepEqual(p.writer.calls[0].entries, wantFirst) {
		t.Fatalf("first turn entries = %#v, want %#v", p.writer.calls[0].entries, wantFirst)
	}
	if !reflect.DeepEqual(p.writer.calls[1].entries, wantSecond) {
		t.Fatalf("second turn entries = %#v, want %#v", p.writer.calls[1].entries, wantSecond)
	}
}

// Gap 4: when the agent's event channel closes without an EventResult, the
// turn ends through the channelClosed branch. A non-silent turn must still
// Finish the collector (emitting the card); a silent one must Abort it.
func TestProcessMessage_ChannelClosedFinishesOrAbortsCollector(t *testing.T) {
	tests := []struct {
		name       string
		events     []Event
		wantWrites int
		wantEntry  string
	}{
		{
			name: "non-silent partial answer emits card",
			events: []Event{
				{Type: EventText, Content: "partial-a"},
				{Type: EventThinking, Content: "thinking"},
				{Type: EventText, Content: "partial-b"},
				{Type: EventToolUse, ToolName: "Bash", ToolInput: "x"},
			},
			wantWrites: 1,
			wantEntry:  "partial-a",
		},
		{
			name: "no-tool folded text is not rebroadcast",
			events: []Event{
				{Type: EventText, Content: "partial-a"},
				{Type: EventThinking, Content: "thinking"},
			},
			wantWrites: 1,
			wantEntry:  "partial-a",
		},
		{
			name: "silent NO_REPLY aborts card",
			events: []Event{
				{Type: EventText, Content: "NO_REPLY"},
				{Type: EventThinking, Content: "thinking"},
				{Type: EventToolUse, ToolName: "Bash", ToolInput: "x"},
			},
			wantWrites: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newProcessMessageTestPlatform()
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer e.cancel()
			e.SetDisplayConfig(DisplayCfg{
				Mode: "full", CardMode: "legacy",
				ThinkingMessages: true, ThinkingMaxLen: 300,
				ToolMessages: true, ToolMaxLen: 500,
			})
			e.SetProcessMessages(true)

			sessionKey := "feishu:closed-user"
			session := e.sessions.GetOrCreateActive(sessionKey)
			// receiptAgentSession closes its event channel at most once, so the
			// engine's cleanup after the abnormal exit does not double-close it.
			as := &receiptAgentSession{queuingAgentSession: newQueuingSession("s1")}
			state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx-1"}
			e.interactiveStates[sessionKey] = state
			for _, evt := range tc.events {
				as.events <- evt
			}
			_ = as.Close() // channelClosed: no EventResult

			e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)

			if len(p.writer.calls) != tc.wantWrites {
				t.Fatalf("writer calls = %d, want %d: %#v", len(p.writer.calls), tc.wantWrites, p.writer.calls)
			}
			if tc.wantWrites == 0 {
				return
			}
			wantTitle := e.processMessageAgentTitle()
			if p.writer.calls[0].title != wantTitle {
				t.Fatalf("title = %q, want %q", p.writer.calls[0].title, wantTitle)
			}
			found := false
			for _, entry := range p.writer.calls[0].entries {
				if entry == tc.wantEntry {
					found = true
				}
			}
			if !found {
				t.Fatalf("collected entries = %#v, want one equal to %q", p.writer.calls[0].entries, tc.wantEntry)
			}
			// P0-2: the collected partial must not also appear in the final reply
			// delivered on the abnormal-exit path.
			for _, sent := range p.getSent() {
				for _, entry := range p.writer.calls[0].entries {
					if strings.Contains(sent, entry) {
						t.Fatalf("channelClosed re-broadcast folded entry %q in final reply %q", entry, sent)
					}
				}
			}
		})
	}
}

// Regression (adversarial review P0): agents like codex/opencode emit
// EventResult with an EMPTY Content and deliver all text via EventText. With
// folding on, the "fullResponse == ”" fallback must NOT re-broadcast all
// collected intermediate text into the final reply.
func TestProcessMessage_EmptyResultContentDoesNotDuplicateIntermediates(t *testing.T) {
	p := newProcessMessageTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy",
		ThinkingMessages: true, ThinkingMaxLen: 300,
		ToolMessages: true, ToolMaxLen: 500,
	})
	e.SetProcessMessages(true)
	sessionKey := "feishu:emptyresult"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-empty"}
	e.interactiveStates[sessionKey] = state
	// Same sequence as the normal test, but EventResult.Content is empty —
	// exactly what codex/opencode emit.
	for _, evt := range processMessageEvents("") {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-empty", 0)

	// The folded card must still receive all three intermediate segments.
	if len(p.writer.calls) != 1 {
		t.Fatalf("writer calls = %d, want 1: %#v", len(p.writer.calls), p.writer.calls)
	}
	for _, want := range []string{"step one", "step two", "step three"} {
		found := false
		for _, e := range p.writer.calls[0].entries {
			if e == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("card missing intermediate %q: %#v", want, p.writer.calls[0].entries)
		}
	}

	// The final reply must NOT contain the two segments already folded, and
	// must not emit a noisy "(empty response)" message when all content went
	// into the process card.
	for _, sent := range p.getSent() {
		for _, intermediate := range []string{"step one", "step two"} {
			if strings.Contains(sent, intermediate) {
				t.Fatalf("final reply re-broadcast folded intermediate %q: %q", intermediate, sent)
			}
		}
		if strings.Contains(sent, e.i18n.T(MsgEmptyResponse)) {
			t.Fatalf("folded-all-content turn emitted empty-response noise: %q", sent)
		}
	}
}

// The card header title must match the thinking card's "<Agent> · Completed/Done"
// convention so the two card types look consistent (adversarial UI review).
func TestProcessMessageAgentTitle_MatchesThinkingCardConvention(t *testing.T) {
	en := NewEngine("test", &stubAgent{}, []Platform{&stubPlatformEngine{n: "feishu"}}, "", LangEnglish)
	defer en.cancel()
	if got, want := en.processMessageAgentTitle(), "Stub · Completed"; got != want {
		t.Fatalf("English title = %q, want %q", got, want)
	}
	zh := NewEngine("test", &stubAgent{}, []Platform{&stubPlatformEngine{n: "feishu"}}, "", LangChinese)
	defer zh.cancel()
	if got, want := zh.processMessageAgentTitle(), "Stub · 已完成"; got != want {
		t.Fatalf("Chinese title = %q, want %q", got, want)
	}
}

// streamerTestPlatform implements ProcessCardStarter so engine routes
// intermediate messages through the streaming path.
type streamerTestPlatform struct {
	stubCompactProgressPlatform
	streamer *stubProcessCardStreamer
}

func (p *streamerTestPlatform) ProcessCardStreamer() ProcessCardStreamer { return p.streamer }

func newStreamerTestPlatform() *streamerTestPlatform {
	return &streamerTestPlatform{
		stubCompactProgressPlatform: stubCompactProgressPlatform{
			stubPlatformEngine: stubPlatformEngine{n: "feishu"},
			style:              "legacy",
		},
		streamer: &stubProcessCardStreamer{},
	}
}

// With the switch on and a streamer-capable platform, engine starts the card
// eagerly at turn start with the localized labels and finishes Completed.
func TestProcessMessage_StreamingTurnStartsAndFinishesCompleted(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:stream-user"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-stream"}
	e.interactiveStates[sessionKey] = state
	for _, evt := range processMessageEvents("final answer") {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-stream", time.Now(), nil, nil, "ctx-stream", 0)

	if len(p.streamer.starts) != 1 {
		t.Fatalf("streamer Start calls = %d, want 1: %#v", len(p.streamer.starts), p.streamer.starts)
	}
	if len(p.streamer.labels) != 1 || p.streamer.labels[0].Running != e.i18n.T(MsgProcessRunning) {
		t.Fatalf("streamer labels = %#v, want Running=%q", p.streamer.labels, e.i18n.T(MsgProcessRunning))
	}
	if len(p.streamer.appends) == 0 {
		t.Fatal("streamer Append never called")
	}
	if len(p.streamer.reasons) != 1 || p.streamer.reasons[0] != FinishCompleted {
		t.Fatalf("streamer Finish reasons = %#v, want [FinishCompleted]", p.streamer.reasons)
	}
}

// A turn with NO intermediate process segments still creates the process card
// eagerly (fixed running row + stop button live; renderer tested in feishu).
func TestProcessMessage_StreamingTurnWithNoSegmentsStillCreatesCard(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:stream-empty"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-stream-empty"}
	e.interactiveStates[sessionKey] = state
	agentSession.events <- Event{Type: EventResult, Content: "final answer", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-empty", time.Now(), nil, nil, "ctx-stream-empty", 0)

	if len(p.streamer.starts) != 1 {
		t.Fatalf("streamer Start calls = %d, want 1 (eager start): %#v", len(p.streamer.starts), p.streamer.starts)
	}
	if len(p.streamer.appends) != 0 {
		t.Fatalf("appends = %#v, want none (fixed row is renderer-owned)", p.streamer.appends)
	}
	if len(p.streamer.reasons) != 1 || p.streamer.reasons[0] != FinishCompleted {
		t.Fatalf("streamer Finish reasons = %#v, want [FinishCompleted]", p.streamer.reasons)
	}
}

// A silent turn creates the card eagerly (stop button available mid-turn) and
// finalizes it with FinishSilent (the streamer deletes the card).
func TestProcessMessage_StreamingSilentTurnFinishesSilent(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:stream-silent"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-stream-silent"}
	e.interactiveStates[sessionKey] = state
	agentSession.events <- Event{Type: EventText, Content: "narration"}
	agentSession.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-silent", time.Now(), nil, nil, "ctx-stream-silent", 0)

	if len(p.streamer.starts) != 1 {
		t.Fatalf("silent turn must still Start the card eagerly, starts=%#v", p.streamer.starts)
	}
	if len(p.streamer.reasons) != 1 || p.streamer.reasons[0] != FinishSilent {
		t.Fatalf("streamer Finish reasons = %#v, want [FinishSilent]", p.streamer.reasons)
	}
}

// Eager Start performs network I/O and must NOT run while state.mu is held.
func TestProcessMessage_BindDoesNotHoldStateMu(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:bind-lock"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-bind"}
	e.interactiveStates[sessionKey] = state

	lockedDuringStart := false
	p.streamer.onStart = func() error {
		if !state.mu.TryLock() {
			lockedDuringStart = true
			return nil
		}
		state.mu.Unlock()
		return nil
	}
	agentSession.events <- Event{Type: EventResult, Content: "answer", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-bind", time.Now(), nil, nil, "ctx-bind", 0)

	if lockedDuringStart {
		t.Fatal("streamer Start ran while state.mu was held (network I/O under state lock)")
	}
	if len(p.streamer.starts) != 1 {
		t.Fatalf("Start calls = %d, want 1", len(p.streamer.starts))
	}
}

// Automated turns (cron/timer/heartbeat) must not create a process card.
func TestProcessMessage_AutomatedTurnSkipsProcessCard(t *testing.T) {
	for _, actor := range []string{"cron", "timer", "heartbeat"} {
		t.Run(actor, func(t *testing.T) {
			p := newStreamerTestPlatform()
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer e.cancel()
			e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
			e.SetProcessMessages(true)
			sessionKey := "feishu:auto-" + actor
			session := e.sessions.GetOrCreateActive(sessionKey)
			agentSession := newControllableSession("s1")
			state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-auto", currentActorID: actor}
			e.interactiveStates[sessionKey] = state
			for _, evt := range processMessageEvents("automated result") {
				agentSession.events <- evt
			}
			e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-auto", time.Now(), nil, nil, "ctx-auto", 0)

			if len(p.streamer.starts) != 0 {
				t.Fatalf("automated actor %q created process card: starts=%#v", actor, p.streamer.starts)
			}
			if len(p.streamer.appends) != 0 {
				t.Fatalf("automated actor %q appended process card: %#v", actor, p.streamer.appends)
			}
		})
	}
}

// A queued turn after a stopped turn must finalize Completed (turnStopped must
// reset on queued turn switch, not leak into the next turn).
func TestProcessMessage_QueuedTurnAfterStoppedFinishesCompleted(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:queued-stopped"
	session := e.sessions.GetOrCreateActive(sessionKey)
	as := &queuedProcessMessageSession{
		controllableAgentSession: controllableAgentSession{
			sessionID: "s1",
			alive:     true,
			events:    make(chan Event, 16),
			closed:    make(chan struct{}),
		},
		second: []Event{{Type: EventResult, Content: "second answer", Done: true}},
	}
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx-1", turnCancelled: true}
	e.interactiveStates[sessionKey] = state
	state.pendingMessages = []queuedMessage{{platform: p, replyCtx: "ctx-2", content: "second question"}}
	// Turn 1: cancellation with empty result sets turnStopped=true and stays
	// silent, then the queued turn 2 starts.
	as.events <- Event{Type: EventResult, Content: "", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-1", 0)

	if len(p.streamer.starts) != 2 {
		t.Fatalf("streamer Start calls = %d, want 2 (each queued turn eager)", len(p.streamer.starts))
	}
	if len(p.streamer.reasons) != 2 {
		t.Fatalf("streamer Finish reasons = %#v, want 2 turns", p.streamer.reasons)
	}
	if p.streamer.reasons[0] != FinishStopped {
		t.Fatalf("turn1 reason = %v, want FinishStopped", p.streamer.reasons[0])
	}
	if p.streamer.reasons[1] != FinishCompleted {
		t.Fatalf("turn2 reason = %v, want FinishCompleted (turnStopped leaked into queued turn)", p.streamer.reasons[1])
	}
}

// EventHookRejected must reset the live process card rows so the rejected
// draft is removed and later output starts clean.
func TestProcessMessage_HookRejectedResetsLiveCard(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:hook-rejected"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-hook"}
	e.interactiveStates[sessionKey] = state
	events := []Event{
		{Type: EventText, Content: "draft text"},
		{Type: EventThinking, Content: "draft thinking"},
		{Type: EventHookRejected},
		{Type: EventText, Content: "fresh text"},
		{Type: EventResult, Content: "fresh answer", Done: true},
	}
	for _, evt := range events {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-hook", time.Now(), nil, nil, "ctx-hook", 0)

	if p.streamer.resets != 1 {
		t.Fatalf("streamer Reset calls = %d, want 1 (HookRejected must clear draft rows)", p.streamer.resets)
	}
	if len(p.streamer.reasons) != 1 || p.streamer.reasons[0] != FinishCompleted {
		t.Fatalf("streamer Finish reasons = %#v, want [FinishCompleted]", p.streamer.reasons)
	}
}

// A pure NO_REPLY turn (no intermediate segments at all) still starts the card
// eagerly and finalizes with FinishSilent so the streamer deletes it.
func TestProcessMessage_StreamingPureNoReplyFinishesSilent(t *testing.T) {
	p := newStreamerTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{Mode: "full", CardMode: "legacy", ThinkingMessages: true, ToolMessages: true})
	e.SetProcessMessages(true)
	sessionKey := "feishu:stream-pure-no-reply"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-pure"}
	e.interactiveStates[sessionKey] = state
	agentSession.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-pure", time.Now(), nil, nil, "ctx-pure", 0)

	if len(p.streamer.starts) != 1 {
		t.Fatalf("pure NO_REPLY must Start eagerly once, starts=%#v", p.streamer.starts)
	}
	if len(p.streamer.reasons) != 1 || p.streamer.reasons[0] != FinishSilent {
		t.Fatalf("streamer Finish reasons = %#v, want [FinishSilent]", p.streamer.reasons)
	}
}

// Regression (ba83110c): with process_messages=true AND narration="progress"
// both enabled, the narration fallback must not re-broadcast text already
// folded into the process card when EventResult.Content is empty.
func TestProcessMessage_EmptyResultWithNarrationProgressDoesNotDuplicateIntermediates(t *testing.T) {
	p := newProcessMessageTestPlatform()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode: "full", CardMode: "legacy", Narration: "progress",
		ThinkingMessages: true, ThinkingMaxLen: 300,
		ToolMessages: true, ToolMaxLen: 500,
	})
	e.SetProcessMessages(true)
	sessionKey := "feishu:both-guards"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s1")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-both"}
	e.interactiveStates[sessionKey] = state
	for _, evt := range processMessageEvents("") {
		agentSession.events <- evt
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, "ctx-both", 0)

	if len(p.writer.calls) != 1 {
		t.Fatalf("writer calls = %d, want 1: %#v", len(p.writer.calls), p.writer.calls)
	}
	for _, sent := range p.getSent() {
		for _, intermediate := range []string{"step one", "step two"} {
			if strings.Contains(sent, intermediate) {
				t.Fatalf("final reply re-broadcast folded intermediate %q: %q", intermediate, sent)
			}
		}
	}
}
