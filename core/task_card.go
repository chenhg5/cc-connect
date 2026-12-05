package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// taskCardMinRenderGap is a variable so tests can disable the throttle.
var taskCardMinRenderGap = 1500 * time.Millisecond

// taskCardRetryGap slows refreshes down while the platform is rejecting them.
// It is a variable so tests can shorten the backoff.
var taskCardRetryGap = 15 * time.Second

const (
	defaultCardTickInterval = 5 * time.Second
	// defaultSubagentResultDigestChars keeps a child result card readable while
	// still showing its own conclusion/P0/P1 summary. The full report stays in
	// the final aggregate on the main card.
	defaultSubagentResultDigestChars = 2000
	// finalResultBodyMaxBytes bounds the body written back to the main card.
	// Feishu rejects cards over ~28KB of JSON, so the cap must be in bytes,
	// not runes (CJK is 3 bytes/rune). Leaves room for the header, subagent
	// list and footer.
	finalResultBodyMaxBytes = 24000
	// finalResultPanelCutoffBytes clears the folded process panel when the
	// final body is large, keeping the main card under the payload budget.
	finalResultPanelCutoffBytes = 12000
	// maxChildCardBodyBytes keeps a subagent result card under the same
	// payload budget; the digest notice reserves a little room.
	maxChildCardBodyBytes = 22000
	// maxFinalCardBodyBytes is the dedicated final-conclusion card budget
	// (no process panel, but still header/footer).
	maxFinalCardBodyBytes = 25000
	// waitingTickerMaxDuration bounds an otherwise unbounded waiting
	// heartbeat, so a lost task notification cannot PATCH Feishu forever.
	waitingTickerMaxDuration = 6 * time.Hour
	// DefaultCardStartDelay keeps quick answers card-free: a turn that finishes
	// within this window replies normally and never posts a card. Long turns
	// get the progress card at the threshold, without waiting for any event.
	// Exported so the cmd layer does not duplicate the value.
	DefaultCardStartDelay   = 2 * time.Second
	taskCardMaxQueueItems   = 5
	taskCardMaxStepLen      = 80
	taskCardMaxQueueItemLen = 40
	// taskCardMaxTimeline caps the foldable timeline so the merged card stays
	// well under the platform's ~30KB payload limit (40 lines × 200 runes).
	taskCardMaxTimeline        = 40
	taskCardMaxTimelineLineLen = 200
	// preambleMaxChars is a generous safety bound for the pinned opening
	// assessment: a normal 初判 is far below it, but a pathological block must
	// not push the card past the platform payload limit.
	preambleMaxChars = 4000
	// taskCardMaxProgressTextLen caps the running body's "what is happening
	// now" line; the finished body is never truncated here.
	taskCardMaxProgressTextLen = 300
	// taskCardMaxStepRowLen caps a tool row in the process panel so a long
	// shell command stays a short summary instead of a wall of text.
	taskCardMaxStepRowLen = 70
	// taskCardDegradedThreshold is when the user is told the card is being
	// throttled. The ticker keeps retrying; it is never permanently disabled
	// mid-turn.
	taskCardDegradedThreshold = 5
	// taskCardDegradedGap is the slower cadence after sustained rejections.
	taskCardDegradedGap = 30 * time.Second
	// taskCardStaleReceiptGap is how old the card's last accepted frame may be
	// before the reply restates the terminal state itself. Below this the card
	// is fresh enough that a receipt would only duplicate it.
	taskCardStaleReceiptGap = 10 * time.Second
)

// taskCardTerminalRetryDelays is a variable so tests can shorten the wait.
// Six attempts over ~47s: the terminal update is the only signal that a turn
// finished, so it is worth outlasting a burst of Feishu 230429 throttling.
var taskCardTerminalRetryDelays = []time.Duration{0, 2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 15 * time.Second}

// taskCardStatus is the lifecycle state shown on the live task card.
type taskCardStatus int

const (
	taskCardRunning taskCardStatus = iota
	taskCardDone
	taskCardStopped
	taskCardFailed
	// taskCardWaiting: the main turn's result arrived but background subagents
	// are still running. The card stays open so it can flip to done when the
	// task level signal empties.
	taskCardWaiting
)

// taskCardStatusVisual centralises the process-panel status wording/colours for
// each lifecycle state, so adding a state updates the panel in one place.
type taskCardStatusVisual struct {
	panelKey   MsgKey
	panelColor string
}

func taskCardStatusVisualFor(status taskCardStatus, processingResults bool) taskCardStatusVisual {
	switch status {
	case taskCardDone:
		return taskCardStatusVisual{
			panelKey: MsgTaskCardProcessStatusDone, panelColor: "green",
		}
	case taskCardStopped:
		return taskCardStatusVisual{
			panelKey: MsgTaskCardProcessStatusStopped, panelColor: "grey",
		}
	case taskCardFailed:
		return taskCardStatusVisual{
			panelKey: MsgTaskCardProcessStatusFailed, panelColor: "red",
		}
	case taskCardWaiting:
		// Two distinct phases hide behind taskCardWaiting: waiting for child
		// agents (they are still running) and processing their results (all
		// children finished, the main agent is writing the answer). The panel
		// must follow the same phase as the header instead of always claiming
		// the children are still running.
		if processingResults {
			return taskCardStatusVisual{
				panelKey: MsgTaskCardProcessStatusProcessing, panelColor: "blue",
			}
		}
		return taskCardStatusVisual{
			panelKey: MsgTaskCardProcessStatusWaiting, panelColor: "orange",
		}
	default:
		return taskCardStatusVisual{
			panelKey: MsgTaskCardProcessStatusRunning, panelColor: "blue",
		}
	}
}

// subagentEntry is one Claude Code background subagent (task_type=local_agent)
// as seen on the card. Status is running/completed/failed/stopped/killed.
type subagentEntry struct {
	taskID       string
	description  string
	subagentType string
	taskType     string
	status       string
	// pendingFinalStatus records a terminal status reported by a notification
	// while the background_tasks_changed level still lists the task. The level
	// is authoritative: the task is only finished once it leaves the level.
	pendingFinalStatus string
	// interimWaiting marks a subagent that reported "waiting on its own
	// background work" / "waiting on agents it started". It is not finished
	// yet and may notify again; keep it in the running set even after the
	// level drops it.
	interimWaiting bool
	background     bool // registered in the background (may outlive the turn)
	// resultCarded prevents a repeated final notification from posting the
	// same subagent result card twice.
	resultCarded bool
	started      time.Time
	finished     time.Time
}

// turnCard keeps one live progress card for the duration of a turn (or a
// drained queue of turns):
//
//	⏳ 正在处理 · 3:12
//	**当前步骤：**查 jinkela 日志
//	📋 排队中 (2)
//	[⏹ 停止]
//
// It refreshes on three triggers: agent step changes, queue changes, and the
// independent ticker, which keeps the elapsed clock moving even when the agent
// is silent (long tool calls) or streaming.
type turnCard struct {
	e        *Engine
	sender   TaskCardSender
	replyCtx any
	key      string

	// renderMu serializes remote calls so two refreshes never race to create
	// the initial message twice.
	renderMu sync.Mutex

	mu      sync.Mutex
	handle  any
	started time.Time
	status  taskCardStatus
	step    string
	// unified merges the progress card and the reply card into one card:
	// timeline (narrative + tool steps, chronological) folds into a panel and
	// body is rendered as the reply below it. Default false keeps the legacy
	// progress-only card, so the switch can be rolled out per machine.
	unified          bool
	body             string
	preamble         string               // unified: pinned opening assessment (初判), never folded
	preambleComplete bool                 // unified: the live preamble has both markers
	process          []CardCollapsibleRow // unified: chronological process (tool steps + narrative)
	narrativeSeen    map[string]struct{}  // unified: folded narrative paragraphs (survives trimming)
	progressText     string               // unified running body: latest step or streamed narrative
	progressIsStep   bool                 // unified: progressText came from a tool step (render literally)
	stepCount        int                  // unified: tool steps seen (panel title)
	droppedProcess   int                  // unified: process rows trimmed from the head
	rootCauseNote    bool                 // unified: root-cause card was delivered separately
	attachmentNote   string               // unified: full process was sent as a file
	footerNote       string               // unified: model/context/elapsed line below the panel
	scene            string
	titleOverride    string // exact terminal title (subagent result cards)
	headerColor      string // exact terminal header colour (subagent result cards)
	kbActionLabel    string // merged card: knowledge-base action shown on the terminal frame
	kbActionValue    string // "问答" / "告警": prefixes the terminal header like "✅ 问答 · 已完成"
	queue            []string
	// Background subagents (Claude Code task_* events). Kept separate from the
	// tool timeline so the card can stay "waiting" after the main result and
	// each completed subagent can be labelled on its own result card.
	subagents     map[string]*subagentEntry
	subagentOrder []string
	// deliveredResults dedupes result cards for task ids the card never
	// adopted via task_started (a repeated notification across turns).
	deliveredResults  map[string]bool
	runningAgents     map[string]bool // authoritative set from background_tasks_changed
	levelSeen         bool            // background_tasks_changed has arrived (set is authoritative)
	waitingAgents     bool            // terminal status deferred until runningAgents empties
	processingResults bool            // subagents all done; main agent's follow-up turn still running
	allDoneAgents     bool            // terminal title variant after waiting resolves
	lastRender        time.Time
	finished          bool
	// finalized is set when the waiting card is closed with the parent's
	// final aggregate. It prevents a queued waiting tick from overwriting the
	// terminal frame with a stale "waiting" snapshot.
	finalized        bool
	degradedNotified bool
	creating         bool
	discardPending   bool // NO_REPLY arrived while the initial create was in flight
	cardStarted      bool
	rendering        bool        // a card request is in flight
	pendingRender    bool        // a refresh was requested while rendering
	backoffTimer     *time.Timer // one-shot retry scheduled while failure backoff holds
	failCount        int
	// Refresh telemetry: fields only, never a log line of its own. Attached to
	// the terminal line so a frozen clock can be explained from one log entry.
	renderCalls      int           // refreshes that reached the network
	skipsThrottled   int           // refreshes suppressed by the render gap
	skipsInFlight    int           // refreshes coalesced behind an in-flight request
	skipsNotStarted  int           // event refreshes dropped before the start threshold
	failMax          int           // highest consecutive-failure count seen
	maxRenderLatency time.Duration // slowest card request of the turn
	lastRenderOK     time.Time     // last frame the platform accepted
	visible          bool          // true once the card message exists
	tickInterval     time.Duration // 0 = no independent ticker
	startDelay       time.Duration // how long a turn may run before the first post
	startScheduled   bool          // Start already armed the delay timer
	startAborted     bool          // the turn's result arrived first; never post
	startGen         int           // invalidates timers superseded by abort/rearm

	done        chan struct{}
	once        sync.Once
	waitingDone chan struct{} // closes the waiting heartbeat; nil when stopped
}

// newTurnCard returns nil when the platform cannot host a live card, so all
// call sites can stay nil-safe.
func newTurnCard(e *Engine, p Platform, replyCtx any, key string) *turnCard {
	return newTurnCardAt(e, p, replyCtx, key, time.Now())
}

// newTurnCardAt anchors the elapsed clock and the start delay at the moment the
// user's message began processing. Slow agent startup then neither delays the
// progress card past the threshold nor resets the elapsed time to zero.
func newTurnCardAt(e *Engine, p Platform, replyCtx any, key string, started time.Time) *turnCard {
	sender, ok := p.(TaskCardSender)
	if !ok || sender == nil {
		return nil
	}
	delay := e.cardStartDelay - time.Since(started)
	if delay < 0 {
		delay = 0
	}
	return &turnCard{
		e:            e,
		sender:       sender,
		replyCtx:     replyCtx,
		key:          key,
		started:      started,
		status:       taskCardRunning,
		tickInterval: e.cardTickInterval,
		startDelay:   delay,
		done:         make(chan struct{}),
	}
}

// Start schedules the first card post. A turn that finishes within the start
// delay never creates a card at all; a longer turn gets the progress card at
// the threshold, without waiting for its first tool or model event.
func (tc *turnCard) Start() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.startScheduled || tc.cardStarted || tc.finished || tc.startAborted {
		tc.mu.Unlock()
		return
	}
	tc.startScheduled = true
	gen := tc.startGen
	delay := tc.startDelay
	tc.mu.Unlock()

	if delay <= 0 {
		// Post immediately, but never on the caller's goroutine: a slow or
		// throttled create must not block the turn (that stalled replies).
		go tc.EnsureStarted()
		return
	}
	slog.Debug("task card start scheduled",
		"platform", tc.senderName(), "delay", delay, "session", tc.key)
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			tc.mu.Lock()
			valid := tc.startGen == gen && !tc.cardStarted && !tc.finished && !tc.startAborted
			tc.mu.Unlock()
			if valid {
				tc.EnsureStarted()
			}
		case <-tc.done:
			// The turn ended first: no card may appear after the reply.
		case <-tc.e.ctx.Done():
		}
	}()
}

// AbortStart prevents a card that has not been posted yet from appearing after
// the turn's final output. It is a no-op once the card started (a visible card
// is finished through the normal terminal path instead).
func (tc *turnCard) AbortStart() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.cardStarted {
		return
	}
	tc.startAborted = true
	tc.startScheduled = false
	tc.startGen++
}

// RearmStart restarts the delayed post for a queued turn that reuses this card
// after the previous turn's result aborted it. The threshold restarts at the
// queued turn's beginning. No-op unless the start was aborted.
func (tc *turnCard) RearmStart() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.cardStarted || tc.finished || !tc.startAborted {
		tc.mu.Unlock()
		return
	}
	tc.startAborted = false
	tc.startScheduled = false
	tc.startGen++
	tc.startDelay = tc.e.cardStartDelay
	// A queued turn reuses the unified card: clear the previous turn's body,
	// process panel and knowledge action so they cannot leak into the new turn.
	// Legacy/rich cards keep their previous behavior untouched.
	if tc.unified {
		tc.step = ""
		tc.progressText = ""
		tc.progressIsStep = false
		tc.process = nil
		tc.narrativeSeen = nil
		tc.stepCount = 0
		tc.droppedProcess = 0
		tc.rootCauseNote = false
		tc.attachmentNote = ""
		tc.footerNote = ""
		tc.body = ""
		tc.scene = ""
		tc.preamble = ""
		tc.preambleComplete = false
		tc.kbActionLabel = ""
		tc.kbActionValue = ""
	}
	tc.mu.Unlock()
	tc.Start()
}

