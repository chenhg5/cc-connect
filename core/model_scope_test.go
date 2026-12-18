package core

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// sessionModelStubAgent is a model-switching stub that can start an agent
// session with a per-session model (SessionModelStarter) and records how each
// session was started.
type sessionModelStubAgent struct {
	stubModelModeAgent

	mu      sync.Mutex
	started []sessionModelStart

	// resolvesPinnedProvider makes the stub act like opencode, which starts a
	// pinned model on whichever configured provider serves it.
	resolvesPinnedProvider bool
}

func (a *sessionModelStubAgent) ResolvesPinnedModelProvider() bool { return a.resolvesPinnedProvider }

type sessionModelStart struct {
	id    string
	model string
}

func (a *sessionModelStubAgent) StartSession(ctx context.Context, sessionID string) (AgentSession, error) {
	return a.StartSessionWithModel(ctx, sessionID, "")
}

func (a *sessionModelStubAgent) StartSessionWithModel(_ context.Context, sessionID, model string) (AgentSession, error) {
	a.mu.Lock()
	a.started = append(a.started, sessionModelStart{id: sessionID, model: model})
	a.mu.Unlock()
	return newControllableSession("live"), nil
}

func (a *sessionModelStubAgent) starts() []sessionModelStart {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]sessionModelStart(nil), a.started...)
}

func newModelScopeTestEngine(scope string) (*Engine, *stubPlatformEngine, *sessionModelStubAgent) {
	p := &stubPlatformEngine{n: "plain"}
	agent := &sessionModelStubAgent{stubModelModeAgent: stubModelModeAgent{
		model: "gpt-4.1-mini",
		providers: []ProviderConfig{{
			Name:   "openai",
			Model:  "gpt-4.1-mini",
			Models: []ModelOption{{Name: "gpt-4.1", Alias: "gpt"}, {Name: "gpt-4.1-mini", Alias: "mini"}},
		}},
	}}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetModelScope(scope)
	return e, p, agent
}

