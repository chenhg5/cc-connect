package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Regression tests for the /bg review findings: stop/cancel delivery, the
// EventError+EventResult pair, silent process exits, lane status lifecycle,
// permission routing and delivery retries.

// reviewRecordingSession is a persistent agent session that records permission
// decisions and lets a test push agent events.
type reviewRecordingSession struct {
	id        string
	events    chan Event
	alive     atomic.Bool
	mu        sync.Mutex
	responses []string
}

func newReviewRecordingSession(id string) *reviewRecordingSession {
	s := &reviewRecordingSession{id: id, events: make(chan Event, 16)}
	s.alive.Store(true)
	return s
}

func (s *reviewRecordingSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	return nil
}
func (s *reviewRecordingSession) RespondPermission(id string, res PermissionResult) error {
	s.mu.Lock()
	s.responses = append(s.responses, id+"="+res.Behavior)
	s.mu.Unlock()
	return nil
}
func (s *reviewRecordingSession) Events() <-chan Event     { return s.events }
func (s *reviewRecordingSession) CurrentSessionID() string { return s.id }
func (s *reviewRecordingSession) Alive() bool              { return s.alive.Load() }
func (s *reviewRecordingSession) Close() error             { s.alive.Store(false); return nil }
func (s *reviewRecordingSession) responded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.responses...)
}

func reviewSend(e *Engine, p Platform, key, user, content string) {
	e.ReceiveMessage(p, &Message{
		SessionKey: key, Platform: p.Name(), UserID: user, UserName: user,
		Content: content, ReplyCtx: "ctx",
	})
}

func reviewWait(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func reviewWaitForState(t *testing.T, e *Engine, key string) {
	t.Helper()
	reviewWait(t, 2*time.Second, "interactive state "+key, func() bool {
		state := e.lookupInteractiveState(key)
		if state == nil {
			return false
		}
		state.mu.Lock()
		alive := state.agentSession != nil && state.agentSession.Alive()
		state.mu.Unlock()
		return alive
	})
}

func reviewCountSent(p *stubPlatformEngine, substr string) int {
	n := 0
	for _, text := range p.getSent() {
		if strings.Contains(text, substr) {
			n++
		}
	}
	return n
}

// TestBackgroundReview_StopCancellableAgentDeliversOnce pins /bg stop against
// the claudecode/ACP interrupt shape: CancelTurn is acknowledged with a
// terminal EventResult, which must neither produce a second completion nor
// overwrite the persisted Stopped status.
func TestBackgroundReview_StopCancellableAgentDeliversOnce(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newControllableSession("cancel-session")
	sess.cancelTurnFn = func() error {
		sess.events <- Event{Type: EventResult, Content: "", Done: true}
		return nil
	}
	ag := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
		return sess, nil
	}}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:review-stop"

	reviewSend(e, p, key, "u", "long task")
	waitForLaneBusy(t, e, key)
	reviewWaitForState(t, e, key)
	reviewSend(e, p, key, "u", "/bg")
	reviewWait(t, 2*time.Second, "lane 1 backgrounded", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusRunning
	})

	reviewSend(e, p, key, "u", "/bg stop 1")
	ack := waitForSentContaining(t, p, "stopped", 2*time.Second)
	if strings.Contains(ack, "%!") {
		t.Fatalf("/bg stop reply has a formatting error: %q", ack)
	}
	time.Sleep(200 * time.Millisecond)
	completions := 0
	for _, text := range p.getSent() {
		if strings.Contains(text, "[Background") && !strings.Contains(text, "Task moved to the background") {
			completions++
		}
	}
	if completions != 0 {
		t.Fatalf("/bg stop delivered %d spurious completion(s): %v", completions, p.getSent())
	}
	if l := e.sessions.LaneByID(key, 1); l == nil || l.Status != LaneStatusStopped {
		t.Fatalf("lane status after stop = %+v, want stopped", l)
	}
}

