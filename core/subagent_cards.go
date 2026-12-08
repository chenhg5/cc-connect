package core

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Subagents run beside the turn that spawned them: a background subagent
// keeps working after the main agent has replied and ended its turn, and
// several may run at once. Folding their steps into the turn's progress card
// tied them to the turn's life (a background subagent went dark the moment
// the turn ended) and interleaved them. Each subagent therefore gets its own
// progress card in the conversation, driven by a per-conversation worker that
// is independent of whichever reader (foreground turn or unsolicited) happens
// to see the events.

const (
	// subagentCardInterval is the least time between two edits of one card,
	// so a chatty subagent (or many in parallel) stays under platform rate
	// limits. Edits held back meanwhile go out once the card is due.
	subagentCardInterval = 2 * time.Second
	// subagentCardTick is how often the worker looks for held-back edits;
	// a card lags its subagent by at most interval + tick.
	subagentCardTick = 500 * time.Millisecond
	// subagentCardBacklog is how many events may wait for the worker before
	// steps are dropped. Starts and finishes are never dropped: losing one
	// would leave a card untitled or running forever.
	subagentCardBacklog = 512
	// subagentCardIdle closes, as failed, the cards of subagents that went
	// silent without finishing (e.g. the agent process died), so they do not
	// show as running forever. A later start reopens such a card.
	subagentCardIdle = 2 * time.Hour
	// subagentCardRetain is how long a closed card is kept so that a woken
	// subagent carries on in it; after that a later start opens a new card.
	// It bounds the cards a long conversation keeps.
	subagentCardRetain = 2 * time.Hour
	// subagentCardShutdownTimeout bounds the final edits that close the open
	// cards when the engine stops.
	subagentCardShutdownTimeout = 3 * time.Second
	// subagentPromptMaxLen bounds the task line a card opens with.
	subagentPromptMaxLen = 300
	// subagentCardCloseMaxRetries caps repeated state-update retries if the
	// platform permanently rejects edits (e.g. message deleted), while allowing
	// transient failures to recover on subsequent ticks.
	subagentCardCloseMaxRetries = 10
)

type subagentOp struct {
	interrupt    bool // close every open card: the agent session is gone
	event        SubagentEvent
	platform     Platform
	replyCtx     any
	workspaceDir string // renders local references like the main card
}

type subagentCard struct {
	writer *compactProgressWriter
	// finished is set when the subagent ended. state is a card state change
	// (closing it, or reopening it) waiting for the card to be due for an
	// edit; empty once sent.
	finished     bool
	state        ProgressCardState
	stateRetries int
	closedAt     time.Time // when its close was sent; for retention
	lastText     string    // the subagent's latest text step
}

// subagentCards owns the subagent progress cards of one conversation. Events
// are queued by the readers and applied in order by a single worker
// goroutine, which also sends held-back edits; the worker exits once no card
// is open.
type subagentCards struct {
	e *Engine

	mu      sync.Mutex
	pending []subagentOp  // events waiting for the worker, in order
	wake    chan struct{} // nudges the worker when pending grows
	running bool
	done    chan struct{} // closed when the running worker exits
	closed  bool          // the agent session is gone; later events are ignored
	open    int           // cards not yet closed; written by the worker under mu

	cards map[string]*subagentCard // worker only

	// The worker's timings: the subagentCard* constants, which tests may
	// shorten before the first event.
	interval time.Duration // subagentCardInterval
	tick     time.Duration // subagentCardTick
	silence  time.Duration // subagentCardIdle
	retain   time.Duration // subagentCardRetain
}

func newSubagentCards(e *Engine) *subagentCards {
	return &subagentCards{
		e:        e,
		wake:     make(chan struct{}, 1),
		cards:    make(map[string]*subagentCard),
		interval: subagentCardInterval,
		tick:     subagentCardTick,
		silence:  subagentCardIdle,
		retain:   subagentCardRetain,
	}
}

// subagentCardsFor returns the conversation's subagent cards, creating them
// on first use. Once the state is stopped (its agent session is going away)
// the cards it returns are closed and ignore events: checked under the same
// lock markStopped takes, so a reader still running after markStopped cannot
// open a card that nothing would ever close.
func (e *Engine) subagentCardsFor(state *interactiveState) *subagentCards {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.subagents == nil {
		state.subagents = newSubagentCards(e)
		state.subagents.closed = state.stopped
	}
	return state.subagents
}

