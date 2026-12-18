package core

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// CUJ: the agent asks a question with a dialog timeout, then stops waiting
// for it without an answer. pi resolves its ask-user dialogs locally when the
// tool's timeout elapses and emits no cancellation notice, so cc-connect arms
// a timer with the timeout pi reported and retires the question at the same
// moment: the turn's event loop (blocked on <-pending.Resolved) unblocks and
// the user gets a visible notice. A later button click must fall into the
// stale path with a visible notice instead of being silently swallowed
// (before the fix the click was answered into a request the agent had
// already dropped, so nothing happened at all).
func TestCUJ_AbandonedAskQuestionExpires(t *testing.T) {
	e, p, sess, key, done := newAskExpireEnv(t)

	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-q"`,
		ToolName:     "AskUserQuestion",
		ToolInput:    `{"questions":[{"id":"database","question":"Which database?"}]}`,
		ToolInputRaw: map[string]any{"timeout_ms": 50.0},
		Questions:    testQuestions(),
	}
	waitForCardCount(t, &p.stubCardPlatform, 1)

	// The agent-side dialog timeout elapses with no user answer: the engine
	// must retire the question on its own and tell the user.
	waitForSentTextContaining(t, &p.stubPlatformEngine, "expired")

	// The turn must keep flowing after the abandonment: EventResult finishes
	// it (before the fix the loop stayed blocked forever here).
	finishAskExpireTurn(t, sess, done)

	// A late click on the now-dead card must NOT reach the agent; it is
	// dropped with a visible stale notice.
	if !e.handlePendingPermission(p, &Message{
		SessionKey: key,
		UserID:     "user1",
		Content:    "askq:0:1",
		ReplyCtx:   "ctx",
	}, "askq:0:1", key) {
		t.Fatal("late click on expired question was not handled by the stale path")
	}
	waitForSentTextContaining(t, &p.stubPlatformEngine, "no longer active")
}

// No timeout reported by the agent (e.g. a dialog that waits indefinitely):
// no expiry is armed, the question stays live and an answer still works.
func TestAskQuestionWithoutTimeoutNeverExpires(t *testing.T) {
	e, p, sess, key, done := newAskExpireEnv(t)

	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-q"`,
		ToolName:     "AskUserQuestion",
		ToolInput:    `{"questions":[{"id":"database","question":"Which database?"}]}`,
		ToolInputRaw: map[string]any{},
		Questions:    testQuestions(),
	}
	waitForCardCount(t, &p.stubCardPlatform, 1)

	// Well past any stray default timer, the question must still be live.
	time.Sleep(200 * time.Millisecond)
	for _, s := range p.getSent() {
		if strings.Contains(s, "expired") {
			t.Fatalf("question without a timeout expired anyway: %q", s)
		}
	}

	if !e.handlePendingPermission(p, &Message{
		SessionKey: key,
		UserID:     "user1",
		Content:    "askq:0:2",
		ReplyCtx:   "ctx",
	}, "askq:0:2", key) {
		t.Fatal("expected the still-live question to accept the answer")
	}

	finishAskExpireTurn(t, sess, done)
}

// The expiry timer must not clobber a newer question that reused the pending
// slot after the old one was answered (the timer's fire callback checks the
// pending identity).
func TestExpiredTimerDoesNotClobberNewerQuestion(t *testing.T) {
	e, p, sess, key, done := newAskExpireEnv(t)

	// First question with a short timeout, answered before it fires.
	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-q1"`,
		ToolName:     "AskUserQuestion",
		ToolInput:    `{"questions":[{"id":"database","question":"Which database?"}]}`,
		ToolInputRaw: map[string]any{"timeout_ms": 50.0},
		Questions:    testQuestions(),
	}
	waitForCardCount(t, &p.stubCardPlatform, 1)
	if !e.handlePendingPermission(p, &Message{
		SessionKey: key,
		UserID:     "user1",
		Content:    "askq:0:1",
		ReplyCtx:   "ctx",
	}, "askq:0:1", key) {
		t.Fatal("expected first question to accept the answer")
	}

	// Second question with a long timeout reuses the pending slot.
	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-q2"`,
		ToolName:     "AskUserQuestion",
		ToolInput:    `{"questions":[{"id":"database","question":"Which database?"}]}`,
		ToolInputRaw: map[string]any{"timeout_ms": 30 * 60 * 1000.0},
		Questions:    testQuestions(),
	}
	waitForCardCount(t, &p.stubCardPlatform, 2)

	// The first timer fires while the second question is pending — it must
	// not retire the newer question.
	time.Sleep(300 * time.Millisecond)
	for _, s := range p.getSent() {
		if strings.Contains(s, "expired") {
			t.Fatalf("stale timer expired the newer question: %q", s)
		}
	}
	if !e.handlePendingPermission(p, &Message{
		SessionKey: key,
		UserID:     "user1",
		Content:    "askq:0:3",
		ReplyCtx:   "ctx",
	}, "askq:0:3", key) {
		t.Fatal("expected second question to accept the answer after the stale timer fired")
	}

	finishAskExpireTurn(t, sess, done)
}

