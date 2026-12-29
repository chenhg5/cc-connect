package core

import (
	"strings"
	"testing"
	"time"
)

func TestBackgroundPermission_ForegroundWordsCannotApprove(t *testing.T) {
	const key = "test:chat"
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	s := newReviewRecordingSession("bg")
	waiting := &interactiveState{baseSessionKey: key, agentSession: s, platform: p}
	waiting.setBackgroundState(true, 1)
	e.interactiveStates[key] = waiting
	for _, words := range []string{"好的", "ok continue", "no thanks", "allow all", "允许", "deny"} {
		waiting.pending = &pendingPermission{ActorID: "u", RequestID: "tool", Resolved: make(chan struct{})}
		msg := &Message{SessionKey: key, LaneKey: LaneKeyForID(key, 2), UserID: "u"}
		if e.handlePendingPermission(p, msg, words, msg.LaneKey) {
			t.Errorf("foreground message %q was consumed by an unrelated pending request", words)
		}
	}
	if got := s.responded(); len(got) != 0 || waiting.approveAll {
		t.Fatalf("foreground conversation changed background permissions: %v", got)
	}
}

func TestBackgroundPermission_QuestionCardsRouteByPrompt(t *testing.T) {
	const key = "test:chat"
	p := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	state := func(id string) *interactiveState {
		return &interactiveState{baseSessionKey: key, platform: p, agentSession: &recordingAgentSession{},
			pending: &pendingPermission{RequestID: "agent-local-id", ActorID: "u", CallbackID: id,
				Questions: testMultiQuestions(), Resolved: make(chan struct{})}}
	}
	fg, bg := state("fg"), state("bg")
	bg.setBackgroundState(true, 2)
	e.interactiveStates[key] = fg
	e.interactiveStates[LaneKeyForID(key, 2)] = bg
	click := func(actor, action string) {
		t.Helper()
		msg := &Message{SessionKey: key, UserID: actor, Content: action, ReplyCtx: "ctx"}
		if _, handled := e.handleAsyncUserInput(p, msg, action, key, e.sessions); !handled {
			if !e.handlePendingPermission(p, msg, action, key) {
				t.Fatalf("callback %q was forwarded as ordinary text", action)
			}
		}
	}
	click("u", "askq:0:1") // old card is ambiguous
	click("u", "askq:s.stale:0:1")
	click("other", "askq:s.bg:0:1")
	if fg.pending.CurrentQuestion != 0 || bg.pending.CurrentQuestion != 0 {
		t.Fatal("unbound, stale or unauthorized click advanced a question")
	}
	click("u", "askq:s.bg:0:2")
	if fg.pending.CurrentQuestion != 0 || bg.pending.CurrentQuestion != 1 {
		t.Fatal("the background question alone must advance")
	}
	if !strings.Contains(p.buttonContent, "#2") || len(p.buttonRows) == 0 || p.buttonRows[0][0].Data != "askq:s.bg:1:1" {
		t.Fatalf("next question lost its lane label or binding: %q %#v", p.buttonContent, p.buttonRows)
	}
	if e.askQuestionCallbackLive(key, "askq:s.bg:0:1") || !e.askQuestionCallbackLive(key, "askq:s.bg:1:1") {
		t.Fatal("platform liveness check disagrees with the requested question")
	}
	click("u", "askq:s.bg:1:1")
	if bg.pending != nil || fg.pending == nil || e.askQuestionCallbackLive(key, "askq:s.bg:1:1") {
		t.Fatal("wrong question was resolved or completed card stayed live")
	}
	answers := bg.agentSession.(*recordingAgentSession).lastResult.UpdatedInput["answers"].(map[string]any)
	if answers["Which database?"] != "SQLite" || answers["Which framework?"] != "Gin" {
		t.Fatalf("wrong answers: %v", answers)
	}
}

func TestBackgroundPermission_AsyncQuestionIsChatScoped(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	s := &asyncInputSession{active: true}
	st := &interactiveState{baseSessionKey: "test:one", laneKey: "test:one", currentActorID: "u", platform: p, agentSession: s}
	e.interactiveStates[st.laneKey] = st
	e.showAsyncUserInput(st, p, "ctx", Event{RequestID: "q1", Questions: testQuestions()})
	button := "askq:" + pendingAsyncID(t, e, st.laneKey) + ":0:2"
	msg := &Message{SessionKey: "test:two", UserID: "u"}
	if _, handled := e.handleAsyncUserInput(p, msg, button, msg.SessionKey, e.sessions); !handled || len(s.steered) != 0 || st.pendingUserInput == nil {
		t.Fatal("a click in another chat answered the prompt")
	}
	if e.askQuestionCallbackLive(msg.SessionKey, button) {
		t.Fatal("an unrelated chat can render this answer as accepted")
	}
	// A local request ID may occur in many live agent processes.
	other := &interactiveState{baseSessionKey: st.baseSessionKey, laneKey: LaneKeyForID(st.laneKey, 2), currentActorID: "u", platform: p, agentSession: s}
	e.interactiveStates[other.laneKey] = other
	e.showAsyncUserInput(other, p, "ctx", Event{RequestID: "q1", Questions: testQuestions()})
	if !e.askQuestionCallbackLive(st.baseSessionKey, button) {
		t.Fatal("agent-local request ID collision made the original button unusable")
	}
	msg = &Message{SessionKey: st.baseSessionKey, LaneKey: other.laneKey, UserID: "u"}
	e.handleAsyncUserInput(p, msg, button, other.laneKey, e.sessions)
	if len(s.steered) != 1 || other.pendingUserInput == nil || st.pendingUserInput != nil || e.askQuestionCallbackLive(st.baseSessionKey, button) {
		t.Fatal("callback did not resolve exactly its own pending question")
	}
}

