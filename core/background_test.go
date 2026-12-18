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

// ──────────────────────────────────────────────────────────────
// /bg, /fg engine behavior tests
// ──────────────────────────────────────────────────────────────

func waitForCondition(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForSentContaining(t *testing.T, p *stubPlatformEngine, want string, timeout time.Duration) string {
	t.Helper()
	var found string
	waitForCondition(t, timeout, "message containing "+want, func() bool {
		for _, text := range p.getSent() {
			if strings.Contains(text, want) {
				found = text
				return true
			}
		}
		return false
	})
	return found
}

func waitForAgentSessionCount(t *testing.T, ag *cujAgent, want int) {
	t.Helper()
	waitForCondition(t, 2*time.Second, "agent session creation", func() bool {
		ag.mu.Lock()
		defer ag.mu.Unlock()
		return len(ag.sessions) >= want
	})
}

func setNextSessionEvents(ag *cujAgent, events []Event, delayMs int) {
	ag.mu.Lock()
	ag.nextSessionEvents = events
	ag.nextSessionDelayMs = delayMs
	ag.mu.Unlock()
}

func setSessionReply(ag *cujAgent, idx int, reply string) {
	ag.mu.Lock()
	var s *cujAgentSession
	if idx >= 0 && idx < len(ag.sessions) {
		s = ag.sessions[idx]
	}
	ag.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	s.reply = reply
	s.mu.Unlock()
}

func newBackgroundTestEngine(t *testing.T, maxTasks int) (*Engine, *cujAgent, *stubPlatformEngine, string, func(string)) {
	t.Helper()
	p := &stubPlatformEngine{n: "test"}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, maxTasks)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:bg-user"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{
			SessionKey: key,
			Platform:   p.Name(),
			UserID:     "bg-user",
			UserName:   "bg-user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
	}
	return e, ag, p, key, send
}

// sendReplyRecordPlatform counts which platform entry point delivered each
// message. Background completions must use Send (proactive chat delivery), not
// Reply (which is tied to the original callback's req_id on WeCom WS).
type sendReplyRecordPlatform struct {
	stubPlatformEngine
	statsMu sync.Mutex
	replies int
	sends   int
}

func (p *sendReplyRecordPlatform) Reply(ctx context.Context, replyCtx any, content string) error {
	p.statsMu.Lock()
	p.replies++
	p.statsMu.Unlock()
	return p.stubPlatformEngine.Reply(ctx, replyCtx, content)
}

func (p *sendReplyRecordPlatform) Send(ctx context.Context, replyCtx any, content string) error {
	p.statsMu.Lock()
	p.sends++
	p.statsMu.Unlock()
	return p.stubPlatformEngine.Send(ctx, replyCtx, content)
}

func (p *sendReplyRecordPlatform) counters() (replies, sends int) {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	return p.replies, p.sends
}

func (p *sendReplyRecordPlatform) resetCounters() {
	p.statsMu.Lock()
	p.replies, p.sends = 0, 0
	p.statsMu.Unlock()
}

// typingRecordPlatform implements the optional typing/reaction capabilities so
// tests can verify that /bg silences indicators mid-flight.
type typingRecordPlatform struct {
	stubPlatformEngine
	mu     sync.Mutex
	starts int
	stops  int
	done   int
}

func (p *typingRecordPlatform) StartTyping(_ context.Context, _ any) func() {
	p.mu.Lock()
	p.starts++
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		p.stops++
		p.mu.Unlock()
	}
}

func (p *typingRecordPlatform) AddDoneReaction(_ any) {
	p.mu.Lock()
	p.done++
	p.mu.Unlock()
}

func (p *typingRecordPlatform) counters() (starts, stops, done int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts, p.stops, p.done
}

// reconstructingPlatform fails Send for the stale reply context captured at
// turn start and only accepts the context rebuilt from the base session key.
type reconstructingPlatform struct {
	stubPlatformEngine
	mu             sync.Mutex
	reconstructKey string
	sends          int
}

