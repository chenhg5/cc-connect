package core

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

type apiSessionEntry struct {
	Project        string `json:"project"`
	SessionKey     string `json:"session_key"`
	SupportsResume bool   `json:"supports_resume"`
	ViewerPinned   bool   `json:"viewer_pinned"`
}

func fetchAPISessions(t *testing.T, api *APIServer) []apiSessionEntry {
	t.Helper()
	rec := httptest.NewRecorder()
	api.handleSessions(rec, httptest.NewRequest(http.MethodGet, "/sessions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("sessions status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var listed []apiSessionEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	return listed
}

type pinBusyTurnSession struct {
	id            string
	alive         atomic.Bool
	events        chan Event
	closed        chan struct{}
	closeOnce     sync.Once
	permResponded chan PermissionResult
	sendStarted   chan struct{}
	holdSend      chan struct{}
}

func newPinBusyTurnSession(id string) *pinBusyTurnSession {
	s := &pinBusyTurnSession{
		id:            id,
		events:        make(chan Event, 8),
		closed:        make(chan struct{}),
		permResponded: make(chan PermissionResult, 1),
	}
	s.alive.Store(true)
	return s
}

func (s *pinBusyTurnSession) Send(_ string, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	if s.sendStarted != nil {
		close(s.sendStarted)
	}
	if s.holdSend != nil {
		<-s.holdSend
		s.events <- Event{Type: EventResult, Content: "turn done", SessionID: s.id, Done: true}
		return nil
	}
	s.events <- Event{
		Type:      EventPermissionRequest,
		RequestID: "req-unpin-1",
		ToolName:  "Bash",
		ToolInput: "echo ok",
	}
	return nil
}

func (s *pinBusyTurnSession) RespondPermission(_ string, res PermissionResult) error {
	s.permResponded <- res
	s.events <- Event{Type: EventResult, Content: "turn done", SessionID: s.id, Done: true}
	return nil
}

func (s *pinBusyTurnSession) Events() <-chan Event     { return s.events }
func (s *pinBusyTurnSession) CurrentSessionID() string { return s.id }
func (s *pinBusyTurnSession) Alive() bool              { return s.alive.Load() }
func (s *pinBusyTurnSession) Close() error {
	s.closeOnce.Do(func() {
		s.alive.Store(false)
		close(s.events)
		close(s.closed)
	})
	return nil
}

type nativeResumeStubAgent struct {
	*stubAgent
	supports bool
}

func (a *nativeResumeStubAgent) SupportsNativeResume() bool { return a.supports }

type nativeResumeControllableSession struct {
	*controllableAgentSession
	supports bool
}

func (s *nativeResumeControllableSession) SupportsNativeResume() bool { return s.supports }

func TestResumeAwareIdleTimeouts_DistinguishesResumeCapability(t *testing.T) {
	resumeEng := newTestEngine()
	resumeEng.agent = &nativeResumeStubAgent{stubAgent: &stubAgent{}, supports: true}
	resumeEng.SetResumeAwareIdleTimeouts(25*time.Millisecond, 250*time.Millisecond)

	resumeKey := "test:resume"
	resumeSess := &nativeResumeControllableSession{controllableAgentSession: newControllableSession("r1"), supports: true}
	resumeState := &interactiveState{agentSession: resumeSess, eventsNeedResync: false}
	resumeEng.interactiveMu.Lock()
	resumeEng.interactiveStates[resumeKey] = resumeState
	resumeEng.interactiveMu.Unlock()

	resumeEng.scheduleAgentSessionIdleClose(resumeKey, resumeState)
	select {
	case <-resumeSess.closed:
	case <-time.After(150 * time.Millisecond):
		t.Fatal("expected native-resume session to close within short idle timeout")
	}

	noResumeEng := newTestEngine()
	noResumeEng.agent = &nativeResumeStubAgent{stubAgent: &stubAgent{}, supports: false}
	noResumeEng.SetResumeAwareIdleTimeouts(25*time.Millisecond, 180*time.Millisecond)

	noResumeKey := "test:no-resume"
	noResumeSess := &nativeResumeControllableSession{controllableAgentSession: newControllableSession("nr1"), supports: false}
	noResumeState := &interactiveState{agentSession: noResumeSess, eventsNeedResync: false}
	noResumeEng.interactiveMu.Lock()
	noResumeEng.interactiveStates[noResumeKey] = noResumeState
	noResumeEng.interactiveMu.Unlock()

	noResumeEng.scheduleAgentSessionIdleClose(noResumeKey, noResumeState)
	select {
	case <-noResumeSess.closed:
		t.Fatal("non-resume session closed too early inside short resume window")
	case <-time.After(80 * time.Millisecond):
	}
	select {
	case <-noResumeSess.closed:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("expected non-resume session to close after longer idle timeout")
	}
}

func TestViewerPin_ExtendsIdleCloseAndUnpinSchedulesClose(t *testing.T) {
	e := newTestEngine()
	e.SetAgentSessionIdleTimeout(25 * time.Millisecond)

	key := "test:pinned"
	sess := newControllableSession("p1")
	state := &interactiveState{agentSession: sess, eventsNeedResync: false}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	status, ok := e.PinSession(key, 180*time.Millisecond)
	if !ok || !status.Pinned || status.CapReached {
		t.Fatalf("unexpected initial pin status: ok=%v status=%+v", ok, status)
	}
	e.scheduleAgentSessionIdleClose(key, state)

	select {
	case <-sess.closed:
		t.Fatal("session closed while actively pinned")
	case <-time.After(75 * time.Millisecond):
	}

	if !e.UnpinSession(key) {
		t.Fatal("expected UnpinSession to find active session")
	}
	select {
	case <-sess.closed:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("expected session to close promptly after unpin")
	}
	waitForInteractiveStateRemoved(t, e, key)
}

func TestViewerPin_HardCapEnforcedUntilReset(t *testing.T) {
	e := newTestEngine()
	e.SetAgentSessionIdleTimeout(140 * time.Millisecond)
	e.SetMaxViewerPinDuration(60 * time.Millisecond)

	key := "test:capped"
	sess := newControllableSession("c1")
	state := &interactiveState{agentSession: sess, eventsNeedResync: false}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	status, ok := e.PinSession(key, 100*time.Millisecond)
	if !ok || !status.Pinned || status.CapReached || status.CapAt == nil {
		t.Fatalf("unexpected initial pin status: ok=%v status=%+v", ok, status)
	}
	e.scheduleAgentSessionIdleClose(key, state)

	deadline := time.Now().Add(120 * time.Millisecond)
	var capped ViewerPinStatus
	for time.Now().Before(deadline) {
		status, ok = e.PinSession(key, 100*time.Millisecond)
		if ok && status.CapReached {
			capped = status
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !capped.CapReached || capped.Pinned {
		t.Fatalf("expected viewer pin to hit hard cap, got %+v", capped)
	}

	select {
	case <-sess.closed:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("expected idle session to close once viewer pin hard cap was reached")
	}

	// Simulate starting a fresh turn resetting the pin cap budget.
	freshSess := newControllableSession("c2")
	freshState := &interactiveState{agentSession: freshSess, eventsNeedResync: false}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = freshState
	e.interactiveMu.Unlock()

	freshStatus, ok := e.PinSession(key, 40*time.Millisecond)
	if !ok || !freshStatus.Pinned || freshStatus.CapReached {
		t.Fatalf("expected new session turn to have a fresh pin budget, got ok=%v status=%+v", ok, freshStatus)
	}
}

func TestViewerPin_RepeatedRenewalsHoldPastIdleThenCloseAtCap(t *testing.T) {
	e := newTestEngine()
	e.SetAgentSessionIdleTimeout(25 * time.Millisecond)
	e.SetMaxViewerPinDuration(90 * time.Millisecond)

	key := "test:renew-cap"
	sess := newControllableSession("rc1")
	state := &interactiveState{agentSession: sess, eventsNeedResync: false}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	if _, ok := e.PinSession(key, 45*time.Millisecond); !ok {
		t.Fatal("initial pin failed")
	}
	e.scheduleAgentSessionIdleClose(key, state)

	// Renew at 30ms so it stays alive past the 25ms idle timeout.
	time.Sleep(30 * time.Millisecond)
	if status, ok := e.PinSession(key, 45*time.Millisecond); !ok || !status.Pinned {
		t.Fatalf("expected renewal before cap to succeed, got ok=%v status=%+v", ok, status)
	}
	select {
	case <-sess.closed:
		t.Fatal("session closed while renewed viewer pin was still valid")
	case <-time.After(20 * time.Millisecond):
	}

	// Once the 90ms hard cap expires, the idle timer must close the session.
	select {
	case <-sess.closed:
	case <-time.After(350 * time.Millisecond):
		t.Fatal("expected idle session to close after reaching max viewer pin duration")
	}
	waitForInteractiveStateRemoved(t, e, key)
}

func TestAPIServer_HandleSessionPinAndSessions(t *testing.T) {
	platform := &stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "cloud_web"}}
	ag := &nativeResumeStubAgent{stubAgent: &stubAgent{}, supports: true}
	engine := NewEngine("demo", ag, []Platform{platform}, "", LangEnglish)
	sess := &nativeResumeControllableSession{controllableAgentSession: newControllableSession("s1"), supports: true}
	engine.interactiveStates["chat-1"] = &interactiveState{
		platform:     platform,
		replyCtx:     "ctx-1",
		agentSession: sess,
	}

	api := &APIServer{engines: map[string]*Engine{"demo": engine}}

	// GET is rejected
	getRec := httptest.NewRecorder()
	api.handleSessionPin(getRec, httptest.NewRequest(http.MethodGet, "/sessions/pin", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", getRec.Code)
	}

	// Missing session_key -> 400
	badRec := httptest.NewRecorder()
	api.handleSessionPin(badRec, httptest.NewRequest(http.MethodPost, "/sessions/pin", bytes.NewBufferString(`{"project":"demo"}`)))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("missing session_key status = %d, want 400", badRec.Code)
	}

	// Unknown session -> 404
	missRec := httptest.NewRecorder()
	api.handleSessionPin(missRec, httptest.NewRequest(http.MethodPost, "/sessions/pin", bytes.NewBufferString(`{"project":"demo","session_key":"missing"}`)))
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("unknown session status = %d, want 404", missRec.Code)
	}

	// Pin session
	pinRec := httptest.NewRecorder()
	api.handleSessionPin(pinRec, httptest.NewRequest(http.MethodPost, "/sessions/pin", bytes.NewBufferString(`{"project":"demo","session_key":"chat-1","ttl_seconds":120}`)))
	if pinRec.Code != http.StatusOK {
		t.Fatalf("pin status = %d, body=%s", pinRec.Code, pinRec.Body.String())
	}
	var pinResp ViewerPinStatus
	if err := json.Unmarshal(pinRec.Body.Bytes(), &pinResp); err != nil {
		t.Fatalf("decode pin response: %v", err)
	}
	if !pinResp.Pinned || pinResp.CapReached || pinResp.ExpiresAt == nil || pinResp.CapAt == nil {
		t.Fatalf("unexpected pin response: %+v", pinResp)
	}

	// GET /sessions reflects supports_resume & viewer_pinned
	listed := fetchAPISessions(t, api)
	if len(listed) != 1 || !listed[0].SupportsResume || !listed[0].ViewerPinned {
		t.Fatalf("unexpected sessions list: %+v", listed)
	}

	// Unpin
	unpinRec := httptest.NewRecorder()
	api.handleSessionPin(unpinRec, httptest.NewRequest(http.MethodPost, "/sessions/pin", bytes.NewBufferString(`{"session_key":"chat-1","unpin":true}`)))
	if unpinRec.Code != http.StatusOK {
		t.Fatalf("unpin status = %d, body=%s", unpinRec.Code, unpinRec.Body.String())
	}
	var unpinResp ViewerPinStatus
	if err := json.Unmarshal(unpinRec.Body.Bytes(), &unpinResp); err != nil {
		t.Fatalf("decode unpin response: %v", err)
	}
	if unpinResp.Pinned {
		t.Fatalf("expected pinned=false after unpin, got %+v", unpinResp)
	}
}

func TestSetAgentSessionIdleTimeout_UniformAcrossResumeCapabilities(t *testing.T) {
	for _, supports := range []bool{true, false} {
		name := "no_resume"
		if supports {
			name = "native_resume"
		}
		t.Run(name, func(t *testing.T) {
			e := newTestEngine()
			e.agent = &nativeResumeStubAgent{stubAgent: &stubAgent{}, supports: supports}

			// Pre-populate resume-aware no-resume timeout; SetAgentSessionIdleTimeout must clear it.
			e.SetResumeAwareIdleTimeouts(10*time.Millisecond, 24*time.Hour)
			e.SetAgentSessionIdleTimeout(15 * time.Millisecond)

			if got := e.agentSessionNoResumeIdleTimeoutNanos.Load(); got != 0 {
				t.Fatalf("agentSessionNoResumeIdleTimeoutNanos = %d, want 0", got)
			}
			if got := time.Duration(e.agentSessionIdleTimeoutNanos.Load()); got != 15*time.Millisecond {
				t.Fatalf("agentSessionIdleTimeoutNanos = %v, want 15ms", got)
			}

			key := "test:uniform:" + name
			sess := &nativeResumeControllableSession{
				controllableAgentSession: newControllableSession("u-" + name),
				supports:                 supports,
			}
			state := &interactiveState{agentSession: sess, eventsNeedResync: false}
			e.interactiveMu.Lock()
			e.interactiveStates[key] = state
			e.interactiveMu.Unlock()

			state.mu.Lock()
			gotTimeout := e.idleTimeoutForStateLocked(state)
			state.mu.Unlock()
			if gotTimeout != 15*time.Millisecond {
				t.Fatalf("idleTimeoutForStateLocked(supports=%v) = %v, want 15ms", supports, gotTimeout)
			}

			e.scheduleAgentSessionIdleClose(key, state)
			select {
			case <-sess.closed:
			case <-time.After(2 * time.Second):
				t.Fatalf("expected session (supports=%v) to close under uniform SetAgentSessionIdleTimeout", supports)
			}
			waitForInteractiveStateRemoved(t, e, key)
		})
	}

	t.Run("disable_clears_no_resume_and_cancels_timer", func(t *testing.T) {
		e := newTestEngine()
		e.agent = &nativeResumeStubAgent{stubAgent: &stubAgent{}, supports: false}
		e.SetResumeAwareIdleTimeouts(10*time.Millisecond, 24*time.Hour)

		key := "test:disable"
		sess := &nativeResumeControllableSession{
			controllableAgentSession: newControllableSession("u-disable"),
			supports:                 false,
		}
		state := &interactiveState{agentSession: sess, eventsNeedResync: false}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()

		e.scheduleAgentSessionIdleClose(key, state)
		e.SetAgentSessionIdleTimeout(0)

		if got := e.agentSessionNoResumeIdleTimeoutNanos.Load(); got != 0 {
			t.Fatalf("agentSessionNoResumeIdleTimeoutNanos = %d, want 0", got)
		}
		if got := e.agentSessionIdleTimeoutNanos.Load(); got != 0 {
			t.Fatalf("agentSessionIdleTimeoutNanos = %d, want 0", got)
		}
		state.mu.Lock()
		cancel := state.agentSessionIdleCancel
		tok := state.agentSessionIdleToken
		state.mu.Unlock()
		if cancel != nil || tok != 0 {
			t.Fatalf("expected pending idle close to be cancelled, cancel=%v tok=%d", cancel != nil, tok)
		}
	})
}

func TestViewerPin_ExpiryBoundary_Deterministic(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("defers_at_minus_1ns_and_closes_at_exact_expiry", func(t *testing.T) {
		clk := newFakeClock(t0)
		e := newTestEngine()
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(10 * time.Second)
		e.SetMaxViewerPinDuration(time.Hour)
		api := &APIServer{engines: map[string]*Engine{"demo": e}}

		key := "test:exp-defer"
		sess := newControllableSession("exp1")
		state := &interactiveState{
			platform:         &stubPlatformEngine{n: "test"},
			replyCtx:         "ctx",
			agentSession:     sess,
			eventsNeedResync: false,
		}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()

		status, ok := e.PinSession(key, 5*time.Second)
		if !ok || !status.Pinned || status.CapReached || status.ExpiresAt == nil {
			t.Fatalf("unexpected pin status: ok=%v status=%+v", ok, status)
		}
		expiresAt := *status.ExpiresAt
		if !expiresAt.Equal(t0.Add(5 * time.Second)) {
			t.Fatalf("ExpiresAt = %v, want %v", expiresAt, t0.Add(5*time.Second))
		}

		e.scheduleAgentSessionIdleClose(key, state)
		state.mu.Lock()
		tok1 := state.agentSessionIdleToken
		state.mu.Unlock()
		if tok1 == 0 {
			t.Fatal("expected initial idle token to be armed")
		}

		// At expiresAt - 1ns: still pinned, cleanup must defer and reschedule without closing.
		clk.Set(expiresAt.Add(-time.Nanosecond))
		listed := fetchAPISessions(t, api)
		if len(listed) != 1 || !listed[0].ViewerPinned {
			t.Fatalf("expected viewer_pinned=true at expiresAt-1ns, got %+v", listed)
		}

		e.cleanupInteractiveStateForIdleToken(key, state, tok1, 10*time.Second)

		select {
		case <-sess.closed:
			t.Fatal("session closed at expiresAt - 1ns; expected deferral")
		default:
		}
		e.interactiveMu.Lock()
		kept := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if kept != state {
			t.Fatalf("expected interactive state to remain at expiresAt - 1ns")
		}
		state.mu.Lock()
		hasCancel := state.agentSessionIdleCancel != nil
		tok2 := state.agentSessionIdleToken
		state.mu.Unlock()
		if !hasCancel || tok2 == 0 || tok2 == tok1 {
			t.Fatalf("expected idle close to be rescheduled with new token, hasCancel=%v tok1=%d tok2=%d", hasCancel, tok1, tok2)
		}

		// At exact expiresAt: no longer pinned, cleanup closes session and removes interactive state.
		clk.Set(expiresAt)
		listed = fetchAPISessions(t, api)
		if len(listed) == 1 && listed[0].ViewerPinned {
			t.Fatalf("expected viewer_pinned=false at exact expiresAt, got %+v", listed)
		}

		state.mu.Lock()
		curTok := state.agentSessionIdleToken
		state.mu.Unlock()
		if curTok != 0 {
			e.cleanupInteractiveStateForIdleToken(key, state, curTok, 10*time.Millisecond)
		}

		select {
		case <-sess.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected session to close at exact expiresAt")
		}
		waitForInteractiveStateRemoved(t, e, key)
	})

	t.Run("direct_close_at_exact_expiresAt_without_deferral", func(t *testing.T) {
		clk := newFakeClock(t0)
		e := newTestEngine()
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(10 * time.Second)
		e.SetMaxViewerPinDuration(time.Hour)

		key := "test:exp-exact"
		sess := newControllableSession("exp2")
		state := &interactiveState{
			platform:               &stubPlatformEngine{n: "test"},
			replyCtx:               "ctx",
			agentSession:           sess,
			eventsNeedResync:       false,
			agentSessionIdleToken:  42,
			agentSessionIdleCancel: func() {},
		}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()

		status, ok := e.PinSession(key, 5*time.Second)
		if !ok || !status.Pinned || status.ExpiresAt == nil {
			t.Fatalf("unexpected pin status: ok=%v status=%+v", ok, status)
		}
		clk.Set(*status.ExpiresAt)

		e.cleanupInteractiveStateForIdleToken(key, state, 42, 10*time.Second)

		select {
		case <-sess.closed:
		default:
			t.Fatal("expected synchronous session close at exact expiresAt without deferral")
		}
		e.interactiveMu.Lock()
		remaining := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if remaining != nil {
			t.Fatalf("expected interactive state to be removed immediately at exact expiresAt")
		}
	})
}

func TestViewerPin_HardCapBoundary_Deterministic(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("renewal_clamped_at_cap_minus_1ns_and_rejected_at_cap", func(t *testing.T) {
		clk := newFakeClock(t0)
		e := newTestEngine()
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(15 * time.Millisecond)
		e.SetMaxViewerPinDuration(10 * time.Minute)

		key := "test:cap-pin"
		sess := newControllableSession("cap1")
		state := &interactiveState{agentSession: sess, eventsNeedResync: false}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()

		s1, ok := e.PinSession(key, 2*time.Minute)
		if !ok || !s1.Pinned || s1.CapReached || s1.CapAt == nil || s1.ExpiresAt == nil {
			t.Fatalf("unexpected initial pin status: ok=%v status=%+v", ok, s1)
		}
		capAt := *s1.CapAt
		if !capAt.Equal(t0.Add(10 * time.Minute)) {
			t.Fatalf("CapAt = %v, want %v", capAt, t0.Add(10*time.Minute))
		}

		// At capAt - 1ns: renewal succeeds and clamps ExpiresAt to capAt.
		clk.Set(capAt.Add(-time.Nanosecond))
		s2, ok := e.PinSession(key, 5*time.Minute)
		if !ok || !s2.Pinned || s2.CapReached || s2.ExpiresAt == nil || s2.CapAt == nil {
			t.Fatalf("expected renewal at capAt-1ns to succeed, got ok=%v status=%+v", ok, s2)
		}
		if !s2.ExpiresAt.Equal(capAt) {
			t.Fatalf("clamped ExpiresAt = %v, want %v", *s2.ExpiresAt, capAt)
		}
		if !s2.CapAt.Equal(capAt) {
			t.Fatalf("CapAt = %v, want %v", *s2.CapAt, capAt)
		}
		select {
		case <-sess.closed:
			t.Fatal("session closed at capAt - 1ns")
		default:
		}

		// At exact capAt: PinSession returns Pinned=false, CapReached=true and arms idle close.
		clk.Set(capAt)
		s3, ok := e.PinSession(key, 5*time.Minute)
		if !ok || s3.Pinned || !s3.CapReached || s3.ExpiresAt != nil || s3.CapAt == nil || !s3.CapAt.Equal(capAt) {
			t.Fatalf("expected cap rejection at exact capAt, got ok=%v status=%+v", ok, s3)
		}

		select {
		case <-sess.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected idle close armed by cap-hit PinSession to close session")
		}
		waitForInteractiveStateRemoved(t, e, key)
	})

	t.Run("cleanup_closes_immediately_at_exact_cap_without_deferring", func(t *testing.T) {
		clk := newFakeClock(t0)
		e := newTestEngine()
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(10 * time.Second)
		e.SetMaxViewerPinDuration(10 * time.Minute)

		key := "test:cap-cleanup"
		sess := newControllableSession("cap2")
		state := &interactiveState{
			agentSession:           sess,
			eventsNeedResync:       false,
			agentSessionIdleToken:  77,
			agentSessionIdleCancel: func() {},
		}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()

		s1, ok := e.PinSession(key, 2*time.Minute)
		if !ok || !s1.Pinned || s1.CapAt == nil {
			t.Fatalf("unexpected initial pin status: ok=%v status=%+v", ok, s1)
		}
		capAt := *s1.CapAt

		clk.Set(capAt.Add(-time.Nanosecond))
		s2, ok := e.PinSession(key, 5*time.Minute)
		if !ok || !s2.Pinned || s2.ExpiresAt == nil || !s2.ExpiresAt.Equal(capAt) {
			t.Fatalf("expected clamped renewal at capAt-1ns, got ok=%v status=%+v", ok, s2)
		}

		clk.Set(capAt)
		e.cleanupInteractiveStateForIdleToken(key, state, 77, 10*time.Second)

		select {
		case <-sess.closed:
		default:
			t.Fatal("expected synchronous session close at exact capAt without deferral")
		}
		e.interactiveMu.Lock()
		remaining := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if remaining != nil {
			t.Fatalf("expected interactive state to be removed immediately at exact capAt")
		}
	})
}

func TestViewerPin_UnpinBoundary_Deterministic(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("idle_unpin_clears_pin_and_arms_close", func(t *testing.T) {
		clk := newFakeClock(t0)
		e := newTestEngine()
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(15 * time.Millisecond)
		e.SetMaxViewerPinDuration(24 * time.Hour)
		api := &APIServer{engines: map[string]*Engine{"demo": e}}

		key := "test:unpin-idle"
		sess := newControllableSession("u1")
		state := &interactiveState{
			platform:         &stubPlatformEngine{n: "test"},
			replyCtx:         "ctx",
			agentSession:     sess,
			eventsNeedResync: false,
		}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()

		status, ok := e.PinSession(key, 10*time.Minute)
		if !ok || !status.Pinned {
			t.Fatalf("unexpected pin status: ok=%v status=%+v", ok, status)
		}
		e.scheduleAgentSessionIdleClose(key, state)
		state.mu.Lock()
		tokBefore := state.agentSessionIdleToken
		state.mu.Unlock()
		if tokBefore == 0 {
			t.Fatal("expected idle token before unpin")
		}

		if !e.UnpinSession(key) {
			t.Fatal("expected UnpinSession to succeed")
		}
		listed := fetchAPISessions(t, api)
		if len(listed) != 1 || listed[0].ViewerPinned {
			t.Fatalf("expected viewer_pinned=false immediately after unpin, got %+v", listed)
		}
		state.mu.Lock()
		tokAfter := state.agentSessionIdleToken
		pinCleared := state.viewerPinFirstAt.IsZero() && state.viewerPinUntil.IsZero() && !state.viewerPinCapReached
		state.mu.Unlock()
		if !pinCleared {
			t.Fatal("expected viewer pin fields to be cleared after unpin")
		}
		if tokAfter == 0 || tokAfter == tokBefore {
			t.Fatalf("expected UnpinSession to re-arm idle close token, before=%d after=%d", tokBefore, tokAfter)
		}

		select {
		case <-sess.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected idle session to close promptly after unpin")
		}
		waitForInteractiveStateRemoved(t, e, key)
	})

	t.Run("busy_pending_unpin_clears_pin_without_closing_until_turn_completes", func(t *testing.T) {
		clk := newFakeClock(t0)
		p := &stubPlatformEngine{n: "test", sentNotify: make(chan string, 16)}
		sess := newPinBusyTurnSession("u-busy-1")
		ag := &controllableAgent{nextSession: sess}
		e := NewEngine("demo", ag, []Platform{p}, "", LangEnglish)
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(15 * time.Millisecond)
		e.SetMaxViewerPinDuration(24 * time.Hour)
		api := &APIServer{engines: map[string]*Engine{"demo": e}}

		key := "test:chat:u1"
		activeSess := e.sessions.GetOrCreateActive(key)
		lockGen, ok := activeSess.TryLock()
		if !ok {
			t.Fatal("failed to lock test session")
		}

		turnDone := make(chan struct{})
		go func() {
			defer close(turnDone)
			e.processInteractiveMessageWith(p, &Message{
				Platform:   "test",
				SessionKey: key,
				UserID:     "u1",
				UserName:   "User One",
				Content:    "run bash",
				ReplyCtx:   "ctx",
			}, activeSess, ag, e.sessions, key, "", "", key, lockGen)
		}()

		select {
		case <-p.sentNotify:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for permission prompt")
		}

		e.interactiveMu.Lock()
		state := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if state == nil {
			t.Fatal("expected interactiveState during active turn")
		}
		state.mu.Lock()
		hasPending := state.pending != nil
		state.mu.Unlock()
		if !hasPending {
			t.Fatal("expected state.pending != nil while waiting for permission")
		}

		status, ok := e.PinSession(key, 10*time.Minute)
		if !ok || !status.Pinned || status.CapReached {
			t.Fatalf("unexpected pin status while busy: ok=%v status=%+v", ok, status)
		}
		listed := fetchAPISessions(t, api)
		if len(listed) != 1 || !listed[0].ViewerPinned {
			t.Fatalf("expected viewer_pinned=true while pinned during turn, got %+v", listed)
		}

		if !e.UnpinSession(key) {
			t.Fatal("expected UnpinSession to succeed while busy")
		}
		listed = fetchAPISessions(t, api)
		if len(listed) != 1 || listed[0].ViewerPinned {
			t.Fatalf("expected viewer_pinned=false immediately after unpin while busy, got %+v", listed)
		}
		state.mu.Lock()
		pinCleared := state.viewerPinFirstAt.IsZero() && state.viewerPinUntil.IsZero() && !state.viewerPinCapReached
		idleCancel := state.agentSessionIdleCancel
		idleTok := state.agentSessionIdleToken
		state.mu.Unlock()
		if !pinCleared {
			t.Fatal("expected viewer pin state to be cleared while busy")
		}
		if idleCancel != nil || idleTok != 0 {
			t.Fatalf("expected UnpinSession while pending != nil not to arm idle close, cancel=%v tok=%d", idleCancel != nil, idleTok)
		}
		select {
		case <-sess.closed:
			t.Fatal("session must not close while turn has pending permission")
		default:
		}

		// Complete the turn by allowing the pending permission.
		e.ReceiveMessage(p, &Message{
			Platform:   "test",
			SessionKey: key,
			UserID:     "u1",
			UserName:   "User One",
			Content:    "allow",
			ReplyCtx:   "ctx",
		})
		select {
		case <-sess.permResponded:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for RespondPermission")
		}
		select {
		case <-turnDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}

		// Once the turn finishes, idle close runs with the cleared pin and closes the session.
		select {
		case <-sess.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected session to close promptly after turn completion once unpinned")
		}
		waitForInteractiveStateRemoved(t, e, key)
	})

	t.Run("busy_in_flight_without_pending_unpin_defers_close_until_turn_completes", func(t *testing.T) {
		clk := newFakeClock(t0)
		p := &stubPlatformEngine{n: "test"}
		sess := newPinBusyTurnSession("u-busy-2")
		sess.sendStarted = make(chan struct{})
		sess.holdSend = make(chan struct{})
		ag := &controllableAgent{nextSession: sess}
		e := NewEngine("demo", ag, []Platform{p}, "", LangEnglish)
		e.nowFunc = clk.Now
		e.SetAgentSessionIdleTimeout(15 * time.Millisecond)
		e.SetMaxViewerPinDuration(24 * time.Hour)

		key := "test:chat:u2"
		activeSess := e.sessions.GetOrCreateActive(key)
		lockGen, ok := activeSess.TryLock()
		if !ok {
			t.Fatal("failed to lock test session")
		}

		turnDone := make(chan struct{})
		go func() {
			defer close(turnDone)
			e.processInteractiveMessageWith(p, &Message{
				Platform:   "test",
				SessionKey: key,
				UserID:     "u2",
				UserName:   "User Two",
				Content:    "long turn",
				ReplyCtx:   "ctx",
			}, activeSess, ag, e.sessions, key, "", "", key, lockGen)
		}()

		select {
		case <-sess.sendStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight turn Send")
		}

		status, ok := e.PinSession(key, 10*time.Minute)
		if !ok || !status.Pinned {
			t.Fatalf("unexpected pin status during turn: ok=%v status=%+v", ok, status)
		}
		if !e.UnpinSession(key) {
			t.Fatal("expected UnpinSession to succeed during in-flight turn")
		}

		e.interactiveMu.Lock()
		state := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		state.mu.Lock()
		pinCleared := state.viewerPinFirstAt.IsZero() && state.viewerPinUntil.IsZero() && !state.viewerPinCapReached
		idleCancel := state.agentSessionIdleCancel
		idleTok := state.agentSessionIdleToken
		state.mu.Unlock()
		if !pinCleared {
			t.Fatal("expected viewer pin state to be cleared during in-flight turn")
		}
		if idleCancel != nil || idleTok != 0 {
			t.Fatalf("expected UnpinSession during active turn not to arm idle close, cancel=%v tok=%d", idleCancel != nil, idleTok)
		}
		select {
		case <-sess.closed:
			t.Fatal("session must not close while turn is in flight")
		default:
		}

		close(sess.holdSend)
		select {
		case <-turnDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight turn completion")
		}

		select {
		case <-sess.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("expected session to close promptly after turn completion once unpinned")
		}
		waitForInteractiveStateRemoved(t, e, key)
	})
}
