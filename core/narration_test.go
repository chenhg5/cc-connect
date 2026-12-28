package core

import (
	"strings"
	"testing"
	"time"
)

func newNarrationEngine(t *testing.T, p Platform, narration string) *Engine {
	t.Helper()
	return newNarrationEngineWith(t, p, DisplayCfg{Mode: "full", ThinkingMessages: true, ToolMessages: true, Narration: narration})
}

func newNarrationEngineWith(t *testing.T, p Platform, cfg DisplayCfg) *Engine {
	t.Helper()
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(cfg)
	return e
}

func runNarrationTurn(t *testing.T, e *Engine, p Platform, key string, events ...Event) *Session {
	t.Helper()
	session := e.sessions.GetOrCreateActive(key)
	s := newControllableSession("narration")
	s.events = make(chan Event, len(events)+1)
	for _, ev := range events {
		s.events <- ev
	}
	state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m", time.Now(), nil, nil, "ctx", 0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not complete")
	}
	return session
}

func newProgressCardPlatform() *stubCompactProgressPlatform {
	return &stubCompactProgressPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, style: "card", supportPayload: true}
}

// lastProgressItems is the progress card as it was last drawn.
func lastProgressItems(t *testing.T, p *stubCompactProgressPlatform) []ProgressCardEntry {
	t.Helper()
	drawn := append(p.getPreviewStarts(), p.getPreviewEdits()...)
	for _, content := range drawn {
		if !strings.HasPrefix(content, ProgressCardPayloadPrefix) {
			t.Fatalf("drew something other than the progress card (a text preview?): %q", content)
		}
	}
	if len(drawn) == 0 {
		t.Fatal("no progress card was drawn")
	}
	payload, ok := ParseProgressCardPayload(drawn[len(drawn)-1])
	if !ok {
		t.Fatalf("unparsable progress card: %q", drawn[len(drawn)-1])
	}
	return payload.Items
}

func infoTexts(items []ProgressCardEntry) []string {
	var out []string
	for _, item := range items {
		if item.Kind == ProgressEntryInfo {
			out = append(out, item.Text)
		}
	}
	return out
}

// Narration "progress": text before a tool call or thinking block becomes
// an update in the progress card; the answer is the turn's only message.
func TestProcessInteractiveEvents_NarrationInProgressCard(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	session := runNarrationTurn(t, e, p, "test:narration",
		Event{Type: EventText, Content: "Let me check the board."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "orb task list"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventThinking, Content: "planning"},
		Event{Type: EventText, Content: "Two tasks are open."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "orb task show 1"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventText, Content: "Answer: "},
		Event{Type: EventText, Content: "both are mine."},
		Event{Type: EventResult, Content: "Answer: both are mine.", Done: true},
	)
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "Answer: both are mine." {
		t.Fatalf("sent = %q, want only the answer", sent)
	}
	got := strings.Join(infoTexts(lastProgressItems(t, p)), "|")
	if got != "Let me check the board.|Two tasks are open." {
		t.Fatalf("progress card updates = %q", got)
	}
	history := session.GetHistory(0)
	if len(history) == 0 || history[len(history)-1].Content != "Answer: both are mine." {
		t.Fatalf("history = %+v", history)
	}
}

// A turn that ends on a tool call answered before it: that narration is
// sent as the answer, after having been an update in the card.
func TestProcessInteractiveEvents_NarrationAnswerBeforeLastTool(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-tail",
		Event{Type: EventText, Content: "Looking."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventText, Content: "The answer is 42."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "orb task finish"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventResult, Done: true},
	)
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "The answer is 42." {
		t.Fatalf("sent = %q, want the last narration as the answer", sent)
	}
}

// NO_REPLY narration is neither an update nor the answer.
func TestProcessInteractiveEvents_NarrationSilentSegment(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-silent",
		Event{Type: EventText, Content: "NO_REPLY"},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventText, Content: "Done."},
		Event{Type: EventResult, Content: "Done.", Done: true},
	)
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "Done." {
		t.Fatalf("sent = %q", sent)
	}
	if updates := infoTexts(lastProgressItems(t, p)); len(updates) != 0 {
		t.Fatalf("silent narration reached the card: %q", updates)
	}
}

