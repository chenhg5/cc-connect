package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// midTurnAgentSession records sends like queuingAgentSession and advertises
// MidTurnInputSender, like an agent whose CLI reads input from one live stdin.
type midTurnAgentSession struct {
	*queuingAgentSession
	sendErr  error
	midTurns int
}

func newMidTurnSession(id string) *midTurnAgentSession {
	return &midTurnAgentSession{queuingAgentSession: newQueuingSession(id)}
}

func (s *midTurnAgentSession) SendMidTurn(prompt string, msgID string, images []ImageAttachment, files []FileAttachment) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sendMu.Lock()
	s.midTurns++
	s.sendMu.Unlock()
	return s.Send(prompt, msgID, images, files)
}

// busySteeringSession advertises UserInputSteerer, like an agent with a native steer RPC.
type busySteeringSession struct {
	*queuingAgentSession
	mu       sync.Mutex
	steered  []string
	steerOK  bool
	steerErr error
}

func (s *busySteeringSession) SteerUserInput(prompt string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerErr != nil || !s.steerOK {
		return false, s.steerErr
	}
	s.steered = append(s.steered, prompt)
	return true, nil
}

// midTurnResultSession completes every turn and also accepts mid-turn input,
// so the idle path can be checked against a capable agent.
type midTurnResultSession struct {
	*resultAgentSession
}

func (s *midTurnResultSession) SendMidTurn(prompt string, msgID string, images []ImageAttachment, files []FileAttachment) error {
	return s.Send(prompt, msgID, images, files)
}

// setupBusyInjectSession installs agentSession as the live agent for key and locks
// the session as if a turn were in flight.
func setupBusyInjectSession(t *testing.T, agentSession AgentSession) (*Engine, *stubPlatformEngine, *interactiveState, *Session) {
	t.Helper()
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetBusyAction(BusyActionInject)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "turn-ctx", busySession: session}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	if _, ok := session.TryLock(); !ok {
		t.Fatal("expected to lock session for busy setup")
	}
	t.Cleanup(func() { session.Unlock(0) })
	return e, p, state, session
}

func busyMessage(content string) *Message {
	return &Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "msg-busy",
		Content:    content,
		ReplyCtx:   "busy-ctx",
	}
}

func pendingCount(state *interactiveState) int {
	state.mu.Lock()
	defer state.mu.Unlock()
	return len(state.pendingMessages)
}