// handleSubagentEvent routes one EventSubagent to the conversation's cards.
// It never blocks the reader: when the worker falls far behind, steps are
// dropped (the card misses a step, the turn is unaffected).
func (e *Engine) handleSubagentEvent(state *interactiveState, event Event) {
	if event.Subagent == nil || event.Subagent.ID == "" {
		return
	}
	state.mu.Lock()
	p := state.platform
	replyCtx := state.replyCtx
	workspaceDir := state.workspaceDir
	state.mu.Unlock()
	if p == nil {
		return
	}
	e.subagentCardsFor(state).enqueue(subagentOp{event: *event.Subagent, platform: p, replyCtx: replyCtx, workspaceDir: workspaceDir})
}

// drainEventsKeepSubagents empties the agent's event channel before a turn,
// discarding the previous turn's leftovers, but hands subagent events to
// their cards: a background
// subagent keeps writing them across turns, so they are no leftovers, and a
// dropped one would leave its card without a title or stuck running.
func (e *Engine) drainEventsKeepSubagents(state *interactiveState, ch <-chan Event) {
	e.handleSubagentEvents(state, drainEventsExceptSubagents(ch))
}

// drainEventsExceptSubagents empties ch, discarding everything but subagent
// events, and returns the subagent events it held, in order, for handleSubagentEvents. It takes no
// lock, so a caller holding state.mu drains with it and hands the events
// over once it has released the lock.
func drainEventsExceptSubagents(ch <-chan Event) []Event {
	var subagent []Event
	drained := 0
	for {
		select {
		case event, ok := <-ch:
			if !ok {
				return subagent
			}
			if event.Type == EventSubagent {
				subagent = append(subagent, event)
				continue
			}
			drained++
		default:
			if drained > 0 {
				slog.Warn("drained stale events from previous turn", "count", drained)
			}
			return subagent
		}
	}
}

// handleSubagentEvents routes subagent events kept by a drain to their cards.
// It locks state.mu.
func (e *Engine) handleSubagentEvents(state *interactiveState, events []Event) {
	for _, event := range events {
		e.handleSubagentEvent(state, event)
	}
}

func (c *subagentCards) enqueue(op subagentOp) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if op.event.Phase == SubagentStep && len(c.pending) >= subagentCardBacklog {
		c.mu.Unlock()
		slog.Warn("subagent cards: backlog full, dropping step", "subagent", op.event.ID)
		return
	}
	// Queued under mu so the worker's exit check, also under mu, never
	// misses an event.
	c.pending = append(c.pending, op)
	c.startLocked()
	c.mu.Unlock()
	c.nudge()
}

// interrupt closes the open cards as failed, once the agent session they
// belong to is gone (reset, recycled, idle-closed or dead): nothing will
// finish them any more. Events after it are ignored. It does not wait; the
// worker sends the closes under the usual edit interval and then exits.
func (c *subagentCards) interrupt() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if !c.running {
		c.mu.Unlock()
		return // no worker, so no card is open
	}
	c.pending = append(c.pending, subagentOp{interrupt: true})
	c.mu.Unlock()
	c.nudge()
}

// startLocked starts the worker unless it is running. c.mu must be held.
func (c *subagentCards) startLocked() {
	if c.running {
		return
	}
	c.running = true
	c.done = make(chan struct{})
	go c.run(c.done)
}