// TestBackgroundReview_ErrorThenResultDeliversOnce pins the bundled-adapter
// failure shape: EventError followed by a terminal EventResult must produce one
// completion and leave the lane failed, not completed.
func TestBackgroundReview_ErrorThenResultDeliversOnce(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)
	setNextSessionEvents(ag, []Event{
		{Type: EventError, Error: errors.New("boom")},
		{Type: EventResult, Content: "", Done: true},
	}, 500)
	send("failing task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")

	waitForSentContaining(t, p, "[Background #1]", 3*time.Second)
	reviewWait(t, 3*time.Second, "lane failed", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusFailed
	})
	time.Sleep(500 * time.Millisecond)
	completions := 0
	for _, text := range p.getSent() {
		if strings.Contains(text, "[Background #1]") && !strings.Contains(text, "Task moved to the background") {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("failure pair delivered %d completions: %v", completions, p.getSent())
	}
}

// reviewClosingSession is a session whose Events channel the test can close to
// simulate a process exit; Close is idempotent so the engine cleanup is safe.
type reviewClosingSession struct {
	id        string
	events    chan Event
	alive     atomic.Bool
	closeOnce sync.Once
}

func newReviewClosingSession(id string) *reviewClosingSession {
	s := &reviewClosingSession{id: id, events: make(chan Event, 8)}
	s.alive.Store(true)
	return s
}
func (s *reviewClosingSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	return nil
}
func (s *reviewClosingSession) RespondPermission(string, PermissionResult) error { return nil }
func (s *reviewClosingSession) Events() <-chan Event                             { return s.events }
func (s *reviewClosingSession) CurrentSessionID() string                         { return s.id }
func (s *reviewClosingSession) Alive() bool                                      { return s.alive.Load() }
func (s *reviewClosingSession) Close() error {
	s.closeOnce.Do(func() {
		s.alive.Store(false)
		close(s.events)
	})
	return nil
}

// TestBackgroundReview_ProcessExitWithoutTextReportsFailure pins the /bg
// contract that a background task always reports one result, even when the
// process dies before emitting any text.
func TestBackgroundReview_ProcessExitWithoutTextReportsFailure(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newReviewClosingSession("dead-session")
	ag := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
		return sess, nil
	}}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:review-exit"

	reviewSend(e, p, key, "u", "task that dies")
	waitForLaneBusy(t, e, key)
	reviewWaitForState(t, e, key)
	reviewSend(e, p, key, "u", "/bg")
	reviewWait(t, 2*time.Second, "lane 1 backgrounded", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusRunning
	})
	_ = sess.Close()

	var failure string
	reviewWait(t, 3*time.Second, "process-exit failure completion", func() bool {
		for _, text := range p.getSent() {
			if strings.Contains(text, "[Background #1]") && !strings.Contains(text, "Task moved to the background") {
				failure = text
				return true
			}
		}
		return false
	})
	if !strings.Contains(strings.ToLower(failure), "fail") && !strings.Contains(failure, "exited") {
		t.Fatalf("process-exit completion lacks a failure reason: %q", failure)
	}
}

// TestBackgroundReview_QueuedContinuationRefreshesLane pins the lane record
// refresh when a queued follow-up turn starts on a background lane.
func TestBackgroundReview_QueuedContinuationRefreshesLane(t *testing.T) {
	e, ag, _, key, send := newBackgroundTestEngine(t, 3)
	setNextSessionEvents(ag, []Event{
		{Type: EventResult, Content: "A done", Done: true},
	}, 500)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)

	ag.mu.Lock()
	sess := ag.sessions[0]
	ag.mu.Unlock()
	// Busy is set before AgentSession.Send. Wait for the first Send to consume
	// its fixture events before installing the follow-up's events.
	reviewWait(t, 2*time.Second, "task A sent to agent", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return len(sess.sentPrompts) == 1
	})
	sess.mu.Lock()
	sess.pendingEvents = []Event{{Type: EventResult, Content: "follow-up done", Done: true}}
	sess.pendingDelayMs = 1500
	sess.mu.Unlock()

	send("follow-up A")
	send("/bg")

	reviewWait(t, 4*time.Second, "queued lane stays running with the follow-up question", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusRunning && strings.Contains(l.Question, "follow-up A")
	})
}