func (p *reconstructingPlatform) Send(ctx context.Context, replyCtx any, content string) error {
	p.mu.Lock()
	p.sends++
	p.mu.Unlock()
	if replyCtx != "fresh-context" {
		return fmt.Errorf("stale reply context")
	}
	return p.stubPlatformEngine.Send(ctx, replyCtx, content)
}

func (p *reconstructingPlatform) ReconstructReplyCtx(sessionKey string) (any, error) {
	p.mu.Lock()
	p.reconstructKey = sessionKey
	p.mu.Unlock()
	return "fresh-context", nil
}

func (p *reconstructingPlatform) stats() (string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reconstructKey, p.sends
}

func waitForLaneBusy(t *testing.T, e *Engine, laneKey string) {
	t.Helper()
	waitForCondition(t, 2*time.Second, "lane busy "+laneKey, func() bool {
		s := e.sessions.ActiveSession(laneKey)
		return s != nil && s.Busy()
	})
}

// TestBackground_TaskRunsQuietlyAndCompletesWithQuestion is the core /bg
// contract: intermediate output is suppressed, the task keeps running, and the
// single completion message names the original question.
func TestBackground_TaskRunsQuietlyAndCompletesWithQuestion(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{Type: EventText, Content: "intermediate work"},
		{Type: EventResult, Content: "final answer", Done: true},
	}, 400)
	send("task one")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)

	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)
	completion := waitForSentContaining(t, p, "final answer", 5*time.Second)

	if !strings.Contains(completion, "Question: task one") {
		t.Fatalf("completion missing original question: %q", completion)
	}
	if !strings.Contains(completion, "[Background #1]") {
		t.Fatalf("completion missing lane label: %q", completion)
	}
	for _, text := range p.getSent() {
		if strings.Contains(text, "intermediate work") {
			t.Fatalf("intermediate output leaked from background task: %q", text)
		}
	}
}

// TestBackground_MultipleTasksRunConcurrently verifies the user's core ask:
// more than one task can be in the background at once, each finishing with its
// own question, while the foreground conversation keeps its own session.
func TestBackground_MultipleTasksRunConcurrently(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{Type: EventText, Content: "A intermediate"},
		{Type: EventResult, Content: "A done", Done: true},
	}, 500)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	lane2 := LaneKeyForID(key, 2)
	setNextSessionEvents(ag, []Event{
		{Type: EventText, Content: "B intermediate"},
		{Type: EventResult, Content: "B done", Done: true},
	}, 500)
	send("task B")
	waitForAgentSessionCount(t, ag, 2)
	waitForLaneBusy(t, e, lane2)
	send("/bg")
	waitForSentContaining(t, p, "[Background #2]", 2*time.Second)

	lane3 := LaneKeyForID(key, 3)
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "C done", Done: true}}, 500)
	send("task C")
	waitForAgentSessionCount(t, ag, 3)
	waitForLaneBusy(t, e, lane3)

	aMsg := waitForSentContaining(t, p, "A done", 5*time.Second)
	bMsg := waitForSentContaining(t, p, "B done", 5*time.Second)
	cMsg := waitForSentContaining(t, p, "C done", 5*time.Second)

	if !strings.Contains(aMsg, "[Background #1]") || !strings.Contains(aMsg, "Question: task A") {
		t.Fatalf("A completion = %q", aMsg)
	}
	if !strings.Contains(bMsg, "[Background #2]") || !strings.Contains(bMsg, "Question: task B") {
		t.Fatalf("B completion = %q", bMsg)
	}
	if strings.Contains(cMsg, "[Background") {
		t.Fatalf("foreground completion must not carry a background label: %q", cMsg)
	}
	for _, text := range p.getSent() {
		if strings.Contains(text, "A intermediate") || strings.Contains(text, "B intermediate") {
			t.Fatalf("background intermediate text leaked: %q", text)
		}
	}
}