func (c *subagentCards) nudge() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// awaitSubagentCards waits, bounded, for the conversations' card workers to
// close their open cards once the engine is cancelled (see shutdown), so the
// final edits go out before the platforms are stopped.
func (e *Engine) awaitSubagentCards() {
	var workers []chan struct{}
	e.interactiveMu.Lock()
	for _, state := range e.interactiveStates {
		state.mu.Lock()
		c := state.subagents
		state.mu.Unlock()
		if c == nil {
			continue
		}
		c.mu.Lock()
		if c.running {
			workers = append(workers, c.done)
		}
		c.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	if len(workers) == 0 {
		return
	}
	timer := time.NewTimer(subagentCardShutdownTimeout + time.Second)
	defer timer.Stop()
	for _, done := range workers {
		select {
		case <-done:
		case <-timer.C:
			slog.Warn("subagent cards: timed out closing open cards on shutdown")
			return
		}
	}
}

func (c *subagentCards) take() []subagentOp {
	c.mu.Lock()
	defer c.mu.Unlock()
	ops := c.pending
	c.pending = nil
	return ops
}

func (c *subagentCards) run(done chan struct{}) {
	defer close(done)
	tick := c.tick
	if tick <= 0 {
		tick = subagentCardTick
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	lastEvent := time.Now()
	for {
		select {
		case <-c.e.ctx.Done():
			c.shutdown()
			return
		case <-c.wake:
			if c.e.ctx.Err() != nil {
				// Both were ready: close the cards rather than apply
				// events on a cancelled context.
				c.shutdown()
				return
			}
			if ops := c.take(); len(ops) > 0 {
				lastEvent = time.Now()
				for _, op := range ops {
					c.apply(op)
				}
			}
		case <-ticker.C:
			silence := c.silence
			if silence <= 0 {
				silence = subagentCardIdle
			}
			silent := time.Since(lastEvent) >= silence
			if silent {
				if n := c.closeOpen(); n > 0 {
					slog.Info("subagent cards: closing subagents that went silent without finishing", "open", n)
				}
			}
			for _, card := range c.cards {
				c.flush(card)
			}
			c.prune()
			if c.idle(silent) {
				return
			}
		}
	}
}

// idle reports whether the worker should exit: nothing is queued and no card
// is open. Once silent, the open cards were closed (see closeOpen); a close
// that could not be counted must not keep the worker alive either.
func (c *subagentCards) idle(silent bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) > 0 || (c.open > 0 && !silent) {
		return false
	}
	c.open = 0
	c.running = false
	return true
}

// closeOpen marks every card still running as failed; flush sends the
// close. It returns how many it closed.
func (c *subagentCards) closeOpen() int {
	n := 0
	for _, card := range c.cards {
		if !card.finished {
			card.finished = true
			card.state = ProgressCardStateFailed
			card.stateRetries = 0
			n++
		}
	}
	return n
}

// prune drops cards closed longer than c.retain (subagentCardRetain) ago.
func (c *subagentCards) prune() {
	retain := c.retain
	if retain <= 0 {
		retain = subagentCardRetain
	}
	for id, card := range c.cards {
		if card.finished && card.state == "" && !card.closedAt.IsZero() && time.Since(card.closedAt) >= retain {
			delete(c.cards, id)
		}
	}
}

// shutdown closes the open cards when the engine stops. The engine context
// is cancelled, so the final edits run on a bounded context of their own,
// and go out at once: there is no later edit to keep them apart from.
// Events still queued are not applied.
func (c *subagentCards) shutdown() {
	c.closeOpen()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.e.ctx), subagentCardShutdownTimeout)
	defer cancel()
	for _, card := range c.cards {
		if card.state == "" {
			continue
		}
		card.writer.ctx = ctx
		card.writer.lastUpdateAt = time.Time{}
		c.flush(card)
	}
	c.mu.Lock()
	c.closed = true
	c.pending = nil
	c.open = 0
	c.running = false
	c.mu.Unlock()
}

func (c *subagentCards) setOpen(delta int) {
	c.mu.Lock()
	c.open += delta
	c.mu.Unlock()
}

// flush sends a card's held-back edit, with its pending state change, once
// the card is due for an edit: one edit carries both.
func (c *subagentCards) flush(card *subagentCard) {
	w := card.writer
	if !w.due() {
		return
	}
	state := card.state
	if state == "" {
		w.flushPending()
		return
	}
	if w.supportsCardState() {
		if err := w.finalizeState(state); err != nil {
			w.lastUpdateAt = time.Now()
			card.stateRetries++
			if card.stateRetries <= subagentCardCloseMaxRetries {
				slog.Warn("subagent cards: state UpdateMessage failed, will retry",
					"platform", w.platform.Name(), "state", state, "attempt", card.stateRetries, "error", err)
				return
			}
			slog.Warn("subagent cards: giving up on state UpdateMessage after retries",
				"platform", w.platform.Name(), "state", state, "attempts", card.stateRetries, "error", err)
		} else {
			w.lastUpdateAt = time.Now()
		}
	} else {
		w.flushPending() // a card without states only shows its steps
	}
	card.state = ""
	card.stateRetries = 0
	if state != ProgressCardStateRunning {
		card.closedAt = time.Now()
		c.setOpen(-1)
	}
}