// EnsureStarted posts the card once and starts its ticker. It is the target of
// the start-delay timer in Start, and stays idempotent so any early caller is
// safe; a card that already finished is never posted.
func (tc *turnCard) EnsureStarted() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.cardStarted || tc.finished || tc.startAborted {
		tc.mu.Unlock()
		return
	}
	tc.cardStarted = true
	interval := tc.tickInterval
	visible := tc.visible
	tc.mu.Unlock()
	// The card may already be visible from an earlier queue/step render; the
	// ticker must still start, otherwise the elapsed clock freezes for the rest
	// of the turn.
	if !visible {
		tc.render(true)
	}
	if interval > 0 {
		// The turn may have finished while the create was being prepared; do
		// not start a ticker that would log started/stopped back to back.
		tc.mu.Lock()
		finished := tc.finished
		tc.mu.Unlock()
		if finished {
			return
		}
		// Info level on purpose: two lines per turn that make ticker lifecycle
		// visible without enabling debug (the cadence itself stays at debug).
		slog.Info("task card ticker started",
			"platform", tc.senderName(), "interval", interval, "session", tc.key)
		go tc.heartbeat(interval)
	}
}

// heartbeat refreshes the card on its own cadence so the elapsed clock advances
// even when the agent emits no events. It renders unconditionally on every tick
// (when healthy); the elapsed field changes every second, so a dirty check
// would only reintroduce the freeze.
func (tc *turnCard) heartbeat(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer func() {
		ticker.Stop()
		d := tc.diag()
		slog.Info("task card ticker stopped", "platform", tc.senderName(), "session", tc.key,
			"message_id", tc.taskCardMessageID(), "refreshes", d.refreshes,
			"max_refresh_ms", d.maxLatency.Milliseconds())
	}()
	for {
		select {
		case <-tc.done:
			return
		case <-tc.e.ctx.Done():
			return
		case <-ticker.C:
			tc.mu.Lock()
			finished := tc.finished
			tc.mu.Unlock()
			if finished {
				return
			}
			tc.renderTick()
		}
	}
}

// Visible reports whether the card message has been posted already. Before
// that, callers must keep using plain-text fallbacks.
func (tc *turnCard) Visible() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.visible
}

// SetStep records what the agent is doing now and refreshes (throttled).
func (tc *turnCard) SetStep(step string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	// Defense in depth: agents other than claude may not sanitize tool input,
	// and the running body is group-visible.
	tc.step = truncateIf(strings.TrimSpace(SanitizeToolOutput(step)), taskCardMaxStepLen)
	if tc.unified {
		tc.progressText = tc.step
		tc.progressIsStep = true
	}
	tc.mu.Unlock()
	tc.render(false)
}

// SetUnified switches the card between the legacy progress-only layout and
// the merged layout (folding timeline + reply body). Call before the first
// render; changing it later re-renders with the new layout.
func (tc *turnCard) SetUnified(on bool) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	changed := tc.unified != on
	tc.unified = on
	tc.mu.Unlock()
	if changed {
		tc.render(false)
	}
}

// SetBody sets the reply body rendered under the folded timeline. Used by the
// merged layout for both streaming text and the final answer.
func (tc *turnCard) SetBody(body string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.finished || tc.body == body {
		tc.mu.Unlock()
		return
	}
	tc.body = body
	tc.mu.Unlock()
	tc.render(false)
}

// SetPreamble pins the opening assessment block (初判) between the reply body
// and the folded process panel. Empty clears it, which is also the degradation
// path when the marker contract is not honoured.
func (tc *turnCard) SetPreamble(preamble string) {
	if tc == nil {
		return
	}
	preamble = strings.TrimSpace(preamble)
	tc.mu.Lock()
	if tc.finished || tc.preamble == preamble {
		tc.mu.Unlock()
		return
	}
	tc.preamble = preamble
	tc.mu.Unlock()
	tc.render(false)
}

// PreambleComplete reports whether the live pinned assessment has both
// markers. The terminal response must not clear a complete live block just
// because the final result text omits it.
func (tc *turnCard) PreambleComplete() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.preambleComplete
}