// TestBackground_ListAndForegroundSwitch covers /bg list and /fg round-trips.
func TestBackground_ListAndForegroundSwitch(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 250)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)
	waitForSentContaining(t, p, "A done", 5*time.Second)

	send("/bg list")
	list := waitForSentContaining(t, p, "Background tasks", 2*time.Second)
	if !strings.Contains(list, "#1") || !strings.Contains(list, "completed") {
		t.Fatalf("/bg list = %q, want lane 1 completed", list)
	}

	send("/fg 1")
	switched := waitForSentContaining(t, p, "Switched to task #1", 2*time.Second)
	if !strings.Contains(switched, "task A") {
		t.Fatalf("/fg reply missing preserved question: %q", switched)
	}

	// The foreground conversation is lane 1 again; a follow-up continues the
	// same agent session and must not carry the background label.
	setSessionReply(ag, 0, "A follow-up answer")
	send("continue A")
	followUp := waitForSentContaining(t, p, "A follow-up answer", 5*time.Second)
	if strings.Contains(followUp, "[Background") {
		t.Fatalf("foreground follow-up still labeled background: %q", followUp)
	}
}

// TestBackground_UnlimitedTasks verifies max_tasks = -1 removes the cap: four
// background tasks (more than the default limit of 3) plus a foreground task
// all run to completion.
func TestBackground_UnlimitedTasks(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, -1)

	// Tasks 1..4 are each moved to the background; task 5 stays foreground.
	for i := 0; i < 4; i++ {
		setNextSessionEvents(ag, []Event{{Type: EventResult, Content: fmt.Sprintf("T%d done", i), Done: true}}, 300)
		send(fmt.Sprintf("task T%d", i))
		waitForAgentSessionCount(t, ag, i+1)
		waitForLaneBusy(t, e, LaneKeyForID(key, i+1))
		send("/bg")
		waitForSentContaining(t, p, fmt.Sprintf("[Background #%d]", i+1), 2*time.Second)
	}
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "T4 done", Done: true}}, 150)
	send("task T4")
	waitForAgentSessionCount(t, ag, 5)
	waitForLaneBusy(t, e, LaneKeyForID(key, 5))

	for i := 0; i < 5; i++ {
		waitForSentContaining(t, p, fmt.Sprintf("T%d done", i), 5*time.Second)
	}
	for _, text := range p.getSent() {
		if strings.Contains(text, "limit reached") {
			t.Fatalf("unlimited config hit the task cap: %q", text)
		}
	}
}

// TestBackground_IdleAndLimitErrors covers the two rejection paths.
func TestBackground_IdleAndLimitErrors(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 1)

	send("/bg")
	waitForSentContaining(t, p, "no running task", 2*time.Second)

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 500)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	lane2 := LaneKeyForID(key, 2)
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "B done", Done: true}}, 500)
	send("task B")
	waitForAgentSessionCount(t, ag, 2)
	waitForLaneBusy(t, e, lane2)
	send("/bg")
	waitForSentContaining(t, p, "limit reached", 2*time.Second)
}

// TestBackground_PermissionResponseRoutesToLane verifies that a plain
// "allow" arriving on the foreground lane is routed to the single background
// lane that is waiting for a permission decision.
func TestBackground_PermissionResponseRoutesToLane(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{
			Type:         EventPermissionRequest,
			RequestID:    "req-bg-1",
			ToolName:     "Bash",
			ToolInput:    "echo hi",
			ToolInputRaw: map[string]any{"command": "echo hi"},
		},
		{Type: EventResult, Content: "permission task done", Done: true},
	}, 250)
	send("permission task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	// The prompt is emitted after /bg; it must be labeled and still delivered.
	waitForSentContaining(t, p, "needs permission", 3*time.Second)

	// The response arrives in the new foreground lane; the fallback must find
	// the single waiting background state.
	e.ReceiveMessage(p, &Message{
		SessionKey:           key,
		Platform:             p.Name(),
		UserID:               "bg-user",
		Content:              "allow",
		IsPermissionResponse: true,
		ReplyCtx:             "ctx",
	})
	completion := waitForSentContaining(t, p, "permission task done", 5*time.Second)
	if !strings.Contains(completion, "[Background #1]") || !strings.Contains(completion, "Question: permission task") {
		t.Fatalf("permission completion = %q", completion)
	}
}

