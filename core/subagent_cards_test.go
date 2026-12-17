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

// cardRecorderPlatform renders progress as structured card payloads and
// keeps the latest content of every card it was asked to show, by handle.
type cardRecorderPlatform struct {
	stubPlatformEngine
	cardsMu sync.Mutex
	order   []string
	latest  map[string]string
	edits   map[string][]time.Time // when each card was sent or edited
	gate    chan struct{}          // when set, sending a card waits for it
}

func (p *cardRecorderPlatform) ProgressStyle() string             { return "card" }
func (p *cardRecorderPlatform) SupportsProgressCardPayload() bool { return true }

func (p *cardRecorderPlatform) SendPreviewStart(_ context.Context, _ any, content string) (any, error) {
	if p.gate != nil {
		<-p.gate
	}
	p.cardsMu.Lock()
	defer p.cardsMu.Unlock()
	if p.latest == nil {
		p.latest = make(map[string]string)
		p.edits = make(map[string][]time.Time)
	}
	handle := fmt.Sprintf("card-%d", len(p.order)+1)
	p.order = append(p.order, handle)
	p.latest[handle] = content
	p.edits[handle] = append(p.edits[handle], time.Now())
	return handle, nil
}

func (p *cardRecorderPlatform) UpdateMessage(_ context.Context, handle any, content string) error {
	p.cardsMu.Lock()
	defer p.cardsMu.Unlock()
	p.latest[handle.(string)] = content
	p.edits[handle.(string)] = append(p.edits[handle.(string)], time.Now())
	return nil
}

// cards returns the latest payload of every card, keyed by its title.
func (p *cardRecorderPlatform) cards(t *testing.T) map[string]*ProgressCardPayload {
	t.Helper()
	p.cardsMu.Lock()
	defer p.cardsMu.Unlock()
	out := make(map[string]*ProgressCardPayload)
	for _, handle := range p.order {
		payload, ok := ParseProgressCardPayload(p.latest[handle])
		if !ok {
			t.Fatalf("card %s is not a progress payload: %q", handle, p.latest[handle])
		}
		if _, dup := out[payload.Agent]; dup {
			t.Fatalf("two cards titled %q", payload.Agent)
		}
		out[payload.Agent] = payload
	}
	return out
}

func waitForCards(t *testing.T, p *cardRecorderPlatform, ok func(map[string]*ProgressCardPayload) bool) map[string]*ProgressCardPayload {
	t.Helper()
	deadline := time.Now().Add(3 * subagentCardInterval)
	for {
		cards := p.cards(t)
		if ok(cards) || time.Now().After(deadline) {
			return cards
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func cardTexts(payload *ProgressCardPayload) []string {
	var out []string
	for _, item := range payload.Items {
		text := item.Text
		if item.Tool != "" {
			text = item.Tool + ": " + text
		}
		out = append(out, string(item.Kind)+"|"+text)
	}
	return out
}

func subagentEvent(ev SubagentEvent) Event {
	return Event{Type: EventSubagent, Subagent: &ev, Metadata: map[string]any{MetaParentToolUseID: ev.ID}}
}

const (
	cardA = subagentMarker + "general-purpose: Count to three"
	cardB = subagentMarker + "Explore: Find the config"
)

// TestSubagentCards_EachSubagentGetsItsOwnCard runs a turn in which the main
// agent spawns two subagents at once. Each must get a card of its own, with
// its own steps; the main agent's progress card must not carry them.
func TestSubagentCards_EachSubagentGetsItsOwnCard(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	e.display.ThinkingMessages = true
	e.display.ToolMessages = true
	sessionKey := "test:subagent-cards"
	session := e.sessions.GetOrCreateActive(sessionKey)
	as := newControllableSession("sid")
	as.events = make(chan Event, 32)
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveStates[sessionKey] = state

	for _, ev := range []Event{
		{Type: EventToolUse, ToolName: "Agent", ToolInput: "Count to three"},
		{Type: EventToolUse, ToolName: "Agent", ToolInput: "Find the config"},
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count 1 2 3"}),
		subagentEvent(SubagentEvent{ID: "b", Phase: SubagentStarted, Title: "Find the config", Kind: "Explore", Prompt: "where is config.toml"}),
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryToolUse, Tool: "Bash", Text: "seq 3"}}),
		subagentEvent(SubagentEvent{ID: "b", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryThinking, Text: "look in config/"}}),
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "A-SAYS 1 2 3"}}),
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed", Summary: "counted"}),
		subagentEvent(SubagentEvent{ID: "b", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "B-LAST"}}),
		subagentEvent(SubagentEvent{ID: "b", Phase: SubagentFinished, Status: "failed", Summary: "B-LAST"}),
		{Type: EventToolResult, ToolResult: "1 2 3", ToolStatus: "completed"},
		{Type: EventResult, Content: "done", Done: true},
	} {
		as.events <- ev
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, nil, 0)

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted &&
			c[cardB] != nil && c[cardB].State == ProgressCardStateFailed
	})
	if got, want := strings.Join(cardTexts(cards[cardA]), "\n"), "info|count 1 2 3\ntool_use|Bash: seq 3\ninfo|A-SAYS 1 2 3\ninfo|✅ counted"; got != want {
		t.Errorf("card A = %v (state %s)\nwant %q", got, cards[cardA].State, want)
	}
	if got, want := strings.Join(cardTexts(cards[cardB]), "\n"), "info|where is config.toml\nthinking|look in config/\ninfo|B-LAST"; got != want || cards[cardB].State != ProgressCardStateFailed {
		t.Errorf("card B = %q (state %s), want %q failed", got, cards[cardB].State, want)
	}
	for title, card := range cards {
		if title == cardA || title == cardB {
			continue
		}
		for _, text := range cardTexts(card) {
			if strings.Contains(text, "A-SAYS") || strings.Contains(text, "look in config/") || strings.Contains(text, "seq 3") {
				t.Errorf("card %q carries a subagent step: %q", title, text)
			}
		}
	}
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "A-SAYS") {
			t.Errorf("subagent text reached the reply: %q", sent)
		}
	}
}