// TestBackgroundReview_ForegroundCompletionSettlesLane pins the phantom
// running lane: a normal foreground completion must stop consuming a
// max_tasks slot.
func TestBackgroundReview_ForegroundCompletionSettlesLane(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 1)

	// Lane 1: A runs in the background.
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 100)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	reviewWaitForState(t, e, key)
	send("/bg")
	reviewWait(t, 3*time.Second, "lane 1 completion", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusCompleted
	})

	// Bring lane 1 back and finish a normal foreground turn.
	send("/fg 1")
	reviewWait(t, 2*time.Second, "lane 1 foreground", func() bool {
		return e.sessions.LaneIsForeground(key)
	})
	ag.mu.Lock()
	s0 := ag.sessions[0]
	ag.mu.Unlock()
	s0.mu.Lock()
	s0.pendingEvents = []Event{{Type: EventResult, Content: "C done", Done: true}}
	s0.pendingDelayMs = 100
	s0.mu.Unlock()
	send("task C")
	waitForLaneBusy(t, e, key)
	// The lane may still be Completed from task A while task C is queued.
	// Observe C's actual completion before checking that the slot is free.
	reviewWait(t, 3*time.Second, "task C reply", func() bool {
		return reviewCountSent(p, "C done") > 0
	})
	reviewWait(t, 3*time.Second, "lane 1 idle after foreground turn", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && !l.Status.Active()
	})

	// Move away and prove the cap is free (max_tasks=1).
	send("/fg 2")
	reviewWait(t, 2*time.Second, "lane 2 foreground", func() bool {
		l := e.sessions.ForegroundLane(key)
		return l != nil && l.ID == 2
	})
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "D done", Done: true}}, 500)
	send("task D")
	waitForLaneBusy(t, e, LaneKeyForID(key, 2))
	reviewWaitForState(t, e, LaneKeyForID(key, 2))
	send("/bg")
	time.Sleep(200 * time.Millisecond)
	if n := reviewCountSent(p, "limit reached"); n != 0 {
		t.Fatalf("phantom lane consumed the max_tasks slot: %v", p.getSent())
	}
}

// TestBackgroundReview_FgDoesNotLeakTyping pins that /fg on an idle completed
// lane does not start an indicator with no event loop to stop it.
func TestBackgroundReview_FgDoesNotLeakTyping(t *testing.T) {
	p := &typingRecordPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:review-typing"

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "T done", Done: true}}, 500)
	reviewSend(e, p, key, "u", "task T")
	waitForLaneBusy(t, e, key)
	reviewWaitForState(t, e, key)
	reviewSend(e, p, key, "u", "/bg")
	waitForSentContaining(t, &p.stubPlatformEngine, "[Background #1]", 3*time.Second)
	reviewWait(t, 2*time.Second, "lane completed", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusCompleted
	})

	startsBefore, _, _ := p.counters()
	reviewSend(e, p, key, "u", "/fg 1")
	reviewWait(t, 2*time.Second, "lane 1 foreground", func() bool { return e.sessions.LaneIsForeground(key) })
	time.Sleep(150 * time.Millisecond)
	startsAfter, _, _ := p.counters()
	if startsAfter != startsBefore {
		t.Fatalf("/fg started %d typing indicator(s) on an idle lane", startsAfter-startsBefore)
	}
}

// sharedReviewPlatform is a shared-conversation platform: every member of the
// chat passes the session-actor gate.
type sharedReviewPlatform struct{ stubPlatformEngine }

func (p *sharedReviewPlatform) SessionIsShared(string) bool          { return true }
func (p *sharedReviewPlatform) SessionActorAllowed(_, _ string) bool { return true }