// TestBackground_PendingPermissionIsChatScoped is a regression test for the
// /bg permission fallback: a pending permission in one chat must never capture
// ordinary messages or permission callbacks from another chat served by the
// same Engine. The fallback must be limited to permission-shaped input in the
// same base chat.
func TestBackground_PendingPermissionIsChatScoped(t *testing.T) {
	e, ag, p, keyA, sendA := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{
			Type:         EventPermissionRequest,
			RequestID:    "req-chat-a",
			ToolName:     "Bash",
			ToolInput:    "echo hi",
			ToolInputRaw: map[string]any{"command": "echo hi"},
		},
		{Type: EventResult, Content: "A done", Done: true},
	}, 250)
	sendA("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, keyA)
	waitForCondition(t, 3*time.Second, "chat A pending permission", func() bool {
		_, pending := e.lookupPending(e.interactiveKeyForSessionKey(keyA))
		return pending != nil
	})

	const keyB = "test:chat-b:user-b"
	plain := &Message{
		SessionKey: keyB,
		Platform:   p.Name(),
		UserID:     "user-b",
		Content:    "hello from another chat",
		ReplyCtx:   "ctx-b",
	}
	if e.handlePendingPermission(p, plain, plain.Content, e.interactiveKeyForMessage(plain)) {
		t.Fatal("ordinary message from another chat was swallowed by a pending permission")
	}
	for _, text := range p.getSent() {
		if strings.Contains(text, "hello from another chat") && strings.Contains(text, "allow") {
			t.Fatalf("cross-chat message was rewritten as a permission prompt: %q", text)
		}
	}

	// A synthetic permission callback from another chat must not resolve chat A.
	click := &Message{
		SessionKey:           keyB,
		Platform:             p.Name(),
		UserID:               "user-b",
		Content:              "allow",
		IsPermissionResponse: true,
		ReplyCtx:             "ctx-b",
	}
	// The stale-callback guard may drop the click; what matters is that the
	// other chat's pending request is still unresolved.
	_ = e.handlePendingPermission(p, click, click.Content, e.interactiveKeyForMessage(click))
	state, pending := e.lookupPending(e.interactiveKeyForSessionKey(keyA))
	if state == nil || pending == nil {
		t.Fatal("chat A's pending permission was resolved by a callback from chat B")
	}

	// And the original chat can still resolve it.
	if !e.handlePendingPermission(p, &Message{
		SessionKey:           keyA,
		Platform:             p.Name(),
		UserID:               "bg-user",
		Content:              "allow",
		IsPermissionResponse: true,
		ReplyCtx:             "ctx",
	}, "allow", e.interactiveKeyForSessionKey(keyA)) {
		t.Fatal("same-chat permission response was not handled")
	}
	waitForSentContaining(t, p, "A done", 5*time.Second)
}