// TestSubagentCards_BackgroundSubagentOutlivesTheTurn reproduces a background
// subagent that keeps working after the main agent ended its turn. Its card
// must keep updating from the unsolicited reader, without opening a turn of
// its own or sending anything else, and close when the subagent finishes.
func TestSubagentCards_BackgroundSubagentOutlivesTheTurn(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	e.display.ToolMessages = true
	sessionKey := "test:subagent-bg"
	session := e.sessions.GetOrCreateActive(sessionKey)
	as := newControllableSession("sid-bg")
	as.events = make(chan Event, 32)
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates[sessionKey] = state
	e.interactiveMu.Unlock()

	as.events <- Event{Type: EventToolUse, ToolName: "Agent", ToolInput: "Count to three"}
	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Background: true, Prompt: "count 1 2 3"})
	as.events <- Event{Type: EventToolResult, ToolResult: "Async agent launched", ToolStatus: "completed"}
	as.events <- Event{Type: EventResult, Content: "LAUNCHED", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, nil, 0)
	sentAfterTurn := len(p.getSent())

	e.startUnsolicitedReader(state, session, e.sessions, sessionKey, "")
	defer e.stopUnsolicitedReader(state)
	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryToolUse, Tool: "Bash", Text: "seq 3"}})
	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "BG-FINAL"}})

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && len(c[cardA].Items) == 3
	})
	if got, want := strings.Join(cardTexts(cards[cardA]), "\n"), "info|count 1 2 3\ntool_use|Bash: seq 3\ninfo|BG-FINAL"; got != want || cards[cardA].State != ProgressCardStateRunning {
		t.Fatalf("card after the turn = %q (state %s), want %q running", got, cards[cardA].State, want)
	}

	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed"})
	cards = waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA].State == ProgressCardStateCompleted
	})
	if cards[cardA].State != ProgressCardStateCompleted {
		t.Fatalf("card state = %s, want completed", cards[cardA].State)
	}
	if sent := p.getSent(); len(sent) != sentAfterTurn {
		t.Errorf("subagent activity sent messages of its own: %q", sent[sentAfterTurn:])
	}
	if history := session.GetHistory(0); len(history) != 1 || history[0].Content != "LAUNCHED" {
		t.Errorf("history = %+v, want only the foreground turn", history)
	}

	// Woken again by a notification, the same card reopens.
	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Background: true})
	cards = waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA].State == ProgressCardStateRunning
	})
	if len(cards) != 2 || cards[cardA].State != ProgressCardStateRunning {
		t.Fatalf("after waking: %d cards, card A state %s; want the same card running again", len(cards), cards[cardA].State)
	}
}

// TestSubagentCards_DrainKeepsSubagentEvents covers the drains before a turn
// (queued message, resync): a background subagent's events sitting in the
// channel are not leftovers of the previous turn and must reach their card,
// or a dropped finish would leave the card running forever.
func TestSubagentCards_DrainKeepsSubagentEvents(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	state := &interactiveState{platform: p, replyCtx: "ctx"}

	ch := make(chan Event, 8)
	ch <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Background: true, Prompt: "count 1 2 3"})
	ch <- Event{Type: EventError, Error: fmt.Errorf("stale")}
	ch <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed", Summary: "counted"})
	e.drainEventsKeepSubagents(state, ch)
	if len(ch) != 0 {
		t.Fatalf("%d events left in the channel", len(ch))
	}

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted
	})
	if got, want := strings.Join(cardTexts(cards[cardA]), "\n"), "info|count 1 2 3\ninfo|✅ counted"; got != want || cards[cardA].State != ProgressCardStateCompleted {
		t.Fatalf("card = %q (state %s), want %q completed", got, cards[cardA].State, want)
	}
}