// preambleLiveState returns the live preamble length in runes and whether the
// live stream has seen both markers. Diagnostic only.
func (tc *turnCard) preambleLiveState() (int, bool) {
	if tc == nil {
		return 0, false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return len([]rune(tc.preamble)), tc.preambleComplete
}

// processStats returns the panel's total rows, tool-step rows and how many
// oldest rows were dropped. Diagnostic only.
func (tc *turnCard) processStats() (rows, steps, dropped int) {
	if tc == nil {
		return 0, 0, 0
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	for _, row := range tc.process {
		if row.Name != "" {
			steps++
		}
	}
	return len(tc.process), steps, tc.droppedProcess
}

// SetScene labels the terminal header with the question type (问答 / 告警),
// so both scenes read "✅ <scene> · 已完成". Empty keeps the generic title.
func (tc *turnCard) SetScene(scene string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	tc.scene = scene
	tc.mu.Unlock()
}

// SetHeaderColor pins the terminal header colour (subagent result cards use
// green for done, red for failed and grey for stopped).
func (tc *turnCard) SetHeaderColor(color string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	tc.headerColor = color
	tc.mu.Unlock()
}

// SetTitleOverride pins an exact terminal title (used by subagent result
// cards, whose title is "🧩 subAgent · <description> · 已完成").
func (tc *turnCard) SetTitleOverride(title string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	tc.titleOverride = title
	tc.mu.Unlock()
}

// SetRootCauseNote marks that a separate root-cause card follows, so the task
// card can point the user at it without folding the logs into the panel.
func (tc *turnCard) SetRootCauseNote() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	tc.rootCauseNote = true
	tc.mu.Unlock()
}

// SetFooter records the model/context/elapsed line rendered below the process
// panel (the reply footer is stripped from the card body).
func (tc *turnCard) SetFooter(text string) {
	if tc == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	tc.mu.Lock()
	tc.footerNote = text
	tc.mu.Unlock()
}

// SetKnowledgeAction puts a knowledge-base action on the terminal frame (e.g.
// "撤销知识库写入"). The merged card shows it where the stop button sits while
// running, so no separate knowledge card is posted.
func (tc *turnCard) SetKnowledgeAction(label, value string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	tc.kbActionLabel = label
	tc.kbActionValue = value
	tc.mu.Unlock()
}

// AppendTimeline appends one narrative line to the unified process panel.
// Tool steps use AppendStep; narrative and steps share one ordered list so the
// panel reads chronologically.
func (tc *turnCard) AppendTimeline(line string) {
	if tc == nil {
		return
	}
	line = truncateIf(strings.TrimSpace(stripProcessTokens(line)), taskCardMaxTimelineLineLen)
	if line == "" {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	tc.appendNarrativeLocked(line)
	tc.mu.Unlock()
	tc.render(false)
}

// AppendUserInsert appends a steered user message to the process panel. The
// label sits in the name column so the renderer keeps the text literal, and
// repeated inserts are all kept (each one is a distinct user message).
func (tc *turnCard) AppendUserInsert(text string) {
	if tc == nil {
		return
	}
	text = truncateIf(strings.TrimSpace(stripProcessTokens(text)), taskCardMaxTimelineLineLen)
	if text == "" {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	tc.process = append(tc.process, CardCollapsibleRow{
		Name: "👤", Text: text,
		Time: formatCardElapsed(time.Since(tc.started)),
	})
	tc.trimProcessLocked()
	tc.mu.Unlock()
}

// AppendStep appends one tool step to the unified process panel. Kept for
// callers that have no tool_use id (tests and agents that do not emit one);
// AppendToolStep is the id-aware variant used by the Claude adapter.
func (tc *turnCard) AppendStep(name, text string) {
	tc.AppendToolStep(name, text, "")
}

// AppendToolStep appends one tool step to the unified process panel. The
// running body is updated separately via SetStep; this only feeds the foldable
// panel. toolUseID lets the matching tool_result attach to this exact row,
// which matters when the same tool runs in parallel.
func (tc *turnCard) AppendToolStep(name, text, toolUseID string) {
	if tc == nil {
		return
	}
	name = strings.TrimSpace(name)
	// Defense in depth: the process panel is group-visible even when the
	// agent adapter did not sanitize its tool input.
	text = truncateMiddle(strings.TrimSpace(stripProcessTokens(SanitizeToolOutput(text))), taskCardMaxStepRowLen)
	if name == "" && text == "" {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	// Deduplicate only the same call. Two parallel invocations with an
	// identical command have different tool_use ids and must keep separate
	// rows, otherwise the second result can never find its row.
	if n := len(tc.process); n > 0 {
		last := tc.process[n-1]
		if last.Name == name && last.Text == text && last.ToolUseID == toolUseID {
			tc.mu.Unlock()
			return
		}
	}
	status := ""
	if name != "" {
		status = "running"
		tc.stepCount++
	}
	tc.process = append(tc.process, CardCollapsibleRow{
		Name: name, Text: text, Status: status, ToolUseID: toolUseID,
		Time: formatCardElapsed(time.Since(tc.started)),
	})
	tc.trimProcessLocked()
	tc.mu.Unlock()
}

// AppendThinking folds one completed thinking block into the process panel and
// mirrors it into the running body (grey "✦" line), so the card feels close
// to the native Claude terminal without storing the full reasoning.
func (tc *turnCard) AppendThinking(text string) {
	if tc == nil {
		return
	}
	snippet := summarizeProcessSnippet(text, tc.e.display.ThinkingMaxLen)
	if snippet == "" {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	if n := len(tc.process); n > 0 && tc.process[n-1].Name == "✦" && tc.process[n-1].Text == snippet {
		tc.mu.Unlock()
		return
	}
	tc.process = append(tc.process, CardCollapsibleRow{
		Name: "✦", Text: snippet, Status: "",
		Time: formatCardElapsed(time.Since(tc.started)),
	})
	tc.progressText = "✦ 思考：" + snippet
	tc.progressIsStep = false
	tc.trimProcessLocked()
	tc.mu.Unlock()
	tc.render(false)
}

// summarizeProcessSnippet turns a raw thinking/tool-result block into one
// concise, secret-safe line for the card.
func summarizeProcessSnippet(text string, max int) string {
	// Tool output often starts with an absolute path (grep/ls/git results).
	// Reuse the command-row path compressor so the one-line digest shows
	// …/last2 instead of a wall of directory names.
	text = shortenPaths(FirstOutputLine(SanitizeToolOutput(text)))
	if text == "" {
		return ""
	}
	return truncateIf(text, max)
}

// findToolRowLocked finds the newest row for a tool_use id (or, as a fallback
// for agents without ids, the newest row with the same tool name).
func (tc *turnCard) findToolRowLocked(toolUseID, toolName string) int {
	if toolUseID != "" {
		for i := len(tc.process) - 1; i >= 0; i-- {
			if tc.process[i].ToolUseID == toolUseID {
				return i
			}
		}
	}
	if toolName != "" {
		for i := len(tc.process) - 1; i >= 0; i-- {
			if tc.process[i].Name == toolName {
				return i
			}
		}
	}
	return -1
}

// ObserveLiveText folds completed process paragraphs into the panel and keeps
// the running body on the latest streamed text. It requests a throttled render
// (1.5s) when something changed; the first pinned 初判 frame is forced so it
// does not have to wait for the 5s ticker; the ticker still advances the clock.
func (tc *turnCard) ObserveLiveText(full string) {
	if tc == nil {
		return
	}
	preamble, liveText := ExtractPreambleLive(full)
	process, _, boundary := SplitProcessAnswer(liveText)
	cleaned := stripProcessTokens(liveText)
	fullParas := SplitParagraphs(cleaned)
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	changed := false
	preambleAppeared := false
	if preamble != tc.preamble {
		if tc.preamble == "" && preamble != "" {
			preambleAppeared = true
		}
		tc.preamble = preamble
		changed = true
	}
	// The closing marker may arrive without changing the preamble text, so
	// track completeness separately from the text comparison.
	if preamble == "" {
		tc.preambleComplete = false
	} else {
		tc.preambleComplete = PreambleComplete(full)
	}
	if last := lastVisibleParagraph(fullParas); last != "" {
		if next := truncateIf(last, taskCardMaxProgressTextLen); next != tc.progressText {
			tc.progressText = next
			tc.progressIsStep = false
			changed = true
		}
	}
	paras := fullParas
	if boundary {
		paras = SplitParagraphs(stripProcessTokens(process))
	} else if !endsWithBlankLine(cleaned) && len(paras) > 0 {
		paras = paras[:len(paras)-1] // the last paragraph is still growing
	}
	for _, para := range paras {
		if tc.appendNarrativeLocked(para) {
			changed = true
		}
	}
	tc.trimProcessLocked()
	tc.mu.Unlock()
	if changed {
		if preambleAppeared {
			// A throttled render(false) is dropped outright, so a short Q&A turn
			// could finish before the 5s ticker and only show the pinned 初判 in
			// the terminal frame. Force this first frame; later increments keep
			// the normal throttle.
			tc.render(true)
			return
		}
		// Streaming text arrives many times per second; render(false) is
		// throttled to taskCardMinRenderGap (1.5s) and coalesced single-flight,
		// so the body stays live without hammering the message API.
		tc.render(false)
	}
}

// FinalizeProcess reconciles the live panel with the final split. When the
// reply never used a conclusion marker/line the whole text is the answer, so
// the provisional narrative rows are dropped and the panel keeps tool steps.
func (tc *turnCard) FinalizeProcess(process string, boundary bool) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if !boundary {
		tc.removeNarrativeLocked()
		return
	}
	for _, para := range SplitParagraphs(stripProcessTokens(process)) {
		tc.appendNarrativeLocked(para)
	}
	tc.trimProcessLocked()
}

func (tc *turnCard) appendNarrativeLocked(text string) bool {
	text = truncateIf(strings.TrimSpace(text), taskCardMaxTimelineLineLen)
	if !isMeaningfulProgressLine(text) {
		return false
	}
	// Remember every folded paragraph for the whole turn: trimming the panel
	// must not make ObserveLiveText re-append old paragraphs at the tail.
	if tc.narrativeSeen == nil {
		tc.narrativeSeen = make(map[string]struct{})
	}
	if _, ok := tc.narrativeSeen[text]; ok {
		return false
	}
	tc.narrativeSeen[text] = struct{}{}
	tc.process = append(tc.process, CardCollapsibleRow{
		Text: text,
		Time: formatCardElapsed(time.Since(tc.started)),
	})
	return true
}

func (tc *turnCard) removeNarrativeLocked() {
	kept := tc.process[:0]
	for _, row := range tc.process {
		// Keep tool steps and user inserts; drop only the provisional narrative.
		if row.Name != "" || strings.HasPrefix(strings.TrimSpace(row.Text), "👤") {
			kept = append(kept, row)
		}
	}
	tc.process = kept
}

func (tc *turnCard) trimProcessLocked() {
	maxRows := taskCardMaxTimeline
	if tc.e != nil && tc.e.display.CardMaxRows > 0 {
		maxRows = tc.e.display.CardMaxRows
	}
	if over := len(tc.process) - maxRows; over > 0 {
		tc.process = tc.process[over:]
		tc.droppedProcess += over
	}
}

// trimProcessBudgetLocked keeps the process panel under the configured soft
// JSON budget before the card is built. Rows are dropped oldest-first and the
// dropped count feeds the "… N earlier steps" row, so the panel never silently
// loses history. The platform's hard 28KB guard remains the final backstop.
func (tc *turnCard) trimProcessBudgetLocked() {
	if tc.e == nil || len(tc.process) == 0 {
		return
	}
	budget := tc.e.display.CardMaxBytes
	if budget <= 0 {
		return
	}
	// Body, pinned assessment, footer and card chrome all share the payload.
	fixed := len(tc.body) + len(tc.preamble) + len(tc.footerNote) + len(tc.attachmentNote) + 2500
	remaining := budget - fixed
	if remaining < 0 {
		remaining = 0
	}
	rowBytes := func(row CardCollapsibleRow) int {
		// JSON escaping and per-row structure overhead; 80 bytes is a generous
		// constant that keeps the estimate conservative.
		return len(row.Name) + len(row.Text) + len(row.Time) + 80
	}
	total := 0
	for _, row := range tc.process {
		total += rowBytes(row)
	}
	drop := 0
	for total > remaining && drop < len(tc.process) {
		total -= rowBytes(tc.process[drop])
		drop++
	}
	// Keep one row so the overflow counter still has a panel to live in.
	if drop >= len(tc.process) && len(tc.process) > 0 {
		drop = len(tc.process) - 1
	}
	if drop > 0 {
		tc.process = tc.process[drop:]
		tc.droppedProcess += drop
	}
}

// SetAttachmentNote tells the final card where the full process transcript
// went. The file itself is delivered separately, so no card payload is spent
// on its contents.
func (tc *turnCard) SetAttachmentNote(name string) {
	if tc == nil {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	tc.mu.Lock()
	tc.attachmentNote = name
	tc.mu.Unlock()
}

func (tc *turnCard) processStepCount() int {
	if tc.stepCount > 0 {
		return tc.stepCount
	}
	return len(tc.process)
}

// FinishStep marks the most recent running row for the tool as done/failed.
// Tool results arrive after tool-use events, so a reverse scan is enough.
func (tc *turnCard) FinishStep(toolName string, ok bool) {
	tc.FinishStepByID("", toolName, ok)
}

// FinishStepByID is the id-aware variant: parallel calls of the same tool get
// their own row marked instead of the newest one being picked by name.
func (tc *turnCard) FinishStepByID(toolUseID, toolName string, ok bool) {
	tc.CompleteToolStep(toolUseID, toolName, "", ok, false)
}

// CompleteToolStep marks a tool row done/failed and (optionally) attaches the
// one-line result digest in the same frame. One lock + one render avoids the
// status/result frames racing each other through the 1.5s card throttle.
func (tc *turnCard) CompleteToolStep(toolUseID, toolName, result string, ok, showResult bool) {
	if tc == nil {
		return
	}
	snippet := ""
	if showResult {
		snippet = summarizeProcessSnippet(result, tc.e.display.ToolResultMaxLen)
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	idx := tc.findRunningToolRowLocked(toolUseID, toolName)
	if idx < 0 {
		idx = tc.findToolRowLocked(toolUseID, toolName)
	}
	if idx >= 0 {
		status := "done"
		if !ok {
			status = "failed"
		}
		row := &tc.process[idx]
		row.Status = status
		if snippet != "" && !strings.Contains(row.Text, "↳") {
			row.Text += " · ↳ " + snippet
		}
	}
	tc.mu.Unlock()
	tc.render(false)
}

// findRunningToolRowLocked prefers an unfinished row for the tool; a result
// frame may arrive after the row was already marked (or after a duplicate).
func (tc *turnCard) findRunningToolRowLocked(toolUseID, toolName string) int {
	if toolUseID != "" {
		for i := len(tc.process) - 1; i >= 0; i-- {
			if tc.process[i].ToolUseID == toolUseID && tc.process[i].Status == "running" {
				return i
			}
		}
	}
	if toolName != "" {
		for i := len(tc.process) - 1; i >= 0; i-- {
			if tc.process[i].Name == toolName && tc.process[i].Status == "running" {
				return i
			}
		}
	}
	return -1
}

// SetQueue mirrors the pending message queue onto the card.
func (tc *turnCard) SetQueue(items []string) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	tc.queue = items
	tc.mu.Unlock()
	tc.render(false)
}

// taskDescription returns the subagent description, falling back to the
// harness summary (`Agent "<description>" finished` / `is waiting on ...`)
// when the notification frame omits the description field.
func taskDescription(t TaskInfo) string {
	if d := strings.TrimSpace(t.Description); d != "" {
		return d
	}
	s := t.Summary
	if i := strings.Index(s, `"`); i >= 0 {
		if j := strings.Index(s[i+1:], `"`); j > 0 {
			return strings.TrimSpace(s[i+1 : i+1+j])
		}
	}
	return ""
}

// isSubagentTask reports whether a task_* frame describes an Agent-tool
// subagent (local_agent) rather than a background shell/monitor task.
func isSubagentTask(t TaskInfo) bool {
	if t.TaskType == "local_agent" {
		return true
	}
	if t.TaskType == "" && t.SubagentType != "" {
		return true
	}
	return false
}

func normalizeTaskStatus(s string) string {
	switch s {
	case "", "completed", "failed", "stopped", "killed", "running":
		if s == "" {
			return "completed"
		}
		return s
	default:
		return s
	}
}

// isTerminalTaskStatus reports whether a task status means the subagent has
// ended. Used to decide whether a notification may be remembered as the
// pending final status while the level signal still lists the task.
func isTerminalTaskStatus(status string) bool {
	switch status {
	case "completed", "failed", "stopped", "killed":
		return true
	default:
		return false
	}
}

// isInterimTaskSummary reports whether a task_notification is only an interim
// report. The CLI keeps status=completed for a subagent that pauses while its
// own background work (or a child agent it started) is still running and will
// notify again with the real report; the summary is the only discriminator.
func isInterimTaskSummary(summary string) bool {
	s := strings.ToLower(strings.TrimSpace(summary))
	for _, phrase := range []string{
		"waiting on its own background work",
		"waiting on agents it started",
		"waiting on background commands",
		"waiting on background tasks",
		"waiting on background work",
		"waiting for a background task",
		"waiting on something it started",
	} {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}

// isInterimTaskInfo reports whether a task notification is only an interim
// "the agent stopped to wait on its own background work" frame. The CLI puts
// the phrase in summary for some stops and only in result for others, so both
// fields are checked before a notification is treated as a real report.
func isInterimTaskInfo(t TaskInfo) bool {
	return isInterimTaskSummary(t.Summary) || isInterimTaskSummary(t.Result)
}

func (tc *turnCard) ensureSubagentLocked(taskID string) *subagentEntry {
	if tc.subagents == nil {
		tc.subagents = map[string]*subagentEntry{}
	}
	a := tc.subagents[taskID]
	if a == nil {
		a = &subagentEntry{taskID: taskID, started: time.Now()}
		tc.subagents[taskID] = a
		tc.subagentOrder = append(tc.subagentOrder, taskID)
	}
	return a
}

// UpsertTask applies one task_started / task_updated / task_notification frame.
func (tc *turnCard) UpsertTask(kind EventType, t TaskInfo) {
	if tc == nil || t.TaskID == "" {
		return
	}
	tc.mu.Lock()
	a := tc.subagents[t.TaskID]
	if a == nil {
		// Only a start can introduce a task to this card. Notifications and
		// level updates for unknown ids belong to another turn and must not
		// contaminate this card's list.
		if kind != EventTaskStarted {
			tc.mu.Unlock()
			return
		}
		a = tc.ensureSubagentLocked(t.TaskID)
	}
	if desc := taskDescription(t); desc != "" {
		a.description = desc
	}
	if t.SubagentType != "" {
		a.subagentType = t.SubagentType
	}
	if t.TaskType != "" {
		a.taskType = t.TaskType
	}
	switch kind {
	case EventTaskStarted:
		a.status = "running"
		a.background = t.IsBackgrounded == nil || *t.IsBackgrounded
		if a.background {
			tc.processingResults = false
			if tc.runningAgents == nil {
				tc.runningAgents = map[string]bool{}
			}
			tc.runningAgents[t.TaskID] = true
		}
	case EventTaskNotification:
		if isInterimTaskInfo(t) {
			// "waiting on its own background work" / "waiting on agents it
			// started": the status is completed but the real report is still
			// pending. Keep the task running and ignore the level drop.
			a.interimWaiting = true
			a.pendingFinalStatus = ""
			a.status = "running"
			if a.background {
				if tc.runningAgents == nil {
					tc.runningAgents = map[string]bool{}
				}
				tc.runningAgents[t.TaskID] = true
			}
		} else {
			a.interimWaiting = false
			st := normalizeTaskStatus(t.Status)
			if a.background && tc.levelSeen && tc.runningAgents[t.TaskID] {
				// The background_tasks_changed level is authoritative and a
				// finishing task leaves it only after its final notification.
				// Notifications may repeat (interim stop, then final completion),
				// so they must not end the task or clear the running set early.
				// Keep the reported terminal status for the level-drop moment.
				if isTerminalTaskStatus(st) {
					a.pendingFinalStatus = st
				}
			} else {
				a.status = st
				a.finished = time.Now()
				delete(tc.runningAgents, t.TaskID)
			}
		}
	case EventTaskUpdated:
		if t.Status != "" {
			st := normalizeTaskStatus(t.Status)
			switch st {
			case "completed", "failed", "stopped", "killed":
				if a.interimWaiting {
					// The subagent paused and will resume; a status edge must
					// not end it before the real report arrives.
					a.status = "running"
				} else if a.background && tc.levelSeen && tc.runningAgents[t.TaskID] {
					// Same authority rule as task_notification: the level
					// snapshot, not a status edge, decides when the task ends.
					a.pendingFinalStatus = st
				} else {
					a.status = st
					a.finished = time.Now()
					delete(tc.runningAgents, t.TaskID)
				}
			case "running", "pending", "paused":
				// pending/paused are not terminal; keep the task in the
				// running set so the parent does not close early.
				a.status = "running"
				a.pendingFinalStatus = ""
				if a.background {
					if tc.runningAgents == nil {
						tc.runningAgents = map[string]bool{}
					}
					tc.runningAgents[t.TaskID] = true
				}
			default:
				a.status = st
			}
		}
		if t.IsBackgrounded != nil {
			a.background = *t.IsBackgrounded
			if a.background {
				tc.processingResults = false
				if tc.runningAgents == nil {
					tc.runningAgents = map[string]bool{}
				}
				tc.runningAgents[t.TaskID] = true
			} else if !a.interimWaiting {
				// A foregrounding edge is not completion. Interim tasks stay
				// running until their real report arrives. A terminal status
				// stored while the level still listed the task must not be
				// lost just because the task was foregrounded.
				if isTerminalTaskStatus(a.pendingFinalStatus) {
					a.status = a.pendingFinalStatus
					a.pendingFinalStatus = ""
					if a.finished.IsZero() {
						a.finished = time.Now()
					}
				}
				delete(tc.runningAgents, t.TaskID)
			}
		}
	}
	tc.mu.Unlock()
	// Task lifecycle changes are infrequent and must land immediately, but
	// only when the card is allowed to exist (started / not aborted).
	tc.renderTaskUpdate()
	if !tc.maybeResolveWaiting() {
		tc.refreshWaitingCard()
	}
}

// BackfillTaskMeta fills missing task type/description on an incoming task
// event from this card's known subagent entry. The CLI's task_notification
// frames carry no task_type/subagent_type, and the same task_id may notify
// more than once (an interim stop while its own background work is still
// running, then the final completion), so the adapter-level cache alone is not
// always enough. Returns true when at least one field was filled.
func (tc *turnCard) BackfillTaskMeta(t *TaskInfo) bool {
	if tc == nil || t == nil || t.TaskID == "" {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	a := tc.subagents[t.TaskID]
	if a == nil {
		return false
	}
	filled := false
	if t.TaskType == "" && a.taskType != "" {
		t.TaskType = a.taskType
		filled = true
	}
	if t.SubagentType == "" && a.subagentType != "" {
		t.SubagentType = a.subagentType
		filled = true
	}
	if t.Description == "" && a.description != "" {
		t.Description = a.description
		filled = true
	}
	return filled
}

// SyncTasks applies the background_tasks_changed level signal: the set is
// authoritative, so consumers never wedge on a missed edge frame.
func (tc *turnCard) SyncTasks(tasks []TaskInfo) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	running := map[string]bool{}
	for _, t := range tasks {
		if t.TaskID == "" {
			continue
		}
		a := tc.subagents[t.TaskID]
		if a == nil {
			// The level signal is session-wide; only tasks this card already
			// adopted (via task_started) belong to it.
			continue
		}
		if t.Description != "" {
			a.description = t.Description
		}
		if t.SubagentType != "" {
			a.subagentType = t.SubagentType
		}
		if t.TaskType != "" {
			a.taskType = t.TaskType
		}
		a.background = true // the level signal only lists background tasks
		if isSubagentTask(TaskInfo{TaskType: a.taskType, SubagentType: a.subagentType}) {
			running[t.TaskID] = true
			// The level snapshot is authoritative for liveness. "completed" is
			// ambiguous: the CLI may send it as an interim notification before
			// the final result, so a task still present in the level stays
			// running. Hard terminal states (failed/stopped/killed) are never
			// downgraded.
			switch a.status {
			case "", "running", "pending", "paused", "completed":
				a.status = "running"
			}
		}
	}
	// Tasks that dropped out of the level either finished or were killed; the
	// task_notification carries the exact status when it arrives. Foreground
	// agents are not part of the level signal at all, so leave their status
	// alone until their own notification lands.
	for _, id := range tc.subagentOrder {
		a := tc.subagents[id]
		if a == nil || running[id] || !a.background || a.interimWaiting {
			continue
		}
		if a.status == "" || a.status == "running" {
			if isTerminalTaskStatus(a.pendingFinalStatus) {
				a.status = a.pendingFinalStatus
			} else {
				a.status = "completed"
			}
			a.pendingFinalStatus = ""
			if a.finished.IsZero() {
				a.finished = time.Now()
			}
		}
	}
	tc.runningAgents = running
	tc.levelSeen = true
	if len(running) > 0 {
		// A new subagent joined while the main agent was processing results:
		// the card must go back to the waiting phase.
		tc.processingResults = false
	}
	tc.mu.Unlock()
	// Task lifecycle changes are infrequent and must land immediately, but
	// only when the card is allowed to exist (started / not aborted).
	tc.renderTaskUpdate()
	if !tc.maybeResolveWaiting() {
		tc.refreshWaitingCard()
	}
}

// runningSubagentsLocked returns the number of subagents still running.
func (tc *turnCard) runningSubagentsLocked() int {
	if tc.levelSeen {
		n := 0
		for id, a := range tc.subagents {
			if a == nil || !isSubagentTask(TaskInfo{
				TaskType: a.taskType, SubagentType: a.subagentType,
			}) {
				continue
			}
			// Interim tasks may already have left the level while their real
			// report is still pending; they stay running until that report.
			if tc.runningAgents[id] || a.interimWaiting {
				n++
			}
		}
		return n
	}
	n := 0
	for _, a := range tc.subagents {
		if !a.background {
			continue
		}
		if a.status == "" || a.status == "running" {
			if isSubagentTask(TaskInfo{TaskType: a.taskType, SubagentType: a.subagentType}) {
				n++
			}
		}
	}
	return n
}

// runningSubagentsForTitleLocked counts every running subagent, including
// foreground ones. Foreground agents (is_backgrounded=false) block the parent
// turn and are deliberately excluded from the waiting/background set, but the
// running title must still say they are executing instead of claiming all
// children are done. Callers must hold tc.mu.
func (tc *turnCard) runningSubagentsForTitleLocked() int {
	n := 0
	for _, a := range tc.subagents {
		if a == nil {
			continue
		}
		if a.status != "" && a.status != "running" {
			continue
		}
		if isSubagentTask(TaskInfo{TaskType: a.taskType, SubagentType: a.subagentType}) {
			n++
		}
	}
	return n
}

// totalSubagentsLocked counts every child agent that entered the turn. It is
// the denominator of the "子Agent R/T" title ratio. Callers must hold tc.mu.
func (tc *turnCard) totalSubagentsLocked() int {
	n := 0
	for _, a := range tc.subagents {
		if a == nil {
			continue
		}
		if isSubagentTask(TaskInfo{TaskType: a.taskType, SubagentType: a.subagentType}) {
			n++
		}
	}
	return n
}

// hasSubagentsLocked reports whether this turn ever involved a subagent, which
// switches the running title to the parent/child wording.
func (tc *turnCard) hasSubagentsLocked() bool {
	for _, a := range tc.subagents {
		if isSubagentTask(TaskInfo{TaskType: a.taskType, SubagentType: a.subagentType}) {
			return true
		}
	}
	return false
}

func (tc *turnCard) failedSubagentsLocked() int {
	n := 0
	for _, a := range tc.subagents {
		if a.status == "failed" && isSubagentTask(TaskInfo{
			TaskType: a.taskType, SubagentType: a.subagentType,
		}) {
			n++
		}
	}
	return n
}

// IsWaiting reports whether the card still owns background subagents and must
// receive later task events (also after a new turn has taken over the session).
func (tc *turnCard) IsWaiting() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.waitingAgents
}

// HasTask reports whether this card already tracks the given task id.
func (tc *turnCard) HasTask(taskID string) bool {
	if tc == nil || taskID == "" {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.subagents[taskID] != nil
}

// ClaimSubagentResultCard marks a subagent's result card as delivered so a
// repeated final notification cannot post the same card twice. Returns true
// for unknown ids (legacy frames without task metadata).
func (tc *turnCard) ClaimSubagentResultCard(taskID string) bool {
	if tc == nil || taskID == "" {
		return true
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if a := tc.subagents[taskID]; a != nil {
		if a.resultCarded {
			return false
		}
		a.resultCarded = true
		return true
	}
	if tc.deliveredResults == nil {
		tc.deliveredResults = map[string]bool{}
	}
	if tc.deliveredResults[taskID] {
		return false
	}
	tc.deliveredResults[taskID] = true
	return true
}

// ReleaseSubagentResultCard undoes ClaimSubagentResultCard when the card
// delivery failed, so a later retry can still post it.
func (tc *turnCard) ReleaseSubagentResultCard(taskID string) {
	if tc == nil || taskID == "" {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if a := tc.subagents[taskID]; a != nil {
		a.resultCarded = false
		return
	}
	delete(tc.deliveredResults, taskID)
}

// BeginWaiting flips a completed turn's card into the "main agent finished,
// subagents still running" terminal state. Returns false when nothing is
// running (the caller keeps the normal done card).
func (tc *turnCard) BeginWaiting() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	n := tc.runningSubagentsLocked()
	tc.mu.Unlock()
	if n == 0 {
		return false
	}
	tc.finishInternal(taskCardWaiting, "", true)
	// The normal card ticker stopped with the parent turn. Without a waiting
	// heartbeat the elapsed clock would freeze between task events (which can
	// be minutes apart), so the card looks stuck even though the subagents are
	// still running.
	tc.startWaitingTicker()
	// A task may have finished between the count check and the terminal build;
	// in that case resolve straight to the all-done frame.
	tc.maybeResolveWaiting()
	return true
}

// startWaitingTicker starts the heartbeat that keeps a waiting card's elapsed
// clock moving. It is a no-op when waiting_ticker_ms is 0 or the card is not
// waiting.
func (tc *turnCard) startWaitingTicker() {
	if tc == nil {
		return
	}
	interval := time.Duration(atomic.LoadInt64(&tc.e.waitingTickNanos))
	tc.mu.Lock()
	if tc.waitingDone != nil || !tc.waitingAgents || tc.finalized || interval <= 0 {
		tc.mu.Unlock()
		return
	}
	done := make(chan struct{})
	tc.waitingDone = done
	tc.mu.Unlock()
	slog.Info("task card waiting ticker started",
		"platform", tc.senderName(), "interval", interval, "session", tc.key)
	go tc.waitingHeartbeat(interval, done)
}

// waitingHeartbeat refreshes only the elapsed clock and subagent list. It
// reuses the normal failure backoff/single-flight so a rate-limited platform
// is never hammered.
func (tc *turnCard) waitingHeartbeat(interval time.Duration, done chan struct{}) {
	ticker := time.NewTicker(interval)
	deadline := time.NewTimer(waitingTickerMaxDuration)
	clearDone := func() {
		tc.mu.Lock()
		if tc.waitingDone == done {
			tc.waitingDone = nil
		}
		tc.mu.Unlock()
	}
	defer func() {
		ticker.Stop()
		deadline.Stop()
		clearDone()
		slog.Info("task card waiting ticker stopped",
			"platform", tc.senderName(), "session", tc.key)
	}()
	for {
		select {
		case <-done:
			return
		case <-tc.e.ctx.Done():
			return
		case <-deadline.C:
			slog.Warn("task card waiting ticker deadline reached",
				"platform", tc.senderName(), "session", tc.key,
				"limit", waitingTickerMaxDuration)
			return
		case <-ticker.C:
			// A config reload may disable or change the interval while the
			// card is already waiting; apply it without a restart.
			current := time.Duration(atomic.LoadInt64(&tc.e.waitingTickNanos))
			if current <= 0 {
				return
			}
			if current != interval {
				ticker.Stop()
				interval = current
				ticker = time.NewTicker(interval)
				continue
			}
			tc.mu.Lock()
			active := tc.waitingAgents && !tc.finalized
			tc.mu.Unlock()
			if !active {
				return
			}
			tc.refreshWaitingTick()
		}
	}
}

// stopWaitingTicker closes the waiting heartbeat. Safe to call multiple times
// and from any path that closes or finalizes the card.
func (tc *turnCard) stopWaitingTicker() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	done := tc.waitingDone
	tc.waitingDone = nil
	tc.mu.Unlock()
	if done != nil {
		close(done)
	}
}

// maybeResolveWaiting advances a waiting card once every subagent has left the
// running set. The task is still not done: the main agent gets woken by the
// last task notification and works another turn, so the card moves to the
// "processing results" phase instead of all-done.
func (tc *turnCard) maybeResolveWaiting() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	if !tc.waitingAgents || tc.runningSubagentsLocked() > 0 || tc.processingResults {
		tc.mu.Unlock()
		return false
	}
	tc.processingResults = true
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	if !tc.canApply() {
		return false
	}
	tc.e.outboxFor(tc.key).push(func() {
		if err := tc.applyCard(card); err != nil {
			slog.Warn("task card subagent-results-processing update failed",
				"platform", tc.senderName(), "session", tc.key, "error", err)
			return
		}
		slog.Info("task card subagent-results-processing delivered",
			"platform", tc.senderName(), "session", tc.key, "title", cardTitle(card))
	})
	return true
}

// refreshWaitingCard re-applies the waiting card after a task-state change
// while the terminal (finished) waiting card is live. Normal render() skips a
// finished card, so the phase transition back to waiting needs an explicit
// patch. Event-driven refreshes keep their immediate path.
func (tc *turnCard) refreshWaitingCard() {
	tc.refreshWaitingCardWithPolicy(false)
}

// refreshWaitingTick is the heartbeat path: it advances the elapsed clock and
// honours the same failure backoff/single-flight as the running ticker.
func (tc *turnCard) refreshWaitingTick() {
	tc.refreshWaitingCardWithPolicy(true)
}

func (tc *turnCard) refreshWaitingCardWithPolicy(ticker bool) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if !tc.waitingAgents || tc.finalized {
		tc.mu.Unlock()
		return
	}
	if ticker {
		if tc.rendering {
			tc.skipsInFlight++
			tc.mu.Unlock()
			return
		}
		minGap := time.Duration(0)
		if tc.failCount > 0 {
			minGap = taskCardRetryGap
		}
		if tc.failCount >= taskCardDegradedThreshold {
			minGap = taskCardDegradedGap
		}
		if time.Since(tc.lastRender) < minGap {
			tc.skipsThrottled++
			tc.mu.Unlock()
			return
		}
		tc.rendering = true
		tc.renderCalls++
	}
	// applyCard owns failCount/lastRenderOK; stamping lastRender here lets the
	// next tick honour the 15s/30s backoff after a rejected PATCH even for an
	// event-driven refresh.
	tc.lastRender = time.Now()
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	if !tc.canApply() {
		if ticker {
			tc.mu.Lock()
			tc.rendering = false
			tc.mu.Unlock()
		}
		return
	}
	tc.e.outboxFor(tc.key).push(func() {
		if ticker {
			defer func() {
				tc.mu.Lock()
				tc.rendering = false
				tc.mu.Unlock()
			}()
		}
		// A waiting tick queued after the final frame must never resurrect the
		// waiting state.
		tc.mu.Lock()
		finalized := tc.finalized
		tc.mu.Unlock()
		if finalized {
			return
		}
		if err := tc.applyCardWithPolicy(card, ticker); err != nil {
			slog.Warn("task card waiting refresh failed",
				"platform", tc.senderName(), "session", tc.key, "error", err)
			return
		}
		if ticker {
			slog.Debug("task card waiting tick delivered",
				"platform", tc.senderName(), "session", tc.key, "title", cardTitle(card))
			return
		}
		slog.Info("task card waiting refresh delivered",
			"platform", tc.senderName(), "session", tc.key, "title", cardTitle(card))
	})
}

// StopWaiting closes a waiting card when its session is torn down and no
// further task events can arrive.
func (tc *turnCard) StopWaiting() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if !tc.waitingAgents {
		tc.mu.Unlock()
		return
	}
	tc.finalized = true
	tc.waitingAgents = false
	tc.processingResults = false
	tc.status = taskCardStopped
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	tc.stopWaitingTicker()
	if !tc.canApply() {
		return
	}
	tc.e.outboxFor(tc.key).push(func() {
		if err := tc.applyCard(card); err != nil {
			slog.Warn("task card waiting-stop update failed",
				"platform", tc.senderName(), "session", tc.key, "error", err)
		}
	})
}

// MarkResultsProcessed flips the card to all-done after the main agent's
// follow-up turn (triggered by the last task notification) has completed.
func (tc *turnCard) MarkResultsProcessed() {
	if tc == nil {
		return
	}
	// A final notification may have stored pendingFinalStatus while the level
	// still listed the task, and the level drop may then be missed entirely.
	// Apply those stale terminal states before deciding the card is still
	// waiting, otherwise it would stay "父Agent等待" forever.
	tc.ResolveStalePendingSubagents()
	tc.mu.Lock()
	if !tc.waitingAgents || tc.runningSubagentsLocked() > 0 {
		tc.mu.Unlock()
		return
	}
	tc.finalized = true
	tc.waitingAgents = false
	tc.processingResults = false
	tc.allDoneAgents = true
	tc.status = taskCardDone
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	tc.stopWaitingTicker()
	if !tc.canApply() {
		return
	}
	tc.e.outboxFor(tc.key).push(func() {
		if err := tc.applyCard(card); err != nil {
			slog.Warn("task card subagent-all-done update failed",
				"platform", tc.senderName(), "session", tc.key, "error", err)
			return
		}
		slog.Info("task card subagent-all-done delivered",
			"platform", tc.senderName(), "session", tc.key, "title", cardTitle(card))
	})
}

// Elapsed is the time since the turn that owns this card started. The final
// frame and the fallback conclusion card use the total, not the last
// unsolicited turn's duration.
func (tc *turnCard) Elapsed() time.Duration {
	if tc == nil {
		return 0
	}
	return time.Since(tc.started)
}

// HasRunningSubagents reports whether this waiting card still owns a running
// subagent. The engine uses it to distinguish the final parent turn from an
// intermediate report.
func (tc *turnCard) HasRunningSubagents() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.runningSubagentsLocked() > 0
}

// ResolveStalePendingSubagents applies a terminal pendingFinalStatus for tasks
// that are only still "running" because the authoritative
// background_tasks_changed frame never arrived (or was dropped). It is a
// last-resort fallback used when the parent says it has no more queued turns,
// so a missing level drop cannot hide the final aggregate forever. Interim
// tasks are never resolved this way.
func (tc *turnCard) ResolveStalePendingSubagents() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	changed := false
	for id, a := range tc.subagents {
		if a == nil || a.interimWaiting || !isTerminalTaskStatus(a.pendingFinalStatus) {
			continue
		}
		a.status = a.pendingFinalStatus
		a.pendingFinalStatus = ""
		if a.finished.IsZero() {
			a.finished = time.Now()
		}
		delete(tc.runningAgents, id)
		changed = true
	}
	tc.mu.Unlock()
	return changed
}

// FinishWaitingWithResult closes a waiting card with the parent's final
// aggregate answer, reusing the same message. The waiting card is already
// terminal (finished=true), so SetBody/render refuse; this writes the body
// directly. Returns false when the caller must send a dedicated final card
// instead (body too large, no visible card, or the card is no longer waiting).
// onApplyFailure, when non-nil, is called asynchronously if the platform
// rejects the body frame; the card is then closed without a body.
func (tc *turnCard) FinishWaitingWithResult(body string, onApplyFailure func(string)) bool {
	if tc == nil {
		return false
	}
	if len(body) > finalResultBodyMaxBytes {
		return false
	}
	tc.mu.Lock()
	if !tc.waitingAgents || tc.finalized || tc.runningSubagentsLocked() > 0 {
		tc.mu.Unlock()
		return false
	}
	if !tc.visible && tc.handle == nil && !tc.creating {
		tc.mu.Unlock()
		return false
	}
	tc.finalized = true
	tc.waitingAgents = false
	tc.processingResults = false
	tc.allDoneAgents = true
	tc.status = taskCardDone
	tc.body = body
	tc.preamble = ""
	if len(body) >= finalResultPanelCutoffBytes {
		// The answer is the payload that matters at this point; the folded
		// process panel would push the card over the platform budget.
		tc.process = nil
		tc.droppedProcess = 0
		tc.stepCount = 0
	}
	if tc.backoffTimer != nil {
		tc.backoffTimer.Stop()
		tc.backoffTimer = nil
	}
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	tc.stopWaitingTicker()
	if !tc.canApply() {
		// The initial create failed and the handle is gone. The card was
		// already finalized above, so the caller must deliver the aggregate in
		// a dedicated card instead of dropping it.
		if onApplyFailure != nil {
			onApplyFailure(body)
		}
		return true
	}
	tc.e.outboxFor(tc.key).push(func() {
		if err := tc.applyCard(card); err != nil {
			slog.Warn("task card final result update failed",
				"platform", tc.senderName(), "session", tc.key,
				"body_len", len([]rune(body)), "error", err)
			tc.applyDoneWithoutBody()
			if onApplyFailure != nil {
				onApplyFailure(body)
			}
			return
		}
		slog.Info("task card final result delivered",
			"platform", tc.senderName(), "session", tc.key,
			"body_len", len([]rune(body)), "title", cardTitle(card))
	})
	return true
}

// FinishWaitingAllDone closes a waiting card without a final body. Used when
// the answer is delivered in a dedicated final-conclusion card.
func (tc *turnCard) FinishWaitingAllDone() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	if !tc.waitingAgents || tc.finalized || tc.runningSubagentsLocked() > 0 {
		tc.mu.Unlock()
		return false
	}
	if !tc.visible && tc.handle == nil && !tc.creating {
		tc.mu.Unlock()
		return false
	}
	tc.finalized = true
	tc.waitingAgents = false
	tc.processingResults = false
	tc.allDoneAgents = true
	tc.status = taskCardDone
	// The aggregate is delivered in a dedicated card; do not leave the
	// first-turn progress summary looking like the final answer.
	tc.body = ""
	tc.preamble = ""
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	tc.stopWaitingTicker()
	if !tc.canApply() {
		return false
	}
	tc.e.outboxFor(tc.key).push(func() {
		if err := tc.applyCard(card); err != nil {
			slog.Warn("task card all-done update failed",
				"platform", tc.senderName(), "session", tc.key, "error", err)
			return
		}
		slog.Info("task card all-done delivered",
			"platform", tc.senderName(), "session", tc.key, "title", cardTitle(card))
	})
	return true
}