// TestBackground_OrdinaryTextDoesNotAnswerBackgroundQuestion ensures plain
// text in the foreground lane is not silently consumed as the answer to a
// background lane's AskUserQuestion; the explicit /fg path remains available.
func TestBackground_OrdinaryTextDoesNotAnswerBackgroundQuestion(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{
			Type:      EventUserInputRequest,
			RequestID: "req-ask-isolation",
			Questions: []UserQuestion{{
				Question: "Pick one",
				Options:  []UserQuestionOption{{Label: "One"}, {Label: "Two"}},
			}},
		},
		{Type: EventResult, Content: "background done", Done: true},
	}, 2000)
	send("question task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)
	waitForSentContaining(t, p, "Pick one", 3*time.Second)

	plain := &Message{
		SessionKey: key,
		LaneKey:    LaneKeyForID(key, 2),
		LaneID:     2,
		Platform:   p.Name(),
		UserID:     "bg-user",
		Content:    "ordinary foreground text",
		ReplyCtx:   "ctx",
	}
	if e.handlePendingPermission(p, plain, plain.Content, e.interactiveKeyForMessage(plain)) {
		t.Fatal("ordinary foreground text was consumed as a background AskUserQuestion answer")
	}
	state, _ := e.lookupPending(e.interactiveKeyForSessionKey(key))
	if state == nil {
		t.Fatal("background lane state disappeared")
	}
	state.mu.Lock()
	hasQuestion := state.pendingUserInput != nil
	state.mu.Unlock()
	if !hasQuestion {
		t.Fatal("background AskUserQuestion was resolved by ordinary foreground text")
	}
}

// TestBackground_AskUserQuestionCallbackRoutesToLane verifies that an
// AskUserQuestion option callback (which carries a unique pending id) finds the
// background lane and the completed answer is queued back into that lane.
func TestBackground_AskUserQuestionCallbackRoutesToLane(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{
			Type:      EventUserInputRequest,
			RequestID: "req-ask-bg",
			Questions: []UserQuestion{{
				Question: "Pick one",
				Options:  []UserQuestionOption{{Label: "One"}, {Label: "Two"}},
			}},
		},
		{Type: EventResult, Content: "first background turn", Done: true},
	}, 150)
	send("question task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)
	waitForSentContaining(t, p, "Pick one", 3*time.Second)

	id := pendingAsyncID(t, e, key)
	e.ReceiveMessage(p, &Message{
		SessionKey:         key,
		Platform:           p.Name(),
		UserID:             "bg-user",
		Content:            fmt.Sprintf("askq:%s:0:2", id),
		CardAnswerRendered: true,
		ReplyCtx:           "ctx",
	})

	// The answer is queued back into lane 1 (not the foreground lane); its
	// completion carries the composed answer as the question.
	completion := waitForSentContaining(t, p, "Question: Pick one: Two", 5*time.Second)
	if !strings.Contains(completion, "[Background #1]") {
		t.Fatalf("queued answer completion = %q", completion)
	}
	for _, text := range p.getSent() {
		if strings.Contains(text, e.i18n.T(MsgAskQuestionStale)) {
			t.Fatalf("answer was treated as stale: %q", text)
		}
	}
}

// TestBackground_ForegroundLaneResolver verifies that base-key entry points
// (external send, scheduled work) address the current foreground lane.
func TestBackground_RetryUsesForegroundLane(t *testing.T) {
	background := &retryAgentSession{controllableAgentSession: newControllableSession("s1")}
	e, p, msg, original := newRetryTestEngine(t, background)
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Errorf("stop engine: %v", err)
		}
	})
	_, lane, err := e.sessions.RotateForeground(msg.SessionKey, msg.SessionKey, "next", LaneStatusCompleted, "", "", 3)
	if err != nil {
		t.Fatal(err)
	}
	current := e.sessions.GetOrCreateActive(lane.Key)
	current.SetAgentSessionID("s2", e.agent.Name())
	current.AddHistory("user", "foreground question")
	current.RecordAgentPrompt("foreground question", false)
	foreground := &retryAgentSession{controllableAgentSession: newControllableSession("s2")}
	e.interactiveStates[lane.Key] = &interactiveState{agentSession: foreground, platform: p, replyCtx: msg.ReplyCtx}

	msg.Content = "/retry"
	e.ReceiveMessage(p, msg)
	if got := waitForRetrySent(p); len(got) != 1 || got[0] != "retried answer" {
		t.Fatalf("foreground retry replies = %v", got)
	}
	waitRetrySessionIdle(t, current)
	if calls, prompt := foreground.snapshot(); calls != 1 || !strings.Contains(prompt, "foreground question") {
		t.Fatalf("foreground revert calls = %d, prompt = %q", calls, prompt)
	}
	if calls, _ := background.snapshot(); calls != 0 || len(original.GetHistory(0)) != 2 {
		t.Fatal("foreground retry changed the background conversation")
	}
}