// TestSubagentCards_StopTimeoutResyncKeepsSubagentEvents covers the resync
// that restarts the background reader after a reader missed its stop
// deadline. That drain runs under state.mu, so the subagent events it keeps
// must reach their card after the lock is released, not be dropped (a lost
// finish leaves the card running) or deadlock on the lock.
func TestSubagentCards_StopTimeoutResyncKeepsSubagentEvents(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	as := newControllableSession("subagent-resync")
	key := "test:subagent-resync"
	session := e.sessions.GetOrCreateActive(key)
	timedOutDone := make(chan struct{})
	close(timedOutDone) // the timed-out reader has already exited
	state := &interactiveState{
		agentSession:            as,
		platform:                p,
		replyCtx:                "ctx",
		eventsNeedResync:        true,
		unsolicitedTimedOutDone: timedOutDone,
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	defer func() { e.cleanupInteractiveState(key, state) }()

	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Background: true, Prompt: "count 1 2 3"})
	as.events <- Event{Type: EventError, Error: fmt.Errorf("stale")}
	as.events <- subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed", Summary: "counted"})
	e.scheduleUnsolicitedReaderRecovery(state, session, e.sessions, key, "")

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted
	})
	if cards[cardA] == nil {
		t.Fatalf("subagent events kept by the resync drain never reached a card; cards = %v", cards)
	}
	if got, want := strings.Join(cardTexts(cards[cardA]), "\n"), "info|count 1 2 3\ninfo|✅ counted"; got != want || cards[cardA].State != ProgressCardStateCompleted {
		t.Fatalf("card = %q (state %s), want %q completed", got, cards[cardA].State, want)
	}
	state.mu.Lock()
	resynced := !state.eventsNeedResync && state.unsolicitedCancel != nil
	state.mu.Unlock()
	if !resynced {
		t.Fatal("background reader did not restart after the resync")
	}
}

// TestSubagentCards_BacklogKeepsStartsAndFinishes stalls the worker on a slow
// platform call while a chatty subagent floods it. Steps beyond the backlog
// may be dropped, but its start and finish must get through: a lost finish
// would leave the card running forever.
func TestSubagentCards_BacklogKeepsStartsAndFinishes(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, gate: make(chan struct{})}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	state := &interactiveState{platform: p, replyCtx: "ctx"}

	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count 1 2 3"}))
	// The worker is now stuck sending card A; flood it past the backlog.
	for i := 0; i < 2*subagentCardBacklog; i++ {
		e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: fmt.Sprintf("step %d", i)}}))
	}
	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "b", Phase: SubagentStarted, Title: "Find the config", Kind: "Explore", Prompt: "where is config.toml"}))
	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed"}))
	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "b", Phase: SubagentFinished, Status: "completed"}))
	close(p.gate)

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted &&
			c[cardB] != nil && c[cardB].State == ProgressCardStateCompleted
	})
	if cards[cardA] == nil || cards[cardA].State != ProgressCardStateCompleted {
		t.Fatalf("card A = %+v, want it closed despite the flood", cards[cardA])
	}
	if cards[cardB] == nil || cards[cardB].State != ProgressCardStateCompleted || cardTexts(cards[cardB])[0] != "info|where is config.toml" {
		t.Fatalf("card B = %+v, want it titled, with its task, closed", cards[cardB])
	}
}

// TestSubagentCards_EditsStayApart checks the per-card rate limit: however
// the steps, held-back edits and the final close fall, two edits of one card
// are at least subagentCardInterval apart.
func TestSubagentCards_EditsStayApart(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	state := &interactiveState{platform: p, replyCtx: "ctx"}

	send := func(ev SubagentEvent) { e.handleSubagentEvent(state, subagentEvent(ev)) }
	send(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count 1 2 3"})
	time.Sleep(subagentCardInterval - 10*time.Millisecond)
	// Card B opens just before the worker's ticks line up with card A's.
	send(SubagentEvent{ID: "b", Phase: SubagentStarted, Title: "Find the config", Kind: "Explore", Prompt: "where is config.toml"})
	for i := 0; i < 5; i++ {
		send(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: fmt.Sprintf("a %d", i)}})
		send(SubagentEvent{ID: "b", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: fmt.Sprintf("b %d", i)}})
		time.Sleep(300 * time.Millisecond)
	}
	send(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed"})
	send(SubagentEvent{ID: "b", Phase: SubagentFinished, Status: "completed"})

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted &&
			c[cardB] != nil && c[cardB].State == ProgressCardStateCompleted
	})
	if cards[cardA].State != ProgressCardStateCompleted || cards[cardB].State != ProgressCardStateCompleted {
		t.Fatalf("cards not closed: A %s, B %s", cards[cardA].State, cards[cardB].State)
	}
	if got := len(cards[cardB].Items); got != 6 {
		t.Errorf("card B has %d items, want its task and 5 steps", got)
	}
	p.cardsMu.Lock()
	defer p.cardsMu.Unlock()
	for handle, times := range p.edits {
		for i := 1; i < len(times); i++ {
			if gap := times[i].Sub(times[i-1]); gap < subagentCardInterval {
				t.Errorf("card %s edited %v after its previous edit, want at least %v", handle, gap, subagentCardInterval)
			}
		}
	}
}