// applyDoneWithoutBody patches a no-body all-done frame after a failed final
// body apply, so the card does not stay visually "processing results".
func (tc *turnCard) applyDoneWithoutBody() {
	tc.mu.Lock()
	saved := tc.body
	tc.body = ""
	card := tc.buildCardLocked()
	tc.body = saved
	tc.mu.Unlock()
	tc.e.outboxFor(tc.key).push(func() {
		if err := tc.applyCard(card); err != nil {
			slog.Warn("task card all-done fallback failed",
				"platform", tc.senderName(), "session", tc.key, "error", err)
		}
	})
}

// subagentMarkdownLocked renders the visible subagent list on the card.
func (tc *turnCard) subagentMarkdownLocked() string {
	if len(tc.subagentOrder) == 0 {
		return ""
	}
	type row struct {
		desc, status string
	}
	rows := make([]row, 0, len(tc.subagentOrder))
	for _, id := range tc.subagentOrder {
		a := tc.subagents[id]
		if a == nil {
			continue
		}
		if !isSubagentTask(TaskInfo{TaskType: a.taskType, SubagentType: a.subagentType}) {
			continue
		}
		desc := truncateIf(strings.TrimSpace(a.description), 60)
		if desc == "" {
			desc = id
		}
		rows = append(rows, row{desc: desc, status: a.status})
	}
	if len(rows) == 0 {
		return ""
	}
	done := 0
	for _, r := range rows {
		if r.status != "" && r.status != "running" {
			done++
		}
	}
	var sb strings.Builder
	sb.WriteString("**" + tc.e.i18n.Tf(MsgTaskCardSubagents, done, len(rows)) + "**")
	shown := 0
	for _, r := range rows {
		if shown >= 12 {
			sb.WriteString(fmt.Sprintf("\n- … +%d", len(rows)-shown))
			break
		}
		// Wording and colour reuse the parent card's process-panel statuses
		// (running=blue 进行中, done=green 已完成, failed=red 已中断,
		// stopped=grey 已停止) so both lists read the same way.
		key, color := MsgTaskCardProcessStatusRunning, "blue"
		icon := "🕐"
		switch r.status {
		case "completed":
			icon, key, color = "✅", MsgTaskCardProcessStatusDone, "green"
		case "failed":
			icon, key, color = "❌", MsgTaskCardProcessStatusFailed, "red"
		case "stopped", "killed":
			icon, key, color = "⏹", MsgTaskCardProcessStatusStopped, "grey"
		}
		word := tc.e.i18n.T(key)
		sb.WriteString(fmt.Sprintf("\n- %s %s · <font color='%s'>%s</font>", icon, r.desc, color, word))
		shown++
	}
	return sb.String()
}