func sentContains(sent []string, want string) bool {
	for _, s := range sent {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

func TestBusyMessage_MidTurnSender_InjectsInsteadOfQueueing(t *testing.T) {
	sess := newMidTurnSession("busy-inject")
	e, p, state, session := setupBusyInjectSession(t, sess)
	accepted := false
	msg := busyMessage("also cover the error path")
	msg.OnAccepted = func() { accepted = true }

	e.ReceiveMessage(p, msg)

	sess.sendMu.Lock()
	calls := append([]string(nil), sess.sendCalls...)
	sess.sendMu.Unlock()
	if len(calls) != 1 || !strings.Contains(calls[0], "also cover the error path") {
		t.Fatalf("Send calls = %v, want one call carrying the message", calls)
	}
	if sess.midTurns != 1 {
		t.Fatalf("SendMidTurn calls = %d, want 1 (busy input must not go through plain Send)", sess.midTurns)
	}
	if n := pendingCount(state); n != 0 {
		t.Fatalf("pending messages = %d, want 0 (message must not be queued)", n)
	}
	sent := p.getSent()
	if !sentContains(sent, e.i18n.T(MsgMessageInjected)) {
		t.Fatalf("sent = %v, want MsgMessageInjected", sent)
	}
	if sentContains(sent, e.i18n.T(MsgMessageQueued)) {
		t.Fatalf("sent = %v, unexpected MsgMessageQueued", sent)
	}
	if !accepted {
		t.Fatal("OnAccepted was not called for the injected message")
	}
	hist := session.GetHistory(0)
	if len(hist) != 1 || hist[0].Role != "user" || hist[0].Content != "also cover the error path" {
		t.Fatalf("history = %#v, want the injected user message", hist)
	}
}

func TestBusyMessage_ConsecutiveMessagesAllInject(t *testing.T) {
	sess := newMidTurnSession("busy-inject-many")
	e, p, state, _ := setupBusyInjectSession(t, sess)

	for i, text := range []string{"first", "second", "third"} {
		msg := busyMessage(text)
		msg.MessageID = fmt.Sprintf("msg-busy-%d", i+1)
		e.ReceiveMessage(p, msg)
	}

	sess.sendMu.Lock()
	n := len(sess.sendCalls)
	sess.sendMu.Unlock()
	if n != 3 {
		t.Fatalf("Send calls = %d, want 3", n)
	}
	if q := pendingCount(state); q != 0 {
		t.Fatalf("pending messages = %d, want 0", q)
	}
}

func TestBusyMessage_UserInputSteerer_SteersTextIntoTurn(t *testing.T) {
	sess := &busySteeringSession{queuingAgentSession: newQueuingSession("busy-steer"), steerOK: true}
	e, p, state, _ := setupBusyInjectSession(t, sess)

	e.ReceiveMessage(p, busyMessage("use the staging config"))

	sess.mu.Lock()
	steered := append([]string(nil), sess.steered...)
	sess.mu.Unlock()
	if len(steered) != 1 || !strings.Contains(steered[0], "use the staging config") {
		t.Fatalf("steered = %v, want the message", steered)
	}
	sess.sendMu.Lock()
	sends := len(sess.sendCalls)
	sess.sendMu.Unlock()
	if sends != 0 {
		t.Fatalf("Send calls = %d, want 0 (steer must be used instead of Send)", sends)
	}
	if n := pendingCount(state); n != 0 {
		t.Fatalf("pending messages = %d, want 0", n)
	}
	if !sentContains(p.getSent(), e.i18n.T(MsgMessageInjected)) {
		t.Fatalf("sent = %v, want MsgMessageInjected", p.getSent())
	}
}

func TestBusyMessage_FallsBackToQueue(t *testing.T) {
	tests := []struct {
		name    string
		session func() AgentSession
		msg     func() *Message
		prep    func(*interactiveState)
	}{
		{
			name:    "agent without mid-turn support",
			session: func() AgentSession { return newQueuingSession("plain") },
		},
		{
			name: "send error",
			session: func() AgentSession {
				s := newMidTurnSession("send-err")
				s.sendErr = errors.New("broken pipe")
				return s
			},
		},
		{
			name: "steerer reports no active turn",
			session: func() AgentSession {
				return &busySteeringSession{queuingAgentSession: newQueuingSession("no-turn")}
			},
		},
		{
			name: "steerer error",
			session: func() AgentSession {
				return &busySteeringSession{queuingAgentSession: newQueuingSession("steer-err"), steerErr: errors.New("rpc closed")}
			},
		},
		{
			name: "steerer with attachment",
			session: func() AgentSession {
				return &busySteeringSession{queuingAgentSession: newQueuingSession("steer-img"), steerOK: true}
			},
			msg: func() *Message {
				m := busyMessage("see screenshot")
				m.Images = []ImageAttachment{{MimeType: "image/png", Data: []byte{1}}}
				return m
			},
		},
		{
			// Its turn answers by voice; an injected message would not.
			name:    "voice message",
			session: func() AgentSession { return newMidTurnSession("voice") },
			msg: func() *Message {
				m := busyMessage("spoken follow-up")
				m.FromVoice = true
				return m
			},
		},
		{
			// Earlier messages are already waiting; injecting this one would
			// let it overtake them.
			name:    "queue already non-empty",
			session: func() AgentSession { return newMidTurnSession("ordered") },
			prep: func(st *interactiveState) {
				st.pendingMessages = append(st.pendingMessages, queuedMessage{messageID: "earlier", content: "earlier"})
			},
		},
		{
			// /stop or a dying process is tearing the turn down; an injected
			// message would be acknowledged and then lost with it. The queue
			// keeps it for the restart path.
			name:    "turn is stopping",
			session: func() AgentSession { return newMidTurnSession("stopping") },
			prep: func(st *interactiveState) {
				st.stopped = true
				st.restartQueuedOnExit = true
			},
		},
		{
			// The live process still runs a turn of a Session that /new or
			// /cancel retired; the message belongs to the active Session.
			name:    "turn owned by a retired session",
			session: func() AgentSession { return newMidTurnSession("retired") },
			prep: func(st *interactiveState) {
				st.busySession = &Session{ID: "retired"}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, p, state, _ := setupBusyInjectSession(t, tt.session())
			if tt.prep != nil {
				tt.prep(state)
			}
			before := pendingCount(state)
			msg := busyMessage("follow-up")
			if tt.msg != nil {
				msg = tt.msg()
			}

			e.ReceiveMessage(p, msg)

			if got := pendingCount(state); got != before+1 {
				t.Fatalf("pending messages = %d, want %d", got, before+1)
			}
			sent := p.getSent()
			if !sentContains(sent, e.i18n.T(MsgMessageQueued)) {
				t.Fatalf("sent = %v, want MsgMessageQueued", sent)
			}
			if sentContains(sent, e.i18n.T(MsgMessageInjected)) {
				t.Fatalf("sent = %v, unexpected MsgMessageInjected", sent)
			}
		})
	}
}

func TestBusyMessage_AgentStillStarting_Queues(t *testing.T) {
	// The first message's agent process is still starting (placeholder state
	// with no agentSession yet): there is nothing to inject into, so the
	// message waits for the startup turn as before (issue #565).
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetBusyAction(BusyActionInject)
	key := "test:user1"
	state := &interactiveState{platform: p}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	session := e.sessions.GetOrCreateActive(key)
	if _, ok := session.TryLock(); !ok {
		t.Fatal("expected to lock session")
	}
	defer session.Unlock(0)

	e.ReceiveMessage(p, busyMessage("while starting"))

	if n := pendingCount(state); n != 1 {
		t.Fatalf("pending messages = %d, want 1", n)
	}
}

func TestIdleMessage_MidTurnSender_StartsNormalTurn(t *testing.T) {
	agentSession := &midTurnResultSession{resultAgentSession: newResultAgentSession("idle turn done")}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &resultAgent{session: agentSession}, []Platform{p}, "", LangEnglish)
	e.SetBusyAction(BusyActionInject)

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:user1",
		Platform:   "test",
		MessageID:  "msg-idle",
		Content:    "start the task",
		ReplyCtx:   "idle-ctx",
	})

	sent := waitForPlatformSend(p, 1, 3*time.Second)
	if len(sent) == 0 || sent[0] != "idle turn done" {
		t.Fatalf("sent = %v, want the turn result", sent)
	}
	if sentContains(sent, e.i18n.T(MsgMessageInjected)) {
		t.Fatalf("sent = %v, idle message must not be injected", sent)
	}
	if len(agentSession.sentPrompts) != 1 || !strings.Contains(agentSession.sentPrompts[0], "start the task") {
		t.Fatalf("prompts = %#v, want one normal turn", agentSession.sentPrompts)
	}
}