// Late steps cannot mutate a terminal card, whether its close is still pending
// or already sent. A subsequent explicit start can reopen the same card.
func TestSubagentCards_IgnoresStepsAfterFinishUntilRestart(t *testing.T) {
	for _, closeSent := range []bool{false, true} {
		t.Run(fmt.Sprintf("closeSent=%v", closeSent), func(t *testing.T) {
			p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer func() { _ = e.Stop() }()
			c := &subagentCards{e: e, cards: make(map[string]*subagentCard)}
			apply := func(ev SubagentEvent) {
				ev.ID = "a"
				c.apply(subagentOp{event: ev, platform: p, replyCtx: "ctx"})
			}
			apply(SubagentEvent{Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count"})
			card := c.cards["a"]
			// Drive the worker synchronously and move its send timestamp rather
			// than sleeping for the platform edit interval.
			card.writer.lastUpdateAt = time.Now()
			apply(SubagentEvent{Phase: SubagentFinished, Status: "completed", Summary: "done"})
			if closeSent {
				card.writer.lastUpdateAt = time.Time{}
				c.flush(card)
			}
			content, lastText := card.writer.content, card.lastText
			apply(SubagentEvent{Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "late"}})
			if card.writer.content != content || card.lastText != lastText {
				t.Fatal("late step mutated a finished card")
			}
			card.writer.lastUpdateAt = time.Time{}
			c.flush(card)
			if payload := p.cards(t)[cardA]; payload == nil || payload.State != ProgressCardStateCompleted || strings.Contains(strings.Join(cardTexts(payload), "\n"), "late") {
				t.Fatalf("unexpected completed card: %+v", payload)
			}
			apply(SubagentEvent{Phase: SubagentStarted})
			apply(SubagentEvent{Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "resumed"}})
			card.writer.lastUpdateAt = time.Time{}
			c.flush(card)
			payload := p.cards(t)[cardA]
			if payload.State != ProgressCardStateRunning || !strings.Contains(strings.Join(cardTexts(payload), "\n"), "resumed") || c.open != 1 {
				t.Fatalf("restarted card did not resume: %+v (open=%d)", payload, c.open)
			}
		})
	}
}

// TestSubagentCards_RenderLocalReferencesLikeTheMainCard runs the same
// thinking step on the main agent's progress card and on a subagent card. With local
// reference rendering enabled, both cards must show the rendered text, not
// one the rendered and the other the raw path.
func TestSubagentCards_RenderLocalReferencesLikeTheMainCard(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &namedStubModelModeAgent{name: "codex"}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	e.SetReferenceConfig(ReferenceRenderCfg{
		NormalizeAgents: []string{"codex"},
		RenderPlatforms: []string{"feishu"},
		DisplayPath:     "relative",
		MarkerStyle:     "emoji",
		EnclosureStyle:  "code",
	})
	e.display.ThinkingMessages = true
	sessionKey := "feishu:subagent-refs"
	session := e.sessions.GetOrCreateActive(sessionKey)
	as := newControllableSession("sid-refs")
	as.events = make(chan Event, 32)
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx", workspaceDir: "/root/code/demo"}
	e.interactiveStates[sessionKey] = state

	const raw = "look at /root/code/demo/src/app.ts:42"
	for _, ev := range []Event{
		{Type: EventThinking, Content: raw},
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose"}),
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryThinking, Text: raw}}),
		subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed"}),
		{Type: EventResult, Content: "done", Done: true},
	} {
		as.events <- ev
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, nil, 0)

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted
	})
	thinkingText := func(title string) string {
		t.Helper()
		card := cards[title]
		if card == nil {
			t.Fatalf("no card %q among %d cards", title, len(cards))
		}
		for _, item := range card.Items {
			if item.Kind == ProgressEntryThinking {
				return item.Text
			}
		}
		t.Fatalf("card %q has no thinking step: %v", title, cardTexts(card))
		return ""
	}
	var mainTitle string
	for title := range cards {
		if title != cardA {
			mainTitle = title
		}
	}
	mainText, subText := thinkingText(mainTitle), thinkingText(cardA)
	if mainText == raw {
		t.Fatalf("main card step was not rendered: %q", mainText)
	}
	if subText != mainText {
		t.Fatalf("subagent card step = %q, main card step = %q; want the same rendering", subText, mainText)
	}
}

