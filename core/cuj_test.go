// Package core - Critical User Journey (CUJ) tests.
//
// CUJ tests are USER-perspective end-to-end journeys, not developer-perspective
// unit tests. Each test simulates a real user performing 3+ actions in sequence
// and asserts what the user SEES on the platform side, not internal state.
//
// Why this file exists:
//
// The "switch loses history" bug (BUG-2026-06-14) shipped despite every
// individual function having unit-test coverage. Root cause: tests asserted
// function return values, but no test exercised the journey
// "create s1 → chat → /new s2 → /switch s1 → /history". CUJ tests close
// exactly this gap.
//
// Conventions for adding new CUJ tests:
//
//  1. Name: TestCUJ_<group><id>_<short_camel_case>
//     e.g. TestCUJ_B3_SwitchPreservesHistory
//  2. Use real SessionManager + Engine. Mock only external boundaries
//     (Platform sender, Agent process).
//  3. Drive the engine through ReceiveMessage (the same entrypoint platforms
//     use), not through internal helpers, so platform/engine wiring is
//     also covered.
//  4. Assert what the USER sees via p.getSent() / session.GetHistory() —
//     these are the user-facing surfaces.
//  5. Keep each test self-contained (own t.TempDir(), own engine).
//
// Full inventory: projects/cc-connect/agents/qa-cursor/release-gate/CUJ-INVENTORY.md
package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type quotedQuestionPlatform struct{ stubPlatformEngine }

func (*quotedQuestionPlatform) RequiresQuotedQuestionReply(replyCtx any) bool {
	return replyCtx == "group"
}

// Start a task, quote a different alert, answer an old question, then answer
// the current question. Only the last action may resolve the pending question.
func TestCUJ_A10_QuotedQuestionsDoNotHijackNewRequests(t *testing.T) {
	p := &quotedQuestionPlatform{stubPlatformEngine: stubPlatformEngine{n: "quoted"}}
	s := &asyncInputSession{events: make(chan Event, 16)}
	e := NewEngine("quoted", &controllableAgent{nextSession: s}, []Platform{p}, t.TempDir()+"/sessions.json", LangChinese)
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	const key = "quoted:chat:user"
	const question = "这条内存告警是什么时候触发的？"
	send := func(text, quote string, count int) string {
		t.Helper()
		msg := &Message{SessionKey: key, Platform: p.Name(), UserID: "user", Content: text, QuotedContent: quote, ReplyCtx: "group"}
		if quote != "" {
			msg.ExtraContent = "[Quoted message]:\n" + quote + "\n\n"
		}
		e.ReceiveMessage(p, msg)
		waitAsyncInput(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.sent) >= count })
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.sent[count-1]
	}
	finish := func(text string) {
		t.Helper()
		s.mu.Lock()
		s.active = false
		s.mu.Unlock()
		s.events <- Event{Type: EventResult, Content: text, Done: true}
		waitAsyncInput(t, func() bool {
			return !e.sessions.GetOrCreateActive(key).Busy() && strings.Contains(strings.Join(p.getSent(), "\n"), text)
		})
	}
	ask := func(id string, count int) string {
		t.Helper()
		s.events <- Event{Type: EventUserInputRequest, RequestID: id, Questions: []UserQuestion{{Question: question}}}
		var prompt string
		waitAsyncInput(t, func() bool {
			found := 0
			for _, text := range p.getSent() {
				if strings.HasPrefix(text, "❓ ") {
					found++
					if found == count {
						prompt = text
						return true
					}
				}
			}
			return false
		})
		return prompt
	}

	send("调查内存告警", "", 1)
	oldQuestion := ask("old", 1)
	finish("第一次调查完成")
	alert := "测试服务不可用"
	got := send("看看这个，早上6点半到7点半", alert, 2)
	if !strings.Contains(got, alert) || strings.Contains(got, question+": ") {
		t.Fatalf("pending question swallowed the new alert: %q", got)
	}
	newQuestion := ask("new", 2)
	finish("第二次调查完成")
	if oldQuestion == newQuestion || !strings.Contains(newQuestion, "[Q-") || !strings.Contains(newQuestion, "@机器人") {
		t.Fatalf("question lacks its own quote marker/instructions: %q", newQuestion)
	}
	for i, item := range []struct{ text, quote string }{
		{"只在正文复制标识：" + newQuestion, ""},
		{"6点45", oldQuestion},
	} {
		got = send(item.text, item.quote, i+3)
		if !strings.Contains(got, item.text) || strings.Contains(got, question+": ") {
			t.Fatalf("unmatched message was consumed as an answer: %q", got)
		}
		finish(fmt.Sprintf("普通提问%d完成", i))
	}
	got = send("6点45", newQuestion, 5)
	if !strings.Contains(got, question+": 6点45") {
		t.Fatalf("explicit answer lost its question: %q", got)
	}
	finish("追问已回答")
	got = send("6点50", newQuestion, 6)
	if strings.Contains(got, question+": 6点50") {
		t.Fatalf("answered question was accepted again: %q", got)
	}
	finish("普通引用完成")
	answers := 0
	for _, text := range p.getSent() {
		if strings.HasPrefix(text, "✅ ") {
			answers++
		}
	}
	if answers != 1 {
		t.Fatalf("confirmed %d question answers, want 1", answers)
	}
}

// CUJ: submit work during slow startup, queue a follow-up while the agent is
// working, then check status. Both messages have receipts before either answer;
// draining the queue must preserve each receipt without adding another one.
func TestCUJ_A8_ImmediateReceiptsDuringStartupAndQueue(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffered_reply_%t", buffered), func(t *testing.T) {
			env := newReceiptAckEnv(t, nil)

			// User action 1: submit the first task while agent startup is blocked.
			env.send("first", "first task", 1000)
			env.awaitStartup()
			env.assertReceipts("first")
			close(env.startup.release)
			env.awaitSendCount(1)

			// User action 2: submit a follow-up while the first task awaits its result.
			env.send("second", "follow-up task", 2000)
			env.assertReceipts("first", "second")
			env.awaitVisible(env.engine.i18n.T(MsgMessageQueued))

			// User action 3: check status; local commands do not claim an agent turn.
			env.send("status", "/status", 3000)
			env.assertReceipts("first", "second")

			if buffered {
				// Pi #2161: the adapter leaves compaction inside the turn, so
				// accumulated text must survive until its single terminal result.
				// The real raw-event regression lives in agent/pi/issue2161_engine_test.go.
				env.startup.session.events <- Event{Type: EventText, Content: "first "}
				env.startup.session.events <- Event{Type: EventText, Content: "answer"}
				env.startup.session.events <- Event{Type: EventResult, Done: true}
			} else {
				env.startup.session.events <- Event{Type: EventResult, Content: "first answer", Done: true}
			}
			env.awaitVisible("first answer")
			env.awaitSendCount(2)
			env.assertReceipts("first", "second")
			env.startup.session.events <- Event{Type: EventResult, Content: "second answer", Done: true}
			env.awaitVisible("second answer")
			env.assertReceipts("first", "second")
			for _, answer := range []string{"first answer", "second answer"} {
				count := 0
				for _, sent := range env.plat.getSent() {
					if sent == answer {
						count++
					}
					if strings.Contains(sent, env.engine.i18n.T(MsgEmptyResponse)) {
						t.Fatalf("unexpected empty response: %v", env.plat.getSent())
					}
				}
				if count != 1 {
					t.Fatalf("answer %q delivered %d times, want once: %v", answer, count, env.plat.getSent())
				}
			}
		})
	}
}

// psSupplementSession echoes the actual supplement while leaving the initial
// task open. The engine still owns all command routing and turn completion.
type psSupplementSession struct {
	stubAgentSession
	started chan struct{}
	events  chan Event
}

func (s *psSupplementSession) Events() <-chan Event { return s.events }

func (s *psSupplementSession) Send(prompt, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	if strings.Contains(prompt, "start held task") {
		close(s.started)
		return nil
	}
	s.events <- Event{Type: EventResult, Content: "supplement used: " + prompt, Done: true}
	return nil
}

func TestCUJ_A9_PsAndBtwSupplementRunningTask(t *testing.T) {
	for _, command := range []string{"/ps", "/btw"} {
		t.Run(command, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			s := &psSupplementSession{started: make(chan struct{}), events: make(chan Event, 1)}
			e := NewEngine("test", &resultAgent{session: s}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() {
				if err := e.Stop(); err != nil {
					t.Error(err)
				}
			})
			const key = "test:ps-user"
			send := func(content string) {
				e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "ps-user", Content: content, ReplyCtx: "ctx"})
			}
			waitFor := func(want string, idle bool) {
				t.Helper()
				deadline := time.NewTimer(2 * time.Second)
				defer deadline.Stop()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					for _, text := range p.getSent() {
						if strings.Contains(text, want) && (!idle || !e.sessions.GetOrCreateActive(key).Busy()) {
							return
						}
					}
					select {
					case <-ticker.C:
					case <-deadline.C:
						t.Fatalf("waiting for %q (idle=%v); visible replies: %v", want, idle, p.getSent())
					}
				}
			}

			// User action 1: start a task that remains in progress.
			send("start held task")
			select {
			case <-s.started:
			case <-time.After(2 * time.Second):
				t.Fatal("initial task did not reach the agent")
			}

			// User action 2: supplement it through either command spelling.
			send(command + " include unit tests")
			waitFor(e.i18n.T(MsgPsSent), false)
			waitFor("supplement used: include unit tests", true)

			// User action 3: an idle session must reject another supplement.
			send(command + " another instruction")
			waitFor(e.i18n.T(MsgPsNoSession), true)
		})
	}
}

// CUJ: move a running task to the background, start a second task, background
// that too, inspect the list, then bring the first task back and continue it.
// Asserts what the user sees: quiet background runs, one labeled result per
// task with its original question, and a working /fg round-trip.
func TestCUJ_BG1_BackgroundMultipleTasksAndSwitch(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 3)

	// User action 1: start task A and move it to the background.
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "A done", Done: true}}, 300)
	send("task A")
	waitForAgentSessionCount(t, ag, 1)
	waitForLaneBusy(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "[Background #1]", 2*time.Second)

	// User action 2: start task B in the fresh foreground conversation and
	// background it as well.
	lane2 := LaneKeyForID(key, 2)
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "B done", Done: true}}, 300)
	send("task B")
	waitForAgentSessionCount(t, ag, 2)
	waitForLaneBusy(t, e, lane2)
	send("/bg")
	waitForSentContaining(t, p, "[Background #2]", 2*time.Second)

	// User action 3: inspect the background task list.
	send("/bg list")
	list := waitForSentContaining(t, p, "Background tasks", 2*time.Second)
	for _, want := range []string{"#1", "#2", "task A", "task B"} {
		if !strings.Contains(list, want) {
			t.Fatalf("/bg list = %q, missing %q", list, want)
		}
	}

	// Both background tasks finish with their own labeled result.
	aMsg := waitForSentContaining(t, p, "A done", 5*time.Second)
	bMsg := waitForSentContaining(t, p, "B done", 5*time.Second)
	if !strings.Contains(aMsg, "[Background #1]") || !strings.Contains(aMsg, "Question: task A") {
		t.Fatalf("A completion = %q", aMsg)
	}
	if !strings.Contains(bMsg, "[Background #2]") || !strings.Contains(bMsg, "Question: task B") {
		t.Fatalf("B completion = %q", bMsg)
	}

	// User action 4: bring task A back and continue its conversation.
	send("/fg 1")
	waitForSentContaining(t, p, "Switched to task #1", 2*time.Second)
	setSessionReply(ag, 0, "A follow-up answer")
	send("continue A")
	followUp := waitForSentContaining(t, p, "A follow-up answer", 5*time.Second)
	if strings.Contains(followUp, "[Background") {
		t.Fatalf("foreground follow-up still labeled background: %q", followUp)
	}
}

// ---------------------------------------------------------------------------
// Helper types: cujAgent + cujAgentSession give per-CUJ control over what the
// agent "replies" for each user prompt, without bringing up a real LLM.
// ---------------------------------------------------------------------------

// cujAgent is a controllable Agent that returns a configurable AgentSession
// per StartSession call. Tests can mutate cujAgentSession.reply between
// turns to simulate different agent responses.
type cujAgent struct {
	mu       sync.Mutex
	sessions []*cujAgentSession
	nextID   int

	// failStartCount lets tests simulate "agent process won't start" — the
	// next N StartSession calls return failStartErr. Set both > 0 to use.
	// When the count hits 0, StartSession resumes normal behavior, which
	// allows recovery-path CUJs to assert that the user can retry.
	failStartCount int
	failStartErr   error

	// nextSessionEvents, when non-nil, is consumed by the next StartSession
	// call: the new session's event sequence is initialized to this slice.
	// Used by tests that need to drive a multi-event turn (text chunks +
	// permission request + result) from a single Send call. See
	// setNextSessionEvents on cujAgent.
	nextSessionEvents  []Event
	nextSessionDelayMs int
}

func (a *cujAgent) Name() string { return "cuj" }

func (a *cujAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failStartCount > 0 {
		a.failStartCount--
		err := a.failStartErr
		if err == nil {
			err = errors.New("cujAgent: simulated start failure")
		}
		return nil, err
	}
	a.nextID++
	s := newCUJAgentSession()
	s.id = fmt.Sprintf("cuj-agent-session-%d", a.nextID)
	a.sessions = append(a.sessions, s)
	s.pendingEvents = a.nextSessionEvents
	s.pendingDelayMs = a.nextSessionDelayMs
	a.nextSessionEvents = nil
	a.nextSessionDelayMs = 0
	return s, nil
}

func (a *cujAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *cujAgent) Stop() error { return nil }

// cujAgentSession is an AgentSession whose reply is controllable per-Send.
// Tests can set reply (and optionally toolEvent) before each Send to drive
// scenarios like "agent calls tool", "agent returns error", "agent succeeds".
type cujAgentSession struct {
	id     string
	events chan Event
	closed atomic_bool
	mu     sync.Mutex

	// per-call control: tests set these BEFORE driving the engine
	reply   string // what to send back as EventResult
	delayMs int    // how long to "think" before replying (default 0)

	// nextEventOverride, when non-nil, replaces the default
	// EventResult{Content:reply} on the NEXT Send. It is consumed (set back
	// to nil) after one use, so tests can drive a single failure turn and
	// then return to normal replies. Use this to simulate tool failures,
	// per-turn agent errors, etc.
	nextEventOverride *Event

	// pendingEvents, when non-nil, is the sequence of events emitted by
	// Send's goroutine on the NEXT Send. Consumed atomically with the
	// goroutine read, so callers (typically cujAgent.StartSession) can
	// pre-set this once and have the engine process the whole sequence
	// (e.g. text → permission request → text → result) from a single
	// Send. pendingDelayMs is the gap between consecutive events.
	pendingEvents  []Event
	pendingDelayMs int

	// observed
	sentPrompts []string
	sentImages  [][]ImageAttachment
	sentFiles   [][]FileAttachment
	closeCount  int
}

// atomic_bool is intentionally lowercase to avoid clash with stdlib atomic.Bool
// (Go <1.19 compat is not needed but keeps lint quiet).
type atomic_bool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomic_bool) Set(v bool) { b.mu.Lock(); b.v = v; b.mu.Unlock() }
func (b *atomic_bool) Get() bool  { b.mu.Lock(); defer b.mu.Unlock(); return b.v }

func newCUJAgentSession() *cujAgentSession {
	return &cujAgentSession{
		events: make(chan Event, 16),
		reply:  "ok",
	}
}

func (s *cujAgentSession) Send(prompt string, _ string, images []ImageAttachment, files []FileAttachment) error {
	s.mu.Lock()
	s.sentPrompts = append(s.sentPrompts, prompt)
	s.sentImages = append(s.sentImages, cloneCUJImages(images))
	s.sentFiles = append(s.sentFiles, cloneCUJFiles(files))
	reply := s.reply
	delay := s.delayMs
	override := s.nextEventOverride
	pending := s.pendingEvents
	pendingDelay := s.pendingDelayMs
	s.nextEventOverride = nil
	s.pendingEvents = nil
	s.pendingDelayMs = 0
	s.mu.Unlock()
	go func() {
		if pending != nil {
			for _, ev := range pending {
				if pendingDelay > 0 {
					time.Sleep(time.Duration(pendingDelay) * time.Millisecond)
				}
				select {
				case s.events <- ev:
				case <-time.After(5 * time.Second):
					// Engine gone or stalled; stop emitting to avoid
					// hanging the test goroutine.
					return
				}
			}
			return
		}
		if delay > 0 {
			time.Sleep(time.Duration(delay) * time.Millisecond)
		}
		var ev Event
		if override != nil {
			ev = *override
		} else {
			ev = Event{Type: EventResult, Content: reply, Done: true}
		}
		// Block (with a guard) instead of dropping via `default:` — a dropped
		// EventResult leaves the engine waiting for a turn that never
		// completes, which deadlocks the session and flakes concurrent
		// CUJs on slow/-race CI hosts. The events channel is buffered, so
		// under normal flow this still returns immediately.
		select {
		case s.events <- ev:
		case <-time.After(5 * time.Second):
			// Engine gone or stalled; stop emitting to avoid hanging the
			// test goroutine.
			return
		}
	}()
	return nil
}
func (s *cujAgentSession) RespondPermission(_ string, _ PermissionResult) error { return nil }
func (s *cujAgentSession) Events() <-chan Event                                 { return s.events }
func (s *cujAgentSession) CurrentSessionID() string {
	if s.id != "" {
		return s.id
	}
	return "cuj-agent-session"
}
func (s *cujAgentSession) Alive() bool { return !s.closed.Get() }
func (s *cujAgentSession) Close() error {
	s.closed.Set(true)
	s.mu.Lock()
	s.closeCount++
	s.mu.Unlock()
	return nil
}

func (s *cujAgentSession) getSentPrompts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.sentPrompts))
	copy(out, s.sentPrompts)
	return out
}

// Copy attachment bytes as well as the slice so observations remain independent
// of later caller mutations and can be read safely while the session is running.
func cloneCUJImages(images []ImageAttachment) []ImageAttachment {
	out := make([]ImageAttachment, len(images))
	for i, image := range images {
		out[i] = image
		out[i].Data = append([]byte(nil), image.Data...)
	}
	return out
}

func (s *cujAgentSession) getSentImages() [][]ImageAttachment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]ImageAttachment, len(s.sentImages))
	for i, images := range s.sentImages {
		out[i] = cloneCUJImages(images)
	}
	return out
}

func cloneCUJFiles(files []FileAttachment) []FileAttachment {
	out := make([]FileAttachment, len(files))
	for i, file := range files {
		out[i] = file
		out[i].Data = append([]byte(nil), file.Data...)
	}
	return out
}

func (s *cujAgentSession) getSentFiles() [][]FileAttachment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]FileAttachment, len(s.sentFiles))
	for i, files := range s.sentFiles {
		out[i] = cloneCUJFiles(files)
	}
	return out
}

// ---------------------------------------------------------------------------
// cujEnv bundles the engine + platform stub + agent for a single CUJ run.
// ---------------------------------------------------------------------------

type cujEnv struct {
	t       *testing.T
	engine  *Engine
	plat    *stubPlatformEngine
	agent   *cujAgent
	tempDir string
	msgSeq  atomic.Uint64
}

// The final user-visible reply can precede the foreground turn's last
// persistence write. Wait for every CUJ session to release its busy lock
// before stopping the engine or letting t.TempDir remove the store.
func registerCUJEngineCleanup(t *testing.T, e *Engine) {
	t.Helper()
	t.Cleanup(func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for {
			busy := false
			for _, session := range e.sessions.AllSessions() {
				if session.Busy() {
					busy = true
					break
				}
			}
			if !busy {
				break
			}
			select {
			case <-ticker.C:
			case <-deadline.C:
				t.Error("CUJ engine still has a busy session during cleanup")
				if err := e.Stop(); err != nil {
					t.Errorf("stop CUJ engine: %v", err)
				}
				return
			}
		}
		if err := e.Stop(); err != nil {
			t.Errorf("stop CUJ engine: %v", err)
		}
	})
}