// TestBackgroundReview_PermissionAnswerRequiresRequester pins that /bg
// allow|deny does not let another chat member approve or deny the requester's
// tool call.
func TestBackgroundReview_PermissionAnswerRequiresRequester(t *testing.T) {
	p := &sharedReviewPlatform{stubPlatformEngine{n: "test"}}
	sess := newReviewRecordingSession("perm-session")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:review-shared"

	if _, _, err := e.sessions.RotateForeground(key, "", "default", LaneStatusRunning, "q", "", 3); err != nil {
		t.Fatalf("create lanes: %v", err)
	}
	lane := e.sessions.LaneByID(key, 1)
	if lane == nil {
		t.Fatal("lane 1 missing")
	}
	pending := &pendingPermission{
		RequestID: "req", ActorID: "alice", CallbackID: "cb", ToolInput: map[string]any{},
		Resolved: make(chan struct{}),
	}
	state := &interactiveState{agentSession: sess, platform: p, pending: pending, baseSessionKey: key, laneKey: key}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	e.cmdBgPermission(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "bob", ReplyCtx: "ctx"}, "allow", []string{"1"})
	if got := sess.responded(); len(got) != 0 {
		t.Fatalf("non-requester approved the tool: %v", got)
	}
	waitForSentContaining(t, &p.stubPlatformEngine, e.i18n.T(MsgCardRequesterOnly), time.Second)

	e.cmdBgPermission(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "alice", ReplyCtx: "ctx"}, "allow", []string{"1"})
	reviewWait(t, time.Second, "requester decision", func() bool { return len(sess.responded()) == 1 })
}

// TestBackgroundReview_PermissionCallbackRoutesByID pins that a permission
// card click for a background lane is resolved by its callback id even while
// the foreground lane has a different request pending.
func TestBackgroundReview_PermissionCallbackRoutesByID(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	const key = "test:review-callback"
	fgSession := newReviewRecordingSession("fg")
	bgSession := newReviewRecordingSession("bg")
	fgPending := &pendingPermission{RequestID: "fg-req", ActorID: "alice", CallbackID: "fg-cb", ToolInput: map[string]any{}, Resolved: make(chan struct{})}
	bgPending := &pendingPermission{RequestID: "bg-req", ActorID: "alice", CallbackID: "bg-cb", ToolInput: map[string]any{}, Resolved: make(chan struct{})}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: fgSession, platform: p, pending: fgPending, baseSessionKey: key, laneKey: key}
	e.interactiveStates[LaneKeyForID(key, 2)] = &interactiveState{agentSession: bgSession, platform: p, pending: bgPending, baseSessionKey: key, laneKey: LaneKeyForID(key, 2)}
	e.interactiveMu.Unlock()

	// An id-less callback is ambiguous while another lane also waits.
	if !e.handlePendingPermission(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "alice", Content: "allow", IsPermissionResponse: true, ReplyCtx: "ctx"}, "allow", key) {
		t.Fatal("ambiguous id-less callback was not handled")
	}
	waitForSentContaining(t, p, e.i18n.T(MsgBgMultiplePending), time.Second)
	if got := fgSession.responded(); len(got) != 0 {
		t.Fatalf("ambiguous click answered the foreground pending: %v", got)
	}

	content := "perm:bg-cb:allow"
	if !e.handlePendingPermission(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "alice", Content: content, IsPermissionResponse: true, ReplyCtx: "ctx"}, content, key) {
		t.Fatal("background callback was not handled")
	}
	reviewWait(t, time.Second, "background lane responds", func() bool { return len(bgSession.responded()) == 1 })
	if got := fgSession.responded(); len(got) != 0 {
		t.Fatalf("foreground pending received the background decision: %v", got)
	}
}

// TestBackgroundReview_NoResendOnMaybeDelivered pins that an uncertain
// completion delivery is reported, not blindly re-sent.
type reviewMaybeDeliveredPlatform struct {
	stubPlatformEngine
	mu    sync.Mutex
	sends int
}

func (p *reviewMaybeDeliveredPlatform) Send(context.Context, any, string) error {
	p.mu.Lock()
	p.sends++
	p.mu.Unlock()
	return ErrMaybeDelivered
}
func (p *reviewMaybeDeliveredPlatform) sendCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sends
}