// TestSubagentCards_DisplayChangesWhileSubagentRuns toggles the display
// options (/quiet, /config, a config reload) while the card worker applies a
// subagent's steps. Run with -race: the worker must read the options under
// their lock.
func TestSubagentCards_DisplayChangesWhileSubagentRuns(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	state := &interactiveState{platform: p, replyCtx: "ctx"}

	var items []configItem
	for _, item := range e.configItems() {
		if item.key == "mode" || item.key == "tool_messages" || item.key == "tool_max_len" {
			items = append(items, item)
		}
	}
	done := make(chan struct{})
	toggled := make(chan struct{})
	go func() {
		defer close(toggled)
		values := map[string][]string{"mode": {"quiet", "full"}, "tool_messages": {"false", "true"}, "tool_max_len": {"5", "0"}}
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			for _, item := range items {
				if err := item.setFunc(values[item.key][i%2]); err != nil {
					t.Errorf("set %s: %v", item.key, err)
					return
				}
			}
			e.cmdQuiet(p, &Message{ReplyCtx: "ctx"}, nil)
			e.SetDisplayConfig(DisplayCfg{Mode: "full", ThinkingMessages: true, ToolMessages: true})
			time.Sleep(time.Millisecond)
		}
	}()

	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose"}))
	for i := 0; i < 50; i++ {
		e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryToolUse, Tool: "Bash", Text: fmt.Sprintf("step %d", i)}}))
		time.Sleep(time.Millisecond)
	}
	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed"}))
	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA] != nil && c[cardA].State == ProgressCardStateCompleted
	})
	close(done)
	<-toggled
	if cards[cardA] == nil || cards[cardA].State != ProgressCardStateCompleted {
		t.Fatalf("subagent card did not complete: %+v", cards[cardA])
	}
}

type flakyUpdateCardPlatform struct {
	*cardRecorderPlatform
	attemptsMu  sync.Mutex
	attempts    int
	failUpdates int
	onUpdate    func(attempt int)
}

func (p *flakyUpdateCardPlatform) UpdateMessage(ctx context.Context, handle any, content string) error {
	p.attemptsMu.Lock()
	p.attempts++
	attempt := p.attempts
	fail := attempt <= p.failUpdates
	p.attemptsMu.Unlock()
	if p.onUpdate != nil {
		p.onUpdate(attempt)
	}
	if fail {
		return errors.New("transient update failure")
	}
	return p.cardRecorderPlatform.UpdateMessage(ctx, handle, content)
}

func (p *flakyUpdateCardPlatform) updateAttempts() int {
	p.attemptsMu.Lock()
	defer p.attemptsMu.Unlock()
	return p.attempts
}

// TestSubagentCards_CloseRetriesTransientUpdateFailure verifies that transient
// UpdateMessage failures while closing a card keep the card open, retry on
// subsequent ticks, and exit the worker only after the terminal state lands.
func TestSubagentCards_CloseRetriesTransientUpdateFailure(t *testing.T) {
	enteredAttempt3 := make(chan struct{})
	allowAttempt3 := make(chan struct{})
	var allowOnce sync.Once
	releaseAttempt3 := func() { allowOnce.Do(func() { close(allowAttempt3) }) }
	defer releaseAttempt3()

	p := &flakyUpdateCardPlatform{
		cardRecorderPlatform: &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
		failUpdates:          2,
		onUpdate: func(attempt int) {
			if attempt == 3 {
				close(enteredAttempt3)
				<-allowAttempt3
			}
		},
	}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	state := &interactiveState{platform: p, replyCtx: "ctx"}

	sc := e.subagentCardsFor(state)
	sc.tick = 5 * time.Millisecond
	sc.interval = 20 * time.Millisecond

	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{
		ID:     "a",
		Phase:  SubagentStarted,
		Title:  "Count to three",
		Kind:   "general-purpose",
		Prompt: "count 1 2 3",
	}))
	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{
		ID:     "a",
		Phase:  SubagentFinished,
		Status: "completed",
	}))

	select {
	case <-enteredAttempt3:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for 3rd close attempt (attempts=%d)", p.updateAttempts())
	}

	// Across the first two failures, the card must remain open and the worker alive.
	sc.mu.Lock()
	openWhileRetrying := sc.open
	runningWhileRetrying := sc.running
	sc.mu.Unlock()
	if openWhileRetrying != 1 || !runningWhileRetrying {
		t.Fatalf("while retrying close: open=%d running=%v, want open=1 running=true", openWhileRetrying, runningWhileRetrying)
	}
	if card := p.cards(t)[cardA]; card == nil || card.State != ProgressCardStateRunning {
		t.Fatalf("card state before 3rd attempt = %+v, want running", card)
	}

	releaseAttempt3()

	deadline := time.Now().Add(3 * time.Second)
	for {
		sc.mu.Lock()
		open := sc.open
		running := sc.running
		sc.mu.Unlock()
		if open == 0 && !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not close and exit after recovery: open=%d running=%v", open, running)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if got := p.updateAttempts(); got != 3 {
		t.Fatalf("UpdateMessage attempts = %d, want 3", got)
	}
	if card := p.cards(t)[cardA]; card == nil || card.State != ProgressCardStateCompleted {
		t.Fatalf("final card = %+v, want completed", card)
	}
}