func TestBackground_ForegroundLaneResolver(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 2000)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	want := LaneKeyForID(key, 2)
	if got := e.foregroundLaneKeyForSession(key); got != want {
		t.Fatalf("foregroundLaneKeyForSession(%q) = %q, want %q", key, got, want)
	}
	if got := e.foregroundLaneKeyForSession(want); got != want {
		t.Fatalf("explicit lane key changed: %q -> %q", want, got)
	}
}

// TestBackground_MutesTypingAndDoneReaction verifies that /bg stops an
// already-running typing indicator and never adds the done reaction, so a
// background lane is actually quiet on Telegram/Discord/Feishu-style platforms.
func TestBackground_MutesTypingAndDoneReaction(t *testing.T) {
	p := &typingRecordPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })

	const key = "test:bg-user"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{
			SessionKey: key,
			Platform:   p.Name(),
			UserID:     "bg-user",
			UserName:   "bg-user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
	}

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "quiet done", Done: true}}, 500)
	send("quiet task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, &p.stubPlatformEngine, "[Background #1]", 2*time.Second)
	waitForSentContaining(t, &p.stubPlatformEngine, "quiet done", 5*time.Second)

	starts, stops, done := p.counters()
	if starts < 1 {
		t.Fatalf("typing indicator was never started: starts=%d", starts)
	}
	if stops < 1 {
		t.Fatalf("/bg did not stop the typing indicator: stops=%d", stops)
	}
	if done != 0 {
		t.Fatalf("background completion added a done reaction: done=%d", done)
	}
}

// TestBackground_CompletionFallsBackToReconstructedContext verifies that a
// failed Send with the reply context captured at turn start is retried with a
// context rebuilt from the stable base session key, and that the lane is only
// marked completed when at least one delivery succeeded.
func TestBackground_CompletionFallsBackToReconstructedContext(t *testing.T) {
	p := &reconstructingPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })

	const key = "test:bg-user"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{
			SessionKey: key,
			Platform:   p.Name(),
			UserID:     "bg-user",
			UserName:   "bg-user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
	}

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "fallback done", Done: true}}, 250)
	send("fallback task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, &p.stubPlatformEngine, "[Background #1]", 2*time.Second)

	completion := waitForSentContaining(t, &p.stubPlatformEngine, "fallback done", 5*time.Second)
	if !strings.Contains(completion, "Question: fallback task") {
		t.Fatalf("completion = %q", completion)
	}
	reconstructKey, sends := p.stats()
	if reconstructKey != key {
		t.Fatalf("ReconstructReplyCtx key = %q, want %q", reconstructKey, key)
	}
	if sends < 2 {
		t.Fatalf("expected stale Send + reconstructed Send, got %d", sends)
	}
	lane := e.sessions.LaneByKey(LaneKeyForID(key, 1))
	if lane == nil || lane.Status != LaneStatusCompleted {
		t.Fatalf("lane status = %+v, want completed", lane)
	}
}

// noConcurrencyAgent opts out of concurrent sessions, like reasonix/tmux with
// a shared pane.
type noConcurrencyAgent struct{ *cujAgent }

func (a *noConcurrencyAgent) SupportsConcurrentSessions() bool { return false }

// TestBackground_LiveInteractiveKeyHandlesWorkspacePrefix verifies that lane
// commands find a running state whose interactive key has a /dir or symlink
// workspace prefix.
func TestBackground_LiveInteractiveKeyHandlesWorkspacePrefix(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	laneKey := "test:user#bg-2"
	prefixed := "/tmp/override:" + laneKey
	e.interactiveMu.Lock()
	e.interactiveStates[prefixed] = &interactiveState{}
	e.interactiveMu.Unlock()

	if got := e.liveInteractiveKeyForLane(laneKey); got != prefixed {
		t.Fatalf("liveInteractiveKeyForLane(%q) = %q, want %q", laneKey, got, prefixed)
	}
	if got := e.liveInteractiveKeyForLane("test:user#bg-3"); got != "" {
		t.Fatalf("liveInteractiveKeyForLane(missing) = %q, want empty", got)
	}
}

// TestBackground_EventResultErrorIsFailure covers adapters that report a
// failed turn as EventResult{Done:true, Error:...} instead of EventError.
func TestBackground_EventResultErrorIsFailure(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{{
		Type:    EventResult,
		Content: "partial answer",
		Done:    true,
		Error:   errors.New("gemini turn failed"),
	}}, 200)
	send("failing task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	completion := waitForSentContaining(t, p, "Task failed", 5*time.Second)
	if !strings.Contains(completion, "Question: failing task") {
		t.Fatalf("failure completion = %q", completion)
	}
	if strings.Contains(completion, "Task completed") {
		t.Fatalf("failed turn was labeled as success: %q", completion)
	}
	lane := e.sessions.LaneByKey(LaneKeyForID(key, 1))
	if lane == nil || lane.Status != LaneStatusFailed {
		t.Fatalf("lane status = %+v, want failed", lane)
	}
}

// TestBackground_AgentWithoutConcurrencyRejected verifies the extension
// contract: an agent that cannot keep two independent sessions refuses /bg
// instead of corrupting the running task.
func TestBackground_AgentWithoutConcurrencyRejected(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	ag := &noConcurrencyAgent{cujAgent: &cujAgent{}}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })

	const key = "test:bg-user"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{
			SessionKey: key,
			Platform:   p.Name(),
			UserID:     "bg-user",
			UserName:   "bg-user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
	}

	setNextSessionEvents(ag.cujAgent, []Event{{Type: EventResult, Content: "done", Done: true}}, 500)
	send("task")
	waitForAgentSessionCount(t, ag.cujAgent, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")

	waitForSentContaining(t, p, e.i18n.T(MsgBgAgentNoConcurrency), 2*time.Second)
	if n := e.sessions.LaneCount(key); n != 0 {
		t.Fatalf("rejected /bg created %d lanes", n)
	}
}