// The normal answer flow is untouched by the expiry machinery: once the
// question is answered, the timer is stopped and no expiry notice appears.
func TestAnsweredQuestionNotExpiredAfterwards(t *testing.T) {
	e, p, sess, key, done := newAskExpireEnv(t)

	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-q"`,
		ToolName:     "AskUserQuestion",
		ToolInput:    `{"questions":[{"id":"database","question":"Which database?"}]}`,
		ToolInputRaw: map[string]any{"timeout_ms": 60 * 1000.0},
		Questions:    testQuestions(),
	}
	waitForCardCount(t, &p.stubCardPlatform, 1)

	if !e.handlePendingPermission(p, &Message{
		SessionKey: key,
		UserID:     "user1",
		Content:    "askq:0:1",
		ReplyCtx:   "ctx",
	}, "askq:0:1", key) {
		t.Fatal("expected the question to accept the answer")
	}

	time.Sleep(150 * time.Millisecond)
	for _, s := range p.getSent() {
		if strings.Contains(s, "expired") {
			t.Fatalf("answered question was expired afterwards: %q", s)
		}
	}

	finishAskExpireTurn(t, sess, done)
}

// newAskExpireEnv wires the rich-card ask-question harness: a blocking agent
// session inside a running processInteractiveEvents loop, ready to receive
// EventPermissionRequest events on sess.events.
func newAskExpireEnv(t *testing.T) (*Engine, *stubAskQuestionRichCardPlatform, *blockingSendAgentSession, string, chan struct{}) {
	t.Helper()
	p := &stubAskQuestionRichCardPlatform{
		stubCardPlatform: stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}},
	}
	sess := newBlockingSendSession("askq-expire")
	e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(DisplayCfg{
		Mode:             "full",
		CardMode:         "rich",
		ThinkingMessages: true,
		ThinkingMaxLen:   defaultThinkingMaxLen,
		ToolMaxLen:       defaultToolMaxLen,
		ToolMessages:     true,
	})

	key := "test:chat:user1"
	session := e.sessions.GetOrCreateActive(key)
	state := &interactiveState{
		agentSession: sess,
		platform:     p,
		replyCtx:     "ctx",
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- sess.Send("prompt", "", nil, nil)
	}()

	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m-askq-expire", time.Now(), nil, sendDone, nil, 0)
		close(done)
	}()

	select {
	case <-sess.sendStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Send did not reach blocking wait")
	}
	return e, p, sess, key, done
}

// finishAskExpireTurn lets the blocking Send return and waits for the event
// loop to wind down after the turn's EventResult.
func finishAskExpireTurn(t *testing.T, sess *blockingSendAgentSession, done chan struct{}) {
	t.Helper()
	close(sess.unblock)
	sess.events <- Event{Type: EventResult, Content: "ok", Done: true}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("processInteractiveEvents did not complete")
	}
}

// waitForCardCount waits until at least n cards have been sent and returns
// the last one.
func waitForCardCount(t *testing.T, p *stubCardPlatform, n int) *Card {
	t.Helper()
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			p.mu.Lock()
			count := len(p.sentCards)
			p.mu.Unlock()
			t.Fatalf("timed out waiting for %d sent cards, have %d", n, count)
		case <-ticker.C:
			p.mu.Lock()
			count := len(p.sentCards)
			var card *Card
			if count >= n {
				card = p.sentCards[count-1]
			}
			p.mu.Unlock()
			if card != nil {
				return card
			}
		}
	}
}