// TestSubagentCards_FlushPendingAndReopenRecoverAfterTransientFailure verifies
// that a transient UpdateMessage failure in flushPending does not poison the
// writer, and waking a card whose close failed keeps the card running.
func TestSubagentCards_FlushPendingAndReopenRecoverAfterTransientFailure(t *testing.T) {
	p := &flakyUpdateCardPlatform{
		cardRecorderPlatform: &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
		failUpdates:          1,
	}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	c := &subagentCards{e: e, cards: make(map[string]*subagentCard)}
	apply := func(ev SubagentEvent) {
		ev.ID = "a"
		c.apply(subagentOp{event: ev, platform: p, replyCtx: "ctx"})
	}

	apply(SubagentEvent{Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count"})
	card := c.cards["a"]
	card.writer.lastUpdateAt = time.Now()
	apply(SubagentEvent{Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "step 1"}})

	// 1st UpdateMessage (in flushPending) fails transiently; writer must stay alive.
	card.writer.lastUpdateAt = time.Time{}
	c.flush(card)
	if card.writer.failed {
		t.Fatal("flushPending permanently marked writer failed on transient error")
	}
	if card.writer.lastUpdateAt.IsZero() {
		t.Fatal("flushPending did not back off lastUpdateAt after error")
	}

	// 2nd UpdateMessage succeeds and delivers step 1.
	card.writer.lastUpdateAt = time.Time{}
	c.flush(card)
	if got := strings.Join(cardTexts(p.cards(t)[cardA]), "\n"); got != "info|count\ninfo|step 1" {
		t.Fatalf("after flushPending recovery = %q, want count + step 1", got)
	}

	// Close fails transiently (attempt #3), then SubagentStarted wakes the card.
	p.attemptsMu.Lock()
	p.failUpdates = 3
	p.attemptsMu.Unlock()
	card.writer.lastUpdateAt = time.Time{}
	apply(SubagentEvent{Phase: SubagentFinished, Status: "completed"})
	if c.open != 1 || card.state != ProgressCardStateCompleted {
		t.Fatalf("after failed close: open=%d state=%q, want open=1 state=completed", c.open, card.state)
	}

	apply(SubagentEvent{Phase: SubagentStarted})
	if card.finished || card.state != "" || c.open != 1 || card.writer.state != ProgressCardStateRunning {
		t.Fatalf("after reopen on failed close: finished=%v state=%q open=%d writer.state=%q",
			card.finished, card.state, c.open, card.writer.state)
	}
	apply(SubagentEvent{Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "woken step"}})
	card.writer.lastUpdateAt = time.Time{}
	c.flush(card)
	if cardPayload := p.cards(t)[cardA]; cardPayload.State != ProgressCardStateRunning || !strings.Contains(strings.Join(cardTexts(cardPayload), "\n"), "woken step") {
		t.Fatalf("reopened card = %+v, want running with woken step", cardPayload)
	}

	card.writer.lastUpdateAt = time.Time{}
	apply(SubagentEvent{Phase: SubagentFinished, Status: "completed"})
	if c.open != 0 {
		t.Fatalf("open = %d, want 0 after final close", c.open)
	}
	if cardPayload := p.cards(t)[cardA]; cardPayload.State != ProgressCardStateCompleted {
		t.Fatalf("final card state = %q, want completed", cardPayload.State)
	}
}

// TestSubagentCards_CloseGivesUpAfterMaxRetries ensures persistent UpdateMessage
// errors eventually give up so the card does not remain open indefinitely.
func TestSubagentCards_CloseGivesUpAfterMaxRetries(t *testing.T) {
	p := &flakyUpdateCardPlatform{
		cardRecorderPlatform: &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
		failUpdates:          subagentCardCloseMaxRetries + 5,
	}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	c := &subagentCards{e: e, cards: make(map[string]*subagentCard)}

	c.apply(subagentOp{
		event:    SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count"},
		platform: p,
		replyCtx: "ctx",
	})
	card := c.cards["a"]
	card.writer.lastUpdateAt = time.Time{}
	c.apply(subagentOp{
		event:    SubagentEvent{ID: "a", Phase: SubagentFinished, Status: "completed"},
		platform: p,
		replyCtx: "ctx",
	})

	for i := 0; i < subagentCardCloseMaxRetries-1; i++ {
		if c.open != 1 || card.state != ProgressCardStateCompleted {
			t.Fatalf("gave up early on retry %d: open=%d state=%q", i+1, c.open, card.state)
		}
		card.writer.lastUpdateAt = time.Time{}
		c.flush(card)
	}
	if c.open != 1 || card.state != ProgressCardStateCompleted {
		t.Fatalf("gave up on retry %d: open=%d state=%q", subagentCardCloseMaxRetries, c.open, card.state)
	}

	// One more failure exceeds subagentCardCloseMaxRetries and closes out.
	card.writer.lastUpdateAt = time.Time{}
	c.flush(card)
	if c.open != 0 || card.state != "" {
		t.Fatalf("did not give up after %d retries: open=%d state=%q", subagentCardCloseMaxRetries, c.open, card.state)
	}
}