// TestBackground_CleanupMarksRunningLaneInterrupted covers the abnormal
// teardown path: a turn that dies without EventResult must not leave the lane
// consuming a max_tasks slot forever.
func TestBackground_CleanupMarksRunningLaneInterrupted(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "never", Done: true}}, 5000)
	send("long task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	laneKey := LaneKeyForID(key, 1)
	e.cleanupInteractiveState(e.interactiveKeyForSessionKey(laneKey))
	waitForCondition(t, 3*time.Second, "lane interrupted", func() bool {
		lane := e.sessions.LaneByKey(laneKey)
		return lane != nil && lane.Status == LaneStatusInterrupted
	})
}

// TestBackground_WebhookPromptTargetsForegroundLane verifies that an external
// webhook prompt uses the chat's current foreground lane instead of the
// backgrounded lane 1 bucket.
func TestBackground_WebhookPromptTargetsForegroundLane(t *testing.T) {
	p := &stubProactiveSendPlatform{
		stubMediaPlatform: stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
	}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })

	const key = "test:bg-user"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{
			SessionKey: key,
			Platform:   p.Name(),
			UserID:     "bg-user",
			UserName:   "bg-user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
	}

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "background done", Done: true}}, 2000)
	send("background task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, &p.stubPlatformEngine, "[Background #1]", 2*time.Second)

	ws := &WebhookServer{}
	ws.executePrompt(e, key, "webhook prompt", true, "test-event")

	lane2Key := LaneKeyForID(key, 2)
	lane2 := e.sessions.GetOrCreateActive(lane2Key)
	if !sessionHistoryContains(lane2, "webhook prompt") {
		t.Fatalf("webhook prompt was not executed in the foreground lane %q", lane2Key)
	}
	lane1 := e.sessions.GetOrCreateActive(key)
	if sessionHistoryContains(lane1, "webhook prompt") {
		t.Fatal("webhook prompt leaked into the backgrounded lane 1")
	}
}

func sessionHistoryContains(s *Session, want string) bool {
	if s == nil {
		return false
	}
	for _, entry := range s.GetHistory(0) {
		if strings.Contains(entry.Content, want) {
			return true
		}
	}
	return false
}

// TestBackground_AllowCommandAnswersPendingPermission covers the explicit
// /bg allow <n> path used when several lanes are waiting (or the user prefers
// not to switch the foreground).
func TestBackground_AllowCommandAnswersPendingPermission(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{
		{
			Type:         EventPermissionRequest,
			RequestID:    "req-bg-allow",
			ToolName:     "Bash",
			ToolInput:    "echo hi",
			ToolInputRaw: map[string]any{"command": "echo hi"},
		},
		{Type: EventResult, Content: "allow task done", Done: true},
	}, 250)
	send("allow task")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)
	waitForSentContaining(t, p, "needs permission", 3*time.Second)

	send("/bg allow 1")
	waitForSentContaining(t, p, "Allowed for background task #1", 2*time.Second)
	completion := waitForSentContaining(t, p, "allow task done", 5*time.Second)
	if !strings.Contains(completion, "Question: allow task") {
		t.Fatalf("allow completion = %q", completion)
	}
}