// Finish renders the terminal state once and stops the heartbeat.
//
// The terminal update is the only signal that tells the user the turn is over.
// Rendering it best-effort left cards frozen at "⏳ 正在处理" forever when a
// single PATCH failed (typically a 230429 rate limit), which users then read as
// "still running". Deliver it with retries and fall back to a plain message.
func (tc *turnCard) Finish(status taskCardStatus, note string) {
	tc.finishInternal(status, note, false)
}

func (tc *turnCard) finishInternal(status taskCardStatus, note string, waiting bool) {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	tc.finished = true
	tc.status = status
	tc.waitingAgents = waiting
	if tc.backoffTimer != nil {
		tc.backoffTimer.Stop()
		tc.backoffTimer = nil
	}
	if tc.unified {
		rowStatus := "done"
		switch status {
		case taskCardFailed:
			rowStatus = "failed"
		case taskCardStopped:
			rowStatus = "stopped"
		}
		for i := range tc.process {
			if tc.process[i].Status == "running" {
				tc.process[i].Status = rowStatus
			}
		}
	}
	if note != "" {
		tc.step = truncateIf(note, taskCardMaxStepLen)
	}
	// creating: the initial card POST is in flight. The terminal task queued
	// below will run after it (FIFO outbox), so the card must not be treated as
	// non-existent just because the create has not completed yet.
	hasCard := tc.visible || tc.handle != nil || tc.creating
	visible := tc.visible
	creating := tc.creating
	fails := tc.failCount
	renders := tc.renderCalls
	started := tc.started
	tc.mu.Unlock()

	tc.once.Do(func() { close(tc.done) })

	if !hasCard {
		// The card was never posted (the turn finished before the start delay
		// or no card was ever rendered); nothing to finish, no text fallback.
		// Logged at warn: if refreshes were attempted but no handle was ever
		// recorded, the card may exist server-side while this process believes
		// it does not, and the card stays "running" forever.
		slog.Warn("task card terminal skipped: no card handle",
			"platform", tc.senderName(), "session", tc.key, "status", status,
			"refreshes", renders, "consecutive_failures", fails,
			"creating", creating, "visible", visible,
			"elapsed", formatCardElapsed(time.Since(started)))
		return
	}

	tc.mu.Lock()
	card := tc.buildCardLocked()
	tc.mu.Unlock()

	// First attempt runs on the outbox so it stays ordered with the turn's
	// final reply. Backoff retries run out of band: a stale card must not delay
	// the next turn's answer behind ~47s of sleeps.
	tc.e.outboxFor(tc.key).push(func() {
		err := tc.applyCard(card)
		d := tc.diag()
		if err == nil {
			slog.Info("task card terminal state delivered",
				"platform", tc.senderName(), "attempt", 1, "status", status,
				"message_id", tc.taskCardMessageID(), "title", cardTitle(card),
				"elapsed", formatCardElapsed(time.Since(started)),
				"refreshes", d.refreshes, "skips_throttled", d.throttled,
				"skips_in_flight", d.inFlight, "skips_not_started", d.notStarted,
				"fail_max", d.failMax, "max_refresh_ms", d.maxLatency.Milliseconds())
			return
		}
		slog.Warn("task card terminal update failed",
			"platform", tc.senderName(), "attempt", 1,
			"message_id", tc.taskCardMessageID(), "title", cardTitle(card),
			"refreshes", d.refreshes, "skips_throttled", d.throttled,
			"skips_in_flight", d.inFlight, "skips_not_started", d.notStarted,
			"fail_max", d.failMax, "max_refresh_ms", d.maxLatency.Milliseconds(),
			"will_retry", len(taskCardTerminalRetryDelays) > 1, "error", err)
		go tc.retryTerminal(card, status, 1)
	})
}

// retryTerminal applies the final card state with exponential backoff. If the
// platform keeps rejecting the update it falls back to a plain message so the
// turn never ends invisibly.
func (tc *turnCard) retryTerminal(card *Card, status taskCardStatus, startAttempt int) {
	delays := taskCardTerminalRetryDelays
	var lastErr error
	for i := startAttempt; i < len(delays); i++ {
		if delay := delays[i]; delay > 0 {
			select {
			case <-tc.e.ctx.Done():
				return
			case <-time.After(delay):
			}
		}
		if err := tc.applyCard(card); err == nil {
			slog.Info("task card terminal state delivered",
				"platform", tc.senderName(), "attempt", i+1, "status", status,
				"message_id", tc.taskCardMessageID(), "title", cardTitle(card),
				"elapsed", formatCardElapsed(time.Since(tc.started)))
			return
		} else {
			lastErr = err
			slog.Warn("task card terminal update failed",
				"platform", tc.senderName(), "attempt", i+1,
				"message_id", tc.taskCardMessageID(), "title", cardTitle(card),
				"will_retry", i+1 < len(delays), "error", err)
		}
	}
	tc.deliverTerminalFallback(status, lastErr)
}

// deliverTerminalFallback is the visible status when every card update failed.
func (tc *turnCard) deliverTerminalFallback(status taskCardStatus, lastErr error) {
	slog.Error("task card terminal update failed permanently",
		"platform", tc.senderName(), "status", status, "error", lastErr)
	tc.sendTerminalText()
}

// applyCard performs one card create/update with a bounded network timeout.
// It runs on the session outbox goroutine (terminal delivery).
func (tc *turnCard) applyCard(card *Card) error {
	return tc.applyCardWithPolicy(card, false)
}

// applyCardWithPolicy is applyCard with a ticker flag. Ticker refreshes use
// the platform's single-attempt update (no internal retry storm) and record
// failures so the caller's 15s/30s backoff actually engages.
func (tc *turnCard) applyCardWithPolicy(card *Card, ticker bool) error {
	ctx, cancel := context.WithTimeout(tc.e.ctx, 10*time.Second)
	defer cancel()

	tc.mu.Lock()
	handle := tc.handle
	tc.mu.Unlock()

	var err error
	if handle == nil {
		// No handle: this terminal attempt posts a brand-new card. If an earlier
		// create failed after the platform had already created the message, the
		// user keeps a frozen "running" card and a second terminal card appears;
		// the message ids in these two lines are what proves it.
		var h any
		h, err = tc.sender.SendTaskCard(ctx, tc.replyCtx, card)
		tc.mu.Lock()
		tc.creating = false
		if err == nil {
			tc.handle = h
			tc.visible = true
			tc.failCount = 0
			tc.lastRenderOK = time.Now()
		} else {
			tc.failCount++
			if tc.failCount > tc.failMax {
				tc.failMax = tc.failCount
			}
		}
		tc.mu.Unlock()
		if err == nil {
			slog.Info("task card terminal created new message",
				"platform", tc.senderName(), "session", tc.key,
				"message_id", taskCardHandleID(h), "title", cardTitle(card))
		} else {
			slog.Warn("task card terminal create failed",
				"platform", tc.senderName(), "session", tc.key,
				"title", cardTitle(card), "error", err)
		}
	} else {
		if ticker {
			if once, ok := tc.sender.(TaskCardTickerSender); ok {
				err = once.UpdateTaskCardOnce(ctx, handle, card)
			} else {
				err = tc.sender.UpdateTaskCard(ctx, handle, card)
			}
		} else {
			err = tc.sender.UpdateTaskCard(ctx, handle, card)
		}
		tc.mu.Lock()
		if err == nil {
			tc.failCount = 0
			tc.lastRenderOK = time.Now()
		} else {
			tc.failCount++
			if tc.failCount > tc.failMax {
				tc.failMax = tc.failCount
			}
		}
		tc.mu.Unlock()
	}
	return err
}

// sendTerminalText is the last-resort visible status when the card itself
// cannot be updated. It retries a few times too: the same frequency limit that
// blocked the card PATCH can block a plain send.
func (tc *turnCard) sendTerminalText() {
	text := tc.terminalText()
	if !tc.sendPlainText(text, "terminal fallback") {
		slog.Error("task card terminal fallback exhausted: user was not notified of the turn result",
			"platform", tc.senderName(), "text", text)
	}
}