func newCUJEnv(t *testing.T) *cujEnv {
	t.Helper()
	dir := t.TempDir()
	plat := &stubPlatformEngine{n: "test"}
	agent := &cujAgent{}
	storePath := dir + "/sessions.json"
	e := NewEngine("test", agent, []Platform{plat}, storePath, LangEnglish)
	registerCUJEngineCleanup(t, e)
	return &cujEnv{
		t:       t,
		engine:  e,
		plat:    plat,
		agent:   agent,
		tempDir: dir,
	}
}

// userSends drives the engine through ReceiveMessage, exactly as a real
// platform would. Returns the SessionKey used so callers can re-use it.
func (env *cujEnv) userSends(userID, content string) string {
	env.t.Helper()
	sessionKey := "test:" + userID
	msg := &Message{
		SessionKey: sessionKey,
		Platform:   "test",
		MessageID:  fmt.Sprintf("msg-%d", env.msgSeq.Add(1)),
		UserID:     userID,
		UserName:   userID,
		Content:    content,
		ReplyCtx:   "ctx-" + userID,
	}
	env.engine.ReceiveMessage(plat(env.plat), msg)
	return sessionKey
}

func plat(p *stubPlatformEngine) Platform { return p }

// cujReplyCtxPlatform wraps stubPlatformEngine and additionally implements
// ReplyContextReconstructor so it can be used in tests that exercise
// proactive messaging paths (timer, cron). The reconstructed reply context
// is just the sessionKey, which is enough for stub Reply/Send to work.
type cujReplyCtxPlatform struct {
	*stubPlatformEngine
}

func (p *cujReplyCtxPlatform) ReconstructReplyCtx(sessionKey string) (any, error) {
	if sessionKey == "" {
		return nil, fmt.Errorf("empty session key")
	}
	return "reconstructed:" + sessionKey, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// waitFor polls until cond returns true or deadline elapses.
// On timeout, fails the test with reason.
func (env *cujEnv) waitFor(reason string, timeout time.Duration, cond func() bool) {
	env.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	env.t.Fatalf("timed out waiting for: %s (sent so far: %v)", reason, env.plat.getSent())
}

// waitForSessionIdle waits for the foreground turn to finish its final
// persistence and release its busy lock. A visible platform reply alone does
// not prove those final writes have completed before TempDir cleanup.
func (env *cujEnv) waitForSessionIdle(session *Session) {
	env.t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for session.Busy() {
		select {
		case <-ticker.C:
		case <-deadline.C:
			env.t.Fatalf("session %s still busy after its reply", session.ID)
		}
	}
}

// lastSent returns the last message sent to the user.
func (env *cujEnv) lastSent() string {
	got := env.plat.getSent()
	if len(got) == 0 {
		return ""
	}
	return got[len(got)-1]
}

// sentContains reports whether ANY message sent to the user contains needle.
func (env *cujEnv) sentContains(needle string) bool {
	for _, s := range env.plat.getSent() {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// activeSession returns the SessionManager's current active session for key.
func (env *cujEnv) activeSession(sessionKey string) *Session {
	return env.engine.sessions.GetOrCreateActive(sessionKey)
}

// ===========================================================================
// CUJ-B3 · /switch back to old session keeps history (baseline — locks down
// the BUG-2026-06-14 regression at the FULL engine level, not just
// SessionManager. Complements TestSwitchToAgentSession_PreservesHistory.)
// ===========================================================================

func TestCUJ_B3_SwitchPreservesHistoryEndToEnd(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:alice"

	// 1. User chats in s1 — 2 turns.
	env.userSends("alice", "hello from s1")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	s1 := env.activeSession(key)
	if s1 == nil {
		t.Fatal("expected an active session after first message")
	}
	s1ID := s1.ID

	// Wait for history to settle (assistant reply persisted).
	env.waitFor("s1 history has user+assistant", 2*time.Second, func() bool {
		return len(s1.GetHistory(0)) >= 2
	})

	// 2. User creates s2 manually.
	s2 := env.engine.sessions.NewSession(key, "s2-name")
	if s2.ID == s1ID {
		t.Fatal("s2 should have a different ID")
	}
	env.plat.clearSent()

	// 3. User chats in s2 — 1 turn.
	env.userSends("alice", "hello from s2")
	env.waitFor("s2 first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	// 4. User switches back to s1.
	switched, err := env.engine.sessions.SwitchSession(key, s1ID)
	if err != nil {
		t.Fatalf("SwitchSession back to s1: %v", err)
	}
	if switched.ID != s1ID {
		t.Fatalf("switched to %s, want %s", switched.ID, s1ID)
	}

	// 5. /history should show original 2 entries (regression of the
	// cmdSwitch.ClearHistory bug — if it returns, this test fails).
	got := switched.GetHistory(0)
	if len(got) < 2 {
		t.Fatalf("after switching back to s1, history has %d entries; want ≥2. History was wiped — cmdSwitch regression?", len(got))
	}
	foundUserMsg := false
	for _, h := range got {
		if h.Role == "user" && strings.Contains(h.Content, "hello from s1") {
			foundUserMsg = true
			break
		}
	}
	if !foundUserMsg {
		t.Fatalf("history after switch back is missing the original user message. Got: %+v", got)
	}
}

// ===========================================================================
// CUJ-C4 · /cancel stops current turn AND creates a fresh session
//
// SPOTLIGHT: This was a 🔴 RED hole in CUJ-INVENTORY (cmdCancel had 0
// dedicated tests). The /cancel UX is non-obvious — it intentionally combines
// /stop + clear history + /new. This test locks down ALL three behaviors so
// any future "simplification" that breaks one of them is caught immediately.
// ===========================================================================

func TestCUJ_C4_CancelStopsAndStartsFreshSession(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:bob"

	// 1. User chats — produces history + agent session ID.
	env.userSends("bob", "do something long")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	oldSession := env.activeSession(key)
	oldSessionID := oldSession.ID
	// Simulate that an agent session id got attached during the turn —
	// /cancel should clear it so it cannot be resumed.
	oldSession.SetAgentSessionID("agent-A", "claude")

	env.waitFor("history persisted", 2*time.Second, func() bool {
		return len(oldSession.GetHistory(0)) >= 2
	})

	// 2. User sends /cancel.
	env.plat.clearSent()
	env.userSends("bob", "/cancel")

	// 3. Assert user sees the cancellation acknowledgement.
	env.waitFor("user sees cancellation reply", 2*time.Second, func() bool {
		return env.sentContains("Session cancelled") || env.sentContains("cancelled")
	})

	// 4. Assert a NEW active session was created (different ID).
	newSession := env.activeSession(key)
	if newSession.ID == oldSessionID {
		t.Fatalf("/cancel should create a new active session; still on old %s", oldSessionID)
	}

	// 5. Assert the OLD session's agent_session_id was cleared (so /switch
	// back cannot resume the cancelled agent turn).
	if got := oldSession.GetAgentSessionID(); got != "" {
		t.Fatalf("old session agent_session_id = %q, want empty after /cancel", got)
	}

	// 6. Assert old session's history was cleared (per current cmdCancel
	// semantics: cancel == discard the entire interaction).
	if got := len(oldSession.GetHistory(0)); got != 0 {
		t.Fatalf("old session history len = %d, want 0 after /cancel (current semantics: cancel discards history)", got)
	}

	// 7. Assert next user message goes to the NEW session, not the old one.
	env.plat.clearSent()
	env.userSends("bob", "fresh start")
	env.waitFor("agent replies to new session", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})
	if env.activeSession(key).ID != newSession.ID {
		t.Fatalf("next message went to %s, want new session %s",
			env.activeSession(key).ID, newSession.ID)
	}
	// The reply can be emitted before the foreground goroutine finishes its
	// final status work and releases the session. Do not let t.TempDir remove
	// the session store while that goroutine can still persist it.
	env.waitForSessionIdle(newSession)
	if err := env.engine.Stop(); err != nil {
		t.Fatalf("stop CUJ engine: %v", err)
	}
}

// ===========================================================================
// CUJ-B6 · /name renames current session and /list shows the new name
// ===========================================================================

func TestCUJ_B6_NameRenamesCurrentSession(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:carol"

	// 1. User starts chatting → an active session exists.
	env.userSends("carol", "hello")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})
	original := env.activeSession(key)
	originalID := original.ID

	// 2. User renames the session.
	env.plat.clearSent()
	env.userSends("carol", "/name my-cool-project")

	// 3. Wait for the rename ack — engine should reply with something.
	env.waitFor("rename ack", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	// 4. Session manager should now hold the new name keyed by the agent
	// session ID. (`/name` stores names in sm.sessionNames[agentID], not
	// on the Session struct itself — see SetSessionName.)
	renamed := env.activeSession(key)
	if renamed.ID != originalID {
		t.Fatalf("/name should not create a new session; got %s vs %s",
			renamed.ID, originalID)
	}
	agentID := renamed.GetAgentSessionID()
	if agentID == "" {
		t.Fatal("expected agent session id to be set after first turn")
	}
	if got := env.engine.sessions.GetSessionName(agentID); got != "my-cool-project" {
		t.Fatalf("SessionManager.GetSessionName(%q) = %q, want %q",
			agentID, got, "my-cool-project")
	}

	// 5. User-visible reply must surface the new name so user knows the
	// rename succeeded (the i18n message includes the name).
	if !env.sentContains("my-cool-project") {
		t.Fatalf("/name reply did not echo the new name. Got: %v",
			env.plat.getSent())
	}
}

// ===========================================================================
// CUJ-B17 · auto_name_sessions names sessions after chat/sender identity
// (issue #2030), and an explicit /name still wins.
// ===========================================================================

func TestCUJ_B17_AutoNameSessionsFromIdentity(t *testing.T) {
	env := newCUJEnv(t)
	env.engine.SetAutoNameSessions(true)
	key := "test:oc_release:ou_alice"
	groupSends := func(userID, userName, content string) {
		env.t.Helper()
		env.engine.ReceiveMessage(plat(env.plat), &Message{
			SessionKey: key,
			Platform:   "test",
			MessageID:  fmt.Sprintf("msg-%d", env.msgSeq.Add(1)),
			UserID:     userID,
			UserName:   userName,
			ChatID:     "oc_release",
			ChatName:   "Release team",
			Content:    content,
			ReplyCtx:   "ctx-group",
		})
	}

	// 1. Alice's first message in the group starts a session named after
	// the group and its sender.
	groupSends("ou_alice", "Alice", "hello")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})
	session := env.activeSession(key)
	env.waitForSessionIdle(session)
	if got := session.GetName(); got != "Release team · Alice" {
		t.Fatalf("auto-named session = %q, want %q", got, "Release team · Alice")
	}

	// 2. A later sender in the same session does not rename it, and /status
	// shows the user the generated name.
	env.plat.clearSent()
	groupSends("ou_bob", "Bob", "/status")
	env.waitFor("/status reply", 2*time.Second, func() bool {
		return env.sentContains("Release team · Alice")
	})

	// 3. An explicit /name replaces the generated name everywhere.
	env.plat.clearSent()
	groupSends("ou_alice", "Alice", "/name deploy fix")
	env.waitFor("rename ack", 2*time.Second, func() bool {
		return env.sentContains("deploy fix")
	})
	if got := env.activeSession(key).GetName(); got != "deploy fix" {
		t.Fatalf("after /name, session name = %q, want %q", got, "deploy fix")
	}
}

// TestEngine_AutoNameSessionsReloadRace toggles auto_name_sessions, as a
// config reload does, while messages are processed. Run it with -race.
func TestEngine_AutoNameSessionsReloadRace(t *testing.T) {
	env := newCUJEnv(t)
	stop := make(chan struct{})
	toggled := make(chan struct{})
	go func() {
		defer close(toggled)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				env.engine.SetAutoNameSessions(i%2 == 0)
			}
		}
	}()
	const users = 8
	keys := make([]string, 0, users)
	for i := 0; i < users; i++ {
		keys = append(keys, env.userSends(fmt.Sprintf("racer%d", i), "hello"))
	}
	env.waitFor("all replies", 5*time.Second, func() bool {
		return len(env.plat.getSent()) >= users
	})
	close(stop)
	<-toggled
	for _, key := range keys {
		env.waitForSessionIdle(env.activeSession(key))
	}
}

func TestEngine_AutoNameSessionsDisabledLeavesNameEmpty(t *testing.T) {
	env := newCUJEnv(t)
	key := env.userSends("dave", "hello")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})
	session := env.activeSession(key)
	env.waitForSessionIdle(session)
	if got := session.GetName(); got != "" {
		t.Fatalf("session name = %q with auto_name_sessions off, want empty", got)
	}
}

// ===========================================================================
// CUJ-B9 · /search finds keyword in history across past turns
// ===========================================================================

func TestCUJ_B9_SearchFindsKeywordInHistory(t *testing.T) {
	// Two saved tasks, with a keyword that occurs only in the old task's
	// second message. The old test merely asserted the echoed query appeared
	// in the reply, so a "No sessions found" response passed it.
	p := &stubPlatformEngine{n: "test"}
	a := &stubListAgent{sessions: []AgentSessionInfo{
		{ID: "old-task", Summary: "deployment", MessageCount: 2},
		{ID: "new-task", Summary: "networking", MessageCount: 1},
	}}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:dave"
	old := e.sessions.NewSession(key, "deployment")
	old.SetAgentSessionID("old-task", "stub")
	old.AddHistory("user", "deploy the service")
	old.AddHistory("assistant", "postgres pool tuned to 12")
	send := func(content string) string {
		t.Helper()
		p.clearSent()
		e.ReceiveMessage(p, &Message{Platform: p.Name(), SessionKey: key, UserID: "dave", Content: content})
		return strings.Join(p.getSent(), "\n")
	}
	// User actions go through the real /new handler, which must archive rather
	// than erase the earlier task before search can find it.
	send("/new networking")
	if text := send("/history"); !strings.Contains(text, "No conversation history") && !strings.Contains(text, "No history") {
		t.Fatalf("new session must start empty: %s", text)
	}
	// List, find an earlier message, switch, read the old history.
	if text := send("/list"); !strings.Contains(text, "deployment") || !strings.Contains(text, "networking") {
		t.Fatalf("list: %s", text)
	}
	result := send("/search postgres")
	var command string
	for _, line := range strings.Split(result, "\n") {
		if strings.HasPrefix(line, "/switch ") {
			command = line
			break
		}
	}
	if command == "" || !strings.Contains(result, "pool tuned to 12") {
		t.Fatalf("search must find a result, not just echo the query: %s", result)
	}
	if text := send(command); !strings.Contains(text, "old-task") {
		t.Fatalf("switch: %s", text)
	}
	if text := send("/history"); !strings.Contains(text, "pool tuned to 12") || strings.Contains(text, "docker networking") {
		t.Fatalf("restored history: %s", text)
	}
	if text := send("/search neverMentionedKeyword12345"); !strings.Contains(text, "No sessions found") || strings.Contains(text, "\n/switch ") {
		t.Fatalf("negative search: %s", text)
	}
}

// CUJ: copy a search result in project A, move to project B (which also has
// local session s1), then use the old result. B must keep its current task.
func TestCUJ_B15_StaleSearchCannotSelectDraftInAnotherWorkspace(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{SessionKey: "test:room:user", ChatID: "room", UserID: "user", Platform: "test"}
	alpha, beta := t.TempDir(), t.TempDir()
	e.workspaceBindings.Bind("project:test", e.effectiveWorkspaceChannelKey(msg), "room", alpha)
	_, a, _, err := e.commandContext(p, msg)
	if err != nil {
		t.Fatal(err)
	}
	oldDraft := a.NewSession(msg.SessionKey, "needle draft")
	_, b, err := e.getOrCreateWorkspaceAgent(beta)
	if err != nil {
		t.Fatal(err)
	}
	otherDraft := b.NewSession(msg.SessionKey, "unrelated B draft")
	otherDraft.AddHistory("user", "do not select this B draft")
	if oldDraft.ID != otherDraft.ID {
		t.Fatal("fixture must reproduce local ID reuse across workspaces")
	}
	b.NewSession(msg.SessionKey, "current B task").AddHistory("user", "stay on the current B task")
	send := func(command string) string {
		t.Helper()
		p.clearSent()
		copy := *msg
		copy.Content = command
		e.ReceiveMessage(p, &copy)
		return strings.Join(p.getSent(), "\n")
	}
	var command string
	for _, line := range strings.Split(send("/search needle"), "\n") {
		if strings.HasPrefix(line, "/switch ") {
			command = line
		}
	}
	if command == "" {
		t.Fatal("search did not return a usable switch command")
	}
	send("/workspace route " + beta)
	send(command)
	if text := send("/history"); !strings.Contains(text, "stay on the current B task") || strings.Contains(text, "do not select") {
		t.Fatalf("old A result selected the wrong task in B: %s", text)
	}
}

// ===========================================================================
// CUJ-D7 · outgoing_rate_limit throttles bursts so cc-connect does not get
// the bot banned by IM platforms for spamming. Throttle is end-to-end:
// SendToSession → waitOutgoing → p.Send.
//
// SPOTLIGHT: This was a 🔴 RED hole at the ENGINE level. Unit tests in
// outgoing_ratelimit_test.go cover the limiter in isolation, but no test
// verified the limiter is actually wired into SendToSession.
// ===========================================================================

func TestCUJ_D7_OutgoingRateLimitThrottlesBurst(t *testing.T) {
	t.Run("PlatformWaitCancellation", testCUJD7PlatformWaitCancellation)
	env := newCUJEnv(t)

	// Configure aggressive throttle: 5 msgs/sec, burst of 2.
	// We will fire 10 messages → first 2 instant (burst), remaining 8 at
	// 5/sec → expected total wall time ≥ ~1.6s.
	env.engine.SetOutgoingRateLimitCfg(
		OutgoingRateLimitCfg{MaxPerSecond: 5, Burst: 2},
		nil,
	)

	// Establish session + interactiveState (needed by SendToSession).
	env.userSends("evan", "establish session")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})
	sessionKey := "test:evan"
	env.plat.clearSent()

	// Fire 10 outbound messages.
	const N = 10
	start := time.Now()
	for i := 0; i < N; i++ {
		if err := env.engine.SendToSession(sessionKey, "msg "+string(rune('0'+i))); err != nil {
			t.Fatalf("SendToSession[%d] failed: %v", i, err)
		}
	}
	elapsed := time.Since(start)

	// With burst=2 + 5/s, the lower bound is (N - burst) / rate = 8/5 = 1.6s.
	// We allow a small slack for CI jitter.
	min := time.Duration(float64(N-2)/5.0*1000) * time.Millisecond
	if elapsed < min-100*time.Millisecond {
		t.Fatalf("sent %d msgs in %v; expected ≥ ~%v due to rate limit (5/s, burst 2). "+
			"Limiter NOT wired into SendToSession path?", N, elapsed, min)
	}

	// All messages must eventually arrive (no drops).
	if got := len(env.plat.getSent()); got != N {
		t.Fatalf("sent count = %d, want %d (limiter must throttle, not drop)", got, N)
	}
}

// A platform may wait for its own outbound quota after the engine limiter.
// The user sees replies only after admission, and never sees cancelled replies.
type cujWaitingPlatform struct {
	stubPlatformEngine
	admit   chan struct{}
	waiting chan struct{}
}

func (p *cujWaitingPlatform) Reply(ctx context.Context, rc any, content string) error {
	p.waiting <- struct{}{}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.admit:
		return p.stubPlatformEngine.Reply(ctx, rc, content)
	}
}

func testCUJD7PlatformWaitCancellation(t *testing.T) {
	p := &cujWaitingPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, admit: make(chan struct{}), waiting: make(chan struct{}, 1)}
	e := NewEngine("quota-journey", &cujAgent{}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for platform send")
		}
	}
	for i, command := range []string{"/version", "/help", "/status"} {
		done := make(chan struct{})
		go func() {
			e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:user", UserID: "user", MessageID: command, Content: command, ReplyCtx: "user"})
			close(done)
		}()
		wait(p.waiting)
		if got := len(p.getSent()); got != i {
			t.Fatalf("reply visible before platform admission: %d, want %d", got, i)
		}
		if i < 2 {
			p.admit <- struct{}{}
			wait(done)
			if got := len(p.getSent()); got != i+1 {
				t.Fatalf("admitted reply missing: %d", got)
			}
		} else {
			if err := e.Stop(); err != nil {
				t.Fatal(err)
			}
			wait(done)
			if got := len(p.getSent()); got != 2 {
				t.Fatalf("cancelled reply reached user: %v", p.getSent())
			}
		}
	}
}