func (c *subagentCards) apply(op subagentOp) {
	if op.interrupt {
		c.closeOpen()
		for _, card := range c.cards {
			c.flush(card)
		}
		return
	}
	ev := op.event
	card := c.cards[ev.ID]
	if card == nil {
		if ev.Phase == SubagentFinished {
			return // nothing was shown for it
		}
		card = &subagentCard{writer: c.newWriter(op)}
		c.cards[ev.ID] = card
		c.setOpen(1)
	}
	w := card.writer
	switch ev.Phase {
	case SubagentStarted:
		// A start for a known subagent may carry a name that arrived after
		// its card was opened (e.g. a Codex child registered under its
		// thread ID before its nickname): the card takes the newer title.
		if strings.TrimSpace(ev.Title) != "" {
			w.relabel(subagentCardLabel(ev))
		}
		if card.finished {
			// Woken again (e.g. by a task notification): the same card
			// carries on.
			card.finished = false
			card.stateRetries = 0
			if card.state != "" {
				card.state = "" // its close was never sent: still open
				w.state = ProgressCardStateRunning
				if w.usePayload && len(w.items) > 0 {
					w.content = BuildProgressCardPayloadV2(w.items, w.truncated, w.agentName, w.lang, w.state)
				}
			} else {
				c.setOpen(1)
				card.state = ProgressCardStateRunning
			}
		}
		if prompt := strings.TrimSpace(ev.Prompt); prompt != "" {
			prompt = truncateIf(prompt, subagentPromptMaxLen)
			w.AppendStructured(ProgressCardEntry{Kind: ProgressEntryInfo, Text: prompt}, prompt)
		}
	case SubagentStep:
		if card.finished {
			return // only a new start may reopen a finished card
		}
		step := ev.Step
		// The worker runs beside the turn, so it reads the display options
		// under their lock: /quiet or /config may change them meanwhile.
		display := c.e.displaySnapshot()
		switch step.Kind {
		case ProgressEntryThinking:
			if !display.ThinkingMessages {
				return
			}
			step.Text = truncateIf(step.Text, display.ThinkingMaxLen)
		case ProgressEntryToolUse:
			if !display.ToolMessages {
				return
			}
			step.Text = truncateIf(step.Text, display.ToolMaxLen)
		}
		if step.Kind == ProgressEntryInfo {
			card.lastText = strings.TrimSpace(step.Text)
		}
		w.AppendStructured(step, step.Text)
	case SubagentFinished:
		if card.finished {
			return
		}
		state := ProgressCardStateCompleted
		mark := "✅ "
		if ev.Status != "" && ev.Status != "completed" {
			state = ProgressCardStateFailed
			mark = "❌ " + ev.Status + " "
		}
		// The summary is usually the subagent's last words, already on the
		// card; only a different one is worth another line.
		if summary := strings.TrimSpace(ev.Summary); summary != "" && summary != card.lastText {
			summary = mark + truncateIf(summary, subagentPromptMaxLen)
			w.AppendStructured(ProgressCardEntry{Kind: ProgressEntryInfo, Text: summary}, summary)
		}
		card.finished = true
		card.state = state
		card.stateRetries = 0
		c.flush(card)
	}
}

// subagentCardLabel is the title of a subagent's card: the marker, its kind
// and its title.
func subagentCardLabel(ev SubagentEvent) string {
	label := subagentMarker
	if kind := strings.TrimSpace(ev.Kind); kind != "" {
		label += kind + ": "
	}
	if title := strings.TrimSpace(ev.Title); title != "" {
		label += title
	} else {
		label += "subagent"
	}
	return label
}

func (c *subagentCards) newWriter(op subagentOp) *compactProgressWriter {
	label := subagentCardLabel(op.event)
	// Render local references the way the main progress card does, so a
	// step reads the same on both cards.
	p, workspaceDir := op.platform, op.workspaceDir
	render := func(content string) string {
		return c.e.renderOutgoingContentForWorkspace(p, content, workspaceDir)
	}
	w := newCompactProgressWriter(c.e.ctx, op.platform, op.replyCtx, label, c.e.i18n.CurrentLang(), render)
	// Keep the label as written: the generic agent-name normalisation would
	// capitalise a subagent's task.
	w.agentName = label
	minInterval := c.interval
	if minInterval <= 0 {
		minInterval = subagentCardInterval
	}
	if w.minUpdateInterval < minInterval {
		w.minUpdateInterval = minInterval
	}
	return w
}

// subagentMarker prefixes a subagent card's title so it reads apart from the
// main agent's own progress card.
const subagentMarker = "↳ "

// relabel changes the card's title. A card already on screen is rebuilt
// with the new title; the edit goes out with the next flush, under the same
// update interval as any other edit.
func (w *compactProgressWriter) relabel(label string) {
	if label == w.agentName {
		return
	}
	w.agentName = label
	if w.usePayload && w.content != "" {
		if content := BuildProgressCardPayloadV2(w.items, w.truncated, w.agentName, w.lang, w.state); content != "" {
			w.content = content
		}
	}
}

// due reports whether the card may be edited again: never edited yet, or
// its update interval since the last edit has passed.
func (w *compactProgressWriter) due() bool {
	return w.lastUpdateAt.IsZero() || time.Since(w.lastUpdateAt) >= w.minUpdateInterval
}

// flushPending sends content that the update interval held back, once the
// card is due.
func (w *compactProgressWriter) flushPending() {
	if !w.enabled || w.failed || w.handle == nil || w.content == "" || w.content == w.lastSent || !w.due() {
		return
	}
	callCtx, cancel := w.withAPITimeout()
	err := w.updater.UpdateMessage(callCtx, w.handle, w.content)
	cancel()
	if err != nil {
		slog.Warn("progress writer: pending UpdateMessage failed", "platform", w.platform.Name(), "style", w.style, "error", err)
		w.lastUpdateAt = time.Now()
		return
	}
	w.lastSent = w.content
	w.lastUpdateAt = time.Now()
}