// sendPlainText delivers a non-card status message with a few retries. Used for
// the terminal fallback and for the "card updates are throttled" notice. It
// runs on the session outbox goroutine.
func (tc *turnCard) sendPlainText(text, kind string) bool {
	p, ok := tc.sender.(Platform)
	if !ok {
		slog.Error("task card plain-text fallback unavailable: sender is not a Platform",
			"platform", tc.senderName(), "kind", kind)
		return false
	}
	delays := []time.Duration{0, time.Second, 3 * time.Second}
	var lastErr error
	for attempt, delay := range delays {
		if delay > 0 {
			select {
			case <-tc.e.ctx.Done():
				return false
			case <-time.After(delay):
			}
		}
		if err := p.Send(tc.e.ctx, tc.replyCtx, text); err != nil {
			lastErr = err
			slog.Error("task card plain-text send failed",
				"platform", tc.senderName(), "kind", kind, "attempt", attempt+1,
				"will_retry", attempt+1 < len(delays), "error", err, "text", text)
			continue
		}
		slog.Warn("task card plain-text fallback sent",
			"platform", tc.senderName(), "kind", kind, "attempt", attempt+1, "text", text)
		return true
	}
	slog.Error("task card plain-text send exhausted",
		"platform", tc.senderName(), "kind", kind, "text", text, "error", lastErr)
	return false
}

// terminalText renders the terminal status as plain text. It keeps the last
// step line too, since a user whose card never updated never saw it.
func (tc *turnCard) terminalText() string {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	card := tc.buildCardLocked()
	title := tc.e.i18n.T(MsgTaskCardDone)
	if card.Header != nil && card.Header.Title != "" {
		title = card.Header.Title
	}
	for _, el := range card.Elements {
		if md, ok := el.(CardMarkdown); ok && strings.TrimSpace(md.Content) != "" {
			text := title + "\n" + md.Content
			for _, el2 := range card.Elements {
				if footer, ok := el2.(CardFooter); ok && strings.TrimSpace(footer.Text) != "" {
					text += "\n\n" + footer.Text
				}
			}
			return text
		}
	}
	return title
}

type renderPolicy int

const (
	renderThrottled renderPolicy = iota
	renderForced
	renderTicker
)

func renderPolicyName(p renderPolicy) string {
	switch p {
	case renderForced:
		return "forced"
	case renderTicker:
		return "ticker"
	default:
		return "throttled"
	}
}

// renderTaskUpdate refreshes after a task lifecycle change. Forced renders are
// only allowed once the card is actually allowed to exist; otherwise the
// normal start-delay gate applies, and an aborted start never posts a card.
func (tc *turnCard) renderTaskUpdate() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	started := tc.cardStarted || tc.visible
	aborted := tc.startAborted
	finished := tc.finished
	tc.mu.Unlock()
	if finished || aborted {
		return
	}
	if started {
		tc.render(true)
		return
	}
	tc.render(false)
}

// canApply reports whether a terminal/waiting update has a card to update.
func (tc *turnCard) canApply() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.visible || tc.handle != nil || tc.creating
}

func (tc *turnCard) render(force bool) {
	policy := renderThrottled
	if force {
		policy = renderForced
	}
	tc.renderWith(policy)
}

// renderTick is the ticker path: it bypasses the normal coalescing gap so the
// elapsed clock advances on every tick, but still honours the failure backoff
// so a rate-limited platform is not hammered.
func (tc *turnCard) renderTick() { tc.renderWith(renderTicker) }

// scheduleForcedRetryLocked schedules one deferred forced render after the
// remaining failure-backoff gap. Callers must hold tc.mu. A ticker would
// eventually retry, but card_tick_ms=0 deployments have none, so a suppressed
// task transition must not be dropped.
func (tc *turnCard) scheduleForcedRetryLocked(delay time.Duration) {
	if delay <= 0 || tc.finished || tc.backoffTimer != nil {
		return
	}
	tc.backoffTimer = time.AfterFunc(delay, func() {
		tc.mu.Lock()
		tc.backoffTimer = nil
		finished := tc.finished
		tc.mu.Unlock()
		if !finished {
			tc.render(true)
		}
	})
}

func (tc *turnCard) renderWith(policy renderPolicy) {
	if tc == nil {
		return
	}

	tc.mu.Lock()
	// Finish uses applyCard directly; a normal render after it must not enqueue.
	if tc.finished {
		tc.mu.Unlock()
		slog.Debug("task card refresh skipped", "platform", tc.senderName(), "reason", "finished")
		return
	}
	// Before the start threshold the card must not exist yet: step/queue
	// updates only refresh memory. EnsureStarted renders with renderForced.
	if !tc.cardStarted && policy != renderForced {
		tc.skipsNotStarted++
		tc.mu.Unlock()
		slog.Debug("task card refresh skipped", "platform", tc.senderName(), "reason", "not_started")
		return
	}
	// A create is already in flight; don't enqueue a second one.
	if tc.handle == nil && tc.creating {
		tc.pendingRender = true
		tc.skipsInFlight++
		tc.mu.Unlock()
		slog.Debug("task card refresh skipped", "platform", tc.senderName(), "reason", "create_in_flight")
		return
	}
	// Single-flight: one card request at a time. Requests arriving while a
	// slow (or rate-limited) PATCH is in flight are coalesced into one pending
	// refresh instead of queueing unboundedly behind it.
	if tc.rendering {
		tc.pendingRender = true
		tc.skipsInFlight++
		tc.mu.Unlock()
		slog.Debug("task card refresh skipped", "platform", tc.senderName(), "reason", "render_in_flight")
		return
	}
	now := time.Now()
	minGap := taskCardMinRenderGap
	if tc.failCount > 0 {
		// Back off after a failure (usually a platform rate limit while the
		// answer text is streaming through its own message). Sustained
		// failures slow down further but never disable the ticker.
		minGap = taskCardRetryGap
	}
	if tc.failCount >= taskCardDegradedThreshold {
		minGap = taskCardDegradedGap
	}
	if policy == renderTicker && tc.failCount == 0 {
		// Healthy ticker refreshes must not be coalesced: the elapsed clock
		// changes every second and the user expects a steady cadence.
		minGap = 0
	}
	// Forced renders (task transitions and pending-state flushes) may skip the
	// normal cadence throttle, but not the failure backoff: after the platform
	// rejects an update, hammering the same message immediately deepens the
	// rate limit (Feishu 230020) and can cascade into the degraded plain-text
	// path. Only a healthy card may bypass the normal 1.5s gap.
	if now.Sub(tc.lastRender) < minGap && !(policy == renderForced && tc.failCount == 0) {
		gap := now.Sub(tc.lastRender)
		if policy == renderForced && tc.failCount > 0 {
			// A ticker would retry eventually, but card_tick_ms=0 deployments
			// have none: schedule one deferred attempt so the state change is
			// not dropped on the floor.
			tc.scheduleForcedRetryLocked(minGap - gap)
		}
		tc.skipsThrottled++
		tc.mu.Unlock()
		slog.Debug("task card refresh skipped",
			"platform", tc.senderName(), "reason", "throttled",
			"gap", gap, "min_gap", minGap, "policy", renderPolicyName(policy))
		return
	}
	tc.lastRender = now
	card := tc.buildCardLocked()
	handle := tc.handle
	if handle == nil {
		tc.creating = true
	}
	tc.rendering = true
	tc.renderCalls++
	tc.mu.Unlock()

	// The network call runs on the session's outbox goroutine so the turn loop
	// never waits for the platform.
	tc.e.outboxFor(tc.key).push(func() {
		defer func() {
			tc.mu.Lock()
			tc.rendering = false
			pending := tc.pendingRender
			tc.pendingRender = false
			finished := tc.finished
			tc.mu.Unlock()
			// Flush one coalesced refresh now that the in-flight request is done.
			// Use the forced policy: the pending flag means a state change was
			// dropped while the request was in flight, and the normal throttle
			// would silently swallow it (e.g. a subagent title transition right
			// after the initial card create).
			if pending && !finished {
				tc.render(true)
			}
		}()
		// A heartbeat refresh queued before Finish may run after the terminal
		// state was applied (e.g. the outbox was full and ran out of band).
		// Never let a stale running-state card overwrite the final one.
		tc.mu.Lock()
		if tc.finished {
			tc.mu.Unlock()
			return
		}
		tc.mu.Unlock()

		ctx, cancel := context.WithTimeout(tc.e.ctx, 10*time.Second)
		defer cancel()

		start := time.Now()
		var err error
		msgID := taskCardHandleID(handle)
		op := "update"
		if handle == nil {
			op = "create"
			var h any
			h, err = tc.sender.SendTaskCard(ctx, tc.replyCtx, card)
			tc.mu.Lock()
			tc.creating = false
			discard := tc.finished && tc.discardPending
			if err == nil {
				tc.handle = h
				tc.visible = true
			}
			tc.mu.Unlock()
			if discard && err == nil {
				// NO_REPLY arrived while this POST was in flight; delete the
				// message now that it exists so no "processing" card is left.
				if cleaner, ok := tc.sender.(PreviewCleaner); ok {
					if delErr := cleaner.DeletePreviewMessage(ctx, h); delErr != nil {
						slog.Warn("task card discard after create failed", "platform", tc.senderName(), "error", delErr)
					}
				}
				tc.mu.Lock()
				tc.handle = nil
				tc.visible = false
				tc.discardPending = false
				tc.mu.Unlock()
				h = nil
			}
			msgID = taskCardHandleID(h)
		} else {
			// Ticker refreshes use a single attempt so the card's own backoff
			// (15s/30s) controls the cadence; terminal delivery still uses the
			// full-retry UpdateTaskCard path.
			if ticker, ok := tc.sender.(TaskCardTickerSender); ok {
				err = ticker.UpdateTaskCardOnce(ctx, handle, card)
			} else {
				err = tc.sender.UpdateTaskCard(ctx, handle, card)
			}
		}
		took := time.Since(start)
		tc.mu.Lock()
		prevFails := tc.failCount
		if err == nil {
			tc.failCount = 0
			tc.degradedNotified = false
			tc.lastRenderOK = time.Now()
		} else {
			tc.failCount++
		}
		fails := tc.failCount
		if fails > tc.failMax {
			tc.failMax = fails
		}
		if took > tc.maxRenderLatency {
			tc.maxRenderLatency = took
		}
		degraded := fails >= taskCardDegradedThreshold
		notify := degraded && !tc.degradedNotified
		if notify {
			tc.degradedNotified = true
		}
		finished := tc.finished
		visible := tc.visible
		elapsed := time.Since(tc.started)
		tc.mu.Unlock()
		if err == nil {
			if prevFails > 0 {
				slog.Info("task card refresh recovered",
					"platform", tc.senderName(), "op", op,
					"previous_failures", prevFails, "finished", finished)
			}
			slog.Debug("task card refresh delivered",
				"platform", tc.senderName(), "op", op,
				"message_id", msgID, "took", took.Round(time.Millisecond),
				"policy", renderPolicyName(policy), "elapsed", formatCardElapsed(elapsed),
				"finished", finished)
			return
		}

		// Log every failed refresh with enough context to reconstruct the
		// incident from cc-connect.log alone.
		slog.Warn("task card refresh failed",
			"platform", tc.senderName(), "op", op, "message_id", msgID,
			"took", took.Round(time.Millisecond), "consecutive", fails,
			"degraded", degraded, "finished", finished,
			"visible", visible, "error", err)
		if notify {
			slog.Error("task card updates degraded after consecutive failures",
				"platform", tc.senderName(), "failures", fails, "error", err)
			// Tell the user the card is unreliable instead of letting a frozen
			// card look like a dead task. The ticker keeps retrying at a slower
			// cadence; it is not permanently disabled.
			tc.sendPlainText(tc.e.i18n.T(MsgTaskCardDegraded), "degraded notice")
		}
	})
}

func (tc *turnCard) senderName() string {
	if p, ok := tc.sender.(Platform); ok {
		return p.Name()
	}
	return "unknown"
}

// taskCardHandleID extracts the platform message id from a card handle so log
// lines can be matched to the message the user is actually looking at. Handles
// that do not expose an id log an empty value; nothing else changes.
func taskCardHandleID(handle any) string {
	if handle == nil {
		return ""
	}
	if h, ok := handle.(TaskCardHandleIDer); ok {
		return h.TaskCardMessageID()
	}
	return ""
}

// cardDiag is the per-turn refresh telemetry attached to the terminal log
// line. It answers "why did the elapsed clock freeze" from a single entry,
// without adding lines on healthy turns.
type cardDiag struct {
	refreshes  int
	throttled  int
	inFlight   int
	notStarted int
	failMax    int
	maxLatency time.Duration
}

func (tc *turnCard) diag() cardDiag {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return cardDiag{
		refreshes:  tc.renderCalls,
		throttled:  tc.skipsThrottled,
		inFlight:   tc.skipsInFlight,
		notStarted: tc.skipsNotStarted,
		failMax:    tc.failMax,
		maxLatency: tc.maxRenderLatency,
	}
}

// shouldAppendTerminalReceipt reports whether the reply should restate the
// terminal state. The trigger is the card's own frame age: when the last frame
// the platform accepted is already well past one ticker interval, the client is
// probably showing an older elapsed time (Feishu does not always repaint a
// patched card), so the reply carries the final number instead. Fresh cards
// stay quiet, which keeps healthy turns free of duplicate "done" lines.
func shouldAppendTerminalReceipt(tc *turnCard) bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	finished, visible := tc.finished, tc.visible
	ticking, last := tc.tickInterval > 0, tc.lastRenderOK
	tc.mu.Unlock()
	// A finished card belongs to an earlier turn (proactive/cron turns keep the
	// previous card in state and never post their own), so it must not trigger
	// a receipt on an unrelated reply.
	if finished || !visible || !ticking || last.IsZero() {
		return false
	}
	return time.Since(last) >= taskCardStaleReceiptGap
}

// terminalReceipt returns the reply line that restates the terminal state, or
// "" when the card is fresh enough that repeating it would only duplicate.
func (e *Engine) terminalReceipt(tc *turnCard, d time.Duration) string {
	if !shouldAppendTerminalReceipt(tc) {
		return ""
	}
	return e.i18n.Tf(MsgTaskCardDoneReceipt, formatCardElapsed(d))
}