// A segment that could still be the start of NO_REPLY ("NO") is held back
// the way the streaming preview holds it: it is not drawn in the card and
// does not become the answer.
func TestProcessInteractiveEvents_NarrationHoldsSilentPrefix(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-silent-prefix",
		Event{Type: EventText, Content: "NO"},
		Event{Type: EventThinking, Content: "checking"},
		Event{Type: EventText, Content: "_REPLY"},
		Event{Type: EventResult, Content: "NO_REPLY", Done: true},
	)
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("sent = %q, want a silent turn", sent)
	}
	if updates := infoTexts(lastProgressItems(t, p)); len(updates) != 0 {
		t.Fatalf("partial NO_REPLY reached the card: %q", updates)
	}
}

// The compact progress style cannot take text back either: a partial
// NO_REPLY is held out of it too.
func TestProcessInteractiveEvents_NarrationHoldsSilentPrefixCompact(t *testing.T) {
	p := &stubCompactProgressPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, style: "compact"}
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-silent-prefix-compact",
		Event{Type: EventText, Content: "Looking."},
		Event{Type: EventThinking, Content: "checking"},
		Event{Type: EventText, Content: "NO"},
		Event{Type: EventThinking, Content: "checking again"},
		Event{Type: EventText, Content: "_REPLY"},
		Event{Type: EventResult, Content: "NO_REPLY", Done: true},
	)
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("sent = %q, want a silent turn", sent)
	}
	drawn := append(p.getPreviewStarts(), p.getPreviewEdits()...)
	if len(drawn) == 0 || !strings.Contains(drawn[len(drawn)-1], "Looking.") {
		t.Fatalf("narration missing from the compact progress: %q", drawn)
	}
	for _, content := range drawn {
		for _, line := range strings.Split(content, "\n") {
			if strings.TrimSpace(line) == "NO" {
				t.Fatalf("partial NO_REPLY reached the compact progress: %q", content)
			}
		}
	}
}

// Without a progress card nothing can be taken back once shown, so there is
// nothing to hold a partial NO_REPLY for: a segment that merely looks like
// the start of one ("NO", "No") is sent as a message, as with "message", and
// a turn ending on a tool call after it is not left without a reply.
func TestProcessInteractiveEvents_NarrationSilentPrefixWithoutProgressCard(t *testing.T) {
	for _, segment := range []string{"N", "NO", "No", "NO_R"} {
		t.Run(segment, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := newNarrationEngine(t, p, narrationProgress)
			runNarrationTurn(t, e, p, "test:narration-plain-prefix-"+segment,
				Event{Type: EventText, Content: segment},
				Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
				Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
				Event{Type: EventResult, Done: true},
			)
			sent := p.getSent()
			count := 0
			for _, msg := range sent {
				if msg == segment {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("%q sent %d times, want once; sent=%q", segment, count, sent)
			}
		})
	}
}

// Without progress cards there is nowhere else to put narration: it is sent
// as messages, as with the default.
func TestProcessInteractiveEvents_NarrationWithoutProgressCard(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-plain",
		Event{Type: EventText, Content: "Let me check."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventText, Content: "Answer."},
		Event{Type: EventResult, Content: "Answer.", Done: true},
	)
	sent := strings.Join(p.getSent(), "\n")
	for _, want := range []string{"Let me check.", "Answer."} {
		if strings.Count(sent, want) != 1 {
			t.Fatalf("%q sent %d times; sent=%q", want, strings.Count(sent, want), sent)
		}
	}
}

// The default keeps narration as messages of their own.
func TestProcessInteractiveEvents_NarrationMessageIsTheDefault(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, "")
	runNarrationTurn(t, e, p, "test:narration-default",
		Event{Type: EventText, Content: "Let me check."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventText, Content: "Answer."},
		Event{Type: EventResult, Content: "Answer.", Done: true},
	)
	visible := strings.Join(append(p.getSent(), p.getPreviewStarts()...), "\n")
	for _, want := range []string{"Let me check.", "Answer."} {
		if !strings.Contains(visible, want) {
			t.Fatalf("%q not sent as a message; sent=%q", want, visible)
		}
	}
}

// Narration that could not go into a card was sent as a message already: a
// turn ending on a tool call does not send it again.
func TestProcessInteractiveEvents_NarrationSentAsMessageIsNotRepeated(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-plain-tail",
		Event{Type: EventText, Content: "The answer is 42."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "orb task finish"},
		Event{Type: EventResult, Done: true},
	)
	if sent := strings.Join(p.getSent(), "\n"); strings.Count(sent, "The answer is 42.") != 1 {
		t.Fatalf("narration sent %d times: %q", strings.Count(sent, "The answer is 42."), sent)
	}
}