// busy_action defaults to "queue": even an agent that can take mid-turn input
// gets the message after the running turn, as before.
func TestBusyMessage_DefaultBusyActionQueues(t *testing.T) {
	sess := newMidTurnSession("default-queue")
	e, p, state, _ := setupBusyInjectSession(t, sess)
	e.SetBusyAction("")

	e.ReceiveMessage(p, busyMessage("follow-up"))

	if sess.midTurns != 0 {
		t.Fatalf("SendMidTurn calls = %d, want 0 with the default busy_action", sess.midTurns)
	}
	if n := pendingCount(state); n != 1 {
		t.Fatalf("pending messages = %d, want 1", n)
	}
	if !sentContains(p.getSent(), e.i18n.T(MsgMessageQueued)) {
		t.Fatalf("sent = %v, want MsgMessageQueued", p.getSent())
	}
}

func TestSetBusyAction_Normalizes(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	if e.busyAction != BusyActionQueue {
		t.Fatalf("default busyAction = %q, want %q", e.busyAction, BusyActionQueue)
	}
	for in, want := range map[string]string{
		"inject":   BusyActionInject,
		" INJECT ": BusyActionInject,
		"queue":    BusyActionQueue,
		"":         BusyActionQueue,
		"drop":     BusyActionQueue,
	} {
		e.SetBusyAction(in)
		if e.busyAction != want {
			t.Fatalf("SetBusyAction(%q) = %q, want %q", in, e.busyAction, want)
		}
	}
}