// TestSubagentCards_LaterTitleRelabelsTheCard covers a subagent whose name
// arrives after its card was opened (a Codex child is registered under its
// thread ID before its nickname or agent path). A later SubagentStarted with
// a new title must retitle the same card, while it runs and when it is woken
// after finishing; a start without a title keeps the current one.
func TestSubagentCards_LaterTitleRelabelsTheCard(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	c := &subagentCards{e: e, cards: make(map[string]*subagentCard)}
	apply := func(ev SubagentEvent) {
		ev.ID = "child-1"
		c.apply(subagentOp{event: ev, platform: p, replyCtx: "ctx"})
	}
	// flush drives the worker synchronously instead of sleeping for the
	// platform edit interval.
	flush := func() {
		card := c.cards["child-1"]
		card.writer.lastUpdateAt = time.Time{}
		c.flush(card)
	}
	only := func(want string) *ProgressCardPayload {
		t.Helper()
		cards := p.cards(t)
		if len(cards) != 1 || cards[want] == nil {
			titles := make([]string, 0, len(cards))
			for title := range cards {
				titles = append(titles, title)
			}
			t.Fatalf("cards = %q, want one card titled %q", titles, want)
		}
		return cards[want]
	}

	apply(SubagentEvent{Phase: SubagentStarted, Title: "child-1", Prompt: "P: explore the repo"})
	only(subagentMarker + "child-1")

	apply(SubagentEvent{Phase: SubagentStarted, Title: "explorer", Kind: "explorer"})
	flush()
	if got := strings.Join(cardTexts(only(subagentMarker+"explorer: explorer")), "\n"); got != "info|P: explore the repo" {
		t.Fatalf("relabelled card lost its steps: %q", got)
	}

	apply(SubagentEvent{Phase: SubagentStarted, Title: "src/explorer", Kind: "explorer"})
	apply(SubagentEvent{Phase: SubagentStarted}) // no title: keep the current one
	flush()
	only(subagentMarker + "explorer: src/explorer")

	apply(SubagentEvent{Phase: SubagentFinished, Status: "completed"})
	flush()
	apply(SubagentEvent{Phase: SubagentStarted, Title: "worker", Kind: "explorer", Prompt: "more"})
	flush()
	if payload := only(subagentMarker + "explorer: worker"); payload.State != ProgressCardStateRunning {
		t.Fatalf("woken card state = %s, want running", payload.State)
	}
}

// TestSubagentCards_SessionTeardownClosesOpenCards resets a conversation
// while one subagent still runs and another has just finished. The agent
// session is gone, so nothing would ever finish the running one: its card
// must close as failed instead of spinning forever, the finished one keeps
// its outcome, and events that arrive after the teardown are ignored.
func TestSubagentCards_SessionTeardownClosesOpenCards(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	sessionKey := "test:subagent-teardown"
	state := &interactiveState{agentSession: newControllableSession("sid"), platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates[sessionKey] = state
	e.interactiveMu.Unlock()

	send := func(ev SubagentEvent) { e.handleSubagentEvent(state, subagentEvent(ev)) }
	send(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count 1 2 3"})
	send(SubagentEvent{ID: "b", Phase: SubagentStarted, Title: "Find the config", Kind: "Explore", Prompt: "where is config.toml"})
	send(SubagentEvent{ID: "b", Phase: SubagentFinished, Status: "completed"})
	waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool { return c[cardA] != nil && c[cardB] != nil })

	e.cleanupInteractiveState(sessionKey)
	send(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "after teardown"}})
	send(SubagentEvent{ID: "c", Phase: SubagentStarted, Title: "Late", Prompt: "late"})

	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA].State == ProgressCardStateFailed && c[cardB].State == ProgressCardStateCompleted
	})
	if cards[cardA].State != ProgressCardStateFailed || cards[cardB].State != ProgressCardStateCompleted {
		t.Fatalf("after teardown: A %s, B %s; want A failed, B completed", cards[cardA].State, cards[cardB].State)
	}
	if len(cards) != 2 || strings.Contains(strings.Join(cardTexts(cards[cardA]), "\n"), "after teardown") {
		t.Fatalf("events after teardown reached the cards: %+v", cards)
	}
	c := e.subagentCardsFor(state)
	deadline := time.Now().Add(2 * subagentCardTick)
	for {
		c.mu.Lock()
		running := c.running
		c.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("card worker still running after every card closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSubagentCards_EngineStopClosesOpenCards stops the engine while a
// subagent runs. Stop must close the card before it returns, i.e. before the
// platforms are stopped, although the engine context is already cancelled.
func TestSubagentCards_EngineStopClosesOpenCards(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	state := &interactiveState{platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates["test:subagent-stop"] = state
	e.interactiveMu.Unlock()

	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count 1 2 3"}))
	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStep, Step: ProgressCardEntry{Kind: ProgressEntryInfo, Text: "one"}}))
	waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool { return c[cardA] != nil })

	_ = e.Stop()
	if card := p.cards(t)[cardA]; card == nil || card.State != ProgressCardStateFailed {
		t.Fatalf("card after Stop = %+v, want it closed as failed", card)
	}
}