// waitForSentTextContaining waits until some sent text contains substr and
// returns it.
func waitForSentTextContaining(t *testing.T, p *stubPlatformEngine, substr string) string {
	t.Helper()
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for text containing %q, sent=%#v", substr, p.getSent())
		case <-ticker.C:
			for _, s := range p.getSent() {
				if strings.Contains(s, substr) {
					return s
				}
			}
		}
	}
}

// recordingExpireSession wraps the blocking session and records
// RespondPermission calls, so tests can assert the agent was actually told
// that its dialog was retired.
type recordingExpireSession struct {
	*blockingSendAgentSession
	mu         sync.Mutex
	rpCalls    int
	rpLastID   string
	rpBehavior string
}

func (s *recordingExpireSession) RespondPermission(id string, r PermissionResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rpCalls++
	s.rpLastID = id
	s.rpBehavior = r.Behavior
	return nil
}

func (s *recordingExpireSession) respondCalls() (int, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rpCalls, s.rpLastID, s.rpBehavior
}

// CUJ: the agent shows a confirm prompt (extension_confirm) with a dialog
// timeout, then stops waiting for it. The engine must retire the pending,
// tell the user AND tell the agent (a cancelled/deny response, which resolves
// pi's still-pending dialog if our timer wins the clock-skew race), and the
// turn must keep flowing. Before the confirm/input coverage this forwarded
// timeout was inert on this path: the event loop stayed blocked on
// <-pending.Resolved forever.
func TestCUJ_AbandonedConfirmExpires(t *testing.T) {
	e, p, sess, key, done := newAskExpireEnv(t)

	rec := &recordingExpireSession{blockingSendAgentSession: sess}
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	state.mu.Lock()
	state.agentSession = rec
	state.mu.Unlock()

	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-confirm"`,
		ToolName:     "extension_confirm",
		ToolInput:    `{"title":"Run command?","message":"deploy --force"}`,
		ToolInputRaw: map[string]any{"timeout_ms": 50.0, "method": "confirm"},
	}

	// The user is told the dialog died.
	waitForSentTextContaining(t, &p.stubPlatformEngine, "expired")

	// The agent is told too, with a deny (cancelled) response.
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		calls, id, behavior := rec.respondCalls()
		if calls == 1 {
			if id != `"req-confirm"` {
				t.Fatalf("RespondPermission id = %q, want %q", id, `"req-confirm"`)
			}
			if behavior != "deny" {
				t.Fatalf("RespondPermission behavior = %q, want deny (cancelled)", behavior)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("agent was never told about the abandoned confirm: calls=%d", calls)
		case <-ticker.C:
		}
	}

	// The turn keeps flowing after the abandonment.
	finishAskExpireTurn(t, sess, done)
}

// Same contract for free-form inputs (extension_input): the forwarded
// timeout_ms must unblock the turn instead of being silently ignored.
func TestCUJ_AbandonedInputExpires(t *testing.T) {
	e, p, sess, key, done := newAskExpireEnv(t)

	rec := &recordingExpireSession{blockingSendAgentSession: sess}
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	state.mu.Lock()
	state.agentSession = rec
	state.mu.Unlock()

	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"req-input"`,
		ToolName:     "extension_input",
		ToolInput:    `{"title":"Project name?","placeholder":"my-app"}`,
		ToolInputRaw: map[string]any{"timeout_ms": 50.0, "method": "input"},
	}

	waitForSentTextContaining(t, &p.stubPlatformEngine, "expired")

	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		calls, id, behavior := rec.respondCalls()
		if calls == 1 {
			if id != `"req-input"` || behavior != "deny" {
				t.Fatalf("RespondPermission = (%q, %q), want (%q, deny)", id, behavior, `"req-input"`)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("agent was never told about the abandoned input: calls=%d", calls)
		case <-ticker.C:
		}
	}

	finishAskExpireTurn(t, sess, done)
}