func TestSetModelScope(t *testing.T) {
	e, _, _ := newModelScopeTestEngine("")
	if e.sessionModelScope() {
		t.Fatal("empty model_scope must default to global")
	}
	for _, tc := range []struct {
		in   string
		want bool
	}{{"global", false}, {"GLOBAL", false}, {"session", true}, {" Session ", true}, {"bogus", false}} {
		e.SetModelScope(tc.in)
		if got := e.sessionModelScope(); got != tc.want {
			t.Errorf("SetModelScope(%q): session scope = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestModelScopeGlobal_DefaultSwitchesAgentForAllSessions pins the upstream
// behaviour that stays the default: /model switch changes the agent model,
// saves it to config and does not pin anything on the session.
func TestModelScopeGlobal_DefaultSwitchesAgentForAllSessions(t *testing.T) {
	e, p, agent := newModelScopeTestEngine("")
	var saved string
	e.SetModelSaveFunc(func(model string) error { saved = model; return nil })

	msgA := &Message{SessionKey: "test:userA", ReplyCtx: "ctx"}
	a := e.sessions.GetOrCreateActive(msgA.SessionKey)
	b := e.sessions.GetOrCreateActive("test:userB")

	e.cmdModel(p, msgA, []string{"switch", "gpt"})

	if agent.GetModel() != "gpt-4.1" {
		t.Fatalf("agent model = %q, want gpt-4.1", agent.GetModel())
	}
	if saved != "gpt-4.1" {
		t.Fatalf("saved model = %q, want gpt-4.1", saved)
	}
	if a.GetModel() != "" || b.GetModel() != "" {
		t.Fatalf("global scope pinned session models: A=%q B=%q", a.GetModel(), b.GetModel())
	}
	if want := e.i18n.Tf(MsgModelChanged, "gpt-4.1"); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}

	// The next agent process for any session starts without a per-session override.
	e.getOrCreateInteractiveStateWith("test:userB", p, "ctx", b, e.sessions, nil, "", "test:userB")
	starts := agent.starts()
	if len(starts) != 1 || starts[0].model != "" {
		t.Fatalf("starts = %+v, want one start without a model override", starts)
	}
}

func TestModelScopeSession_KeepsModelPerSession(t *testing.T) {
	e, p, agent := newModelScopeTestEngine(ModelScopeSession)
	saveCalled := false
	e.SetModelSaveFunc(func(string) error { saveCalled = true; return nil })

	keyA, keyB := "test:userA", "test:userB"
	a := e.sessions.GetOrCreateActive(keyA)
	a.SetAgentSessionID("agent-session-a", "test")
	b := e.sessions.GetOrCreateActive(keyB)

	liveA := newControllableSession("agent-session-a")
	e.interactiveMu.Lock()
	e.interactiveStates[keyA] = &interactiveState{agentSession: liveA, busySession: a, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	e.cmdModel(p, &Message{SessionKey: keyA, ReplyCtx: "ctx"}, []string{"switch", "gpt"})

	if got := a.GetModel(); got != "gpt-4.1" {
		t.Fatalf("session A model = %q, want gpt-4.1", got)
	}
	if got := b.GetModel(); got != "" {
		t.Fatalf("session B model = %q, want unpinned", got)
	}
	if got := agent.GetModel(); got != "gpt-4.1-mini" {
		t.Fatalf("agent default model = %q, want unchanged gpt-4.1-mini", got)
	}
	if saveCalled {
		t.Fatal("session scope must not write the model back to config")
	}
	if got := a.GetAgentSessionID(); got != "agent-session-a" {
		t.Fatalf("agent session id = %q, want preserved", got)
	}
	if !isClosed(liveA.closed) {
		t.Fatal("idle session-scoped switch did not restart the agent session")
	}
	if want := e.i18n.Tf(MsgModelSessionChanged, "gpt-4.1"); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}

	// Each session's next agent process starts with its own model.
	stateA := e.getOrCreateInteractiveStateWith(keyA, p, "ctx", a, e.sessions, nil, "", keyA)
	liveA2 := stateA.agentSession.(*controllableAgentSession)
	e.getOrCreateInteractiveStateWith(keyB, p, "ctx", b, e.sessions, nil, "", keyB)
	starts := agent.starts()
	want := []sessionModelStart{{id: "agent-session-a", model: "gpt-4.1"}, {id: "", model: ""}}
	if !slices.Equal(starts, want) {
		t.Fatalf("starts = %+v, want %+v", starts, want)
	}

	// /model in session A shows A's model and the default for new sessions.
	e.cmdModel(p, &Message{SessionKey: keyA, ReplyCtx: "ctx"}, nil)
	sent := p.getSent()
	listing := sent[len(sent)-1]
	if !strings.Contains(listing, e.i18n.Tf(MsgModelSessionDefault, "gpt-4.1-mini")) {
		t.Fatalf("/model listing = %q, want default-for-new-sessions line", listing)
	}

	// Switching A again with a live state recycles it so the new model applies.
	e.cmdModel(p, &Message{SessionKey: keyA, ReplyCtx: "ctx"}, []string{"switch", "gpt-4.1-mini"})
	if got := a.GetModel(); got != "gpt-4.1-mini" {
		t.Fatalf("session A model = %q, want gpt-4.1-mini", got)
	}
	if !isClosed(liveA2.closed) {
		t.Fatal("second switch did not restart session A's agent process")
	}
}

func TestModelScopeSession_NewSessionUsesDefault(t *testing.T) {
	e, p, agent := newModelScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	old := e.sessions.GetOrCreateActive(key)

	e.cmdModel(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"switch", "gpt"})
	if old.GetModel() != "gpt-4.1" {
		t.Fatalf("old session model = %q, want gpt-4.1", old.GetModel())
	}

	fresh := e.sessions.NewSession(key, "fresh")
	if fresh.GetModel() != "" {
		t.Fatalf("new session model = %q, want unpinned", fresh.GetModel())
	}
	if got := e.effectiveSessionModel(agent, e.sessions, key); got != "gpt-4.1-mini" {
		t.Fatalf("effective model of new session = %q, want default gpt-4.1-mini", got)
	}
	e.getOrCreateInteractiveStateWith(key, p, "ctx", fresh, e.sessions, nil, "", key)
	starts := agent.starts()
	if len(starts) != 1 || starts[0].model != "" {
		t.Fatalf("starts = %+v, want new session started with the agent default", starts)
	}
}

func TestModelScopeSession_DuringTurnDefersRestart(t *testing.T) {
	e, p, _ := newModelScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	if _, ok := session.TryLock(); !ok {
		t.Fatal("could not lock session")
	}
	as := newControllableSession("live")
	state := &interactiveState{agentSession: as, busySession: session, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	e.cmdModel(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"switch", "gpt"})

	if isClosed(as.closed) {
		t.Fatal("session-scoped /model closed the agent session mid-turn")
	}
	if want := e.i18n.Tf(MsgModelSessionChangeQueued, "gpt-4.1"); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}
	if session.GetModel() != "gpt-4.1" {
		t.Fatalf("session model = %q, want gpt-4.1", session.GetModel())
	}
}

func TestModelScopeSession_UnsupportedAgent(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	agent := &stubModelModeAgent{model: "gpt-4.1-mini"}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)

	e.cmdModel(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"switch", "gpt-4.1"})

	if agent.GetModel() != "gpt-4.1-mini" || session.GetModel() != "" {
		t.Fatalf("unsupported agent changed models: agent=%q session=%q", agent.GetModel(), session.GetModel())
	}
	want := e.i18n.Tf(MsgModelChangeFailed, e.i18n.T(MsgModelSessionScopeUnsupported))
	if !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}
}