func TestBackgroundPermission_LateAnswerCanRetryAfterLimit(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 1)
	s := &asyncInputSession{events: make(chan Event, 8)}
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID(s.CurrentSessionID(), e.agent.Name())
	_, b, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "A", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	st := &interactiveState{baseSessionKey: key, laneKey: key, currentActorID: "bg-user", platform: p, agentSession: s, busySession: session}
	st.setBackgroundState(true, 1)
	e.interactiveStates[key] = st
	e.showAsyncUserInput(st, p, "ctx", Event{RequestID: "q1", Questions: testQuestions()})
	button := "askq:" + pendingAsyncID(t, e, key) + ":0:2"
	e.sessions.SetLaneStatus(key, LaneStatusCompleted, "")
	if _, _, err := e.sessions.RotateForeground(key, b.Key, "default", LaneStatusRunning, "B", "", 1); err != nil {
		t.Fatal(err)
	}

	send(button)
	waitForSentContaining(t, p, "limit reached", time.Second)
	if !e.askQuestionCallbackLive(key, button) || e.sessions.LaneByID(key, 1).Status.Active() {
		t.Fatal("limit rejection consumed the answer or started an extra turn")
	}
	e.sessions.SetLaneStatus(b.Key, LaneStatusCompleted, "")
	// The button has already passed the inbound limiter. Feeding the answer
	// back into the chat as a second inbound message would lose it.
	e.SetRateLimitCfg(RateLimitCfg{MaxMessages: 1, Window: time.Hour})
	send(button)
	if reviewCountSent(p, e.i18n.T(MsgRateLimited)) != 0 {
		t.Fatal("one async answer charged twice")
	}
	waitAsyncInput(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.sent) == 1 && s.sent[0] == "Which database?: SQLite"
	})
	s.events <- Event{Type: EventResult, Content: "choice accepted", Done: true}
	waitForSentContaining(t, p, "choice accepted", time.Second)
	waitAsyncInput(t, func() bool { return !session.Busy() })
	if e.askQuestionCallbackLive(key, button) || e.sessions.activeBackground(key) != 0 {
		t.Fatal("completed answer left its callback or quota reservation active")
	}
}

func TestBackgroundPermission_DeadlineInvalidatesApproval(t *testing.T) {
	const key = "test:deadline"
	p := &stubPlatformEngine{n: "test"}
	s := newReviewRecordingSession("blocked")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetMaxTurnTime(200 * time.Millisecond)
	session := e.sessions.GetOrCreateActive(key)
	if _, _, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "task", "", 1); err != nil {
		t.Fatal(err)
	}
	state := &interactiveState{baseSessionKey: key, laneKey: key, currentActorID: "u", platform: p, agentSession: s}
	state.setBackgroundState(true, 1)
	e.interactiveStates[key] = state
	s.events <- Event{Type: EventPermissionRequest, RequestID: "req", ToolName: "Bash"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.processInteractiveEvents(state, session, e.sessions, key, "", time.Now(), nil, nil, "ctx", 0)
	}()
	waitForSentContaining(t, p, "needs permission", time.Second)
	_, pending := e.lookupPending(key)
	if pending == nil {
		t.Fatal("permission must be pending before timeout")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waiting for approval defeated the configured turn deadline")
	}
	if l := e.sessions.LaneByID(key, 1); l == nil || l.Status != LaneStatusFailed || s.Alive() {
		t.Fatalf("deadline left the task running: %+v", l)
	}
	data := "perm:" + pending.CallbackID + ":allow"
	e.handlePendingPermission(p, &Message{SessionKey: key, UserID: "u", IsPermissionResponse: true}, data, key)
	if len(s.responded()) != 0 || reviewCountSent(p, "[Background #1]") != 1 {
		t.Fatalf("unexpected permission response or repeated notification: %v %v", s.responded(), p.getSent())
	}
}

type scopedInlinePlatform struct{ stubInlineButtonPlatform }

func (*scopedInlinePlatform) SupportsScopedPermissionButtons() bool { return true }

func TestBackgroundPermission_InlineRequestBinding(t *testing.T) {
	p := &scopedInlinePlatform{}
	e := newTestEngine()
	e.sendPermissionPrompt(p, "ctx", "prompt", "tool", "input", "request")
	if got := p.buttonRows[0][0].Data; got != "perm:request:allow" {
		t.Fatalf("inline permission button = %q", got)
	}
}