func TestBusyActionConcurrentReload(t *testing.T) {
	e := &Engine{busyAction: BusyActionQueue}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				e.SetBusyAction(BusyActionInject)
				value := e.getBusyAction()
				if value != BusyActionQueue && value != BusyActionInject {
					t.Errorf("invalid busy action %q", value)
				}
				e.SetBusyAction(BusyActionQueue)
			}
		}()
	}
	wg.Wait()
}

type perTurnMidTurnSession struct {
	*midTurnAgentSession
}

func (s *perTurnMidTurnSession) SpawnsProcessPerTurn() bool { return true }

func TestBusyMessage_PerTurnProcessSessionQueues(t *testing.T) {
	sess := &perTurnMidTurnSession{midTurnAgentSession: newMidTurnSession("per-turn")}
	e, p, state, _ := setupBusyInjectSession(t, sess)

	e.ReceiveMessage(p, busyMessage("do not spawn a second process"))

	if sess.midTurns != 0 {
		t.Fatalf("SendMidTurn calls = %d, want 0 for PerTurnProcessSession", sess.midTurns)
	}
	if n := pendingCount(state); n != 1 {
		t.Fatalf("pending messages = %d, want 1 queued", n)
	}
	if !sentContains(p.getSent(), e.i18n.T(MsgMessageQueued)) {
		t.Fatalf("sent = %v, want MsgMessageQueued", p.getSent())
	}
}

func TestBusyMessage_InjectedRecordsTaskLifecycle(t *testing.T) {
	sess := newMidTurnSession("busy-lifecycle")
	e, p, _, _ := setupBusyInjectSession(t, sess)
	msg := busyMessage("track injection lifecycle")
	msg.UserID = "user1"
	msg.MessageID = "msg-inject-status"

	e.ReceiveMessage(p, msg)

	status, ok := e.taskStatuses.Get(msg.SessionKey, msg.MessageID)
	if !ok || status.Phase != TaskCompleted || status.Delivery != DeliveryDelivered || status.ActorID != "user1" {
		t.Fatalf("task status = (%+v, %v), want completed/delivered for user1", status, ok)
	}
}