func TestModelScopeSession_CardActionPinsSession(t *testing.T) {
	e, _, agent := newModelScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)

	card := e.handleModelCardAction("switch gpt", key)
	if card == nil {
		t.Fatal("expected a result card")
	}
	if session.GetModel() != "gpt-4.1" {
		t.Fatalf("session model = %q, want gpt-4.1", session.GetModel())
	}
	if agent.GetModel() != "gpt-4.1-mini" {
		t.Fatalf("agent default model = %q, want unchanged", agent.GetModel())
	}
}

func TestSessionModel_PersistsAcrossReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm1 := NewSessionManager(path)
	s := sm1.GetOrCreateActive("user1")
	s.SetModel("gpt-4.1")
	sm1.Save()

	sm2 := NewSessionManager(path)
	got := sm2.FindByID(sm2.ActiveSessionID("user1"))
	if got == nil {
		t.Fatal("session missing after reload")
	}
	if got.GetModel() != "gpt-4.1" {
		t.Fatalf("model after reload = %q, want gpt-4.1", got.GetModel())
	}
}

func TestModelScopeSession_CardActionDuringTurnDefersRestart(t *testing.T) {
	e, p, _ := newModelScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	if _, ok := session.TryLock(); !ok {
		t.Fatal("could not lock session")
	}
	as := newControllableSession("live")
	state := &interactiveState{agentSession: as, busySession: session, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	if card := e.handleModelCardAction("switch gpt", key); card == nil {
		t.Fatal("expected a result card")
	}
	if isClosed(as.closed) {
		t.Fatal("session-scoped model card closed the agent session mid-turn")
	}
	if session.GetModel() != "gpt-4.1" {
		t.Fatalf("session model = %q, want gpt-4.1", session.GetModel())
	}
}

func TestSessionSetModelTrims(t *testing.T) {
	s := &Session{}
	s.SetModel("  gpt-4.1 ")
	if got := s.GetModel(); got != "gpt-4.1" {
		t.Fatalf("GetModel() = %q, want trimmed", got)
	}
}

// TestModelScopeSession_AsyncCardActionPinsBeforeRestart pins the ordering of
// the asynchronous card path: the model is pinned before the live agent
// process is torn down, so a message arriving before the result card is
// pushed already starts on the new model.
func TestModelScopeSession_AsyncCardActionPinsBeforeRestart(t *testing.T) {
	e, p, _ := newModelScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	as := newControllableSession("live")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	e.executeCardAction("/model", "switch gpt", key)

	// Checked right after the synchronous part returns, before the
	// asynchronous result goroutine has necessarily run.
	if session.GetModel() != "gpt-4.1" {
		t.Fatalf("session model right after the card action = %q, want gpt-4.1", session.GetModel())
	}
	if !isClosed(as.closed) {
		t.Fatal("card action did not restart the live agent session")
	}
}

// TestModelScopeSession_AsyncCardActionUnsupportedKeepsProcess checks that an
// agent without per-session model support keeps its live process and gets no
// pin from the asynchronous card path.
func TestModelScopeSession_AsyncCardActionUnsupportedKeepsProcess(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	agent := &stubModelModeAgent{model: "gpt-4.1-mini"}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	as := newControllableSession("live")
	live := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = live
	e.interactiveMu.Unlock()

	e.executeCardAction("/model", "switch gpt", key)

	// Wait for the asynchronous result goroutine to finish: it either clears
	// the model-switch card state (live process kept) or removes the state.
	deadline := time.Now().Add(2 * time.Second)
	for {
		live.mu.Lock()
		done := live.modelSwitch == nil
		live.mu.Unlock()
		e.interactiveMu.Lock()
		done = done || e.interactiveStates[key] != live
		e.interactiveMu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("asynchronous model switch did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if session.GetModel() != "" {
		t.Fatalf("unsupported agent got a pinned model %q", session.GetModel())
	}
	if isClosed(as.closed) {
		t.Fatal("unsupported agent's live session was closed")
	}
	e.interactiveMu.Lock()
	kept := e.interactiveStates[key] == live
	e.interactiveMu.Unlock()
	if !kept {
		t.Fatal("unsupported agent's interactive state was removed")
	}
}

func newProviderPinTestEngine(t *testing.T) (*Engine, *stubPlatformEngine, *sessionModelStubAgent) {
	t.Helper()
	e, p, agent := newModelScopeTestEngine(ModelScopeSession)
	agent.providers = append(agent.providers, ProviderConfig{
		Name:   "other",
		Model:  "other-large",
		Models: []ModelOption{{Name: "other-large"}, {Name: "other-small", Alias: "small"}},
	})
	agent.active = "openai"
	return e, p, agent
}

func TestModelScopeSession_ProviderSwitchWarnsAboutUnlistedPin(t *testing.T) {
	e, p, _ := newProviderPinTestEngine(t)
	msg := &Message{SessionKey: "test:user1", ReplyCtx: "ctx"}
	e.sessions.GetOrCreateActive(msg.SessionKey).SetModel("gpt-4.1")

	e.cmdProvider(p, msg, []string{"switch", "other"})

	want := e.i18n.Tf(MsgModelSessionPinNotOnProvider, "gpt-4.1", "other")
	if !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want warning %q", p.getSent(), want)
	}
}

func TestModelScopeSession_ProviderSwitchPerModelResolverWarnsOnlyWhenNoProviderServesPin(t *testing.T) {
	for _, tc := range []struct {
		pinned string
		warn   bool
	}{
		{"gpt-4.1", false},       // served by the inactive "openai" provider
		{"openai/custom", false}, // routed by its provider prefix
		{"unknown-model", true},  // no configured provider serves it
	} {
		e, p, agent := newProviderPinTestEngine(t)
		agent.resolvesPinnedProvider = true
		msg := &Message{SessionKey: "test:user1", ReplyCtx: "ctx"}
		e.sessions.GetOrCreateActive(msg.SessionKey).SetModel(tc.pinned)

		e.cmdProvider(p, msg, []string{"switch", "other"})

		want := e.i18n.Tf(MsgModelSessionPinNotOnProvider, tc.pinned, "other")
		if got := slices.Contains(p.getSent(), want); got != tc.warn {
			t.Fatalf("pin %q: warned = %v, want %v (replies %q)", tc.pinned, got, tc.warn, p.getSent())
		}
	}
}

func TestModelScopeSession_ProviderSwitchNoWarningWhenPinListed(t *testing.T) {
	for _, pinned := range []string{"", "other-small", "small", "OTHER-LARGE"} {
		e, p, _ := newProviderPinTestEngine(t)
		msg := &Message{SessionKey: "test:user1", ReplyCtx: "ctx"}
		e.sessions.GetOrCreateActive(msg.SessionKey).SetModel(pinned)

		e.cmdProvider(p, msg, []string{"switch", "other"})

		for _, sent := range p.getSent() {
			if strings.Contains(sent, "/model switch") {
				t.Fatalf("pin %q: unexpected warning %q", pinned, sent)
			}
		}
	}
}

func TestModelScopeGlobal_ProviderSwitchNeverWarns(t *testing.T) {
	e, p, _ := newProviderPinTestEngine(t)
	e.SetModelScope(ModelScopeGlobal)
	msg := &Message{SessionKey: "test:user1", ReplyCtx: "ctx"}
	e.sessions.GetOrCreateActive(msg.SessionKey).SetModel("gpt-4.1")

	e.cmdProvider(p, msg, []string{"switch", "other"})

	for _, sent := range p.getSent() {
		if strings.Contains(sent, "/model switch") {
			t.Fatalf("global scope: unexpected warning %q", sent)
		}
	}
}

// TestModelScopeCardActionUsesScopeFromDispatch reloads model_scope between
// the synchronous card dispatch and its asynchronous half. The async half must
// follow the scope the dispatch saw: a session pin stays a session pin, and a
// global switch is still applied to the agent.
func TestModelScopeCardActionUsesScopeFromDispatch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dispatchScope string
		reloadScope   string
		wantAgent     string
		wantSession   string
	}{
		{"session then reload to global", ModelScopeSession, ModelScopeGlobal, "gpt-4.1-mini", "gpt-4.1"},
		{"global then reload to session", ModelScopeGlobal, ModelScopeSession, "gpt-4.1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, p, agent := newModelScopeTestEngine(tc.dispatchScope)
			var pending func()
			e.runModelSwitchAsync = func(run func()) { pending = run }
			key := "test:user1"
			session := e.sessions.GetOrCreateActive(key)
			live := &interactiveState{agentSession: newControllableSession("live"), platform: p, replyCtx: "ctx"}
			e.interactiveMu.Lock()
			e.interactiveStates[key] = live
			e.interactiveMu.Unlock()

			e.executeCardAction("/model", "switch gpt", key)
			if pending == nil {
				t.Fatal("card action did not queue the asynchronous switch")
			}
			e.interactiveMu.Lock()
			state := e.interactiveStates[key]
			e.interactiveMu.Unlock()
			if state == nil {
				t.Fatal("card action left no interactive state for the result card")
			}

			e.SetModelScope(tc.reloadScope)
			pending()

			state.mu.Lock()
			var result string
			if state.modelSwitch != nil {
				result = state.modelSwitch.result
			}
			state.mu.Unlock()

			if got := agent.GetModel(); got != tc.wantAgent {
				t.Errorf("agent model = %q, want %q", got, tc.wantAgent)
			}
			if got := session.GetModel(); got != tc.wantSession {
				t.Errorf("session model = %q, want %q", got, tc.wantSession)
			}
			if want := e.i18n.Tf(MsgModelCardSwitched, "gpt-4.1"); result != want {
				t.Errorf("result card = %q, want %q", result, want)
			}
		})
	}
}