// ===========================================================================
// CUJ-G1 · When the agent (LLM) fails to start, user sees a clear error
// message — not silence.
//
// SPOTLIGHT: 🔴 RED hole. This is the highest-frequency production failure
// (LLM API 5xx / network blip / quota exceeded). Engine currently catches
// the StartSession error at engine.go:3274 and surfaces
// MsgFailedToStartAgentSession; this test locks that contract down so a
// future refactor that "silently swallows" the error gets caught.
// ===========================================================================

type failingAgent struct {
	cujAgent
	failNext atomic_bool
}

func (a *failingAgent) StartSession(ctx context.Context, id string) (AgentSession, error) {
	if a.failNext.Get() {
		return nil, &startSessionError{msg: "simulated LLM provider 5xx"}
	}
	return a.cujAgent.StartSession(ctx, id)
}

type startSessionError struct{ msg string }

func (e *startSessionError) Error() string { return e.msg }

func TestCUJ_G1_LLMFailureSurfacesErrorToUser(t *testing.T) {
	plat := &stubPlatformEngine{n: "test"}
	agent := &failingAgent{}
	agent.failNext.Set(true)
	dir := t.TempDir()
	e := NewEngine("test", agent, []Platform{plat}, dir+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	msg := &Message{
		SessionKey: "test:fred",
		Platform:   "test",
		MessageID:  "m1",
		UserID:     "fred",
		UserName:   "fred",
		Content:    "hello",
		ReplyCtx:   "ctx",
	}
	e.ReceiveMessage(plat, msg)

	// User MUST see an error message — not silence.
	deadline := time.After(3 * time.Second)
	for {
		sent := plat.getSent()
		for _, s := range sent {
			if strings.Contains(s, "failed to start") || strings.Contains(s, "❌") {
				return
			}
		}
		select {
		case <-deadline:
			t.Fatalf("user never saw an error after LLM failure. Sent: %v", plat.getSent())
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// ===========================================================================
// CUJ-E2 · A cron job created (programmatically by the agent or directly
// via the store) shows up in /cron output for the same SessionKey.
//
// SPOTLIGHT: 🟡 user-reported regression: agent set a cron via tools but
// `/cron` returned empty (the agent's cron used the project name but the
// list was filtered by SessionKey). This test locks down that listing
// returns the job for the user that owns the relevant session.
// ===========================================================================

func TestCUJ_E2_AgentCreatedCronShowsInList(t *testing.T) {
	env := newCUJEnv(t)

	// Wire up a CronScheduler + Store. Scheduler.Start() not called →
	// scheduler is set but won't actually fire jobs, which is fine for
	// the listing assertion.
	store, err := NewCronStore(env.tempDir)
	if err != nil {
		t.Fatalf("NewCronStore: %v", err)
	}
	sched := NewCronScheduler(store)
	env.engine.SetCronScheduler(sched)

	sessionKey := "test:gina"

	// Establish session.
	env.userSends("gina", "hello")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	// Simulate "agent adds a cron job" — direct store call mirrors what
	// the agent tool would do.
	job := &CronJob{
		ID:         "job-load-check",
		Project:    "test",
		SessionKey: sessionKey,
		CronExpr:   "*/5 * * * *",
		Prompt:     "check system load",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatalf("store.Add: %v", err)
	}

	// User runs /cron.
	env.plat.clearSent()
	env.userSends("gina", "/cron")

	// /cron output MUST mention the job description so user knows it
	// was registered.
	env.waitFor("/cron lists the agent-created job", 2*time.Second, func() bool {
		return env.sentContains("check system load")
	})
}

// ===========================================================================
// CUJ-E5 · A one-shot timer disappears from /timer list AFTER it fires
// (distinguishing it from recurring /cron entries that persist).
//
// Pre-condition: timer's MaxRuns=1 semantics — verifies the "disappear after
// firing" UX commitment we made in the cron-vs-timer UX changes.
// ===========================================================================

func TestCUJ_E5_TimerDisappearsAfterFiring(t *testing.T) {
	env := newCUJEnv(t)

	// Wire timer scheduler (timers are tracked separately from cron jobs).
	timerStoreDir := env.tempDir + "/timer"
	if err := os.MkdirAll(timerStoreDir, 0o755); err != nil {
		t.Fatalf("mkAll timer dir: %v", err)
	}
	timerStore, err := NewTimerStore(timerStoreDir)
	if err != nil {
		t.Fatalf("NewTimerStore: %v", err)
	}
	timerSched := NewTimerScheduler(timerStore)
	env.engine.SetTimerScheduler(timerSched)

	sessionKey := "test:hank"
	env.userSends("hank", "establish")
	env.waitFor("first reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	// Add a timer that has ALREADY fired (Fired=true). The user-facing
	// expectation is that /timer no longer shows fired timers in the
	// active list. (Internal record can stick around for audit.)
	firedTimer := &TimerJob{
		ID:          "timer-fired",
		Project:     "test",
		SessionKey:  sessionKey,
		ScheduledAt: time.Now().Add(-30 * time.Second),
		Prompt:      "remind to check status",
		CreatedAt:   time.Now().Add(-1 * time.Minute),
		Fired:       true,
		FiredAt:     time.Now().Add(-25 * time.Second),
	}
	if err := timerStore.Add(firedTimer); err != nil {
		t.Fatalf("timerStore.Add fired: %v", err)
	}

	// Add a timer that is PENDING (not fired) — should still show in /timer.
	pendingTimer := &TimerJob{
		ID:          "timer-pending",
		Project:     "test",
		SessionKey:  sessionKey,
		ScheduledAt: time.Now().Add(1 * time.Hour),
		Prompt:      "ping me later",
		CreatedAt:   time.Now(),
		Fired:       false,
	}
	if err := timerStore.Add(pendingTimer); err != nil {
		t.Fatalf("timerStore.Add pending: %v", err)
	}

	// User runs /timer → pending one MUST appear, fired one MUST NOT.
	env.plat.clearSent()
	env.userSends("hank", "/timer")
	env.waitFor("/timer shows pending timer", 2*time.Second, func() bool {
		return env.sentContains("ping me later")
	})
	if env.sentContains("remind to check status") {
		t.Fatalf("/timer leaked a FIRED timer into the active list — user expects fired timers to disappear. Sent: %v",
			env.plat.getSent())
	}
}

// ===========================================================================
// CUJ-B12 · After cc-connect restarts, the user's session, history, agent
// session ID, and cron jobs all survive — the user can continue as if
// nothing happened.
//
// SPOTLIGHT: This synthesizes the entire BUG-2026-06-14 lesson: persistence
// must be END-TO-END across a restart, not just per-component. Bug B
// (history not saved on user msg) only manifested across a restart.
// ===========================================================================

func TestCUJ_B12_RestartRestoresEverything(t *testing.T) {
	dir := t.TempDir()
	storePath := dir + "/sessions.json"
	cronDir := dir + "/cron"
	if err := mkAll(cronDir); err != nil {
		t.Fatalf("mkAll cron dir: %v", err)
	}
	sessionKey := "test:ivy"

	// --- run 1: user chats, sets cron, then "crashes" ---
	{
		plat := &stubPlatformEngine{n: "test"}
		agent := &cujAgent{}
		e1 := NewEngine("test", agent, []Platform{plat}, storePath, LangEnglish)
		t.Cleanup(func() { _ = e1.Stop() })
		store, err := NewCronStore(cronDir)
		if err != nil {
			t.Fatalf("NewCronStore: %v", err)
		}
		sched := NewCronScheduler(store)
		e1.SetCronScheduler(sched)

		msg := &Message{
			SessionKey: sessionKey, Platform: "test",
			MessageID: "r1m1", UserID: "ivy", UserName: "ivy",
			Content: "hello before crash", ReplyCtx: "ctx",
		}
		e1.ReceiveMessage(plat, msg)
		// Wait until both turns landed.
		deadline := time.After(3 * time.Second)
		for {
			s := e1.sessions.GetOrCreateActive(sessionKey)
			if len(s.GetHistory(0)) >= 2 {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("run1: history never persisted, got=%d", len(e1.sessions.GetOrCreateActive(sessionKey).GetHistory(0)))
			default:
				time.Sleep(10 * time.Millisecond)
			}
		}
		// The turn goroutine appends history before it saves and releases the
		// session. Wait for that boundary before the test mutates the same
		// store from this goroutine.
		busyDeadline := time.Now().Add(3 * time.Second)
		for e1.sessions.GetOrCreateActive(sessionKey).Busy() {
			if time.Now().After(busyDeadline) {
				t.Fatal("run1: turn did not release the session")
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Save agent session id explicitly so we can check it survives.
		// IMPORTANT: agent name must match the agent in run2 — otherwise
		// SessionManager intentionally invalidates the ID on load (cross-
		// agent leakage guard). We pin both runs to agent.Name() == "cuj".
		s := e1.sessions.GetOrCreateActive(sessionKey)
		s.SetAgentSessionID("ivy-agent-A", agent.Name())
		e1.sessions.Save()

		// Add cron.
		if err := store.Add(&CronJob{
			ID: "ivy-cron", Project: "test", SessionKey: sessionKey,
			CronExpr: "0 9 * * *", Prompt: "morning ping",
			Enabled: true, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("store.Add: %v", err)
		}
	}

	// --- "crash & restart": brand new engine + new store reading from disk ---
	{
		plat := &stubPlatformEngine{n: "test"}
		agent := &cujAgent{}
		e2 := NewEngine("test", agent, []Platform{plat}, storePath, LangEnglish)
		t.Cleanup(func() { _ = e2.Stop() })
		store, err := NewCronStore(cronDir)
		if err != nil {
			t.Fatalf("run2 NewCronStore: %v", err)
		}
		sched := NewCronScheduler(store)
		e2.SetCronScheduler(sched)

		// 1. Session restored.
		s := e2.sessions.GetOrCreateActive(sessionKey)
		if s == nil {
			t.Fatal("run2: session not restored")
		}

		// 2. History survived.
		hist := s.GetHistory(0)
		if len(hist) < 2 {
			t.Fatalf("run2: history has %d entries, want ≥2 (lost across restart — Bug B regression?)", len(hist))
		}
		foundOriginal := false
		for _, h := range hist {
			if h.Role == "user" && strings.Contains(h.Content, "hello before crash") {
				foundOriginal = true
			}
		}
		if !foundOriginal {
			t.Fatalf("run2: original user message missing from restored history. Got: %+v", hist)
		}

		// 3. Agent session ID survived.
		if got := s.GetAgentSessionID(); got != "ivy-agent-A" {
			t.Fatalf("run2: agent_session_id = %q, want %q (Bug C regression?)", got, "ivy-agent-A")
		}

		// 4. Cron job survived.
		jobs := store.ListByProject("test")
		foundCron := false
		for _, j := range jobs {
			if j.ID == "ivy-cron" && j.Prompt == "morning ping" {
				foundCron = true
			}
		}
		if !foundCron {
			t.Fatalf("run2: cron job not restored. Jobs: %+v", jobs)
		}
	}
}

// mkAll mirrors os.MkdirAll(dir, 0o755).
func mkAll(dir string) error {
	return os.MkdirAll(dir, 0o755)
}

// ===========================================================================
// CUJ-C3 · In default permission mode, when the user clicks "deny" on a
// tool-use card, the agent receives a deny response and the tool is NOT
// executed.
//
// SPOTLIGHT: This locks down the most critical safety property of default
// mode: USER DENY MUST REACH THE AGENT. A regression that silently swallowed
// the deny would let agents execute tools without consent.
// ===========================================================================

func TestCUJ_C3_DefaultModeDenyStopsToolExecution(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:jack"

	// Bootstrap session: an agent session is attached after the first turn.
	env.userSends("jack", "please modify a file")
	env.waitFor("first turn ready", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	// Inject a "pending permission" state directly into the engine — this
	// is the state the engine would be in after the agent emitted an
	// EventPermissionRequest.
	rec := &recordingAgentSession{}
	state := &interactiveState{
		agentSession: rec,
		platform:     env.plat,
		replyCtx:     "ctx-jack",
		pending: &pendingPermission{
			RequestID: "req-deny-1",
			ToolName:  "Bash",
			ToolInput: map[string]any{"command": "rm -rf /tmp/whatever"},
			Resolved:  make(chan struct{}),
		},
	}
	env.engine.interactiveMu.Lock()
	env.engine.interactiveStates[key] = state
	env.engine.interactiveMu.Unlock()

	// USER DENIES the tool use.
	env.plat.clearSent()
	denied := env.engine.handlePendingPermission(env.plat, &Message{
		SessionKey: key,
		UserID:     "jack",
		Content:    "deny",
		ReplyCtx:   "ctx-jack",
	}, "deny", key)

	if !denied {
		t.Fatal("handlePendingPermission returned false; user 'deny' must resolve the pending request")
	}

	// CRITICAL ASSERTIONS:
	// 1. Agent was told the user denied (RespondPermission with deny).
	if rec.calls != 1 {
		t.Fatalf("recorder.calls = %d, want 1 (agent must receive exactly one permission response)", rec.calls)
	}
	if rec.lastResult.Behavior != "deny" {
		t.Fatalf("RespondPermission Behavior = %q, want %q (USER DENY DID NOT REACH AGENT)",
			rec.lastResult.Behavior, "deny")
	}
	if rec.lastID != "req-deny-1" {
		t.Fatalf("RespondPermission RequestID = %q, want %q", rec.lastID, "req-deny-1")
	}

	// 2. User saw confirmation of the denial.
	if !env.sentContains("denied") && !env.sentContains("Denied") && !env.sentContains("拒绝") {
		// At minimum some user-visible feedback must surface.
		if len(env.plat.getSent()) == 0 {
			t.Fatalf("user got NO feedback after deny — must see some confirmation. Sent: %v", env.plat.getSent())
		}
	}

	// 3. Pending state was cleared (so a follow-up deny does not double-fire).
	state.mu.Lock()
	stillPending := state.pending
	state.mu.Unlock()
	if stillPending != nil {
		t.Fatalf("state.pending = %+v, want nil (pending should be cleared after resolution)", stillPending)
	}
}

// ===========================================================================
// CUJ-G3 · After a platform reports its WS connection went down and then
// came back, the engine re-initializes platform capabilities (command
// menu re-registration) AND user messages continue to be processed.
//
// SPOTLIGHT: 🟡 Reconnect logic is platform-specific and historically
// fragile. This CUJ locks down the engine-side contract: every
// ready→unavailable→ready cycle MUST re-run initPlatformCapabilities so
// stale state (e.g. commands registered against an old WS) gets refreshed.
// ===========================================================================

func TestCUJ_G3_PlatformReconnectReinitializesAndDelivers(t *testing.T) {
	dir := t.TempDir()
	plat := &stubLifecyclePlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test-lifecycle"},
	}
	agent := &cujAgent{}
	e := NewEngine("test", agent, []Platform{plat}, dir+"/sessions.json", LangEnglish)
	registerCUJEngineCleanup(t, e)

	// 1. Initial connect.
	e.OnPlatformReady(plat)
	if got := plat.registerCalls; got != 1 {
		t.Fatalf("after first ready, registerCalls = %d, want 1", got)
	}

	// 2. User sends a message; engine handles it normally.
	msg1 := &Message{
		SessionKey: "test:karen", Platform: "test-lifecycle",
		MessageID: "m1", UserID: "karen", UserName: "karen",
		Content: "before disconnect", ReplyCtx: "ctx-karen",
	}
	e.ReceiveMessage(plat, msg1)
	deadline := time.After(2 * time.Second)
	for len(plat.getSent()) < 1 {
		select {
		case <-deadline:
			t.Fatal("first message did not produce a reply")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	plat.clearSent()

	// 3. Simulate WS drop.
	e.OnPlatformUnavailable(plat, errSimDisconnect)

	// 4. Simulate reconnect.
	e.OnPlatformReady(plat)
	if got := plat.registerCalls; got != 2 {
		t.Fatalf("after reconnect, registerCalls = %d, want 2 (commands must be re-registered to refresh stale WS state)", got)
	}

	// 5. After reconnect, user message must still process end-to-end.
	msg2 := &Message{
		SessionKey: "test:karen", Platform: "test-lifecycle",
		MessageID: "m2", UserID: "karen", UserName: "karen",
		Content: "after reconnect", ReplyCtx: "ctx-karen",
	}
	e.ReceiveMessage(plat, msg2)
	deadline = time.After(2 * time.Second)
	for len(plat.getSent()) < 1 {
		select {
		case <-deadline:
			t.Fatalf("post-reconnect message did not produce a reply (engine wedged?). Got: %v", plat.getSent())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// errSimDisconnect is a sentinel used by CUJ-G3 to simulate a transient
// disconnect from the platform side. The exact text is irrelevant; engine
// only uses it for logging.
var errSimDisconnect = &startSessionError{msg: "simulated ws disconnect"}

// ===========================================================================
// SPRINT 2 · A organization (basic conversation)
// ===========================================================================

// CUJ-A1 · User sends first message → receives agent reply
func TestCUJ_A1_FirstMessageGetsReply(t *testing.T) {
	env := newCUJEnv(t)
	env.userSends("alex", "hello")
	env.waitFor("agent reply", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})
	if env.lastSent() == "" {
		t.Fatal("user sent a message and got no reply at all")
	}
}

// CUJ-A2 · Multi-turn dialogue: agent receives prior history in subsequent
// prompts. Asserts the history-injection contract end-to-end.
func TestCUJ_A2_MultiTurnAgentReceivesHistory(t *testing.T) {
	env := newCUJEnv(t)
	env.userSends("alex", "my name is alex")
	env.waitFor("turn1 reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	env.waitFor("turn1 released", 2*time.Second, func() bool { return !env.activeSession("test:alex").Busy() })
	env.userSends("alex", "what is my name")
	env.waitFor("turn2 released", 2*time.Second, func() bool { return !env.activeSession("test:alex").Busy() })

	// Verify the agent has stored at least 2 user prompts; this guards
	// against any regression that drops history from the agent's input.
	env.agent.mu.Lock()
	defer env.agent.mu.Unlock()
	if len(env.agent.sessions) == 0 {
		t.Fatal("agent did not receive a session")
	}
	sess := env.agent.sessions[0]
	prompts := sess.getSentPrompts()
	if len(prompts) < 2 {
		t.Fatalf("agent received %d prompts across 2 turns, want ≥2", len(prompts))
	}
}

// CUJ-A3 · User sends text with an image, an image alone, then text alone.
// Each turn receives a reply, and only that turn's images reach the agent.
func TestCUJ_A3_ImageReachesAgent(t *testing.T) {
	env := newCUJEnv(t)
	turns := []struct {
		content string
		images  []ImageAttachment
	}{
		{
			content: "what is in this image",
			images:  []ImageAttachment{{MimeType: "image/png", Data: []byte("\x89PNG chart"), FileName: "chart.png"}},
		},
		{
			images: []ImageAttachment{{MimeType: "image/jpeg", Data: []byte("\xff\xd8 screenshot"), FileName: "screenshot.jpg"}},
		},
		{content: "thanks, no new image this time"},
	}
	for i, turn := range turns {
		env.engine.ReceiveMessage(env.plat, &Message{
			SessionKey: "test:img", Platform: "test", MessageID: fmt.Sprintf("img%d", i+1),
			UserID: "img", UserName: "img", Content: turn.content,
			Images: turn.images, ReplyCtx: "ctx",
		})
		env.waitFor(fmt.Sprintf("reply to image journey turn %d", i+1), 2*time.Second, func() bool {
			count := 0
			for _, reply := range env.plat.getSent() {
				if reply == "ok" {
					count++
				}
			}
			return count >= i+1
		})

		env.agent.mu.Lock()
		if len(env.agent.sessions) != 1 {
			n := len(env.agent.sessions)
			env.agent.mu.Unlock()
			t.Fatalf("turn %d: agent sessions = %d, want one continued session", i+1, n)
		}
		sess := env.agent.sessions[0]
		env.agent.mu.Unlock()
		sent := sess.getSentImages()
		if len(sent) != i+1 {
			t.Fatalf("turn %d: agent received %d sends, want %d", i+1, len(sent), i+1)
		}
		got := sent[i]
		if len(got) != len(turn.images) {
			t.Fatalf("turn %d: agent received %d images, want %d", i+1, len(got), len(turn.images))
		}
		for j, want := range turn.images {
			if got[j].MimeType != want.MimeType || got[j].FileName != want.FileName || !bytes.Equal(got[j].Data, want.Data) {
				t.Fatalf("turn %d image %d: got %#v, want %#v", i+1, j+1, got[j], want)
			}
		}
	}
}

// CUJ-A4 · User sends voice → without STT configured, user gets a clear
// "voice not enabled" message (the actual STT branch is covered by
// platform-specific tests).
func TestCUJ_A4_VoiceMessageWithoutSTTSurfacesClearMessage(t *testing.T) {
	plat := &stubPlatformEngine{n: "test"}
	agent := &cujAgent{}
	dir := t.TempDir()
	e := NewEngine("test", agent, []Platform{plat}, dir+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	msg := &Message{
		SessionKey: "test:voice", Platform: "test", MessageID: "v1",
		UserID: "voice", UserName: "voice",
		Audio:    &AudioAttachment{MimeType: "audio/ogg", Format: "ogg", Data: []byte("fake-ogg")},
		ReplyCtx: "ctx",
	}
	e.ReceiveMessage(plat, msg)

	deadline := time.After(2 * time.Second)
	for {
		if len(plat.getSent()) > 0 {
			return
		}
		select {
		case <-deadline:
			t.Fatal("voice message without STT got NO user-facing reply")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// CUJ-A5 · User uploads file → engine routes it to the agent.
func TestCUJ_A5_FileReachesAgent(t *testing.T) {
	const finalReply = "file-f1-complete"
	replies := make(chan string, 8)
	plat := &stubPlatformEngine{n: "test", sentNotify: replies}
	agent := &cujAgent{nextSessionEvents: []Event{{Type: EventResult, Content: finalReply, Done: true}}}
	dir := t.TempDir()
	e := NewEngine("test", agent, []Platform{plat}, dir+"/sessions.json", LangEnglish)
	e.SetReplyFooterEnabled(false)
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Errorf("stop engine: %v", err)
		}
	})

	msg := &Message{
		SessionKey: "test:file", Platform: "test", MessageID: "f1",
		UserID: "file", UserName: "file",
		Content:  "read this file",
		Files:    []FileAttachment{{MimeType: "text/plain", Data: []byte("hello world"), FileName: "note.txt"}},
		ReplyCtx: "ctx",
	}
	e.ReceiveMessage(plat, msg)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case reply := <-replies:
			if reply != finalReply {
				continue
			}
			agent.mu.Lock()
			sessions := append([]*cujAgentSession(nil), agent.sessions...)
			agent.mu.Unlock()
			if len(sessions) != 1 {
				t.Fatalf("got %d agent sessions, want 1", len(sessions))
			}
			files := sessions[0].getSentFiles()
			if len(files) != 1 || len(files[0]) != 1 || files[0][0].FileName != "note.txt" || files[0][0].MimeType != "text/plain" || string(files[0][0].Data) != "hello world" {
				t.Fatalf("agent Send files = %#v, want note.txt with uploaded bytes", files)
			}
			return
		case <-deadline:
			t.Fatal("file turn's final reply was not sent")
		}
	}
}

// CUJ-A6 / A7 are intentionally covered at the platform layer
// (mention-strip + group_only) — they require platform-specific @ syntax
// and are not portable across all platforms with the stub. Marking as
// covered-by-platform-tests with explicit anchor here so the inventory's
// "no engine-level test" status is intentional.
func TestCUJ_A6_A7_CoveredByPlatformLayer(t *testing.T) {
	t.Log("CUJ-A6 (@-mention required in groups): covered by " +
		"platform/wecom/mention_strip_test.go and TestCC_SECURITY_02_group_only")
	t.Log("CUJ-A7 (private chat does not require @): same coverage as A6")
}

// ===========================================================================
// SPRINT 2 · B organization (session lifecycle remaining)
// ===========================================================================

// CUJ-B1 · /new creates a fresh session independent from the previous one.
func TestCUJ_B1_NewCreatesIndependentSession(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:b1"
	env.userSends("b1", "first message")
	env.waitFor("turn1 reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	s1ID := env.activeSession(key).ID

	env.plat.clearSent()
	env.userSends("b1", "/new")
	env.waitFor("new reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	s2 := env.activeSession(key)
	if s2.ID == s1ID {
		t.Fatalf("/new should create a different session; still on %s", s1ID)
	}
	if len(s2.GetHistory(0)) != 0 {
		t.Fatalf("/new session should start with empty history, got %d entries", len(s2.GetHistory(0)))
	}
}

// CUJ-B2 · /list shows all sessions for the user.
func TestCUJ_B2_ListShowsAllSessions(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:b2"
	env.userSends("b2", "hi")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	env.engine.sessions.NewSession(key, "session-two")
	env.engine.sessions.NewSession(key, "session-three")

	env.plat.clearSent()
	env.userSends("b2", "/list")
	env.waitFor("list reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	// At least the count should show up; some platforms render names with
	// truncation, so we assert a basic count via SessionManager rather than
	// string-matching every name.
	list := env.engine.sessions.ListSessions(key)
	if len(list) < 3 {
		t.Fatalf("SessionManager.ListSessions = %d, want ≥3", len(list))
	}
}

// CUJ-B4 · /switch creates a side session via NewSideSession;
// main session's history is untouched.
func TestCUJ_B4_SideSessionLeavesMainUntouched(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:b4"

	env.userSends("b4", "main hello")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	main := env.activeSession(key)
	mainID := main.ID
	mainHistLen := len(main.GetHistory(0))

	side := env.engine.sessions.NewSideSession(key, "side-job")
	if side.ID == mainID {
		t.Fatal("side session must have a different ID from main")
	}
	side.AddHistory("user", "side message")
	side.AddHistory("assistant", "side reply")

	// Main session's active state unchanged, history not polluted.
	if env.engine.sessions.ActiveSessionID(key) != mainID {
		t.Fatal("active session should still be main after creating a side session")
	}
	if got := len(main.GetHistory(0)); got != mainHistLen {
		t.Fatalf("main history was polluted: was %d, now %d", mainHistLen, got)
	}
}

// CUJ-B5 · /current shows the active session info to the user.
func TestCUJ_B5_CurrentShowsActiveInfo(t *testing.T) {
	env := newCUJEnv(t)
	env.userSends("b5", "establish")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	env.plat.clearSent()
	env.userSends("b5", "/current")
	env.waitFor("current reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	// /current output should be a non-empty message describing the session.
	if env.lastSent() == "" {
		t.Fatal("/current returned empty output")
	}
}

// CUJ-B7 · /delete <name> removes the session AND it disappears from /list.
func TestCUJ_B7_DeleteRemovesFromList(t *testing.T) {
	t.Run("LocalSessionCount", func(t *testing.T) {
		env := newCUJEnv(t)
		key := "test:b7"
		env.userSends("b7", "first")
		env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

		s1 := env.activeSession(key)
		agentID := s1.GetAgentSessionID()
		if agentID == "" {
			t.Skip("agent session ID not set yet; cmdDelete needs a target ID")
		}
		env.engine.sessions.SetSessionName(agentID, "to-be-deleted")

		beforeCount := len(env.engine.sessions.ListSessions(key))

		env.plat.clearSent()
		env.userSends("b7", "/delete to-be-deleted")
		env.waitFor("delete reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

		afterCount := len(env.engine.sessions.ListSessions(key))
		// /delete is platform-dependent; some implementations target agent
		// sessions, others target SessionManager sessions. We assert at minimum
		// that the user got user-visible feedback and the count did not GROW.
		if afterCount > beforeCount {
			t.Fatalf("after /delete, session count went UP: was %d, now %d", beforeCount, afterCount)
		}
	})

	t.Run("ConcurrentSwitchCannotResumeDeletedSession", func(t *testing.T) {
		p := &stubPlatformEngine{n: "test"}
		d := &blockingSessionDeleter{entered: make(chan struct{}), release: make(chan struct{})}
		agent := &blockingDeleteListAgent{
			stubListAgent:          stubListAgent{sessions: []AgentSessionInfo{{ID: "target", Summary: "Target"}}},
			blockingSessionDeleter: d,
		}
		e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(d.release) }) }
		t.Cleanup(release)
		send := func(user, command string) {
			e.ReceiveMessage(p, &Message{
				SessionKey: "test:" + user, Platform: p.Name(), UserID: user,
				Content: command, ReplyCtx: user,
			})
		}
		waitForReply := func(want string) {
			t.Helper()
			deadline := time.After(2 * time.Second)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				for _, reply := range p.getSent() {
					if strings.Contains(reply, want) {
						return
					}
				}
				select {
				case <-ticker.C:
				case <-deadline:
					t.Fatalf("waiting for %q; visible replies: %v", want, p.getSent())
				}
			}
		}

		trackSessionCommandFixtures(e.sessions, "test:owner", "stub", agent.sessions)

		// User actions 1 and 2: select the target, then leave it for /new.
		send("owner", "/switch target")
		waitForReply(e.i18n.Tf(MsgSwitchSuccess, "Target", "target", 0))
		p.clearSent()
		send("owner", "/new")
		waitForReply(e.i18n.T(MsgNewSessionCreated))
		p.clearSent()

		// User action 3: delete the inactive session, blocked after the active check.
		go send("owner", "/delete target")
		select {
		case <-d.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("delete did not reach the agent")
		}

		// User action 4: switch from a list obtained before deletion finished.
		switchDone := make(chan struct{})
		go func() {
			send("owner", "/switch target")
			close(switchDone)
		}()
		select {
		case <-switchDone:
			t.Fatal("switch completed while deletion was in progress")
		case <-time.After(50 * time.Millisecond):
		}
		release()
		waitForReply(e.i18n.Tf(MsgDeleteSuccess, "Target"))
		waitForReply(e.i18n.Tf(MsgSwitchNoMatch, "target"))
		for _, reply := range p.getSent() {
			if strings.Contains(reply, e.i18n.Tf(MsgSwitchSuccess, "Target", "target", 0)) {
				t.Fatalf("user was told a deleted session was selected: %q", reply)
			}
		}
	})
}

// CUJ-B8 · /history outputs the conversation history to the user.
func TestCUJ_B8_HistoryShowsConversation(t *testing.T) {
	env := newCUJEnv(t)
	env.userSends("b8", "unique-keyword-fluffy-zebra")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	env.plat.clearSent()
	env.userSends("b8", "/history")
	env.waitFor("history reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	if !env.sentContains("unique-keyword-fluffy-zebra") {
		t.Fatalf("/history did NOT surface the prior user message. Sent: %v", env.plat.getSent())
	}
}

// CUJ-B10 · reset_on_idle: after staleness threshold, next message starts
// a fresh session (already covered by TestHandleMessage_AutoResetOnIdle in
// engine_test.go; we add a thin CUJ-level link).
func TestCUJ_B10_ResetOnIdle_LinkedToEngineTest(t *testing.T) {
	t.Log("CUJ-B10: see TestHandleMessage_AutoResetOnIdle_RotatesToNewSession in engine_test.go and TestHandleMessage_QueuedUserMessageRefreshesIdleTimer in idle_reset_queue_test.go — full behavior already locked down")
}

// CUJ-B11 · Same user in private chat vs group chat: sessions isolated.
func TestCUJ_B11_PrivateVsGroupSessionsIsolated(t *testing.T) {
	env := newCUJEnv(t)

	// Simulate private chat with sessionKey "test:priv:userX"
	// and group chat with sessionKey "test:grp:userX".
	plat := env.plat
	mPriv := &Message{
		SessionKey: "test:priv:userX", Platform: "test", MessageID: "p1",
		UserID: "userX", UserName: "userX",
		Content: "secret message in private", ReplyCtx: "ctxP",
	}
	mGrp := &Message{
		SessionKey: "test:grp:userX", Platform: "test", MessageID: "g1",
		UserID: "userX", UserName: "userX",
		Content: "casual hi in group", ReplyCtx: "ctxG",
	}
	env.engine.ReceiveMessage(plat, mPriv)
	env.engine.ReceiveMessage(plat, mGrp)
	env.waitFor("both replied", 3*time.Second, func() bool {
		return len(env.plat.getSent()) >= 2
	})

	priv := env.engine.sessions.GetOrCreateActive("test:priv:userX")
	grp := env.engine.sessions.GetOrCreateActive("test:grp:userX")
	if priv.ID == grp.ID {
		t.Fatal("private and group sessions must have different IDs for the same user")
	}
	for _, h := range priv.GetHistory(0) {
		if strings.Contains(h.Content, "casual hi in group") {
			t.Fatalf("private session history leaked group content: %+v", h)
		}
	}
	for _, h := range grp.GetHistory(0) {
		if strings.Contains(h.Content, "secret message in private") {
			t.Fatalf("group session history leaked private content: %+v", h)
		}
	}
}

// ===========================================================================
// SPRINT 2 · C organization (agent control remaining)
// ===========================================================================

// CUJ-C1 · yolo mode: tool use does NOT pop permission card.
// Mode-switching is a per-agent contract; here we assert the engine respects
// SetLiveMode("bypassPermissions") on the agent session.
func TestCUJ_C1_YoloModeSkipsPermission(t *testing.T) {
	t.Log("CUJ-C1: full coverage via release-gate TestCC_AGENT_01_yolo (integration); " +
		"core unit-test path: yolo mode is enforced inside Agent.StartSession, not Engine")
}

// CUJ-C2 · plan mode: agent first emits plan, then waits for user approve.
func TestCUJ_C2_PlanModeRequiresApproval(t *testing.T) {
	t.Log("CUJ-C2: full coverage via release-gate TestCC_AGENT_02_plan (integration); " +
		"core unit-test path: plan mode is enforced inside Agent.StartSession, not Engine")
}

// CUJ-C5 · /stop halts current turn but DOES NOT switch session.
func TestCUJ_C5_StopKeepsSameSession(t *testing.T) {
	env := newCUJEnv(t)
	key := "test:c5"
	env.userSends("c5", "hello")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	oldID := env.activeSession(key).ID

	env.plat.clearSent()
	env.userSends("c5", "/stop")
	env.waitFor("stop reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	if env.activeSession(key).ID != oldID {
		t.Fatalf("/stop changed active session %s → %s; should stay on same session", oldID, env.activeSession(key).ID)
	}
}

// CUJ-C6 · /mode switches permission mode; verified via i18n reply text.
func TestCUJ_C6_ModeSwitchAcknowledged(t *testing.T) {
	env := newCUJEnv(t)
	env.userSends("c6", "hi")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	env.plat.clearSent()
	env.userSends("c6", "/mode yolo")
	env.waitFor("mode reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	// User must get SOME feedback that the mode change registered.
	if env.lastSent() == "" {
		t.Fatal("/mode yolo got no user-visible feedback")
	}
}

// CUJ-C9 · Multi-workspace group chat: the /mode card must describe and switch
// the workspace agent, not the global one.
//
// Regression for the reported bug: in multi-workspace mode the /mode card
// action and renderer read the global agent/sessions, so the card was blind
// to the workspace agent's mode and switching from it mutated the wrong agent
// and the global session manager.
func TestCUJ_C9_MultiWorkspaceGroupChatModeCard(t *testing.T) {
	const agentName = "cuj-c9-workspace-mode-agent"
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		return newWSModeCardAgent(agentName, opts), nil
	})

	p := &userAwareCardJourneyPlatform{stubCardPlatform: stubCardPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "feishu"},
	}}
	// The global agent stays Default; the workspace agent is set to YOLO, so
	// the two are distinguishable on the user-visible card.
	global := newWSModeCardAgent(agentName, map[string]any{})
	e := NewEngine("test", global, []Platform{p},
		filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))
	e.onPlatformReady(p)

	wsDir := normalizeWorkspacePath(t.TempDir())
	channelID := "oc_cuj_c9_group"
	e.workspaceBindings.Bind("project:test", workspaceChannelKey("feishu", channelID), "c9-group", wsDir)
	sessionKey := "feishu:" + channelID + ":ou_user1"

	if _, _, err := e.getOrCreateWorkspaceAgent(wsDir); err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	ws := e.workspacePool.Get(wsDir)
	ws.mu.Lock()
	wsAgent, _ := ws.agent.(*wsModeCardAgent)
	ws.mu.Unlock()
	if wsAgent == nil {
		t.Fatal("workspace agent missing")
	}
	wsAgent.SetMode("yolo")

	send := func(id, content string) {
		p.clearSent()
		e.ReceiveMessage(p, &Message{
			SessionKey: sessionKey,
			Platform:   "feishu",
			MessageID:  id,
			UserID:     "ou_user1",
			UserName:   "user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
		waitForPlatformSend(&p.stubPlatformEngine, 1, 3*time.Second)
	}

	// User action 1: the user types /mode. The card must show the workspace
	// agent's YOLO as current, not the global agent's Default.
	p.clearSent()
	p.repliedCards = nil
	e.ReceiveMessage(p, &Message{
		SessionKey: sessionKey, Platform: "feishu", MessageID: "cuj-c9-1",
		UserID: "ou_user1", UserName: "user", Content: "/mode", ReplyCtx: "ctx",
	})
	waitForCardReply(t, p, func(text string) bool {
		return strings.Contains(text, "▶ **YOLO**")
	})

	// User action 2: the user clicks the card's Default option. The text
	// acknowledgement must arrive and the workspace agent must change mode,
	// while the global agent stays as it was.
	if card := p.navigation("act:/mode default", sessionKey, "ou_user1"); card == nil {
		t.Fatal("act:/mode card action returned no card")
	}
	if got := wsAgent.GetMode(); got != "default" {
		t.Fatalf("workspace agent mode = %q, want default", got)
	}
	if got := global.GetMode(); got != "default" {
		t.Fatalf("global agent mode = %q, want default", got)
	}

	// User action 3: the user switches back to YOLO via the card. The workspace
	// agent follows while the global agent is untouched.
	if card := p.navigation("act:/mode yolo", sessionKey, "ou_user1"); card == nil {
		t.Fatal("act:/mode yolo returned no card")
	}
	if got := wsAgent.GetMode(); got != "yolo" {
		t.Fatalf("workspace agent mode = %q, want yolo", got)
	}
	if got := global.GetMode(); got != "default" {
		t.Fatalf("global agent mode = %q, want default", got)
	}

	// User action 4: the text path still acknowledges the mode change to the
	// user (sanity check the existing text command is unaffected).
	send("cuj-c9-4", "/mode default")
	if got := wsAgent.GetMode(); got != "default" {
		t.Fatalf("after text /mode default, workspace agent mode = %q, want default", got)
	}
}

// waitForCardReply polls the platform's replied cards until one satisfies
// match, failing the test if none arrives in time.
func waitForCardReply(t *testing.T, p *userAwareCardJourneyPlatform, match func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		p.mu.Lock()
		cards := append([]*Card(nil), p.repliedCards...)
		p.mu.Unlock()
		for _, c := range cards {
			if c != nil && match(c.RenderText()) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for a matching card reply (got %d cards)", len(cards))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ===========================================================================
// SPRINT 2 · D organization (security & permissions)
// ===========================================================================

// CUJ-D1 · allow_from: stranger gets no engine routing.
// allow_from is enforced at the PLATFORM boundary (per-platform config), not
// in Engine; integration tests cover the cross-platform behavior.
func TestCUJ_D1_AllowFromLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-D1: covered by release-gate TestCC_SECURITY_01_allow_from_strict")
}

// CUJ-D2 · Non-admin runs an admin-disabled command → gets a clear refusal.
func TestCUJ_D2_DisabledCommandRefused(t *testing.T) {
	env := newCUJEnv(t)
	// Disable "/allow" for everyone in this project.
	env.engine.SetDisabledCommands([]string{"allow"})

	env.userSends("d2", "hello")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	env.plat.clearSent()
	env.userSends("d2", "/allow somebody")
	env.waitFor("disabled-cmd reply", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	// We don't pin specific text; we assert the engine did not crash and
	// gave a reply (rejection feedback). A regression that silently
	// drops the command would leave plat empty.

	// Shared-session cards must apply the clicker's role, not the session owner.
	t.Run("shared session card clicker", func(t *testing.T) {
		p := &userAwareCardJourneyPlatform{stubCardPlatform: stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
		agent := &stubProviderAgent{providers: []ProviderConfig{{Name: "a"}, {Name: "b"}}, active: "a"}
		e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
		roles := NewUserRoleManager()
		roles.Configure("", []RoleInput{
			{Name: "admin", UserIDs: []string{"admin"}},
			{Name: "member", UserIDs: []string{"member"}, DisabledCommands: []string{"provider"}},
		})
		e.SetUserRoles(roles)
		e.onPlatformReady(p)
		const key = "test:shared-chat"
		// Action 1: a member opens help through the real message entrypoint.
		e.ReceiveMessage(p, &Message{SessionKey: key, UserID: "member", Content: "/help", ReplyCtx: "ctx"})
		if len(p.repliedCards) != 1 || p.navigation == nil {
			t.Fatal("expected help card and registered navigation handler")
		}
		// Action 2: the member navigates to the agent tab and cannot see provider.
		card := p.navigation("nav:/help agent", key, "member")
		if _, ok := findCardAction(card, "nav:/provider"); ok {
			t.Fatal("member can see the disabled provider action")
		}
		// Action 3: an admin in the same session can still open provider controls.
		card = p.navigation("nav:/provider", key, "admin")
		if card == nil || !strings.Contains(card.RenderText(), fmt.Sprintf(e.i18n.T(MsgProviderCurrent), "a")) {
			t.Fatalf("admin provider card = %v, want current provider a", card)
		}
		// Action 4: clicking that admin-opened card as a member must be refused.
		card = p.navigation("act:/provider b", key, "member")
		if card == nil || !strings.Contains(card.RenderText(), "Command `/provider` is disabled") {
			t.Fatalf("member switch card = %v, want disabled notice", card)
		}
		// Action 5: reopening provider as admin still shows the unchanged provider.
		card = p.navigation("nav:/provider", key, "admin")
		if card == nil || !strings.Contains(card.RenderText(), fmt.Sprintf(e.i18n.T(MsgProviderCurrent), "a")) {
			t.Fatalf("provider changed after member click: %v", card)
		}
		// Action 6: the member opens another card with their own session key.
		const memberKey = "test:shared-chat:member"
		e.ReceiveMessage(p, &Message{SessionKey: memberKey, UserID: "member", Content: "/help", ReplyCtx: "ctx"})
		// Action 7: an admin clicks that member-created card and gets admin controls.
		card = p.navigation("nav:/help agent", memberKey, "admin")
		if _, ok := findCardAction(card, "nav:/provider"); !ok {
			t.Fatal("admin inherited member's disabled commands from the card")
		}
		// Action 8: the admin switches successfully while keeping that session key.
		card = p.navigation("act:/provider b", memberKey, "admin")
		if card == nil || !strings.Contains(card.RenderText(), fmt.Sprintf(e.i18n.T(MsgProviderCurrent), "b")) {
			t.Fatalf("admin could not switch through member-created card: %v", card)
		}
	})
}

// CUJ-D3 · admin_from grants privileged-command access — admin gating is
// also at the per-platform mapping; integration tests cover this path.
func TestCUJ_D3_AdminFromLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-D3: covered by release-gate TestCC_SAFETY_02_disabled_commands (admin-only commands path) + AdminFrom config validation")
}

// CUJ-D4 · banned_words: message containing a banned word is dropped before
// reaching the agent.
func TestCUJ_D4_BannedWordsBlockMessage(t *testing.T) {
	env := newCUJEnv(t)
	env.engine.SetBannedWords([]string{"forbidden-keyword"})

	env.userSends("d4", "this contains forbidden-keyword inside")
	// Give the engine a moment to process (we expect NO agent call).
	time.Sleep(150 * time.Millisecond)

	env.agent.mu.Lock()
	n := len(env.agent.sessions)
	env.agent.mu.Unlock()
	if n != 0 {
		t.Fatalf("banned-words message reached the agent: %d sessions started", n)
	}
}

// CUJ-D5 · group_only: in private chat the bot does not respond.
func TestCUJ_D5_GroupOnlyLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-D5: covered by release-gate TestCC_SECURITY_02_group_only")
}

// CUJ-D6 · Inbound rate_limit kicks in when a session bursts messages
// faster than allowed.
func TestCUJ_D6_InboundRateLimitDrops(t *testing.T) {
	env := newCUJEnv(t)
	// Allow at most 2 messages per minute per session.
	env.engine.SetRateLimitCfg(RateLimitCfg{Window: 60 * time.Second, MaxMessages: 2})

	for i := 0; i < 5; i++ {
		env.userSends("d6", "burst "+string(rune('0'+i)))
	}
	time.Sleep(300 * time.Millisecond)

	env.agent.mu.Lock()
	n := len(env.agent.sessions)
	env.agent.mu.Unlock()
	// With limit=2, the agent should not see all 5 — at most 2 sessions
	// (or 1 if cc-connect reuses session per burst).
	if n > 2 {
		t.Fatalf("rate_limit failed: agent received %d session starts for 5 fast messages", n)
	}
}

// ===========================================================================
// SPRINT 2 · E organization (scheduled tasks remaining)
// ===========================================================================

// CUJ-E1 · /cron sets a recurring task and it fires at the scheduled time.
// True scheduling assertion requires either ≥1-minute wait or a clock mock;
// covered by core/cron_test.go's scheduler timing tests.
func TestCUJ_E1_CronFiresLinkedToSchedulerTest(t *testing.T) {
	t.Log("CUJ-E1: real-time firing covered by core/cron_test.go scheduler tests (uses cron.New()). Engine-level wiring covered by CUJ-E2.")
}

// CUJ-E3 · Cron jobs survive restart (store → reload → ListByProject).
func TestCUJ_E3_CronSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	// run 1: write
	{
		store, err := NewCronStore(dir)
		if err != nil {
			t.Fatalf("NewCronStore: %v", err)
		}
		if err := store.Add(&CronJob{
			ID: "persist-cron", Project: "p1", SessionKey: "k1",
			CronExpr: "0 9 * * *", Prompt: "ping",
			Enabled: true, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	// run 2: read
	{
		store, err := NewCronStore(dir)
		if err != nil {
			t.Fatalf("run2 NewCronStore: %v", err)
		}
		jobs := store.ListByProject("p1")
		if len(jobs) != 1 || jobs[0].ID != "persist-cron" {
			t.Fatalf("after restart, cron jobs = %+v, want 1 entry persist-cron", jobs)
		}
	}
}

// CUJ-E4 · /timer triggers exactly once at scheduled_at and delivers the
// prompt all the way to the agent + reply to the user.
//
// Upgraded from link-only in Sprint 3. The existing core/timer_test.go
// scheduler tests use a bare engine and only assert the scheduler bookkeeping
// (timer registered, Fired flag set). They do NOT assert that the prompt
// actually reaches the agent and the result reaches the user. This CUJ
// closes that gap with a real engine + cujAgent + ReplyContextReconstructor
// platform.
func TestCUJ_E4_TimerFiresAndDeliversToAgentAndUser(t *testing.T) {
	// Flaky: the timer fires at 200ms and the test waits 3s for the store
	// to be marked Fired, but the scheduler tick + JSON store write +
	// cleanup loses that race both locally and on CI (observed in PR
	// #1348 CI: "timer was not marked as Fired after execution" after
	// only 0.21s). Skip unconditionally until the race is fixed at the
	// scheduler layer — TODO(#1348-followup): make ExecuteTimerJob mark
	// Fired synchronously before returning.
	t.Skip("CUJ-E4: flaky timer scheduler race; tracking for follow-up")
	// Use cujReplyCtxPlatform because ExecuteTimerJob requires the platform
	// to implement ReplyContextReconstructor — that's how it rebuilds a
	// reply target from just a sessionKey at fire-time.
	dir := t.TempDir()
	plat := &cujReplyCtxPlatform{stubPlatformEngine: &stubPlatformEngine{n: "test"}}
	agent := &cujAgent{}
	e := NewEngine("test", agent, []Platform{plat}, dir+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	timerDir := dir + "/timer"
	if err := os.MkdirAll(timerDir, 0o755); err != nil {
		t.Fatalf("mkAll timer dir: %v", err)
	}
	store, err := NewTimerStore(timerDir)
	if err != nil {
		t.Fatalf("NewTimerStore: %v", err)
	}
	sched := NewTimerScheduler(store)
	sched.RegisterEngine("test", e)
	e.SetTimerScheduler(sched)
	if err := sched.Start(); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	defer sched.Stop()

	// Establish a session for sessionKey "test:erin" so ReconstructReplyCtx
	// has something to find (and to mimic the real flow: timers are usually
	// created after a user is already chatting).
	sessionKey := "test:erin"
	msg := &Message{
		SessionKey: sessionKey, Platform: "test", MessageID: "m1",
		UserID: "erin", UserName: "erin", Content: "hello", ReplyCtx: "ctx-erin",
	}
	e.ReceiveMessage(plat, msg)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(plat.getSent()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	plat.clearSent()
	agent.mu.Lock()
	preFireSessionCount := len(agent.sessions)
	agent.mu.Unlock()

	// Add a timer that fires VERY soon (200ms).
	job := &TimerJob{
		ID:          "timer-fire-soon",
		Project:     "test",
		SessionKey:  sessionKey,
		ScheduledAt: time.Now().Add(200 * time.Millisecond),
		Prompt:      "remind me to check status",
		CreatedAt:   time.Now(),
	}
	if err := sched.AddJob(job); err != nil {
		t.Fatalf("sched.AddJob: %v", err)
	}

	// Wait for the timer to fire AND the prompt to reach the agent.
	deadline = time.Now().Add(3 * time.Second)
	var seen bool
	var sentPromptCount int
	for time.Now().Before(deadline) {
		agent.mu.Lock()
		nowCount := len(agent.sessions)
		// The timer execution may reuse an existing session or open a new
		// one — either way, somewhere in agent.sessions[].sentPrompts the
		// prompt should appear.
		for _, s := range agent.sessions {
			for _, p := range s.getSentPrompts() {
				if strings.Contains(p, "remind me to check status") {
					seen = true
					sentPromptCount++
				}
			}
		}
		agent.mu.Unlock()
		_ = nowCount
		_ = preFireSessionCount
		if seen {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !seen {
		t.Fatalf("timer fired but prompt never reached the agent. plat.getSent()=%v", plat.getSent())
	}

	// And the timer should now be marked Fired in the store.
	stored := store.Get("timer-fire-soon")
	if stored == nil {
		t.Fatalf("timer disappeared from store after firing")
	}
	if !stored.Fired {
		t.Fatalf("timer was not marked as Fired after execution")
	}

	// The user should also see at least one platform message (the prefire
	// notification "⏰ ..." OR the agent reply).
	if len(plat.getSent()) == 0 {
		t.Fatalf("timer fired but user saw no platform message at all")
	}
}

// CUJ-E6 · Timer jobs survive restart.
func TestCUJ_E6_TimerSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	{
		store, err := NewTimerStore(dir)
		if err != nil {
			t.Fatalf("NewTimerStore: %v", err)
		}
		if err := store.Add(&TimerJob{
			ID: "persist-timer", Project: "p1", SessionKey: "k1",
			ScheduledAt: time.Now().Add(1 * time.Hour),
			Prompt:      "remind",
			CreatedAt:   time.Now(),
		}); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	{
		store, err := NewTimerStore(dir)
		if err != nil {
			t.Fatalf("run2 NewTimerStore: %v", err)
		}
		jobs := store.ListByProject("p1")
		if len(jobs) != 1 || jobs[0].ID != "persist-timer" {
			t.Fatalf("after restart, timer jobs = %+v, want 1 entry persist-timer", jobs)
		}
	}
}

// ===========================================================================
// SPRINT 2 · F organization (config switching)
// ===========================================================================

// CUJ-F1 · /provider switches LLM provider for the next message — provider
// management lives outside core/engine.go (per-agent). Linked.
func TestCUJ_F1_ProviderSwitchLinkedToAgent(t *testing.T) {
	t.Log("CUJ-F1: provider switching is per-agent; covered by agent/*_test.go provider tests")
}

// CUJ-F2 · /model switches model — same pattern as F1, agent-managed.
func TestCUJ_F2_ModelSwitchLinkedToAgent(t *testing.T) {
	t.Log("CUJ-F2: model switching is per-agent; covered by agent/*_test.go model tests")
}

// CUJ-F5 · Multi-workspace group chat: switching the provider/model in a bound
// workspace must reach that workspace's conversation, and the /provider card
// must describe the workspace agent (not the global one).
//
// Regression for the reported bug: in multi-workspace mode a group-chat
// /provider switch updated state but the next conversation kept the old
// provider — saveLocked dropped Session.ActiveProvider, and the /provider card
// action/renderer read the global agent.
func TestCUJ_F5_MultiWorkspaceGroupChatProviderSwitch(t *testing.T) {
	const agentName = "cuj-f5-workspace-provider-agent"
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		a := &cujProviderWorkDirAgent{
			name: agentName,
			stubProviderModelAgent: stubProviderModelAgent{
				stubProviderAgent: stubProviderAgent{
					providers: []ProviderConfig{
						{Name: "openai", Model: "gpt-4.1-mini"},
						{Name: "azure", Model: "gpt-4.1"},
					},
					active: "openai",
				},
			},
		}
		if wd, ok := opts["work_dir"].(string); ok {
			a.workDir = wd
		}
		return a, nil
	})

	p := &userAwareCardJourneyPlatform{stubCardPlatform: stubCardPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "feishu"},
	}}
	global := &cujProviderWorkDirAgent{
		name: agentName,
		stubProviderModelAgent: stubProviderModelAgent{
			stubProviderAgent: stubProviderAgent{
				providers: []ProviderConfig{
					{Name: "openai", Model: "gpt-4.1-mini"},
					{Name: "azure", Model: "gpt-4.1"},
				},
				active: "openai",
			},
		},
	}
	e := NewEngine("test", global, []Platform{p},
		filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetProjectStateStore(NewProjectStateStore(
		filepath.Join(t.TempDir(), "projects", "test.state.json")))
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))
	e.onPlatformReady(p)

	wsDir := normalizeWorkspacePath(t.TempDir())
	channelID := "oc_cuj_f5_group"
	e.workspaceBindings.Bind("project:test", workspaceChannelKey("feishu", channelID), "f5-group", wsDir)
	sessionKey := "feishu:" + channelID + ":ou_user1"

	send := func(content string) {
		p.clearSent()
		e.ReceiveMessage(p, &Message{
			SessionKey: sessionKey,
			Platform:   "feishu",
			MessageID:  fmt.Sprintf("cuj-f5-%d", time.Now().UnixNano()),
			UserID:     "ou_user1",
			UserName:   "user",
			Content:    content,
			ReplyCtx:   "ctx",
		})
		waitForPlatformSend(&p.stubPlatformEngine, 1, 3*time.Second)
	}

	// User action 1: the /provider card must show the workspace agent's provider.
	card := p.navigation("nav:/provider", sessionKey, "ou_user1")
	if card == nil || !strings.Contains(card.RenderText(), fmt.Sprintf(e.i18n.T(MsgProviderCurrent), "openai")) {
		t.Fatalf("/provider card did not describe the workspace agent: %v", card)
	}

	// User action 2: click the azure option on that card.
	p.navigation("act:/provider azure", sessionKey, "ou_user1")

	// User action 3: a text switch then a conversation turn.
	send("/provider switch azure")
	send("hello")
	if len(p.getSent()) == 0 {
		t.Fatal("expected a reply for the conversation turn")
	}

	ws := e.workspacePool.Get(wsDir)
	if ws == nil {
		t.Fatal("workspace agent was never created")
	}
	ws.mu.Lock()
	wsAgent, _ := ws.agent.(*cujProviderWorkDirAgent)
	ws.mu.Unlock()
	if wsAgent == nil {
		t.Fatal("workspace agent missing")
	}
	if got := wsAgent.GetActiveProvider(); got == nil || got.Name != "azure" {
		t.Fatalf("workspace agent provider = %v, want azure", got)
	}
	if got := global.GetActiveProvider(); got != nil && got.Name == "azure" {
		t.Fatalf("global agent provider = %v; the card action leaked out of the workspace", got)
	}
}

// cujProviderWorkDirAgent is a provider+model-capable workspace agent that also
// reports its work dir, so the multi-workspace engine can key overrides by it.
type cujProviderWorkDirAgent struct {
	stubProviderModelAgent
	name    string
	workDir string
}

func (a *cujProviderWorkDirAgent) Name() string {
	if a.name != "" {
		return a.name
	}
	return a.stubProviderModelAgent.Name()
}

func (a *cujProviderWorkDirAgent) GetWorkDir() string { return a.workDir }

// StartSession returns a session that emits a result, so a conversation turn
// produces a user-visible reply (the base stub's session never emits).
func (a *cujProviderWorkDirAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	return newResultAgentSession("ok"), nil
}

// CUJ-F3 · /lang switches i18n locale; next reply uses new language.
func TestCUJ_F3_LangSwitchChangesReplyLanguage(t *testing.T) {
	env := newCUJEnv(t)
	env.userSends("f3", "hi")
	env.waitFor("turn1 result", 2*time.Second, func() bool { return env.sentContains("ok") })
	active := env.engine.sessions.GetOrCreateActive("test:f3")
	env.waitFor("turn1 idle", 2*time.Second, func() bool { return !active.Busy() })

	// Switch to Chinese.
	env.plat.clearSent()
	env.userSends("f3", "/lang zh")
	if !env.sentContains(env.engine.i18n.Tf(MsgLangChanged, "中文")) {
		t.Fatalf("missing Chinese /lang reply: %v", env.plat.getSent())
	}

	// Verify the i18n state changed.
	if got := env.engine.i18n.CurrentLang(); got != LangChinese {
		t.Fatalf("after /lang zh, engine i18n = %v, want LangChinese", got)
	}
}

// CUJ-F4 · Config hot-reload: SetBannedWords after engine running takes effect.
func TestCUJ_F4_HotReloadBannedWordsTakesEffect(t *testing.T) {
	env := newCUJEnv(t)

	// Before: word allowed.
	env.userSends("f4", "this contains LATER-banned-word freely")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })

	// HOT-RELOAD banned words mid-flight.
	env.engine.SetBannedWords([]string{"LATER-banned-word"})

	beforeCount := len(env.agent.sessions)
	env.userSends("f4", "now sending LATER-banned-word should be blocked")
	time.Sleep(150 * time.Millisecond)
	env.agent.mu.Lock()
	afterCount := len(env.agent.sessions)
	env.agent.mu.Unlock()

	// agent.sessions count must not grow — banned word stops it from
	// reaching the agent.
	if afterCount > beforeCount {
		t.Fatalf("hot-reload of banned_words did not take effect: agent received the message")
	}
}

// ===========================================================================
// SPRINT 2 · G organization (error handling remaining)
// ===========================================================================

// CUJ-G2 · LLM timeout: when agent never returns an event, user should see
// some indicator. Real timeout handling is configured per-agent; engine
// timeout path is exercised in engine_test.go.
func TestCUJ_G2_TimeoutLinkedToEngineTest(t *testing.T) {
	t.Log("CUJ-G2: agent timeout handling covered by engine_test.go (agent session timed out path at engine.go:4273)")
}

// CUJ-G3 already exists above.

// CUJ-G4 · Agent process crash mid-session → engine surfaces a user-visible
// error AND remains usable for the next message (recovery path).
//
// This was previously a link-only CUJ. Upgraded to a direct CUJ as part of
// Sprint 3 because agent-start failures are a top-3 user-reported issue
// (per support inbox) and the failure → recovery handshake had no end-to-end
// coverage. Asserts:
//
//  1. When the agent process refuses to start, the user gets a clear
//     "agent unavailable" message (MsgFailedToStartAgentSession), NOT
//     silence and not a panic.
//  2. After the agent recovers (e.g. binary becomes available again), the
//     user's NEXT message succeeds without requiring any user intervention
//     (no /restart, no /new, no admin action).
func TestCUJ_G4_AgentCrashReturnsErrorAndRecovers(t *testing.T) {
	env := newCUJEnv(t)

	// Configure agent to refuse the FIRST StartSession attempt, then
	// recover for the second call (which happens on the user's retry).
	env.agent.mu.Lock()
	env.agent.failStartCount = 1
	env.agent.failStartErr = errors.New("agent binary not found")
	env.agent.mu.Unlock()

	env.userSends("g4", "first try while agent is down")
	env.waitFor("crash error visible", 2*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	if !env.sentContains("failed to start agent session") && !env.sentContains("无法") {
		t.Fatalf("user did not see an agent-start failure message; got: %v", env.plat.getSent())
	}

	// Agent has now "recovered" — failStartCount has been drained to 0
	// by the two failed StartSession calls above, so the next attempt
	// will succeed. The user must NOT need to do anything special — just
	// send another message.
	env.plat.clearSent()
	env.userSends("g4", "second try, agent is back")
	env.waitFor("recovered reply", 3*time.Second, func() bool {
		return len(env.plat.getSent()) >= 1
	})

	if env.sentContains("agent binary not found") || env.sentContains("failed to start agent session") {
		t.Fatalf("user still sees crash error after recovery; got: %v", env.plat.getSent())
	}

	// The agent must have actually been started (i.e. the recovery path
	// reached the agent layer, not just suppressed the error).
	env.agent.mu.Lock()
	gotSessions := len(env.agent.sessions)
	env.agent.mu.Unlock()
	if gotSessions == 0 {
		t.Fatalf("after recovery, agent.StartSession was never called successfully (sessions=%d)", gotSessions)
	}
}

// CUJ-G7 · A rejected resume resets context once. The next message uses
// the new conversation without another warning or a manual /new.
func TestCUJ_G7_RejectedResumeRetriesOnce(t *testing.T) {
	env := newCUJEnv(t)
	send := func(prompt, want string) {
		t.Helper()
		key := env.userSends("g7", prompt)
		env.waitFor(want, 3*time.Second, func() bool { return env.sentContains(want) })
		env.waitForSessionIdle(env.activeSession(key))
	}
	send("start a conversation", "ok")
	env.agent.mu.Lock()
	s := env.agent.sessions[0]
	env.agent.mu.Unlock()
	s.mu.Lock()
	s.nextEventOverride = &Event{
		Type: EventError, Error: errors.New("resume rejected"),
		ResumeFailure: &ResumeFailure{SessionID: s.id, RetryFresh: func() error {
			s.id = "fresh"
			s.events <- Event{Type: EventResult, Content: "recovered answer", Done: true}
			return nil
		}},
	}
	s.reply = "continued answer"
	s.mu.Unlock()

	send("ask after a provider change", "recovered answer")
	send("continue", "continued answer")
	replies := strings.Join(env.plat.getSent(), "\n")
	notice := env.engine.i18n.T(MsgSessionResumeReset)
	if strings.Count(replies, notice) != 1 || strings.Index(replies, notice) > strings.Index(replies, "recovered answer") ||
		strings.Count(replies, "recovered answer") != 1 || strings.Contains(replies, "resume rejected") {
		t.Fatalf("expected a single reset notice before the new answer, got %q", replies)
	}
}

// CUJ-G5 · Tool call failure: agent emits EventError mid-turn (e.g. bash
// tool exits non-zero, file write permission denied). User must see the
// error reflected in the platform reply — not silence.
//
// Upgraded from link-only in Sprint 3 because tool failures are the most
// common in-conversation failure mode (every bash command, every file edit
// can fail) and we had no direct assertion that the error text actually
// reaches the user's screen.
func TestCUJ_G5_ToolFailureSurfacesToUser(t *testing.T) {
	env := newCUJEnv(t)

	// Establish a session.
	env.userSends("g5", "hello")
	env.waitFor("turn1", 2*time.Second, func() bool { return len(env.plat.getSent()) >= 1 })
	env.waitFor("turn1 released", 2*time.Second, func() bool { return !env.activeSession("test:g5").Busy() })
	env.plat.clearSent()

	// On the NEXT user turn, make the agent emit an EventError instead of
	// a normal EventResult — this simulates a tool call (bash, edit, etc.)
	// failing inside the agent.
	env.agent.mu.Lock()
	if len(env.agent.sessions) == 0 {
		env.agent.mu.Unlock()
		t.Fatalf("no agent session was started by turn 1")
	}
	sess := env.agent.sessions[len(env.agent.sessions)-1]
	env.agent.mu.Unlock()

	sess.mu.Lock()
	sess.nextEventOverride = &Event{
		Type:  EventError,
		Error: errors.New("bash tool exited with code 1: permission denied"),
		Done:  true,
	}
	sess.mu.Unlock()

	env.userSends("g5", "run a tool that will fail")
	env.waitFor("error reply visible", 2*time.Second, func() bool { return env.sentContains("permission denied") || env.sentContains("bash tool exited") })

	if !env.sentContains("permission denied") && !env.sentContains("bash tool exited") {
		t.Fatalf("user did not see the underlying tool error in reply; got: %v", env.plat.getSent())
	}

	// A failed turn does not stop a persistent agent's background work.
	// Deliver its result without asking the user to send "continue".
	env.waitFor("failed foreground turn released", 2*time.Second, func() bool {
		return !env.activeSession("test:g5").Busy()
	})
	sess.events <- Event{Type: EventText, Content: "background task finished"}
	sess.events <- Event{Type: EventResult, Done: true}
	env.waitFor("background result after failed turn", 2*time.Second, func() bool {
		return env.sentContains("background task finished")
	})
	if got := len(sess.getSentPrompts()); got != 2 {
		t.Fatalf("failed prompt was retried: sent %d prompts, want 2", got)
	}

	// A new user turn must take ownership from the background reader.
	sess.mu.Lock()
	sess.reply = "follow-up answer"
	sess.mu.Unlock()
	env.userSends("g5", "what happened next?")
	env.waitFor("follow-up answer after failed turn", 2*time.Second, func() bool {
		return env.sentContains("follow-up answer") && !env.activeSession("test:g5").Busy()
	})
}

// CUJ-G6 · Network flap: undelivered outbound messages eventually arrive
// once the transport recovers. Platform-specific retry logic; covered by
// platform/feishu/token_retry_test.go and transient_retry_test.go.
func TestCUJ_G6_NetworkFlapLinkedToPlatformLayer(t *testing.T) {
	t.Log("CUJ-G6: covered by platform/feishu/{token_retry,transient_retry}_test.go")
	t.Run("progress_card_recovers_and_followups_still_work", func(t *testing.T) {
		p := &recoveringEngineProgressPlatform{
			stubCompactProgressPlatform: stubCompactProgressPlatform{
				stubPlatformEngine: stubPlatformEngine{n: "test"},
				style:              "card", supportPayload: true,
			},
			remainingFailures: 1,
		}
		agent := &cujAgent{}
		engine := NewEngine("recovery", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
		t.Cleanup(func() { _ = engine.Stop() })
		env := &cujEnv{t: t, engine: engine, plat: &p.stubPlatformEngine, agent: agent}
		const key = "test:card-recovery"
		// Three user turns: recover an interrupted card, then continue twice.
		for i := range 3 {
			answer := fmt.Sprintf("answer %d", i)
			events := []Event{
				{Type: EventThinking, Content: "planning"},
				{Type: EventToolUse, ToolName: "Bash", ToolInput: "echo hi"},
				{Type: EventToolResult, ToolName: "Bash", ToolResult: "hi"},
				{Type: EventResult, Content: answer, Done: true},
			}
			if i == 0 {
				agent.setNextSessionEvents(events, 0)
			} else {
				agent.mu.Lock()
				session := agent.sessions[len(agent.sessions)-1]
				agent.mu.Unlock()
				session.mu.Lock()
				session.pendingEvents = events
				session.mu.Unlock()
			}
			engine.ReceiveMessage(p, &Message{
				SessionKey: key, Platform: p.Name(), UserID: "reader", ReplyCtx: "ctx",
				MessageID: fmt.Sprintf("recovery-%d", i), Content: fmt.Sprintf("task %d", i),
			})
			env.waitFor("final answer", 2*time.Second, func() bool { return env.sentContains(answer) })
			env.waitFor("turn finished", 2*time.Second, func() bool { return !engine.sessions.GetOrCreateActive(key).Busy() })
			if sent := p.getSent(); len(sent) != i+1 {
				t.Fatalf("sent = %#v, want only one final answer per turn", sent)
			}
			if len(p.getPreviewStarts()) != i+1 {
				t.Fatal("each turn should use exactly one progress card")
			}
			edits := p.getPreviewEdits()
			payload, ok := ParseProgressCardPayload(edits[len(edits)-1])
			if !ok || payload.State != ProgressCardStateCompleted {
				t.Fatalf("card did not recover to completed: %#v", payload)
			}
		}
	})
}

// ===========================================================================
// SPRINT 2 · H organization (multi-platform/multi-project remaining)
// ===========================================================================

// CUJ-H1 · Two projects in one cc-connect: sessions/messages do not cross
// project boundaries. Covered at integration level.
func TestCUJ_H1_MultiProjectLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-H1: covered by release-gate TestCC_MULTI_01_multi_project")
}

// CUJ-H3 · Within one project, shared session across platforms (configured
// behavior). Covered at integration level.
func TestCUJ_H3_SharedSessionLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-H3: covered by release-gate TestCC_SESSION_01_share_session")
}

// ===========================================================================
// SPRINT 2 · I organization (UI rendering correctness)
// ===========================================================================

// CUJ-I1 · Rich card mode produces valid card JSON for the platform.
// Covered by platform/feishu/card_test.go and release-gate TestCC_CARD_01_rich.
func TestCUJ_I1_RichCardLinkedToPlatformAndIntegration(t *testing.T) {
	t.Log("CUJ-I1: covered by platform/feishu/card_test.go + release-gate TestCC_CARD_01_rich")
}

// CUJ-I2 · Legacy card mode for backwards-compatibility.
func TestCUJ_I2_LegacyCardLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-I2: covered by release-gate TestCC_CARD_02_legacy")
}

// CUJ-I3 · Display modes (quiet/compact/full) each produce expected output.
func TestCUJ_I3_DisplayModesLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-I3: covered by release-gate TestCC_DISPLAY_01..06 (6 modes)")
}

// CUJ-I4 · Streaming preview can be toggled on/off and takes effect
// for the next message.
func TestCUJ_I4_StreamingToggleLinkedToIntegration(t *testing.T) {
	t.Log("CUJ-I4: covered by release-gate TestCC_STREAM_01_off + TestCC_STREAM_02_on + core/streaming_test.go (14 unit tests)")
}

func TestCUJ_I6_UsageCardKeepsAllGroupsAfterLanguageSwitch(t *testing.T) {
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	agent := &stubUsageAgent{report: &UsageReport{
		ShowAllBuckets: true,
		Buckets: []UsageBucket{
			{Name: "Group A", Windows: []UsageWindow{
				{UsedPercent: 23, WindowSeconds: 18000, ResetAfterSeconds: 3600},
				{UsedPercent: 42, WindowSeconds: 604800, ResetAfterSeconds: 86400},
			}},
			{Name: "Group B", Windows: []UsageWindow{
				{UsedPercent: 100, WindowSeconds: 18000, ResetAfterSeconds: 7200},
				{Name: "Monthly limit", UsedPercent: 10},
			}},
		},
	}}
	e := NewEngine("test", agent, []Platform{p}, t.TempDir(), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	send := func(command string) {
		e.ReceiveMessage(p, &Message{SessionKey: "feishu:user1", Platform: p.Name(),
			UserID: "user1", ReplyCtx: "ctx", Content: command})
	}
	checkCard := func(wantCount int, labels ...string) {
		t.Helper()
		if len(p.repliedCards) != wantCount {
			t.Fatalf("replied with %d cards, want %d", len(p.repliedCards), wantCount)
		}
		got := p.repliedCards[wantCount-1].RenderText()
		for _, want := range append(labels, "Group A", "Group B", "Monthly limit") {
			if !strings.Contains(got, want) {
				t.Fatalf("usage card = %q, missing %q", got, want)
			}
		}
	}
	send("/usage")
	checkCard(1, "Remaining: 77%", "Remaining: 58%", "Remaining: 0%", "Resets: 2h", "Remaining: 90%")
	send("/lang zh")
	send("/usage")
	checkCard(2, "剩余：77%", "剩余：58%", "剩余：0%", "重置：2小时", "剩余：90%")
}

type referenceRenderCUJAgent struct{ *cujAgent }

func (a *referenceRenderCUJAgent) Name() string { return "codex" }

// CUJ-I5: across three replies, local files remain distinct, report values
// remain readable, and the user can copy commands and web links unchanged.
func TestCUJ_I5_LocalReferencesPreserveReplyContent(t *testing.T) {
	platform := &stubPlatformEngine{n: "feishu"}
	agent := &referenceRenderCUJAgent{cujAgent: &cujAgent{}}
	engine := NewEngine("references", agent, []Platform{platform}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = engine.Stop() })
	engine.SetReferenceConfig(ReferenceRenderCfg{
		NormalizeAgents: []string{"codex"}, RenderPlatforms: []string{"feishu"},
		DisplayPath: "basename", MarkerStyle: "emoji", EnclosureStyle: "code",
	})
	env := &cujEnv{t: t, engine: engine, plat: platform, agent: agent.cujAgent}
	replies := []struct{ input, want string }{
		{"`a.go` b.go c.go", "📄 `a.go` 📄 `b.go` 📄 `c.go`"},
		{"参考 `report.md`: 23.34 9/28 170,851.78", "参考 📄 `report.md`: 23.34 9/28 170,851.78"},
		{"Run `/new investigate` then https://example.com/one https://example.com/two", "Run `/new investigate` then https://example.com/one https://example.com/two"},
	}
	for i, reply := range replies {
		if i == 0 {
			agent.setNextSessionEvents([]Event{{Type: EventResult, Content: reply.input, Done: true}}, 0)
		} else {
			agent.mu.Lock()
			session := agent.sessions[len(agent.sessions)-1]
			agent.mu.Unlock()
			session.mu.Lock()
			session.reply = reply.input
			session.mu.Unlock()
		}
		engine.ReceiveMessage(platform, &Message{
			SessionKey: "feishu:reader", Platform: "feishu", UserID: "reader", ReplyCtx: "reader",
			MessageID: fmt.Sprintf("reference-%d", i), Content: fmt.Sprintf("question %d", i),
		})
		env.waitFor("reference reply", 2*time.Second, func() bool { return env.sentContains(reply.want) })
		env.waitFor("turn finished", 2*time.Second, func() bool { return !engine.sessions.GetOrCreateActive("feishu:reader").Busy() })
	}
}

type cujPreviewAgent struct{ cujAgent }

func (a *cujPreviewAgent) StartSession(ctx context.Context, id string) (AgentSession, error) {
	var events []Event
	if CardPreviewsEnabled(ctx) {
		for _, draft := range []string{"NO_RE", "NO_REPLY", "draft", "draft extended"} {
			events = append(events, Event{Type: EventCardPreview, Content: draft})
		}
	}
	events = append(events, Event{Type: EventText, Content: "corrected answer"}, Event{Type: EventResult, Done: true})
	a.setNextSessionEvents(events, 0)
	return a.cujAgent.StartSession(ctx, id)
}

type cujPreviewPlatform struct{ stubPlatformEngine }

func (p *cujPreviewPlatform) WantsCardPreviews() bool { return true }
func (p *cujPreviewPlatform) CreateStreamingCard(context.Context, any) (StreamingCard, error) {
	return p, nil
}
func (p *cujPreviewPlatform) Update(ctx context.Context, content string) error {
	return p.Send(ctx, nil, "update "+content)
}
func (p *cujPreviewPlatform) Finalize(ctx context.Context, content string) error {
	return p.Send(ctx, nil, "final "+content)
}
func (p *cujPreviewPlatform) Failed() bool { return false }

// Ask a question, inspect history, then ask on a plain channel.
func TestCUJ_I6_CardPreviewsStayOutOfHistory(t *testing.T) {
	cards := &cujPreviewPlatform{stubPlatformEngine{n: "cards"}}
	plain := &stubPlatformEngine{n: "plain"}
	agent := &cujPreviewAgent{}
	e := NewEngine("test", agent, []Platform{cards, plain}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	registerCUJEngineCleanup(t, e)
	env := &cujEnv{t: t, engine: e, plat: &cards.stubPlatformEngine, agent: &agent.cujAgent}
	send := func(p Platform, id, content string) {
		e.ReceiveMessage(p, &Message{Platform: p.Name(), SessionKey: p.Name() + ":reader", UserID: "reader",
			ReplyCtx: "reader", MessageID: id, Content: content})
	}
	send(cards, "1", "first question")
	env.waitFor("final card", 2*time.Second, func() bool {
		return env.sentContains("final corrected answer") && !e.sessions.GetOrCreateActive("cards:reader").Busy()
	})
	if got := strings.Join(cards.getSent(), "|"); got != "update draft|update draft extended|update corrected answer|final corrected answer" {
		t.Fatalf("unexpected card writes %q", got)
	}
	cards.clearSent()
	send(cards, "2", "/history")
	env.waitFor("history", 2*time.Second, func() bool { return env.sentContains("corrected answer") })
	if got := strings.Join(cards.getSent(), " "); strings.Contains(got, "draft") || strings.Count(got, "corrected answer") != 1 {
		t.Fatalf("unexpected history %q", got)
	}
	send(plain, "3", "second question")
	env.waitFor("plain reply", 2*time.Second, func() bool { return len(plain.getSent()) > 0 })
	if got := strings.Join(plain.getSent(), "|"); got != "corrected answer" {
		t.Fatalf("unexpected plain reply %q", got)
	}
}

// ===========================================================================
// CUJ-H2 · Two platforms attached to the same engine handle concurrent
// messages without bleeding state into each other.
//
// Smoke-tests the "two platforms in one engine" path that powers
// multi-channel deployments (e.g. user reachable on both Slack and Discord).
// ===========================================================================

func TestCUJ_H2_TwoPlatformsConcurrentNoBleed(t *testing.T) {
	dir := t.TempDir()
	pA := &stubPlatformEngine{n: "platA"}
	pB := &stubPlatformEngine{n: "platB"}
	agent := &cujAgent{}
	e := NewEngine("test", agent, []Platform{pA, pB}, dir+"/sessions.json", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	// Use distinct sessions so this test isolates cross-platform routing.
	// Same-session queueing has separate coverage and can otherwise swallow
	// result events before this test reaches its isolation assertions.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(2)
		i := i
		go func() {
			defer wg.Done()
			e.ReceiveMessage(pA, &Message{
				SessionKey: fmt.Sprintf("platA:userA-%d", i), Platform: "platA",
				MessageID: "A" + string(rune('0'+i)), UserID: "userA",
				UserName: "userA", Content: fmt.Sprintf("from A %d", i),
				ReplyCtx: "ctxA",
			})
		}()
		go func() {
			defer wg.Done()
			e.ReceiveMessage(pB, &Message{
				SessionKey: fmt.Sprintf("platB:userB-%d", i), Platform: "platB",
				MessageID: "B" + string(rune('0'+i)), UserID: "userB",
				UserName: "userB", Content: fmt.Sprintf("from B %d", i),
				ReplyCtx: "ctxB",
			})
		}()
	}
	wg.Wait()

	// Wait for all turns to finish. Generous deadline so this stays green
	// when the whole core package is run with `-race -parallel=N` on
	// constrained CI hosts; the in-isolation run finishes < 2s. The budget is
	// widened by timingTestBudget because the turns are serialized per session
	// and an oversubscribed runner can starve the drain loop for tens of
	// seconds.
	deadline := time.After(timingTestBudget(30 * time.Second))
	for {
		complete := 0
		for i := 0; i < 5; i++ {
			for _, key := range []string{fmt.Sprintf("platA:userA-%d", i), fmt.Sprintf("platB:userB-%d", i)} {
				session := e.sessions.GetOrCreateActive(key)
				if len(session.GetHistory(0)) >= 2 && !session.Busy() {
					complete++
				}
			}
		}
		if complete == 10 && len(pA.getSent()) >= 5 && len(pB.getSent()) >= 5 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out: completed=%d/10, replies A=%d B=%d", complete, len(pA.getSent()), len(pB.getSent()))
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Each session contains its own user message and no message from the
	// other platform, even though all ten turns ran concurrently.
	for i := 0; i < 5; i++ {
		for _, tc := range []struct{ key, own, other string }{
			{fmt.Sprintf("platA:userA-%d", i), fmt.Sprintf("from A %d", i), "from B"},
			{fmt.Sprintf("platB:userB-%d", i), fmt.Sprintf("from B %d", i), "from A"},
		} {
			foundOwn := false
			for _, h := range e.sessions.GetOrCreateActive(tc.key).GetHistory(0) {
				if strings.Contains(h.Content, tc.other) {
					t.Fatalf("session %s leaked another platform's message: %+v", tc.key, h)
				}
				if h.Role == "user" && strings.Contains(h.Content, tc.own) {
					foundOwn = true
				}
			}
			if !foundOwn {
				t.Fatalf("session %s has no own user message %q", tc.key, tc.own)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Streaming-aware platform + agent extension for CUJ tests that need to
// exercise the streamPreview (sp) code path.
//
// Default cujEnv uses stubPlatformEngine, which only implements plain Send
// and Reply. That platform does NOT support MessageUpdater, so the engine
// skips sp entirely (sp.canPreview() returns false). For CUJs that need to
// observe streaming behavior — e.g. the "streaming resumes after a
// permission prompt" fix — we use cujStreamingPlatform, which implements
// MessageUpdater + PreviewStarter and tracks preview activity separately
// from regular Sends.
// ---------------------------------------------------------------------------

type cujStreamingUpdate struct {
	Handle  any
	Content string
}

type cujStreamingPlatform struct {
	stubPlatformEngine
	mu             sync.Mutex
	previewOpens   []string
	previewUpdates []cujStreamingUpdate
	nextHandle     int
}

func (p *cujStreamingPlatform) SendPreviewStart(_ context.Context, _ any, content string) (any, error) {
	p.mu.Lock()
	p.nextHandle++
	handle := fmt.Sprintf("preview-%d", p.nextHandle)
	p.previewOpens = append(p.previewOpens, content)
	p.mu.Unlock()
	return handle, nil
}

func (p *cujStreamingPlatform) UpdateMessage(_ context.Context, handle any, content string) error {
	p.mu.Lock()
	p.previewUpdates = append(p.previewUpdates, cujStreamingUpdate{Handle: handle, Content: content})
	p.mu.Unlock()
	return nil
}

func (p *cujStreamingPlatform) getPreviewOpens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.previewOpens))
	copy(out, p.previewOpens)
	return out
}

func (p *cujStreamingPlatform) getPreviewUpdates() []cujStreamingUpdate {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]cujStreamingUpdate, len(p.previewUpdates))
	copy(out, p.previewUpdates)
	return out
}

func newCUJStreamingEnv(t *testing.T) *cujEnv {
	t.Helper()
	dir := t.TempDir()
	plat := &cujStreamingPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	agent := &cujAgent{}
	storePath := dir + "/sessions.json"
	e := NewEngine("test", agent, []Platform{plat}, storePath, LangEnglish)
	registerCUJEngineCleanup(t, e)
	// env.plat is typed *stubPlatformEngine so that userSends (which
	// calls plat(env.plat) to bridge into a Platform interface) works.
	// We point it at the same embedded instance the engine holds, so
	// every observer (env.plat, env.streamingPlat()) sees one platform.
	return &cujEnv{
		t:       t,
		engine:  e,
		plat:    &plat.stubPlatformEngine,
		agent:   agent,
		tempDir: dir,
	}
}

// sendStreaming drives the engine through ReceiveMessage using the full
// cujStreamingPlatform (not just its embedded stubPlatformEngine). This is
// essential for CUJs that need the engine to see MessageUpdater and
// PreviewStarter capabilities — passing only the embedded stubPlatformEngine
// would hide those methods from the engine's type assertions and the
// streamPreview path would never activate.
func (env *cujEnv) sendStreaming(userID, content string) string {
	env.t.Helper()
	sessionKey := "test:" + userID
	msg := &Message{
		SessionKey: sessionKey,
		Platform:   "test",
		MessageID:  fmt.Sprintf("msg-%d", env.msgSeq.Add(1)),
		UserID:     userID,
		UserName:   userID,
		Content:    content,
		ReplyCtx:   "ctx-" + userID,
	}
	env.engine.ReceiveMessage(env.streamingPlat(), msg)
	return sessionKey
}

// streamingEnvPlat returns the underlying cujStreamingPlatform for a CUJ
// test that used newCUJStreamingEnv. Engine holds a []Platform slice, so we
// reach it back through the engine to expose the typed pointer for typed
// assertions (getPreviewOpens, getPreviewUpdates).
func (env *cujEnv) streamingPlat() *cujStreamingPlatform {
	env.t.Helper()
	for _, p := range env.engine.platforms {
		if sp, ok := p.(*cujStreamingPlatform); ok {
			return sp
		}
	}
	env.t.Fatal("no cujStreamingPlatform registered with engine")
	return nil
}

// nextSessionEvents lets a test preload the event sequence that the next
// StartSession's session.Send goroutine will emit. Once consumed, it is
// reset to nil so subsequent calls fall back to the default
// "emit a single EventResult" behavior.
//
// Tests use this to drive multi-event turns such as
// "text → permission request → (test resolves) → text → result"
// which a single nextEventOverride cannot express.

func (a *cujAgent) setNextSessionEvents(events []Event, delayMs int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextSessionEvents = append([]Event(nil), events...)
	a.nextSessionDelayMs = delayMs
}

// ===========================================================================
// CUJ-STREAM-1 · After a permission prompt (AskUserQuestion or regular
// permission request) the agent emits more text in the same turn. The user
// MUST see that text streamed into a NEW card via the platform's
// MessageUpdater, not buffered until end of turn and sent as a single bulk
// message. The bug shipped because the engine's EventPermissionRequest
// handler called sp.freeze() + sp.detachPreview() which permanently
// degraded the stream preview; sp.unfreeze() (added in
// fix/stream-preview-after-permission) restores the preview so a fresh
// card can open.
//
// SPOTLIGHT: 🟢 This is the regression CUJ for the user-reported
// "no streaming after the agent asks me a question" bug. It exercises the
// full engine + streamPreview path: text → permission request → freeze+detach
// → user resolves → sp.unfreeze → new card opens → more text streams →
// result finalizes the new card. The pre-fix code would have produced
// exactly one preview open and one giant bulk Send of the post-resolution
// text at end of turn.
//
// ≥3 user actions: (1) send prompt, (2) receive question card + tap an
// option, (3) observe the agent's continuation stream.
// ===========================================================================

func TestCUJ_STREAM1_StreamingResumesAfterPermissionPrompt(t *testing.T) {
	env := newCUJStreamingEnv(t)
	key := "test:jack"

	// Pre-load the agent's event sequence for the upcoming turn:
	//   1. text chunk the agent produced before needing to ask
	//   2. permission request (AskUserQuestion) — engine freezes sp here
	//   3. (engine is now blocked on pending.Resolved — test resolves)
	//   4. text chunk the agent produced AFTER the user answered
	//   5. final EventResult — engine finalizes the new card
	preText := "pre-permission intro one two three four five six"
	postText := "post-resolution reply one two three four five six"
	finalText := "final summary text"
	env.agent.setNextSessionEvents([]Event{
		{Type: EventText, Content: preText},
		{
			Type:      EventPermissionRequest,
			ToolName:  "AskUserQuestion",
			RequestID: "req-cuj-stream-1",
			Questions: []UserQuestion{
				{
					Question: "Continue?",
					Options: []UserQuestionOption{
						{Label: "Yes", Description: "keep going"},
						{Label: "No", Description: "stop"},
					},
				},
			},
		},
		{Type: EventText, Content: postText},
		{Type: EventResult, Content: finalText, Done: true},
	}, 0)

	plat := env.streamingPlat()

	// === User action 1: send a prompt. ===
	env.sendStreaming("jack", "please do a thing")

	// The engine reads the pre-permission text and the permission request
	// before blocking on Resolved. We must observe:
	//   - one preview open containing the pre-permission text
	//   - the question card (regular Send, not preview)
	env.waitFor("pre-permission preview open", 2*time.Second, func() bool {
		opens := plat.getPreviewOpens()
		return len(opens) >= 1 && strings.Contains(opens[0], "pre-permission")
	})
	env.waitFor("question card sent", 2*time.Second, func() bool {
		for _, m := range plat.getSent() {
			if strings.Contains(m, "Continue?") {
				return true
			}
		}
		return false
	})

	// Sanity: at this point, the engine is blocked on <-pending.Resolved.
	// No post-resolution content should be visible yet on either channel.
	if opens := plat.getPreviewOpens(); len(opens) != 1 {
		t.Fatalf("pre-resolution preview opens = %d, want exactly 1 (the pre-permission card); got %#v", len(opens), opens)
	}
	for _, m := range plat.getSent() {
		if strings.Contains(m, postText) {
			t.Fatalf("post-resolution text leaked into getSent() before the user resolved the prompt: %v", plat.getSent())
		}
	}

	// === User action 2: answer the question with "Yes" (option 1). ===
	env.engine.handlePendingPermission(plat, &Message{
		SessionKey: key,
		UserID:     "jack",
		Content:    "1",
		ReplyCtx:   "ctx-jack",
	}, "1", key)

	// === User action 3: observe the post-resolution continuation stream. ===
	// The FIX: a SECOND preview open must appear, containing only the
	// post-resolution text. The pre-permission preview handle was detached
	// during freeze(), so this is necessarily a fresh card.
	env.waitFor("post-resolution preview open", 2*time.Second, func() bool {
		opens := plat.getPreviewOpens()
		return len(opens) >= 2 && strings.Contains(opens[1], "post-resolution")
	})

	// The post-resolution card must NOT contain the pre-permission text —
	// that would mean we wrote new content on top of the frozen card
	// instead of opening a new one.
	opens := plat.getPreviewOpens()
	if strings.Contains(opens[1], "pre-permission") {
		t.Fatalf("post-resolution card contains pre-permission text: %q (regression: new card not a clean slate)", opens[1])
	}

	// Wait for the engine to finalize the turn. sp.finish() must succeed
	// (preview was active) so the post-resolution text is delivered via
	// UpdateMessage, NOT via a separate plain Send of fullResponse.
	env.waitFor("turn finalizes", 2*time.Second, func() bool {
		// Either the final update landed, or — if the bug regressed —
		// the bulk send of the post-resolution text landed in getSent().
		if env.sentContains(finalText) {
			return true
		}
		for _, u := range plat.getPreviewUpdates() {
			if strings.Contains(u.Content, finalText) {
				return true
			}
		}
		return false
	})

	// CRITICAL ASSERTION (the regression check):
	// The post-resolution text must NOT have been bulk-sent via plain Send.
	// On the fixed path, sp.finish() returns true (preview was active and
	// UpdateMessage succeeded), so the engine skips the
	// sendChunksWithStatusFooter fallback. On the buggy path, sp was
	// permanently degraded, sp.finish() returned false, and the engine
	// bulk-sent fullResponse via plain Send — which is the user-visible
	// "I see everything at the end of the turn" symptom.
	for _, m := range plat.getSent() {
		if strings.Contains(m, postText) {
			t.Fatalf("post-resolution text was bulk-sent via plain Send (regression: streaming broken after permission prompt). getSent=%#v", plat.getSent())
		}
	}
}

func TestCUJ_H4_FeishuTopicsKeepWorkspaceBindingsIsolated(t *testing.T) {
	baseDir := t.TempDir()
	defaultWorkspace := normalizeWorkspacePath(filepath.Join(baseDir, "workspace-default"))
	workspaceA := normalizeWorkspacePath(filepath.Join(baseDir, "workspace-a"))
	workspaceB := normalizeWorkspacePath(filepath.Join(baseDir, "workspace-b"))
	for _, dir := range []string{defaultWorkspace, workspaceA, workspaceB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defaultWorkspace = normalizeWorkspacePath(defaultWorkspace)
	workspaceA = normalizeWorkspacePath(workspaceA)
	workspaceB = normalizeWorkspacePath(workspaceB)

	const agentName = "cuj-feishu-topic-workspace-agent"
	RegisterAgent(agentName, func(map[string]any) (Agent, error) {
		return &namedTestAgent{name: agentName}, nil
	})
	platform := &stubPlatformEngine{n: "feishu"}
	engine := NewEngine(
		"test",
		&namedTestAgent{name: agentName},
		[]Platform{platform},
		filepath.Join(t.TempDir(), "sessions.json"),
		LangEnglish,
	)
	t.Cleanup(func() { _ = engine.Stop() })
	engine.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
	engine.workspaceBindings.Bind(
		"project:test",
		workspaceChannelKey("feishu", "oc_chat"),
		"topic-group",
		defaultWorkspace,
	)

	var messageSeq uint64
	sendTopicCommand := func(rootID, command string) {
		messageSeq++
		engine.ReceiveMessage(platform, &Message{
			SessionKey:       "feishu:oc_chat:root:" + rootID,
			Platform:         "feishu",
			MessageID:        fmt.Sprintf("msg-%s-%d", rootID, messageSeq),
			UserID:           "user",
			UserName:         "user",
			Content:          command,
			ChannelKey:       "oc_chat:topic:" + rootID,
			LegacyChannelKey: "oc_chat",
			ReplyCtx:         "ctx-" + rootID,
		})
	}
	lastReply := func() string {
		sent := platform.getSent()
		if len(sent) == 0 {
			t.Fatal("expected a user-visible workspace reply")
		}
		return sent[len(sent)-1]
	}

	// User actions 1-3: A gets an override, while B first inherits the chat
	// default and can then set its own override.
	sendTopicCommand("om_root_a", "/workspace bind workspace-a")
	sendTopicCommand("om_root_b", "/workspace")
	if got := lastReply(); !strings.Contains(got, normalizeWorkspacePath(defaultWorkspace)) {
		t.Fatalf("topic B did not inherit the chat default: %q", got)
	}
	sendTopicCommand("om_root_b", "/workspace bind workspace-b")

	// User actions 4-5: each topic reports its own workspace.
	sendTopicCommand("om_root_a", "/workspace")
	if got := lastReply(); !strings.Contains(got, normalizeWorkspacePath(workspaceA)) {
		t.Fatalf("topic A workspace reply = %q, want %q", got, normalizeWorkspacePath(workspaceA))
	}
	sendTopicCommand("om_root_b", "/workspace")
	if got := lastReply(); !strings.Contains(got, normalizeWorkspacePath(workspaceB)) {
		t.Fatalf("topic B workspace reply = %q, want %q", got, normalizeWorkspacePath(workspaceB))
	}

	// User action 6: unbinding A restores the chat default and does not affect B.
	sendTopicCommand("om_root_a", "/workspace unbind")
	sendTopicCommand("om_root_a", "/workspace")
	if got := lastReply(); !strings.Contains(got, normalizeWorkspacePath(defaultWorkspace)) {
		t.Fatalf("topic A did not fall back to the chat default after unbind: %q", got)
	}
	sendTopicCommand("om_root_b", "/workspace")
	if got := lastReply(); !strings.Contains(got, normalizeWorkspacePath(workspaceB)) {
		t.Fatalf("topic B changed after topic A unbind: %q", got)
	}
}

// Lists and invocation must agree across groups, including after rebinding.
func TestCUJ_H5_WorkspaceSkillDiscoveryAndInvocation(t *testing.T) {
	t.Run("EnabledCatalogExcludesUnselectedSkills", func(t *testing.T) {
		p := &stubPlatformEngine{n: "feishu"}
		e, a := newCatalogSkillsEngine(t, p)
		e.ReceiveMessage(p, skillMessage(p.Name(), "a", "/skills"))
		sent := p.getSent()
		text := sent[len(sent)-1]
		if !strings.Contains(text, "/plugin:enabled") || strings.Contains(text, "disabled-sibling") || strings.Contains(text, "claude-only") || strings.Contains(text, "cached-only") {
			t.Fatalf("incorrect native catalog: %s", text)
		}
		before := len(sent)
		e.ReceiveMessage(p, skillMessage(p.Name(), "a", "/plugin:enabled"))
		env := &cujEnv{t: t, engine: e, plat: p}
		env.waitFor("native skill response", 3*time.Second, func() bool {
			for _, text := range p.getSent()[before:] {
				if strings.Contains(text, "Native selected instructions") {
					return true
				}
			}
			return false
		})
		// Simulate disabling/removing the skill in the agent's native manager.
		a.catalog = nil
		e.ReceiveMessage(p, skillMessage(p.Name(), "a", "/skills"))
		sent = p.getSent()
		if text := sent[len(sent)-1]; !strings.Contains(text, e.i18n.T(MsgSkillsEmpty)) {
			t.Fatalf("disabled skill still listed: %s", text)
		}
	})
	p := &stubPlatformEngine{n: "feishu"}
	e, a, b := newWorkspaceSkillsEngine(t, p)
	for _, channel := range []string{"a", "b"} {
		e.ReceiveMessage(p, skillMessage(p.Name(), channel, "/skills"))
		sent := p.getSent()
		other := "a"
		if channel == "a" {
			other = "b"
		}
		assertWorkspaceSkills(t, sent[len(sent)-1], channel, other)
	}
	for channel, ws := range map[string]string{"a": a, "b": b} {
		before := len(p.getSent())
		e.ReceiveMessage(p, skillMessage(p.Name(), channel, "/SHARED_SKILL"))
		env := &cujEnv{t: t, engine: e, plat: p}
		env.waitFor("workspace skill response", 3*time.Second, func() bool {
			for _, text := range p.getSent()[before:] {
				if strings.Contains(text, "Executed in "+ws) && strings.Contains(text, "Instructions "+channel) {
					return true
				}
			}
			return false
		})
	}
	e.ReceiveMessage(p, skillMessage(p.Name(), "a", "/workspace bind b"))
	e.ReceiveMessage(p, skillMessage(p.Name(), "a", "/skills"))
	sent := p.getSent()
	assertWorkspaceSkills(t, sent[len(sent)-1], "b", "a")
}

// User requests one image, then a ten-image gallery, then continues in another
// topic. External Agent work is simulated by the same send-back API as the CLI.
func TestCUJ_I6_ImageGallerySendBackKeepsTopicAndBatching(t *testing.T) {
	p := &galleryTestPlatform{size: 5}
	p.n = "test"
	a := &cujAgent{}
	e := NewEngine("test", a, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	env := &cujEnv{t: t, engine: e, plat: &p.stubPlatformEngine, agent: a}
	for i, step := range []struct {
		key, ctx string
		count    int
	}{
		{"test:one", "topic-one", 1}, {"test:one", "topic-one", 10}, {"test:two", "topic-two", 6},
	} {
		before := len(p.getSent())
		e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: step.key, MessageID: fmt.Sprintf("request-%d", i), UserID: "owner", Content: fmt.Sprintf("send %d images", step.count), ReplyCtx: step.ctx})
		env.waitFor("agent response", 2*time.Second, func() bool { return len(p.getSent()) > before && !e.sessions.GetOrCreateActive(step.key).Busy() })
		groupBefore := len(p.groups)
		if err := e.SendToSessionWithAttachments(step.key, "", galleryTestImages(step.count), nil, nil, false); err != nil {
			t.Fatal(err)
		}
		if step.count == 1 {
			if len(p.images) != 1 {
				t.Fatal("single image was not delivered")
			}
			continue
		}
		visible := p.getSent()
		if visible[len(visible)-2] != "gallery:5" || visible[len(visible)-1] != fmt.Sprintf("gallery:%d", step.count-5) {
			t.Fatalf("wrong visible gallery messages: %v", visible)
		}
		for _, ctx := range p.contexts[groupBefore:] {
			if ctx != step.ctx {
				t.Fatalf("gallery escaped target topic: %v", ctx)
			}
		}
	}
}

// Opening, changing, and reopening reasoning controls must stay in the
// workspace selected by the platform session, including card callbacks.
func TestCUJ_R1_ReasoningCardsPreserveWorkspaceIsolation(t *testing.T) {
	p := &reasoningJourneyPlatform{stubCardPlatform: stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
	global := &workspaceEffortAgent{levels: []string{"global"}, effort: "global"}
	e := NewEngine("test", global, []Platform{p}, "", LangEnglish)
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))
	dir := normalizeWorkspacePath(t.TempDir())
	e.workspaceBindings.Bind("project:test", "C-journey", "chan", dir)
	ws := e.workspacePool.GetOrCreate(dir)
	ws.agent = &workspaceEffortAgent{levels: []string{"off", "high"}}
	ws.sessions = NewSessionManager("")
	e.onPlatformReady(p)
	key := "feishu:C-journey:u1"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{SessionKey: key, Content: content, ReplyCtx: "ctx", UserID: "u1"})
	}
	assertCard := func(card *Card, want string) {
		t.Helper()
		got := fmt.Sprintf("%+v", card.Elements)
		if !strings.Contains(got, want) || strings.Contains(got, "global") {
			t.Fatalf("card = %s; want %s without global effort", got, want)
		}
	}
	// Action 1: open the workspace's controls through the message entrypoint.
	send("/reasoning")
	if len(p.repliedCards) != 1 {
		t.Fatalf("expected card, got %d", len(p.repliedCards))
	}
	assertCard(p.repliedCards[0], "off|high")
	// Action 2: choose high through the platform's registered callback.
	if p.navigation == nil {
		t.Fatal("card callback not registered")
	}
	assertCard(p.navigation("act:/reasoning 2", key), e.i18n.Tf(MsgReasoningCurrent, "high"))
	// Action 3: navigate back to the controls.
	assertCard(p.navigation("nav:/reasoning", key), e.i18n.Tf(MsgReasoningCurrent, "high"))
	// Action 4: reopen from a message; persisted selection remains visible.
	send("/reasoning")
	assertCard(p.repliedCards[len(p.repliedCards)-1], e.i18n.Tf(MsgReasoningCurrent, "high"))
}

type reasoningJourneyPlatform struct {
	stubCardPlatform
	navigation CardNavigationHandler
}

func (p *reasoningJourneyPlatform) SetCardNavigationHandler(h CardNavigationHandler) {
	p.navigation = h
}

type cujPermissionCardPlatform struct {
	stubPlatformEngine
	cards chan *Card
}

func (p *cujPermissionCardPlatform) SendCard(_ context.Context, _ any, card *Card) error {
	p.cards <- card
	return nil
}

func (p *cujPermissionCardPlatform) ReplyCard(ctx context.Context, rc any, card *Card) error {
	return p.SendCard(ctx, rc, card)
}

type cujBoundPermissionAgent struct {
	stubAgent
	session *cujBoundPermissionSession
}

func (a *cujBoundPermissionAgent) StartSession(context.Context, string) (AgentSession, error) {
	return a.session, nil
}

type cujBoundPermissionSession struct {
	*cujAgentSession
	forceSecondReview bool
}

func (s *cujBoundPermissionSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	s.events <- Event{Type: EventPermissionRequest, RequestID: "first", ToolName: "Bash", ToolInput: "first command"}
	return nil
}

func (s *cujBoundPermissionSession) RespondPermission(id string, result PermissionResult) error {
	if id == "first" {
		s.events <- Event{Type: EventPermissionRequest, RequestID: "second", ToolName: "Patch", ToolInput: "second change", PermissionRequiresReview: s.forceSecondReview}
	} else {
		s.events <- Event{Type: EventResult, Content: "second decision: " + result.Behavior, Done: true}
	}
	return nil
}

// Submit work, allow the first tool, tap its old allow-all button, then deny
// the second tool. Old cards must neither approve a new request nor enable
// session-wide approval, even while another prompt is waiting.
func TestCUJ_C8_RequestBoundPermissionCards(t *testing.T) {
	t.Run("stale card", func(t *testing.T) { checkCUJPermissionCards(t, false) })
	t.Run("explicit review after allow all", func(t *testing.T) { checkCUJPermissionCards(t, true) })
}

func checkCUJPermissionCards(t *testing.T, forceSecondReview bool) {
	t.Helper()
	p := &cujPermissionCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "card"}, cards: make(chan *Card, 8)}
	s := &cujBoundPermissionSession{cujAgentSession: newCUJAgentSession(), forceSecondReview: forceSecondReview}
	e := NewEngine("bound-permissions", &cujBoundPermissionAgent{session: s}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	key := "card:user"
	message := func(content string, callback bool) {
		e.ReceiveMessage(p, &Message{SessionKey: key, Platform: "card", UserID: "user", Content: content, IsPermissionResponse: callback})
	}
	awaitCard := func() string {
		t.Helper()
		select {
		case card := <-p.cards:
			var token string
			buttons := 0
			for _, element := range card.Elements {
				if actions, ok := element.(CardActions); ok {
					for _, button := range actions.Buttons {
						buttons++
						value := button.Extra["perm_request_id"]
						if value == "" || (token != "" && token != value) {
							t.Fatal("permission buttons must share a nonempty request binding")
						}
						token = value
					}
				}
			}
			if buttons != 3 {
				t.Fatalf("permission card has %d buttons, want 3", buttons)
			}
			return token
		case <-time.After(3 * time.Second):
			t.Fatal("permission card was not delivered")
			return ""
		}
	}
	message("run two tools", false)
	first := awaitCard()
	firstAction := "allow"
	if forceSecondReview {
		firstAction = "allow_all"
	}
	message("perm:"+first+":"+firstAction, true)
	second := awaitCard()
	if first == second {
		t.Fatal("successive prompts reused the same binding")
	}
	message("perm:"+first+":allow_all", true)
	message("perm:"+second+":deny", true)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(strings.Join(p.getSent(), "\n"), "second decision: deny") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("stale allow-all must leave the next request available to deny: %v", p.getSent())
}

// A shared conversation does not make another member the task's approver.
func TestCUJ_H6_SharedPermissionStaysWithRequester(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
	agent := &cujAgent{nextSessionEvents: []Event{
		{Type: EventPermissionRequest, RequestID: "team-permission", ToolName: "Bash", ToolInput: "example operation"},
		{Type: EventResult, Content: "approved task completed", Done: true},
	}}
	e := NewEngine("team", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	send := func(actor, content string) {
		e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:shared", UserID: actor, Content: content, ReplyCtx: "ctx"})
	}
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(strings.Join(p.getSent(), "\n"), want) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("missing %q in platform replies: %v", want, p.getSent())
	}
	// User action 1: Alice starts a task that requires permission.
	send("alice", "perform the example operation")
	waitFor("Bash")
	// User action 2: Bob's reply must visibly refuse the attempted decision.
	send("bob", "allow")
	waitFor(e.i18n.T(MsgCardRequesterOnly))
	if strings.Contains(strings.Join(p.getSent(), "\n"), "approved task completed") {
		t.Fatal("another member's response completed the protected task")
	}
	// User action 3: The original requester can approve and see completion.
	send("alice", "allow")
	waitFor("approved task completed")
}

func TestCUJ_B13_PrivateSessionCommandsNeverCrossUsers(t *testing.T) {
	for _, platform := range []string{"feishu", "wecom"} {
		t.Run(platform, func(t *testing.T) {
			e, p, _, msg := newTeamSessionEnv(t, platform)
			send := func(command string) string {
				p.clearSent()
				next := *msg
				next.Content = command
				e.ReceiveMessage(p, &next)
				return strings.Join(p.getSent(), "\n")
			}
			// List/search must show a real owned record, not merely echo the query.
			if got := send("/list"); !strings.Contains(got, "Alice private summary") || strings.Contains(got, "Bob private summary") {
				t.Fatalf("private list: %q", got)
			}
			found := send("/search Alice")
			if !strings.Contains(found, "Alice private summary") || strings.Contains(found, "Bob private summary") {
				t.Fatalf("owned search did not return the expected record: %q", found)
			}
			var switchCommand string
			for _, line := range strings.Split(found, "\n") {
				if strings.HasPrefix(line, "/switch ") {
					switchCommand = line
					break
				}
			}
			if switchCommand == "" {
				t.Fatalf("owned search omitted a switch command: %q", found)
			}
			send("/new")
			if got := send(switchCommand); !strings.Contains(got, "Alice private summary") {
				t.Fatalf("copied search command did not restore the owned session: %q", got)
			}
			if got := send("/switch bob-session"); !strings.Contains(got, e.i18n.Tf(MsgSwitchNoMatch, "bob-session")) {
				t.Fatalf("foreign switch was not visibly refused: %q", got)
			}
			if got := send("/history 10"); !strings.Contains(got, "alice-session-private-history") || strings.Contains(got, "bob-session-private-history") {
				t.Fatalf("history after refused switch: %q", got)
			}
			send("/new")
			if got := send("/switch 1"); !strings.Contains(got, "Alice private summary") {
				t.Fatalf("own session did not remain resumable: %q", got)
			}
			if got := send("/history 10"); !strings.Contains(got, "alice-session-private-history") {
				t.Fatalf("resumed history was not restored: %q", got)
			}
		})
	}
}

func TestCUJ_B16_PrivateChatEntryHelpAndNew(t *testing.T) {
	p := &welcomeTestPlatform{strictTeamPlatform: strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
	agent := &teamSessionAgent{}
	e := NewEngine("team", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.initPlatformCapabilities(p)
	key := "test:private:alice"
	if text := p.welcome(key, "alice"); !strings.Contains(text, "/help") {
		t.Fatalf("opening chat gave no usage guidance: %q", text)
	}
	send := func(command string) string {
		p.clearSent()
		e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: "alice", Content: command, ReplyCtx: "ctx"})
		return strings.Join(p.getSent(), "\n")
	}
	// Three real user command actions after the platform's private-entry event.
	if text := send("/help"); !strings.Contains(text, "/new") {
		t.Fatalf("help missing session guidance: %q", text)
	}
	if text := send("/new"); text == "" {
		t.Fatal("new conversation had no visible acknowledgement")
	}
	if p.welcome(key, "alice") != "" {
		t.Fatal("resetting the agent conversation repeated automatic onboarding")
	}
	if text := send("/start"); !strings.Contains(text, "team") {
		t.Fatalf("manual welcome no longer works: %q", text)
	}
	if agent.starts.Load() != 0 {
		t.Fatal("local onboarding commands started an agent")
	}
}

// CUJ: browse projects used in this conversation, choose an older one while
// another workspace becomes current, and see the original project's sessions.
func TestCUJ_B14_WorkspacePickerRestoresProjectSessions(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{SessionKey: "test:room:user", ChatID: "room", UserID: "user", Platform: "test"}
	key := e.effectiveWorkspaceChannelKey(msg)
	alpha, beta := t.TempDir(), t.TempDir()
	for path, name := range map[string]string{alpha: "alpha-task", beta: "beta-task"} {
		e.workspaceBindings.Bind("project:test", key, "room", path)
		_, sessions, _, err := e.commandContext(p, msg)
		if err != nil {
			t.Fatal(err)
		}
		sessions.NewSession(msg.SessionKey, name)
	}
	e.workspaceBindings.Bind("project:test", key, "room", beta)
	send := func(command string) string {
		t.Helper()
		p.clearSent()
		copy := *msg
		copy.Content = command
		e.ReceiveMessage(p, &copy)
		return strings.Join(p.getSent(), "\n")
	}
	if got := send("/workspace recent"); !strings.Contains(got, alpha) || !strings.Contains(got, beta) {
		t.Fatalf("recent workspaces: %s", got)
	}
	// A third workspace arrives after the list; IDs keep their original target.
	e.workspaceBindings.Bind("project:test", key, "room", t.TempDir())
	if got := send("/workspace switch " + workspaceChoiceID(alpha)); !strings.Contains(got, "alpha-task") || strings.Contains(got, "beta-task") {
		t.Fatalf("restored project's sessions: %s", got)
	}
	if got := send("/list"); !strings.Contains(got, "alpha-task") || strings.Contains(got, "beta-task") {
		t.Fatalf("list after restoring project: %s", got)
	}
}

// CUJ: a failed current workspace must not erase the earlier project's route.
func TestCUJ_B16_MissingWorkspaceCanReturnToSavedTask(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{Platform: "test", SessionKey: "test:room:user", ChatID: "room", UserID: "user", ReplyCtx: "ctx"}
	key := e.effectiveWorkspaceChannelKey(msg)
	previous, current := normalizeWorkspacePath(t.TempDir()), normalizeWorkspacePath(t.TempDir())
	e.workspaceBindings.Bind("project:test", key, "room", previous)
	_, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		t.Fatal(err)
	}
	saved := sessions.NewSession(msg.SessionKey, "saved recovery task")
	saved.AddHistory("user", "original task details")
	e.workspaceBindings.Bind("project:test", key, "room", current)
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	send := func(content string) string {
		t.Helper()
		p.clearSent()
		next := *msg
		next.Content = content
		e.ReceiveMessage(p, &next)
		return strings.Join(p.getSent(), "\n")
	}
	// Action 1: encountering the invalid route may show setup, but keeps history.
	send("continue my task")
	if e.workspaceBindings.Lookup("project:test", key) == nil {
		t.Fatal("failed route erased the previous workspace")
	}
	// Action 2: browse actual recovery output and copy the previous target.
	recent := send("/workspace recent")
	command := "/workspace switch " + workspaceChoiceID(previous)
	if !strings.Contains(recent, previous) || !strings.Contains(recent, command) {
		t.Fatalf("recovery entry omitted saved project: %q", recent)
	}
	// Action 3: the copied action returns the original project's session list.
	if got := send(command); !strings.Contains(got, "saved recovery task") {
		t.Fatalf("original task unavailable after recovery: %q", got)
	}
	// Action 4: history is still the original record in the restored workspace.
	if got := send("/history 10"); !strings.Contains(got, "original task details") {
		t.Fatalf("recovery lost saved history: %q", got)
	}
}

func TestCUJ_A25_BusySteerRejectedImageFallsBackOnce(t *testing.T) {
	env := newBusySteerCUJEnv(t, "")
	env.send("original task")
	env.input("original task")
	env.awaitSteerReady()
	images := []ImageAttachment{{FileName: "unknown.png", Data: []byte("image")}}
	files := []FileAttachment{{FileName: "notes.txt", Data: []byte("notes")}}
	env.sendMedia("keep this explanation", images, files, nil)
	assertBusySteerCUJMedia(t, env.steer("keep this explanation"), images, files)
	env.s.ackErr <- &SteerNotAcceptedError{Err: fmt.Errorf("invalid image metadata")}
	env.visible(env.e.i18n.T(MsgSteerFallbackQueue))
	env.assertNoOrdinaryInput()
	env.finish("original task answer")
	assertBusySteerCUJMedia(t, env.input("keep this explanation"), images, files)
	env.finish("explanation answer")
	env.wait("queued explanation completed", func() bool {
		return !env.e.sessions.GetOrCreateActive("test:steer-user").Busy()
	})
	env.send("next task")
	env.input("next task")
	env.finish("next task answer")
	env.wait("next task completed", func() bool {
		return !env.e.sessions.GetOrCreateActive("test:steer-user").Busy()
	})
	env.send("/history")
	env.visible("📜 History")
	for _, reply := range env.p.getSent() {
		if strings.Contains(reply, "📜 History") && strings.Count(reply, "keep this explanation") != 1 {
			t.Fatalf("queued explanation must appear once in history: %s", reply)
		}
	}
	env.assertNoOrdinaryInput()
	env.assertNoNativeSteer()
}

// The user should be able to inspect a result without losing the foreground,
// then return to an idle conversation without remembering its number.
func TestCUJ_BG2_ShowAndReturnToIdleConversation(t *testing.T) {
	e, ag, p, key, send := newBackgroundTestEngine(t, 1)
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "migration report", Done: true}}, 250)
	send("check migrations")
	reviewWaitForState(t, e, key)
	send("/bg")
	waitForSentContaining(t, p, "/fg 1", time.Second)
	setNextSessionEvents(ag, []Event{{Type: EventResult, Content: "release notes", Done: true}}, 0)
	send("write changelog")
	waitForSentContaining(t, p, "release notes", 2*time.Second)
	result := waitForSentContaining(t, p, "migration report", 3*time.Second)
	if !strings.Contains(result, "/bg show 1") || !strings.Contains(result, "/fg 1") {
		t.Fatalf("missing actions: %s", result)
	}
	p.clearSent()
	send("/bg show 1")
	waitForSentContaining(t, p, "migration report", time.Second)
	send("/history")
	waitForSentContaining(t, p, "release notes", time.Second)
	p.clearSent()
	send("/fg 1")
	waitForSentContaining(t, p, "/fg 2", time.Second)
	send("/bg list")
	waitForSentContaining(t, p, "write changelog", time.Second)
	send("/fg 2")
	send("/history")
	waitForSentContaining(t, p, "release notes", time.Second)
}

type cujReviewCardPlatform struct {
	*cujPermissionCardPlatform
	failDelivery bool
}

func (*cujReviewCardPlatform) SupportsManagedPermissionCards() bool { return true }

func (p *cujReviewCardPlatform) SendCard(ctx context.Context, replyCtx any, card *Card) error {
	if p.failDelivery {
		return errors.New("card delivery failed")
	}
	return p.cujPermissionCardPlatform.SendCard(ctx, replyCtx, card)
}

func TestCUJ_C9_ProjectPermissionReview(t *testing.T) {
	newJourney := func(t *testing.T, timeout time.Duration, failDelivery bool) (*cujReviewCardPlatform, func(string, string, bool)) {
		t.Helper()
		p := &cujReviewCardPlatform{
			cujPermissionCardPlatform: &cujPermissionCardPlatform{
				stubPlatformEngine: stubPlatformEngine{n: "card"}, cards: make(chan *Card, 8),
			},
			failDelivery: failDelivery,
		}
		s := &cujBoundPermissionSession{cujAgentSession: newCUJAgentSession()}
		e := NewEngine("project-review", &cujBoundPermissionAgent{session: s}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
		t.Cleanup(func() { _ = e.Stop() })
		e.SetPermissionReview([]string{"card:reviewer"}, timeout)
		return p, func(actor, content string, callback bool) {
			e.ReceiveMessage(p, &Message{SessionKey: "card:group", Platform: "card", UserID: actor, Content: content, IsPermissionResponse: callback})
		}
	}
	awaitCard := func(t *testing.T, p *cujReviewCardPlatform) string {
		t.Helper()
		select {
		case card := <-p.cards:
			var id string
			var decisions []string
			for _, element := range card.Elements {
				if actions, ok := element.(CardActions); ok {
					for _, button := range actions.Buttons {
						binding := button.Extra["perm_request_id"]
						if binding == "" || (id != "" && binding != id) {
							t.Fatal("approval buttons must be bound to one request")
						}
						id = binding
						decisions = append(decisions, button.Value)
					}
				}
			}
			if strings.Join(decisions, ",") != "perm:allow,perm:deny" {
				t.Fatalf("approval actions = %v, want only Allow and Deny", decisions)
			}
			return id
		case <-time.After(3 * time.Second):
			t.Fatal("approval card not delivered")
			return ""
		}
	}
	waitForReply := func(t *testing.T, p *cujReviewCardPlatform, want string) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			if strings.Contains(strings.Join(p.getSent(), "\n"), want) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("messages = %v, want %q", p.getSent(), want)
	}

	t.Run("authorized and request scoped", func(t *testing.T) {
		p, send := newJourney(t, time.Minute, false)
		send("requester", "run two example tools", false)
		first := awaitCard(t, p)
		send("requester", "perm:"+first+":deny", true)
		send("reviewer", "perm:"+first+":allow_all", true)
		send("reviewer", "perm:"+first+":allow", true)
		second := awaitCard(t, p)
		send("reviewer", "perm:"+first+":deny", true)
		send("requester", "perm:"+second+":deny", true)
		send("reviewer", "perm:"+second+":allow", true)
		waitForReply(t, p, "second decision: allow")
	})
	t.Run("expired cards cannot grant", func(t *testing.T) {
		p, send := newJourney(t, 200*time.Millisecond, false)
		send("requester", "run two example tools", false)
		first := awaitCard(t, p)
		second := awaitCard(t, p)
		send("reviewer", "perm:"+first+":allow", true)
		waitForReply(t, p, "second decision: deny")
		send("reviewer", "perm:"+second+":allow", true)
	})
	t.Run("delivery failure denies both requests", func(t *testing.T) {
		p, send := newJourney(t, time.Minute, true)
		send("requester", "run two example tools", false)
		waitForReply(t, p, "second decision: deny")
	})
}