// A Stop-hook-rejected draft's narration is not the rewritten turn's answer.
func TestProcessInteractiveEvents_NarrationForgottenOnHookRejection(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	runNarrationTurn(t, e, p, "test:narration-hook",
		Event{Type: EventText, Content: "Draft answer."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventHookRejected},
		Event{Type: EventText, Content: "NO_REPLY"},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventResult, Done: true},
	)
	if sent := p.getSent(); strings.Contains(strings.Join(sent, "\n"), "Draft answer.") {
		t.Fatalf("the rejected draft was sent as the answer: %q", sent)
	}
}

// queuedTurnSession answers the queued message with the next turn's events,
// once the engine has sent it (stale events are drained before that).
type queuedTurnSession struct {
	*controllableAgentSession
	next []Event
}

func (s *queuedTurnSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	go func() {
		for _, ev := range s.next {
			s.events <- ev
		}
	}()
	return nil
}

// An aborted turn must stay silent even when narration was already shown in
// the progress card. /stop (and ACP CancelTurn) ack the user; lastNarration
// must not become the answer after that.
func TestProcessInteractiveEvents_NarrationAbortedStaySilent(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	key := "test:narration-abort"
	session := e.sessions.GetOrCreateActive(key)
	s := newControllableSession("narration-abort")
	s.events = make(chan Event, 8)
	for _, ev := range []Event{
		{Type: EventText, Content: "I am about to delete things."},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "rm -rf /"},
		{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		{Type: EventResult, Done: true},
	} {
		s.events <- ev
	}
	state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx", turnCancelled: true}
	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m", time.Now(), nil, nil, "ctx", 0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not complete")
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("aborted turn sent %q, want silence", sent)
	}
	if updates := infoTexts(lastProgressItems(t, p)); len(updates) != 1 || updates[0] != "I am about to delete things." {
		t.Fatalf("progress card updates = %q", updates)
	}
}

// A queued turn starts without the previous turn's narration.
func TestProcessInteractiveEvents_NarrationForgottenBetweenQueuedTurns(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	key := "test:narration-queued"
	session := e.sessions.GetOrCreateActive(key)
	s := &queuedTurnSession{controllableAgentSession: newControllableSession("narration-queued"), next: []Event{
		{Type: EventText, Content: "NO_REPLY"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		{Type: EventResult, Done: true},
	}}
	for _, ev := range []Event{
		{Type: EventText, Content: "First answer."},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		{Type: EventResult, Done: true},
	} {
		s.events <- ev
	}
	state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx",
		pendingMessages: []queuedMessage{{platform: p, replyCtx: "ctx", content: "next", messageID: "m2"}}}
	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m1", time.Now(), nil, nil, "ctx", 0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turns did not complete")
	}
	if sent := strings.Join(p.getSent(), "\n"); strings.Count(sent, "First answer.") != 1 {
		t.Fatalf("first answer sent %d times: %q", strings.Count(sent, "First answer."), sent)
	}
}

// visibleOutput is everything a stub platform showed: messages, previews
// started and preview edits.
func visibleOutput(p *stubCompactProgressPlatform) []string {
	out := append([]string{}, p.getSent()...)
	out = append(out, "--previews--")
	out = append(out, p.getPreviewStarts()...)
	out = append(out, "--edits--")
	return append(out, p.getPreviewEdits()...)
}