func TestBackgroundReview_NoResendOnMaybeDelivered(t *testing.T) {
	p := &reviewMaybeDeliveredPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:review-maybe"

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "M done", Done: true}}, 500)
	reviewSend(e, p, key, "u", "task M")
	waitForLaneBusy(t, e, key)
	reviewWaitForState(t, e, key)
	reviewSend(e, p, key, "u", "/bg")
	reviewWait(t, 3*time.Second, "uncertain completion attempt", func() bool { return p.sendCount() == 1 })
	if n := p.sendCount(); n != 1 {
		t.Fatalf("uncertain completion was sent %d times, want 1", n)
	}
	reviewWait(t, 3*time.Second, "completed with unknown delivery", func() bool {
		l := e.sessions.LaneByID(key, 1)
		return l != nil && l.Status == LaneStatusCompleted && l.Delivery == DeliveryUnknown
	})
}

// TestResolveDisabledCmds_PrefixAfterBackgroundNames pins that adding /fg does
// not break prefix-based disabled_commands such as ["f"].
func TestResolveDisabledCmds_PrefixAfterBackgroundNames(t *testing.T) {
	if got := resolveDisabledCmds([]string{"f"}); !got["search"] {
		t.Fatalf(`disabled_commands ["f"] no longer disables search: %v`, got)
	}
}

// TestSnapshotV1UpgradeKeepsLegacyData pins that the lane schema bump does not
// re-run the legacy-data heuristic on a clean v1 snapshot.
func TestSnapshotV1UpgradeKeepsLegacyData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	snap := sessionSnapshot{
		Version:        1,
		PastIDTracking: true,
		LegacyData:     false,
		Sessions: map[string]*Session{
			"unused": {ID: "unused"},
		},
		ActiveSession: map[string]string{},
		UserSessions:  map[string][]string{},
		SessionNames:  map[string]string{},
		UserMeta:      map[string]*UserMeta{},
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(path)
	if sm.legacyData {
		t.Fatal("v1 snapshot was misclassified as legacy data")
	}
	if sm.KnownAgentSessionIDs() == nil {
		t.Fatal("ownership tracking was disabled by a clean v1 upgrade")
	}
}

// TestBackgroundReview_DisabledFeatureKeepsLaneCommandsReachable pins that a
// chat which still owns lanes can list/stop them after the feature is disabled
// on reload (the names are otherwise released for the agent).
func TestBackgroundReview_DisabledFeatureKeepsLaneCommandsReachable(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	const key = "test:review-disabled"
	if _, _, err := e.sessions.RotateForeground(key, "", "default", LaneStatusIdle, "", "", 3); err != nil {
		t.Fatalf("create lanes: %v", err)
	}
	e.SetBackgroundConfig(false, 0)

	msg := &Message{SessionKey: key, Platform: p.Name(), UserID: "u", ReplyCtx: "ctx"}
	if got := e.resolveBuiltinCommandID(p, msg, "bg"); got != "bg" {
		t.Fatalf("bg resolved to %q, want bg while the chat owns lanes", got)
	}
	other := &Message{SessionKey: "test:review-disabled-other", Platform: p.Name(), UserID: "u", ReplyCtx: "ctx"}
	if got := e.resolveBuiltinCommandID(p, other, "bg"); got != "" {
		t.Fatalf("bg resolved to %q for a chat without lanes, want empty", got)
	}
}

// TestBackgroundReview_StatusCardUsesChatKeyForCron pins that the /status card
// keeps showing cron jobs after a lane switch (jobs are stored under the base
// chat key, not the lane bucket).
func TestBackgroundReview_StatusCardUsesChatKeyForCron(t *testing.T) {
	e, _, _, key, _ := newBackgroundTestEngine(t, 3)
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)
	e.cronScheduler = scheduler
	t.Cleanup(func() { scheduler.Stop() })
	if err := store.Add(&CronJob{
		ID: "status-job", Project: "test", SessionKey: key,
		CronExpr: "0 6 * * *", Prompt: "status probe", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.sessions.RotateForeground(key, "", "default", LaneStatusRunning, "q", "", 3); err != nil {
		t.Fatalf("create lanes: %v", err)
	}
	card := e.renderStatusCardForActor(LaneKeyForID(key, 2), "u", "u")
	want := e.i18n.Tf(MsgStatusCron, 1, 1)
	if !strings.Contains(card.RenderText(), want) {
		t.Fatalf("status card after /bg lost its cron job: %q", card.RenderText())
	}
}