func TestBusyMessage_CommittedInbound(t *testing.T) {
	setup := func(t *testing.T, as AgentSession) (*Engine, *strictLegacyTestPlatform, *interactiveState, *Session) {
		t.Helper()
		e, p := newCommittedInboundEngine(t)
		e.SetBusyAction(BusyActionInject)
		const key = "test:room:alice"
		session := e.sessions.GetOrCreateActive(key)
		state := &interactiveState{
			agentSession:                 as,
			platform:                     p,
			replyCtx:                     "turn-ctx",
			busySession:                  session,
			currentTurnUserMessageTimeMs: 1000,
		}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()
		if _, ok := session.TryLock(); !ok {
			t.Fatal("expected to lock session for busy setup")
		}
		t.Cleanup(func() { session.Unlock(0) })
		return e, p, state, session
	}

	t.Run("injects and consumes receipt", func(t *testing.T) {
		sess := newMidTurnSession("committed-inject")
		e, p, state, _ := setup(t, sess)
		tok, err := e.AdmitInbound(committedRequest(p, "msg-inject", 2000))
		if err != nil {
			t.Fatal(err)
		}
		// Advance the turn watermark after admission so timestamp alone would
		// look stale; committed admission must still inject.
		state.mu.Lock()
		state.currentTurnUserMessageTimeMs = 5000
		state.mu.Unlock()
		msg := committedMessage("msg-inject", 2000)
		msg.Content = "follow-up"
		msg.ReplyCtx = "ctx"
		if err := e.ReceiveAdmittedMessage(p, msg, []*InboundAdmission{tok}); err != nil {
			t.Fatal(err)
		}
		if sess.midTurns != 1 || pendingCount(state) != 0 {
			t.Fatalf("midTurns=%d pending=%d, want 1 and 0", sess.midTurns, pendingCount(state))
		}
		if tok.inboundPending {
			t.Fatal("committed inbound token still pending after injection")
		}
		if !sentContains(p.getSent(), e.i18n.T(MsgMessageInjected)) {
			t.Fatalf("sent = %v, want MsgMessageInjected", p.getSent())
		}
		status, ok := e.taskStatuses.Get(msg.SessionKey, msg.MessageID)
		if !ok || status.Phase != TaskCompleted || status.Delivery != DeliveryDelivered {
			t.Fatalf("task status = (%+v, %v), want completed/delivered", status, ok)
		}
	})

	t.Run("falls back to queue preserving receipt", func(t *testing.T) {
		sess := &busySteeringSession{queuingAgentSession: newQueuingSession("committed-fallback"), steerOK: false}
		e, p, state, _ := setup(t, sess)
		tok, err := e.AdmitInbound(committedRequest(p, "msg-fallback", 2000))
		if err != nil {
			t.Fatal(err)
		}
		msg := committedMessage("msg-fallback", 2000)
		msg.Content = "queued supplement"
		msg.ReplyCtx = "ctx"
		if err := e.ReceiveAdmittedMessage(p, msg, []*InboundAdmission{tok}); err != nil {
			t.Fatal(err)
		}
		if pendingCount(state) != 1 || !tok.inboundPending {
			t.Fatalf("pending=%d inboundPending=%v, want 1 and true", pendingCount(state), tok.inboundPending)
		}
		state.mu.Lock()
		receipt := state.pendingMessages[0].committedInboundReceipt
		state.mu.Unlock()
		if err := e.admissions.handoffInbound(receipt, p, msg.SessionKey, msg.UserID); err != nil {
			t.Fatalf("handoffInbound after fallback failed: %v", err)
		}
		if tok.inboundPending {
			t.Fatal("committed inbound token still pending after queued handoff")
		}
	})

	t.Run("rejects reset generation without queueing or sending", func(t *testing.T) {
		sess := newMidTurnSession("committed-reset")
		e, p, state, session := setup(t, sess)
		tok, err := e.AdmitInbound(committedRequest(p, "msg-reset", 2000))
		if err != nil {
			t.Fatal(err)
		}
		lease, err := e.admissions.reserve([]*InboundAdmission{tok})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := e.admissions.claim(lease)
		if err != nil {
			t.Fatal(err)
		}
		e.admissions.resetGeneration("test:room:alice")
		msg := committedMessage("msg-reset", 2000)
		msg.Content = "stale after reset"
		msg.ReplyCtx = "ctx"
		msg.committedInboundReceipt = receipt
		if !e.injectMessageIntoBusyTurn(p, msg, "test:room:alice", session, e.sessions) {
			t.Fatal("reset generation should be handled without falling back to queue")
		}
		if sess.midTurns != 0 || pendingCount(state) != 0 {
			t.Fatalf("midTurns=%d pending=%d, want 0 and 0", sess.midTurns, pendingCount(state))
		}
		if !sentContains(p.getSent(), e.i18n.T(MsgMessageAdmissionUnavailable)) {
			t.Fatalf("sent = %v, want MsgMessageAdmissionUnavailable", p.getSent())
		}
	})

	t.Run("rolls back reservation on failed delivery for queue fallback", func(t *testing.T) {
		sess := newMidTurnSession("committed-send-err")
		sess.sendErr = errors.New("pipe closed")
		e, p, state, _ := setup(t, sess)
		tok, err := e.AdmitInbound(committedRequest(p, "msg-rollback", 2000))
		if err != nil {
			t.Fatal(err)
		}
		msg := committedMessage("msg-rollback", 2000)
		msg.Content = "retry via queue"
		msg.ReplyCtx = "ctx"
		if err := e.ReceiveAdmittedMessage(p, msg, []*InboundAdmission{tok}); err != nil {
			t.Fatal(err)
		}
		if pendingCount(state) != 1 || !tok.inboundPending || tok.inboundSending {
			t.Fatalf("pending=%d inboundPending=%v inboundSending=%v, want 1/true/false", pendingCount(state), tok.inboundPending, tok.inboundSending)
		}
		state.mu.Lock()
		receipt := state.pendingMessages[0].committedInboundReceipt
		state.mu.Unlock()
		if err := e.admissions.handoffInbound(receipt, p, msg.SessionKey, msg.UserID); err != nil {
			t.Fatalf("handoffInbound after rollback failed: %v", err)
		}
		if tok.inboundPending || tok.inboundSending {
			t.Fatalf("token still pending/sending after handoff: pending=%v sending=%v", tok.inboundPending, tok.inboundSending)
		}
	})
}