// liveTaskCardID returns the message id of the session's current card. Card
// actions log it so a stop click can be matched to the card it came from.
func (e *Engine) liveTaskCardID(sessionKey string) string {
	e.interactiveMu.Lock()
	state := e.interactiveStates[sessionKey]
	e.interactiveMu.Unlock()
	if tc := stateTaskCard(state); tc != nil {
		return tc.taskCardMessageID()
	}
	return ""
}

// cardTitle returns the rendered title for log correlation.
func cardTitle(card *Card) string {
	if card == nil || card.Header == nil {
		return ""
	}
	return card.Header.Title
}

// taskCardMessageID returns the id of the message currently backing the card.
func (tc *turnCard) taskCardMessageID() string {
	tc.mu.Lock()
	handle := tc.handle
	tc.mu.Unlock()
	return taskCardHandleID(handle)
}

// preambleMarkdown renders the pinned opening assessment (初判). The content
// is quoted so it reads as a distinct callout and is never truncated; an empty
// preamble renders nothing (degradation path when the markers are missing).
func (tc *turnCard) preambleMarkdown() string {
	p := normalizePreambleSections(truncateIf(strings.TrimSpace(tc.preamble), preambleMaxChars))
	if p == "" {
		return ""
	}
	label := "<font color='grey'>" + tc.e.i18n.T(MsgTaskCardPreambleLabel) + "</font>"
	// Tables and fenced code cannot live inside a blockquote without losing
	// their rendering; keep the block as-is and let the label separate it.
	if preambleHasBlockMarkdown(p) {
		return label + "\n\n" + p
	}
	lines := strings.Split(p, "\n")
	quoted := make([]string, 0, len(lines)+2)
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			// A real blank line breaks the blockquote into separate blocks;
			// Feishu collapses a ">"-only line, which would glue the five
			// 初判 sections back into one paragraph.
			quoted = append(quoted, "")
			continue
		}
		t = strings.TrimPrefix(t, "> ")
		quoted = append(quoted, "> "+t)
	}
	return label + "\n\n" + strings.Join(quoted, "\n")
}

// preambleBreakRe matches the fixed 初判 section headings, including optional
// parentheticals (影响面（3 维）、触发机制（疑似）) and bold wrappers. The
// model often writes them inline ("初步结论：…触发机制：…"); the card splits
// on these matches so every section starts on its own line.
var preambleBreakRe = regexp.MustCompile(`(\*\*)?(初步结论|触发机制|影响面|候选原因|历史参照)(（[^）]*）)?(\*\*)?[：:]`)

// preambleLabelRe matches a 初判 section label at the start of a line.
var preambleLabelRe = regexp.MustCompile(`^(初步结论|触发机制|影响面|候选原因|历史参照)(（[^）]*）)?[：:]`)

// boldPreambleLabel bolds the section label that starts a line unless the
// agent already did. The pinned block always reads as: **触发机制**：…
func boldPreambleLabel(line string) string {
	m := preambleLabelRe.FindStringSubmatch(line)
	if m == nil {
		return line
	}
	label := m[1] + m[2]
	if strings.HasPrefix(line, "**"+label+"**") {
		return line
	}
	return "**" + label + "**" + line[len(label):]
}

// normalizePreambleSections inserts line breaks before the fixed 初判 section
// headings when they appear mid-line, so the pinned block is readable even
// when the agent ignored the per-line template.
func normalizePreambleSections(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		rest := line
		for {
			cut := -1
			for _, loc := range preambleBreakRe.FindAllStringIndex(rest, -1) {
				if loc[0] > 0 {
					cut = loc[0]
					break
				}
			}
			if cut < 0 {
				out = append(out, boldPreambleLabel(strings.TrimSpace(rest)))
				break
			}
			out = append(out, boldPreambleLabel(strings.TrimSpace(rest[:cut])))
			rest = rest[cut:]
		}
	}
	// Feishu collapses a single newline into a soft break, so the five fixed
	// sections need a blank line between them to render as separate paragraphs.
	kept := make([]string, 0, len(out)*2)
	for _, line := range out {
		if len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) != "" && startsPreambleSection(line) {
			kept = append(kept, "")
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// startsPreambleSection reports whether line starts with one of the fixed
// 初判 section labels (optionally bolded or parenthesised).
func startsPreambleSection(line string) bool {
	loc := preambleBreakRe.FindStringIndex(line)
	return loc != nil && loc[0] == 0
}

// preambleHasBlockMarkdown reports whether the pinned block contains markdown
// that cannot be safely quoted (tables or fenced code).
func preambleHasBlockMarkdown(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "|") {
			return true
		}
	}
	return false
}

// buildCardLocked renders the card. Callers must hold tc.mu.
func (tc *turnCard) buildCardLocked() *Card {
	if tc.unified {
		tc.trimProcessBudgetLocked()
	}
	elapsed := time.Since(tc.started)
	header := &CardHeader{}
	switch tc.status {
	case taskCardDone:
		header.Color = "green"
		if tc.titleOverride != "" {
			header.Title = tc.titleOverride
		} else if tc.allDoneAgents {
			if failed := tc.failedSubagentsLocked(); failed > 0 {
				header.Title = tc.e.i18n.Tf(MsgTaskCardAllDoneFailed, failed, formatCardElapsed(elapsed))
				header.Color = "red"
			} else {
				header.Title = tc.e.i18n.Tf(MsgTaskCardAllDone, formatCardElapsed(elapsed))
			}
		} else if tc.scene != "" {
			header.Title = tc.e.i18n.Tf(MsgTaskCardDoneScene, tc.scene, formatCardElapsed(elapsed))
		} else {
			header.Title = tc.e.i18n.Tf(MsgTaskCardDone, formatCardElapsed(elapsed))
		}
		if tc.headerColor != "" {
			header.Color = tc.headerColor
		}
	case taskCardWaiting:
		if tc.processingResults {
			header.Title = tc.e.i18n.Tf(MsgTaskCardProcessingResults, formatCardElapsed(elapsed))
			// The main agent is working again, not waiting: use the running
			// colour so the card does not look stuck after the children end.
			header.Color = "blue"
		} else {
			total := tc.totalSubagentsLocked()
			done := total - tc.runningSubagentsLocked()
			if done < 0 {
				done = 0
			}
			header.Title = tc.e.i18n.Tf(MsgTaskCardWaiting, done, total, formatCardElapsed(elapsed))
			header.Color = "orange"
		}
	case taskCardStopped:
		header.Title = tc.e.i18n.Tf(MsgTaskCardStopped, formatCardElapsed(elapsed))
		header.Color = "grey"
	case taskCardFailed:
		header.Title = tc.e.i18n.Tf(MsgTaskCardFailed, formatCardElapsed(elapsed))
		header.Color = "red"
	default:
		header.Color = "blue"
		if tc.hasSubagentsLocked() {
			// Parent/child scenario: name both roles once a child agent enters
			// the turn, instead of the generic "working" wording. This counts
			// foreground agents too; they block the parent turn (so they never
			// drive the waiting state) but are still visibly running.
			if running := tc.runningSubagentsForTitleLocked(); running > 0 {
				total := tc.totalSubagentsLocked()
				done := total - running
				if done < 0 {
					done = 0
				}
				header.Title = tc.e.i18n.Tf(MsgTaskCardParentRunning, done, total, formatCardElapsed(elapsed))
			} else {
				header.Title = tc.e.i18n.Tf(MsgTaskCardParentRunningSolo, formatCardElapsed(elapsed))
			}
		} else {
			header.Title = tc.e.i18n.Tf(MsgTaskCardRunning, formatCardElapsed(elapsed))
		}
	}
	visual := taskCardStatusVisualFor(tc.status, tc.processingResults)

	step := tc.step
	stepKey := MsgTaskCardStep
	if tc.finished {
		stepKey = MsgTaskCardLastStep
	}
	if step == "" {
		step = tc.e.i18n.T(MsgTaskCardPreparing)
	} else {
		// Inline code keeps the step on one line while rendering the command
		// (including <at>, links, backticks and emphasis) literally.
		step = cardInlineCode(step)
	}
	body := tc.e.i18n.Tf(stepKey, step)

	if len(tc.queue) > 0 && tc.status == taskCardRunning {
		body += "\n" + tc.e.i18n.Tf(MsgTaskCardQueue, len(tc.queue))
		shown := 0
		for i, item := range tc.queue {
			if i >= taskCardMaxQueueItems {
				if tc.unified {
					body += "\n" + tc.e.i18n.Tf(MsgTaskCardQueueOverflow, len(tc.queue)-shown)
				} else {
					body += fmt.Sprintf("\n↳ 还有 %d 条未显示", len(tc.queue)-shown)
				}
				break
			}
			body += fmt.Sprintf("\n↳ %d. %s", i+1, cardInlineCode(truncateIf(item, taskCardMaxQueueItemLen)))
			shown++
		}
	}

	if tc.unified {
		elements := make([]CardElement, 0, 5)
		content := tc.body
		if !tc.finished {
			// While running the reply area shows the latest action (streamed
			// narrative or tool step) in bold, so the user sees what is
			// happening right now.
			s := truncateIf(strings.TrimSpace(tc.progressText), taskCardMaxProgressTextLen)
			if s == "" {
				s = truncateIf(strings.TrimSpace(tc.step), taskCardMaxStepLen)
			}
			hasProgress := s != ""
			if s == "" {
				s = tc.e.i18n.T(MsgTaskCardStarting)
			}
			if tc.progressIsStep && tc.progressText != "" {
				// A short current-step label without the inline-code background;
				// escape HTML-ish characters so the command stays literal.
				content = tc.e.i18n.Tf(MsgTaskCardStep, plainStepText(s))
			} else if hasProgress {
				// A muted label keeps the latest narrative distinct from the
				// pinned assessment below without adding a full section row.
				content = "<font color='grey'>" + tc.e.i18n.T(MsgTaskCardLatestProgress) + "</font>　**" + s + "**"
			} else {
				content = "**" + s + "**"
			}
		} else if content == "" {
			content = body
		}
		if tc.finished && tc.status == taskCardFailed {
			hint := tc.e.i18n.T(MsgTaskCardFailedHint)
			if strings.TrimSpace(content) == "" {
				content = hint
			} else {
				// The hint is secondary: muted grey keeps the error body the
				// only focal text in the failed card.
				content += "\n\n**" + tc.e.i18n.T(MsgTaskCardFailedDetail) + "**\n<font color='grey'>" + hint + "</font>"
			}
		}
		elements = append(elements, CardMarkdown{Content: content})
		// The pinned opening assessment (初判) sits between the reply body and
		// the folded timeline. It is rendered in full and never truncated:
		// users anchor the whole investigation on this block.
		if md := tc.preambleMarkdown(); md != "" {
			elements = append(elements, CardMarkdown{Content: md})
		}
		if md := tc.subagentMarkdownLocked(); md != "" {
			elements = append(elements, CardMarkdown{Content: md})
		}
		if len(tc.process) > 0 || tc.droppedProcess > 0 {
			// Copy the rows: the card is rendered after the lock is released,
			// while later events may still mutate tc.process.
			rows := append([]CardCollapsibleRow(nil), tc.process...)
			if tc.droppedProcess > 0 {
				rows = append([]CardCollapsibleRow{{Text: tc.e.i18n.Tf(MsgTaskCardOverflow, tc.droppedProcess)}}, rows...)
			}
			base := tc.e.i18n.Tf(MsgTaskCardProcessPanel, tc.processStepCount())
			status := tc.e.i18n.T(visual.panelKey)
			hint := tc.e.i18n.T(MsgTaskCardProcessExpandHint)
			elements = append(elements, CardCollapsible{
				// The toggle hint sits on the same line as the panel title, so
				// no extra content row is spent on it. Feishu only toggles a
				// collapsible panel from its header, and the title is already
				// rendered as markdown by the 2.0 renderer.
				Title: base + " · " + status + " · " + hint,
				// The status word carries the state colour; the rest of the
				// panel header stays muted grey. Kept separate from Title so
				// non-Feishu platforms still get plain text.
				TitleMarkdown: "<font color='grey'>" + base + " · </font><font color='" + visual.panelColor + "'>" + status + "</font><font color='grey'> · " + hint + "</font>",
				Rows:          rows,
				// The process detail is always collapsed by default (running and
				// finished): the card body already shows the latest step; users
				// expand the panel when they want the full timeline.
				Expanded: false,
			})
		}
		if tc.finished && tc.rootCauseNote {
			elements = append(elements, CardNote{Text: tc.e.i18n.T(MsgTaskCardRootCauseNote)})
		}
		if tc.finished && tc.attachmentNote != "" {
			elements = append(elements, CardNote{Text: "<font color='grey'>" + tc.e.i18n.Tf(MsgTaskCardProcessAttachment, tc.attachmentNote) + "</font>"})
		}
		if len(tc.queue) > 0 && tc.status == taskCardRunning {
			var queue strings.Builder
			queue.WriteString(tc.e.i18n.Tf(MsgTaskCardQueue, len(tc.queue)))
			shown := 0
			for i, item := range tc.queue {
				if i >= taskCardMaxQueueItems {
					queue.WriteString("\n" + tc.e.i18n.Tf(MsgTaskCardQueueOverflow, len(tc.queue)-shown))
					break
				}
				queue.WriteString("\n↳ " + cardInlineCode(truncateIf(item, taskCardMaxQueueItemLen)))
				shown++
			}
			elements = append(elements, CardNote{Text: "<font color='grey'>" + queue.String() + "</font>"})
		}
		footerText := ""
		var footerButton *CardButton
		if tc.status == taskCardRunning {
			// The header already shows the running state and elapsed time; the
			// footer left side teaches the steer affordance instead of repeating
			// the status.
			footerText = tc.e.i18n.T(MsgTaskCardRunningFooter)
			stop := Btn(tc.e.i18n.T(MsgTaskCardStopBtn), "danger", "cmd:/stop")
			footerButton = &stop
		} else {
			footerText = tc.footerNote
			// The waiting title carries no clock (the turn is over but the
			// subagents are not), so keep the elapsed time in the footer.
			if tc.status == taskCardWaiting && footerText != "" && !strings.Contains(footerText, "⏱") {
				footerText += " · ⏱ " + formatCardElapsed(elapsed)
			}
			if tc.kbActionValue != "" {
				kb := Btn(tc.kbActionLabel, "default", tc.kbActionValue)
				footerButton = &kb
			}
		}
		if footerText != "" || footerButton != nil {
			elements = append(elements, CardFooter{Text: footerText, Button: footerButton})
		}
		return &Card{Header: header, Elements: elements, Version: "2.0"}
	}

	card := &Card{
		Header:   header,
		Elements: []CardElement{CardMarkdown{Content: body}},
	}
	if tc.status == taskCardRunning {
		card.Elements = append(card.Elements, CardActions{
			Buttons: []CardButton{Btn(tc.e.i18n.T(MsgTaskCardStopBtn), "danger", "cmd:/stop")},
		})
	}
	return card
}