// TestBackground_QueuedMessagesStayWithTask verifies that messages queued
// before /bg drain quietly with the background task, each with its own
// question in the completion notice.
func TestBackground_QueuedMessagesStayWithTask(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 400)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)

	send("follow-up A")
	waitForSentContaining(t, p, e.i18n.T(MsgMessageQueued), 2*time.Second)

	send("/bg")
	ack := waitForSentContaining(t, p, "[Background #1]", 2*time.Second)
	if !strings.Contains(ack, "queued message") {
		t.Fatalf("/bg ack should mention retained queued messages: %q", ack)
	}

	waitForSentContaining(t, p, "A done", 5*time.Second)
	queuedCompletion := waitForSentContaining(t, p, "Question: follow-up A", 5*time.Second)
	if !strings.Contains(queuedCompletion, "[Background #1]") {
		t.Fatalf("queued turn completion = %q", queuedCompletion)
	}
}

// TestBackground_CompletionUsesSend verifies the delivery path used by WeCom:
// background completions are proactive chat sends, never Reply (WS req_id may
// have expired by the time a long task finishes).
func TestBackground_CompletionUsesSend(t *testing.T) {
	p := &sendReplyRecordPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	ag := &cujAgent{}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	e.SetBackgroundConfig(true, 3)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:bg-send"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "u", Content: content, ReplyCtx: "ctx"})
	}

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 200)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, &p.stubPlatformEngine, "[Background #1]", 2*time.Second)

	p.resetCounters()
	waitForSentContaining(t, &p.stubPlatformEngine, "A done", 5*time.Second)
	replies, sends := p.counters()
	if sends == 0 {
		t.Fatal("background completion did not use Send")
	}
	if replies != 0 {
		t.Fatalf("background completion used Reply %d time(s); must use Send", replies)
	}
}

// TestBackground_StopThenForegroundResumes covers /bg stop and the preserved
// session/agent id used by /fg.
func TestBackground_StopThenForegroundResumes(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 500)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	// Background the next foreground lane again so lane 1 stays background
	// while we stop it.
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "B done", Done: true}}, 2000)
	send("task B")
	waitForAgentSessionCount(t, ag, 2)
	waitForLaneBusy(t, e, LaneKeyForID(key, 2))

	send("/bg stop 1")
	waitForSentContaining(t, p, "Background task #1 stopped", 2*time.Second)

	send("/fg 1")
	waitForSentContaining(t, p, "Switched to task #1", 2*time.Second)
}