type barrierQueuedInboundPlatform struct {
	*accessControlledStrictVoicePlatform
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	drops   []string
	once    sync.Once
}

func (p *barrierQueuedInboundPlatform) ReportInputQueued(context.Context, any) {
	p.once.Do(func() { close(p.entered) })
	<-p.release
}

func (p *barrierQueuedInboundPlatform) ReportDropped(_ context.Context, _ any, reason string) {
	p.mu.Lock()
	p.drops = append(p.drops, reason)
	p.mu.Unlock()
}

func (p *barrierQueuedInboundPlatform) getDrops() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.drops...)
}

type hookMidTurnSession struct {
	*midTurnAgentSession
	onSend func()
}

func (s *hookMidTurnSession) SendMidTurn(prompt, msgID string, images []ImageAttachment, files []FileAttachment) error {
	if s.onSend != nil {
		s.onSend()
	}
	return s.midTurnAgentSession.SendMidTurn(prompt, msgID, images, files)
}

func TestBusyMessage_CommittedInboundBarrierBeforeDelivery(t *testing.T) {
	const key = "test:room:alice"
	cases := []struct {
		name    string
		steerer bool
		mutate  func(*Engine, *barrierQueuedInboundPlatform)
	}{
		{name: "mid-turn reset generation", mutate: func(e *Engine, _ *barrierQueuedInboundPlatform) {
			e.admissions.resetGeneration(key)
		}},
		{name: "mid-turn revoke actor", mutate: func(_ *Engine, p *barrierQueuedInboundPlatform) {
			p.allowed.Store(false)
		}},
		{name: "steerer reset generation", steerer: true, mutate: func(e *Engine, _ *barrierQueuedInboundPlatform) {
			e.admissions.resetGeneration(key)
		}},
		{name: "steerer revoke actor", steerer: true, mutate: func(_ *Engine, p *barrierQueuedInboundPlatform) {
			p.allowed.Store(false)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := &accessControlledStrictVoicePlatform{
				strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}},
			}
			base.allowed.Store(true)
			p := &barrierQueuedInboundPlatform{
				accessControlledStrictVoicePlatform: base,
				entered:                             make(chan struct{}),
				release:                             make(chan struct{}),
			}
			var as AgentSession
			var midSess *midTurnAgentSession
			var steerSess *busySteeringSession
			if tc.steerer {
				steerSess = &busySteeringSession{queuingAgentSession: newQueuingSession("barrier-steer"), steerOK: true}
				as = steerSess
			} else {
				midSess = newMidTurnSession("barrier-mid")
				as = midSess
			}
			e := NewEngine("barrier-test", &stubAgent{}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			if err := e.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.Stop() })
			e.SetBusyAction(BusyActionInject)
			session := e.sessions.GetOrCreateActive(key)
			state := &interactiveState{
				agentSession:                 as,
				platform:                     p,
				replyCtx:                     "turn-ctx",
				busySession:                  session,
				currentTurnUserMessageTimeMs: 1000,
			}
			e.interactiveMu.Lock()
			e.interactiveStates[key] = state
			e.interactiveMu.Unlock()
			if _, ok := session.TryLock(); !ok {
				t.Fatal("expected to lock session for busy setup")
			}
			t.Cleanup(func() { session.Unlock(0) })

			tok, err := e.AdmitInbound(committedRequest(p, "msg-barrier", 2000))
			if err != nil {
				t.Fatal(err)
			}
			msg := committedMessage("msg-barrier", 2000)
			msg.Content = "do not deliver after barrier"
			msg.ReplyCtx = "ctx"
			done := make(chan error, 1)
			go func() {
				done <- e.ReceiveAdmittedMessage(p, msg, []*InboundAdmission{tok})
			}()
			select {
			case <-p.entered:
			case <-time.After(5 * time.Second):
				close(p.release)
				t.Fatal("timed out waiting for ReportInputQueued barrier")
			}
			tc.mutate(e, p)
			close(p.release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if midSess != nil {
				midSess.sendMu.Lock()
				calls := midSess.midTurns
				midSess.sendMu.Unlock()
				if calls != 0 {
					t.Fatalf("SendMidTurn calls = %d, want 0", calls)
				}
			}
			if steerSess != nil {
				steerSess.mu.Lock()
				calls := len(steerSess.steered)
				steerSess.mu.Unlock()
				if calls != 0 {
					t.Fatalf("SteerUserInput calls = %d, want 0", calls)
				}
			}
			if pendingCount(state) != 0 {
				t.Fatalf("pending = %d, want 0", pendingCount(state))
			}
			if tok.inboundPending || tok.inboundSending {
				t.Fatalf("token state pending=%v sending=%v, want false/false", tok.inboundPending, tok.inboundSending)
			}
			if drops := p.getDrops(); len(drops) != 1 || drops[0] != "cancelled" {
				t.Fatalf("drops = %v, want [cancelled]", drops)
			}
			if !sentContains(p.getSent(), e.i18n.T(MsgMessageAdmissionUnavailable)) {
				t.Fatalf("sent = %v, want MsgMessageAdmissionUnavailable", p.getSent())
			}
		})
	}
}