var skillNameRe = regexp.MustCompile(`(?i)"skill"\s*:\s*"([^"]+)"`)

// plainStepText keeps a step label literal without an inline-code background:
// escape the markdown/HTML characters that could otherwise style or tag it.
func plainStepText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "`", "'")
	return s
}

// stepDisplayText renders a raw tool input for the unified card body and
// process rows. It reuses the progress card's compactCommand (cd/export
// prefixes, ~, long paths) and additionally drops pipe/redirect plumbing so
// the line stays a short, readable "what it is doing" label.
func stepDisplayText(toolName, input string) string {
	if strings.EqualFold(toolName, "Skill") {
		if m := skillNameRe.FindStringSubmatch(input); len(m) == 2 {
			return m[1]
		}
	}
	s := compactCommand(input)
	if s == "" {
		return ""
	}
	for strings.HasPrefix(s, "echo ") || strings.HasPrefix(s, "printf ") {
		if i := strings.Index(s, ";"); i >= 0 {
			s = strings.TrimSpace(s[i+1:])
			continue
		}
		break
	}
	if i := strings.IndexAny(s, "|;"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if i := strings.Index(s, " && "); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	for _, noise := range []string{"2>&1", "2>/dev/null", ">/dev/null", "1>/dev/null"} {
		s = strings.ReplaceAll(s, noise, "")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		s = compactCommand(input)
	}
	return truncateMiddle(s, 60)
}

// cardInlineCode renders user text as a single-line code span: links, bold,
// mentions and other markdown stay literal. Newlines are collapsed because an
// inline span cannot span lines; the delimiter is longer than any backtick run
// inside the text.
func cardInlineCode(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	fence := strings.Repeat("`", backtickRun(s)+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

func backtickRun(s string) int {
	maxRun, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
			continue
		}
		run = 0
	}
	return maxRun
}

var (
	thinkBlockRe = regexp.MustCompile(`(?is)<think[^>]*>.*?</think[^>]*>`)
	thinkTagRe   = regexp.MustCompile(`(?is)</?think[^>]*>`)
	histBlockRe  = regexp.MustCompile(`(?is)<conversation-history-summary[^>]*>.*?</conversation-history-summary[^>]*>`)
	histTagRe    = regexp.MustCompile(`(?is)</?conversation-history-summary[^>]*>`)
	// The marker body must start with a non-dash, non-pipe character: a run of
	// six or more dashes ("------", the |------|------| separator) must not be
	// read as "---<body>---", and crossing "|" is forbidden so table rows never
	// match. Otherwise table separators get rewritten into "||" and break.
	internalMarkerRe = regexp.MustCompile(`<?---[^-|\n>][^>|\n]{0,200}--->?`)
)

// stripProcessTokens removes script-produced token lines, internal markers and
// reasoning blocks from user-visible text. The card path bypasses the platform
// stripInternalTags helper, so this is the core-side equivalent.
func stripProcessTokens(s string) string {
	out, _ := stripProcessTokensCount(s)
	return out
}

// stripProcessTokensCount is stripProcessTokens plus how many token lines,
// reasoning blocks and internal markers it removed, for diagnostics.
func stripProcessTokensCount(s string) (string, int) {
	removed := 0
	removed += len(thinkBlockRe.FindAllStringIndex(s, -1))
	s = thinkBlockRe.ReplaceAllString(s, "")
	removed += len(thinkTagRe.FindAllStringIndex(s, -1))
	s = thinkTagRe.ReplaceAllString(s, "")
	removed += len(histBlockRe.FindAllStringIndex(s, -1))
	s = histBlockRe.ReplaceAllString(s, "")
	removed += len(histTagRe.FindAllStringIndex(s, -1))
	s = histTagRe.ReplaceAllString(s, "")
	lines := strings.Split(s, "\n")
	kept := lines[:0]
	inFence := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		// Token lines are internal directives: remove them everywhere, even
		// inside a code block, so they never reach user-visible text.
		if strings.HasPrefix(t, "KNOWLEDGE_CACHE_DIR=") ||
			strings.HasPrefix(t, "CC_DELIVER_FILE_") ||
			strings.HasPrefix(t, "CC_DELIVER_FILE=") {
			removed++
			continue
		}
		if delim, rest, ok := fenceDelimiter(line); ok {
			inFence = updateFence(inFence, delim, rest)
			kept = append(kept, line)
			continue
		}
		if !inFence && internalMarkerRe.MatchString(line) {
			// Count only the markers actually stripped: matches inside inline
			// code are documentation, not protocol markers.
			for _, loc := range internalMarkerRe.FindAllStringIndex(line, -1) {
				if !inInlineCode(line, loc[0]) {
					removed++
				}
			}
			// Remove internal markers without swallowing prose glued to them;
			// the pattern tolerates a missing leading "<" or trailing ">".
			// Markers quoted inside inline code are documentation, not protocol
			// markers — keep them so prose about the marker stays readable.
			line = stripMarkersOutsideInlineCode(line)
			if strings.TrimSpace(line) == "" {
				continue
			}
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), removed
}

// stripMarkersOutsideInlineCode removes internal marker matches that are not
// inside a `code span` on the line.
func stripMarkersOutsideInlineCode(line string) string {
	var b strings.Builder
	last := 0
	for _, loc := range internalMarkerRe.FindAllStringIndex(line, -1) {
		if inInlineCode(line, loc[0]) {
			continue
		}
		b.WriteString(line[last:loc[0]])
		last = loc[1]
	}
	b.WriteString(line[last:])
	return b.String()
}

// endsWithBlankLine reports whether the streamed text ends at a paragraph
// boundary, i.e. the final paragraph is complete.
func endsWithBlankLine(s string) bool {
	return strings.HasSuffix(strings.TrimRight(s, " \t"), "\n\n")
}

// lastVisibleParagraph returns the newest paragraph that is safe to show in
// the running body: the conclusion marker line itself must never surface.
func lastVisibleParagraph(paras []string) string {
	for i := len(paras) - 1; i >= 0; i-- {
		if p := strings.TrimSpace(paras[i]); isMeaningfulProgressLine(p) {
			return p
		}
	}
	return ""
}

// isMeaningfulProgressLine filters fragments that make a useless running
// body: bare markdown headings ("##"), list markers and punctuation-only
// lines. Prose and list items with content still pass.
func isMeaningfulProgressLine(t string) bool {
	t = strings.TrimSpace(t)
	if t == "" || isConclusionMarkerLine(t) || len([]rune(t)) < 3 {
		return false
	}
	if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "|") || strings.HasPrefix(t, "```") {
		return false
	}
	return strings.Trim(t, "#*_- \t>") != ""
}

// formatElapsed renders a duration as m:ss (or h:mm:ss past an hour).
func formatCardElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Seconds())
	h, m, s := total/3600, (total%3600)/60, total%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// stripCardFooterElapsed removes the trailing elapsed-time segment (for
// example " · ⏱ 03m12s") before a reply footer is shown on the finished task
// card. The card header already shows the same duration in mm:ss, so keeping
// the footer copy duplicates it in a different format and crowds the row.
func stripCardFooterElapsed(footer string) string {
	if i := strings.LastIndex(footer, " · ⏱ "); i >= 0 {
		return strings.TrimSpace(footer[:i])
	}
	return footer
}

// cardFooterText trims the reply footer for the unified card: the elapsed tail
// duplicates the header. The workspace path stays visible. Plain replies keep
// both.
func cardFooterText(footer string) string {
	return strings.TrimSpace(stripCardFooterElapsed(footer))
}

// stateTaskCard returns the state's task card without racing the writer.
func stateTaskCard(state *interactiveState) *turnCard {
	if state == nil {
		return nil
	}
	state.mu.Lock()
	tc := state.taskCard
	state.mu.Unlock()
	return tc
}

// syncTaskCardQueue mirrors the pending queue onto the task card.
func (e *Engine) syncTaskCardQueue(state *interactiveState) {
	tc := stateTaskCard(state)
	if tc == nil {
		return
	}
	state.mu.Lock()
	items := make([]string, 0, len(state.pendingMessages))
	for _, queued := range state.pendingMessages {
		items = append(items, queued.content)
	}
	state.mu.Unlock()
	// Always mirror the queue, including an empty one: SetQueue is memory-only
	// until the delayed start posts the card, and a popped entry left in memory
	// would otherwise appear as a phantom "排队中" row on the first post.
	tc.SetQueue(items)
}

// taskCardStepText turns a tool event into the one-line "current step" label:
// the tool name plus its compacted input, so the card stays a raw, useful
// trace of what the agent is actually doing.
func taskCardStepText(tool, input string) string {
	tool = strings.TrimSpace(tool)
	input = compactCommand(input)
	if tool == "" {
		return truncateMiddle(input, taskCardMaxStepLen)
	}
	if input == "" {
		return tool
	}
	return tool + " · " + truncateMiddle(input, 70)
}

// compactCommand collapses a raw tool input into a single readable line while
// keeping the actual command intact.
func compactCommand(input string) string {
	s := strings.TrimSpace(strings.ReplaceAll(input, "\n", " "))
	for _, prefix := range []string{"bash -lc \"", "bash -c \"", "sh -c \"", "zsh -c \""} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSuffix(strings.TrimPrefix(s, prefix), "\"")
			break
		}
	}
	for {
		trimmed := strings.TrimSpace(s)
		cut := -1
		switch {
		case strings.HasPrefix(trimmed, "cd "), strings.HasPrefix(trimmed, "export "):
			if i := strings.Index(trimmed, "&&"); i >= 0 {
				cut = i + 2
			} else if i := strings.Index(trimmed, ";"); i >= 0 {
				cut = i + 1
			}
		}
		if cut < 0 {
			break
		}
		s = trimmed[cut:]
	}
	s = strings.Join(strings.Fields(s), " ")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		s = strings.ReplaceAll(s, home, "~")
	}
	s = strings.ReplaceAll(s, "$HOME", "~")
	return shortenPaths(s)
}

// pathRE matches an absolute, home-relative or ./-relative path at a token
// boundary. Matching at the boundary (instead of treating the whole token as a
// path) keeps a flag or a call around it intact: --config=/a/b/c and
// require('/a/b/c') shorten only the path itself.
var pathRE = regexp.MustCompile("(?:^|[\\s=\"'(])((?:~|/|\\./)[^\\s\"'`()<>\\[\\]{}|&;,:]+)")

// shortenPaths collapses long paths to their last two segments, so a command
// stays readable inside the one-line step regardless of how deep the path is.
func shortenPaths(s string) string {
	matches := pathRE.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		start, end := m[2], m[3] // group 1: the path without its boundary char
		b.WriteString(s[last:start])
		b.WriteString(shortenPath(s[start:end]))
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// shortenPath keeps the tail of one path: …/<last2> when that is compact
// enough, …/<base> otherwise. Short paths and paths that would barely shrink
// are left alone.
func shortenPath(p string) string {
	orig := utf8.RuneCountInString(p)
	if orig <= 24 {
		return p
	}
	segs := strings.Split(p, "/")
	if len(segs) < 3 {
		return p
	}
	short := "…/" + strings.Join(segs[len(segs)-2:], "/")
	if utf8.RuneCountInString(short) > 32 {
		short = "…/" + segs[len(segs)-1]
	}
	if orig-utf8.RuneCountInString(short) < 8 {
		return p
	}
	return short
}

// truncateMiddle keeps both ends of a long string so the tail (usually the
// script name or arguments) stays readable.
func truncateMiddle(s string, max int) string {
	// Slice by runes, not bytes: a Chinese character is 3 bytes and cutting
	// mid-rune renders as garbage in the card.
	runes := []rune(s)
	if max <= 0 || len(runes) <= max {
		return s
	}
	head := max * 2 / 5
	tail := max - head - 1
	if tail < 0 {
		tail = 0
	}
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
}

// Discard removes a unified card that must not be shown at all (NO_REPLY).
// It aborts a pending post and deletes the message when the platform supports
// deletion; the deferred Finish is a no-op afterwards.
func (tc *turnCard) Discard() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	if tc.finished {
		tc.mu.Unlock()
		return
	}
	tc.finished = true
	tc.startAborted = true
	tc.startScheduled = false
	tc.startGen++
	handle := tc.handle
	if handle == nil && tc.creating {
		// The initial POST is in flight: let its completion delete the message.
		tc.discardPending = true
	}
	tc.mu.Unlock()
	tc.once.Do(func() { close(tc.done) })
	if handle == nil {
		return
	}
	if cleaner, ok := tc.sender.(PreviewCleaner); ok {
		ctx, cancel := context.WithTimeout(tc.e.ctx, 10*time.Second)
		defer cancel()
		if err := cleaner.DeletePreviewMessage(ctx, handle); err != nil {
			slog.Warn("task card discard failed", "platform", tc.senderName(), "error", err)
		}
	}
}

// Finished reports whether the card already reached a terminal state.
// Finished reports whether the card already reached a terminal state.
func (tc *turnCard) Finished() bool {
	if tc == nil {
		return true
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.finished
}

// rotateTaskCardIfFinished gives a queued turn a fresh card when the previous
// one was already closed (e.g. the user stopped mid-run and then followed up).
// Without this the follow-up would run under a card that still says
// "已停止", which looks like the bot never picked the message up.
func (e *Engine) rotateTaskCardIfFinished(state *interactiveState, p Platform, replyCtx any, key string) *turnCard {
	if state == nil {
		return nil
	}
	if cur := stateTaskCard(state); cur != nil && !cur.Finished() {
		return cur
	}
	tc := newTurnCard(e, p, replyCtx, key)
	if tc == nil {
		return nil
	}
	if e.display.CardMode == "unified" {
		tc.SetUnified(true)
		// The merged card is the reply surface: it must appear immediately and
		// must not fall back to the legacy layout for a queued turn.
		tc.startDelay = 0
	}
	state.mu.Lock()
	state.taskCard = tc
	state.mu.Unlock()
	// Mirror the queue before arming the timer so the first post already has
	// the current queue (and nothing stale from a previous turn).
	e.syncTaskCardQueue(state)
	tc.Start()
	return tc
}