// TestSubagentCards_SilentCardsCloseAndClosedCardsArePruned runs the worker
// with its timings shortened: subagents silent for the silence interval get
// their cards closed as failed, and a closed card is dropped from the map
// once the retention has passed, so a long conversation does not keep every
// card it ever showed. A later start reopens a card closed for silence.
func TestSubagentCards_SilentCardsCloseAndClosedCardsArePruned(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	c := newSubagentCards(e)
	c.interval = 10 * time.Millisecond
	c.tick = 10 * time.Millisecond
	c.retain = 100 * time.Millisecond
	c.silence = 400 * time.Millisecond // well past b's retention
	enqueue := func(ev SubagentEvent) { c.enqueue(subagentOp{event: ev, platform: p, replyCtx: "ctx"}) }
	running := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.running
	}

	enqueue(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count"})
	enqueue(SubagentEvent{ID: "b", Phase: SubagentStarted, Title: "Find the config", Kind: "Explore", Prompt: "where"})
	enqueue(SubagentEvent{ID: "b", Phase: SubagentFinished, Status: "completed"})
	// a never finishes: only its silence closes it, and only then may the
	// worker exit.
	deadline := time.Now().Add(5 * time.Second)
	for running() {
		if time.Now().After(deadline) {
			t.Fatal("worker still running long after its subagents went silent")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cards := p.cards(t); cards[cardA] == nil || cards[cardA].State != ProgressCardStateFailed ||
		cards[cardB] == nil || cards[cardB].State != ProgressCardStateCompleted {
		t.Fatalf("cards = %+v; want the silent one failed, the finished one completed", cards)
	}
	// The worker has exited (seen under c.mu), so its map is ours to read.
	c.mu.Lock()
	_, keptB := c.cards["b"]
	keptA := c.cards["a"] != nil
	c.mu.Unlock()
	if keptB || !keptA {
		t.Fatalf("prune kept the expired card (b: %v) or dropped the recent one (a: %v)", keptB, keptA)
	}

	// A later start reopens the card closed for silence, in place: a second
	// card with the same title would fail p.cards.
	enqueue(SubagentEvent{ID: "a", Phase: SubagentStarted})
	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool {
		return c[cardA].State == ProgressCardStateRunning
	})
	if cards[cardA].State != ProgressCardStateRunning {
		t.Fatalf("start did not reopen the silent card: state %s", cards[cardA].State)
	}
}

// TestSubagentCards_StoppedStateOpensNoCards covers a reader still running
// after markStopped found no cards to close: its subagent events must not
// open a card on the stopped state, where nothing would ever close it.
func TestSubagentCards_StoppedStateOpensNoCards(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	state := &interactiveState{platform: p, replyCtx: "ctx"}
	state.markStopped() // no subagent cards yet: nothing to close

	e.handleSubagentEvent(state, subagentEvent(SubagentEvent{ID: "a", Phase: SubagentStarted, Title: "Count to three", Kind: "general-purpose", Prompt: "count 1 2 3"}))
	c := e.subagentCardsFor(state)
	c.mu.Lock()
	running, closed, queued := c.running, c.closed, len(c.pending)
	c.mu.Unlock()
	if running || !closed || queued != 0 {
		t.Fatalf("stopped state took a subagent event: running=%v closed=%v queued=%d", running, closed, queued)
	}
	p.cardsMu.Lock()
	shown := len(p.order)
	p.cardsMu.Unlock()
	if shown != 0 {
		t.Fatalf("stopped state showed %d subagent cards", shown)
	}
}

// TestSubagentCards_UnsolicitedReaderKeepsSubagentEventOnCancel races the
// unsolicited reader's cancellation against a subagent event: with both
// ready, the reader may read the event and then see that it was cancelled.
// It drops other events then, but a subagent event must still reach its card
// (a lost finish would leave the card running). The reader runs many times
// so that it reads the event, rather than seeing the cancellation first, in
// some of them.
func TestSubagentCards_UnsolicitedReaderKeepsSubagentEventOnCancel(t *testing.T) {
	p := &cardRecorderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	key := "test:subagent-cancelled-reader"
	session := e.sessions.GetOrCreateActive(key)
	state := &interactiveState{platform: p, replyCtx: "ctx"}

	read := 0
	for i := 0; i < 64; i++ {
		as := newControllableSession("sid")
		as.events <- subagentEvent(SubagentEvent{ID: fmt.Sprintf("s%d", i), Phase: SubagentStarted, Title: fmt.Sprintf("task %d", i), Prompt: "go"})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		e.runUnsolicitedReader(ctx, cancel, make(chan struct{}), make(chan struct{}), state, as, session, e.sessions, key, "")
		if len(as.events) == 0 {
			read++
		}
	}
	if read == 0 {
		t.Skip("the reader never read an event after its cancellation")
	}
	cards := waitForCards(t, p, func(c map[string]*ProgressCardPayload) bool { return len(c) == read })
	if len(cards) != read {
		t.Fatalf("reader read %d subagent starts after its cancellation, but %d reached a card", read, len(cards))
	}
	state.mu.Lock()
	resync := state.eventsNeedResync
	state.mu.Unlock()
	if resync {
		t.Fatal("a subagent event handed to its card must not force a resync")
	}
}