func TestBusyMessage_CommittedInboundRollbackRefusedOnRevokeOrReset(t *testing.T) {
	const key = "test:room:alice"
	for _, tc := range []struct {
		name   string
		mutate func(*Engine, *barrierQueuedInboundPlatform)
	}{
		{name: "reset during failed send", mutate: func(e *Engine, _ *barrierQueuedInboundPlatform) {
			e.admissions.resetGeneration(key)
		}},
		{name: "revoke during failed send", mutate: func(_ *Engine, p *barrierQueuedInboundPlatform) {
			p.allowed.Store(false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &accessControlledStrictVoicePlatform{
				strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}},
			}
			base.allowed.Store(true)
			p := &barrierQueuedInboundPlatform{
				accessControlledStrictVoicePlatform: base,
				entered:                             make(chan struct{}),
				release:                             make(chan struct{}),
			}
			close(p.release)
			midSess := newMidTurnSession("rollback-refused")
			midSess.sendErr = errors.New("write failed")
			e := NewEngine("rollback-refused-test", &stubAgent{}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			if err := e.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.Stop() })
			e.SetBusyAction(BusyActionInject)
			sess := &hookMidTurnSession{midTurnAgentSession: midSess, onSend: func() {
				tc.mutate(e, p)
			}}
			session := e.sessions.GetOrCreateActive(key)
			state := &interactiveState{
				agentSession:                 sess,
				platform:                     p,
				replyCtx:                     "turn-ctx",
				busySession:                  session,
				currentTurnUserMessageTimeMs: 1000,
			}
			e.interactiveMu.Lock()
			e.interactiveStates[key] = state
			e.interactiveMu.Unlock()
			if _, ok := session.TryLock(); !ok {
				t.Fatal("expected to lock session for busy setup")
			}
			t.Cleanup(func() { session.Unlock(0) })

			tok, err := e.AdmitInbound(committedRequest(p, "msg-rollback-refused", 2000))
			if err != nil {
				t.Fatal(err)
			}
			msg := committedMessage("msg-rollback-refused", 2000)
			msg.Content = "do not requeue after revoke or reset"
			msg.ReplyCtx = "ctx"
			if err := e.ReceiveAdmittedMessage(p, msg, []*InboundAdmission{tok}); err != nil {
				t.Fatal(err)
			}
			if pendingCount(state) != 0 {
				t.Fatalf("pending = %d, want 0", pendingCount(state))
			}
			if tok.inboundPending || tok.inboundSending {
				t.Fatalf("token state pending=%v sending=%v, want false/false", tok.inboundPending, tok.inboundSending)
			}
			if drops := p.getDrops(); len(drops) != 1 || drops[0] != "cancelled" {
				t.Fatalf("drops = %v, want [cancelled]", drops)
			}
			if !sentContains(p.getSent(), e.i18n.T(MsgMessageAdmissionUnavailable)) {
				t.Fatalf("sent = %v, want MsgMessageAdmissionUnavailable", p.getSent())
			}
		})
	}
}