// display.mode = "quiet" keeps its own path under narration "progress": all
// text in one streamed card, its parts kept apart by the separator, exactly
// as with "message".
func TestProcessInteractiveEvents_NarrationQuietKeepsQuietPath(t *testing.T) {
	events := []Event{
		{Type: EventText, Content: "First part"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		{Type: EventThinking, Content: "planning"},
		{Type: EventText, Content: "Second part"},
		{Type: EventResult, Content: "Second part", Done: true},
	}
	run := func(narration string) []string {
		p := &stubCompactProgressPlatform{stubPlatformEngine: stubPlatformEngine{n: "telegram"}}
		e := newNarrationEngineWith(t, p, DisplayCfg{Mode: "quiet", CardMode: "legacy", Narration: narration})
		runNarrationTurn(t, e, p, "telegram:narration-quiet-"+narration, events...)
		return visibleOutput(p)
	}
	progress := run(narrationProgress)
	if joined := strings.Join(progress, "\n"); !strings.Contains(joined, "First part\n\nSecond part") ||
		strings.Contains(joined, "First partSecond part") {
		t.Fatalf("quiet text parts not kept apart under narration progress: %q", progress)
	}
	if message := run("message"); strings.Join(message, "\x00") != strings.Join(progress, "\x00") {
		t.Fatalf("quiet output differs:\nmessage:  %q\nprogress: %q", message, progress)
	}
}

type narrationRichPlatform struct {
	stubCompactProgressPlatform
}

// BuildRichCard clears wall-clock step timestamps so two independent runs can
// be compared verbatim; timestamp behavior is covered in progress_timestamp_test.go.
func (p *narrationRichPlatform) BuildRichCard(status CardStatus, title string, steps []ToolStep, markdown string, streaming bool, statusFooter string) string {
	normalized := make([]ToolStep, len(steps))
	copy(normalized, steps)
	for i := range normalized {
		normalized[i].Timestamp = time.Time{}
	}
	return p.stubCompactProgressPlatform.BuildRichCard(status, title, normalized, markdown, streaming, statusFooter)
}

// card_mode = "rich" keeps its own path under narration "progress": the
// narration stays in the rich card and no progress card is drawn.
func TestProcessInteractiveEvents_NarrationRichKeepsRichPath(t *testing.T) {
	events := []Event{
		{Type: EventText, Content: "Let me check."},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		{Type: EventText, Content: "Answer."},
		{Type: EventResult, Content: "Answer.", Done: true},
	}
	run := func(narration string) []string {
		p := &narrationRichPlatform{stubCompactProgressPlatform: *newProgressCardPlatform()}
		e := newNarrationEngineWith(t, p, DisplayCfg{Mode: "full", CardMode: "rich", ThinkingMessages: true, ToolMessages: true, Narration: narration})
		runNarrationTurn(t, e, p, "test:narration-rich-"+narration, events...)
		return visibleOutput(&p.stubCompactProgressPlatform)
	}
	progress := run(narrationProgress)
	if !strings.Contains(strings.Join(progress, "\n"), "Let me check.") {
		t.Fatalf("narration missing from the rich card: %q", progress)
	}
	for _, content := range progress {
		if strings.HasPrefix(content, ProgressCardPayloadPrefix) {
			t.Fatalf("rich mode drew a progress card under narration progress: %q", progress)
		}
	}
	if message := run("message"); strings.Join(message, "\x00") != strings.Join(progress, "\x00") {
		t.Fatalf("rich output differs:\nmessage:  %q\nprogress: %q", message, progress)
	}
}

type narrationCommentaryCardPlatform struct {
	stubCompactProgressPlatform
}

func (p *narrationCommentaryCardPlatform) SupportsCommentaryFlush() bool { return true }

// On a CommentaryFlushPlatform that also renders a progress card (such as
// Telegram), narration = "progress" puts completed commentary parts into the
// progress card and leaves only the final answer (or the last commentary when
// nothing follows) as the turn's message.
func TestProcessInteractiveEvents_NarrationCommentaryUsesProgressCard(t *testing.T) {
	t.Run("commentary commentary final", func(t *testing.T) {
		p := &narrationCommentaryCardPlatform{stubCompactProgressPlatform: *newProgressCardPlatform()}
		p.n = "telegram"
		e := newNarrationEngine(t, p, narrationProgress)
		runNarrationTurn(t, e, p, "telegram:narration-commentary-card",
			Event{Type: EventText, Content: "Checking.", PartID: "part-a", TextPhase: TextPhaseCommentary},
			Event{Type: EventText, Content: "Narrowing down.", PartID: "part-b", TextPhase: TextPhaseCommentary},
			Event{Type: EventText, Content: "Answer.", PartID: "part-c", TextPhase: TextPhaseFinalAnswer},
			Event{Type: EventResult, Done: true},
		)
		if sent := p.getSent(); len(sent) != 1 || sent[0] != "Answer." {
			t.Fatalf("sent = %q, want only the final answer", sent)
		}
		if got := strings.Join(infoTexts(lastProgressItems(t, &p.stubCompactProgressPlatform)), "|"); got != "Checking.|Narrowing down." {
			t.Fatalf("progress card updates = %q", got)
		}
	})

	t.Run("commentary tool final", func(t *testing.T) {
		p := &narrationCommentaryCardPlatform{stubCompactProgressPlatform: *newProgressCardPlatform()}
		p.n = "telegram"
		e := newNarrationEngine(t, p, narrationProgress)
		runNarrationTurn(t, e, p, "telegram:narration-commentary-tool",
			Event{Type: EventText, Content: "Checking.", PartID: "part-a", TextPhase: TextPhaseCommentary},
			Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
			Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
			Event{Type: EventText, Content: "Answer.", PartID: "part-b", TextPhase: TextPhaseFinalAnswer},
			Event{Type: EventResult, Done: true},
		)
		if sent := p.getSent(); len(sent) != 1 || sent[0] != "Answer." {
			t.Fatalf("sent = %q, want only the final answer", sent)
		}
		if got := strings.Join(infoTexts(lastProgressItems(t, &p.stubCompactProgressPlatform)), "|"); got != "Checking." {
			t.Fatalf("progress card updates = %q, want single carded commentary", got)
		}
	})

	t.Run("commentary only", func(t *testing.T) {
		p := &narrationCommentaryCardPlatform{stubCompactProgressPlatform: *newProgressCardPlatform()}
		p.n = "telegram"
		e := newNarrationEngine(t, p, narrationProgress)
		runNarrationTurn(t, e, p, "telegram:narration-commentary-only",
			Event{Type: EventText, Content: "Checking.", PartID: "part-a", TextPhase: TextPhaseCommentary},
			Event{Type: EventText, Content: "The answer is 42.", PartID: "part-b", TextPhase: TextPhaseCommentary},
			Event{Type: EventResult, Done: true},
		)
		if sent := p.getSent(); len(sent) != 1 || sent[0] != "The answer is 42." {
			t.Fatalf("sent = %q, want only the last commentary", sent)
		}
		if got := strings.Join(infoTexts(lastProgressItems(t, &p.stubCompactProgressPlatform)), "|"); got != "Checking.|The answer is 42." {
			t.Fatalf("progress card updates = %q", got)
		}
	})
}

// On a CommentaryFlushPlatform without a progress card, narration = "progress"
// preserves immediate commentary flush without repeating the final segment.
func TestProcessInteractiveEvents_NarrationCommentaryWithoutProgressCard(t *testing.T) {
	t.Run("commentary final", func(t *testing.T) {
		p := &commentaryFlushPlatform{stubPlatformEngine: stubPlatformEngine{n: "telegram"}}
		e := newNarrationEngine(t, p, narrationProgress)
		runNarrationTurn(t, e, p, "telegram:narration-commentary-plain",
			Event{Type: EventText, Content: "Checking.", PartID: "part-a", TextPhase: TextPhaseCommentary},
			Event{Type: EventText, Content: "Answer.", PartID: "part-b", TextPhase: TextPhaseFinalAnswer},
			Event{Type: EventResult, Done: true},
		)
		if sent := p.getSent(); len(sent) != 2 || sent[0] != "Checking." || sent[1] != "Answer." {
			t.Fatalf("sent = %q, want commentary then answer", sent)
		}
	})

	t.Run("commentary only", func(t *testing.T) {
		p := &commentaryFlushPlatform{stubPlatformEngine: stubPlatformEngine{n: "telegram"}}
		e := newNarrationEngine(t, p, narrationProgress)
		runNarrationTurn(t, e, p, "telegram:narration-commentary-plain-only",
			Event{Type: EventText, Content: "The answer is 42.", PartID: "part-a", TextPhase: TextPhaseCommentary},
			Event{Type: EventResult, Done: true},
		)
		if sent := p.getSent(); len(sent) != 1 || sent[0] != "The answer is 42." {
			t.Fatalf("sent = %q, want commentary once", sent)
		}
	})
}

// A standalone trailing NO_REPLY text segment after carded narration resolves
// to the last narration rather than concatenating prior carded narrations.
func TestProcessInteractiveEvents_NarrationStandaloneTrailingSilentUsesLastNarration(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngine(t, p, narrationProgress)
	session := runNarrationTurn(t, e, p, "test:narration-standalone-silent",
		Event{Type: EventText, Content: "First."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventText, Content: "Second."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "pwd"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "ok"},
		Event{Type: EventText, Content: "NO_REPLY"},
		Event{Type: EventResult, Content: "NO_REPLY", Done: true},
	)
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "Second." {
		t.Fatalf("sent = %q, want only last narration", sent)
	}
	history := session.GetHistory(0)
	if len(history) == 0 || history[len(history)-1].Content != "Second." {
		t.Fatalf("history = %+v", history)
	}
}
