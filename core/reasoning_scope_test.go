package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// sessionEffortStubAgent can switch its default reasoning effort and start an
// agent session with a per-session model and effort
// (SessionReasoningEffortStarter). It records how each session was started.
type sessionEffortStubAgent struct {
	sessionModelStubAgent

	effortMu     sync.Mutex
	effort       string
	effortStarts []sessionEffortStart
}

type sessionEffortStart struct {
	id     string
	model  string
	effort string
}

func (a *sessionEffortStubAgent) SetReasoningEffort(effort string) {
	a.effortMu.Lock()
	defer a.effortMu.Unlock()
	a.effort = effort
}

func (a *sessionEffortStubAgent) GetReasoningEffort() string {
	a.effortMu.Lock()
	defer a.effortMu.Unlock()
	return a.effort
}

func (a *sessionEffortStubAgent) AvailableReasoningEfforts() []string {
	return []string{"low", "medium", "high"}
}

func (a *sessionEffortStubAgent) StartSessionWithReasoningEffort(_ context.Context, sessionID, model, effort string) (AgentSession, error) {
	a.effortMu.Lock()
	a.effortStarts = append(a.effortStarts, sessionEffortStart{id: sessionID, model: model, effort: effort})
	a.effortMu.Unlock()
	return newControllableSession("live"), nil
}

func (a *sessionEffortStubAgent) startsWithEffort() []sessionEffortStart {
	a.effortMu.Lock()
	defer a.effortMu.Unlock()
	return append([]sessionEffortStart(nil), a.effortStarts...)
}

func newReasoningScopeTestEngine(scope string) (*Engine, *stubPlatformEngine, *sessionEffortStubAgent) {
	p := &stubPlatformEngine{n: "plain"}
	agent := &sessionEffortStubAgent{sessionModelStubAgent: sessionModelStubAgent{stubModelModeAgent: stubModelModeAgent{model: "gpt-4.1-mini"}}}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetModelScope(scope)
	return e, p, agent
}

func TestReasoningScopeSession_PinsEffortPerSession(t *testing.T) {
	e, p, agent := newReasoningScopeTestEngine(ModelScopeSession)
	keyA, keyB := "test:userA", "test:userB"
	a := e.sessions.GetOrCreateActive(keyA)
	a.SetAgentSessionID("agent-session-a", "test")
	a.AddHistory("user", "hello")
	b := e.sessions.GetOrCreateActive(keyB)

	liveA := newControllableSession("agent-session-a")
	e.interactiveMu.Lock()
	e.interactiveStates[keyA] = &interactiveState{agentSession: liveA, busySession: a, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	e.cmdReasoning(p, &Message{SessionKey: keyA, ReplyCtx: "ctx"}, []string{"high"})

	if got := a.GetReasoningEffort(); got != "high" {
		t.Fatalf("session A effort = %q, want high", got)
	}
	if got := b.GetReasoningEffort(); got != "" {
		t.Fatalf("session B effort = %q, want unpinned", got)
	}
	if got := agent.GetReasoningEffort(); got != "" {
		t.Fatalf("agent default effort = %q, want unchanged", got)
	}
	if got := a.GetAgentSessionID(); got != "agent-session-a" {
		t.Fatalf("agent session id = %q, want preserved", got)
	}
	if len(a.GetHistory(0)) == 0 {
		t.Fatal("session-scoped /reasoning cleared the session history")
	}
	if !isClosed(liveA.closed) {
		t.Fatal("idle session-scoped switch did not restart the agent session")
	}
	if want := e.i18n.Tf(MsgReasoningSessionChanged, "high"); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}

	// Session A resumes with its pinned effort; B starts with the default.
	e.getOrCreateInteractiveStateWith(keyA, p, "ctx", a, e.sessions, nil, "", keyA)
	e.getOrCreateInteractiveStateWith(keyB, p, "ctx", b, e.sessions, nil, "", keyB)
	if got, want := agent.startsWithEffort(), []sessionEffortStart{{id: "agent-session-a", effort: "high"}}; !slices.Equal(got, want) {
		t.Fatalf("effort starts = %+v, want %+v", got, want)
	}
	if got, want := agent.starts(), []sessionModelStart{{id: "", model: ""}}; !slices.Equal(got, want) {
		t.Fatalf("default starts = %+v, want %+v", got, want)
	}

	// /reasoning in session A lists A's pinned effort as current.
	e.cmdReasoning(p, &Message{SessionKey: keyA, ReplyCtx: "ctx"}, nil)
	sent := p.getSent()
	if listing := sent[len(sent)-1]; !strings.Contains(listing, e.i18n.Tf(MsgReasoningCurrent, "high")) {
		t.Fatalf("/reasoning listing = %q, want session A's effort as current", listing)
	}
}

func TestReasoningScopeSession_ChangedEffortRecyclesLiveProcess(t *testing.T) {
	e, p, agent := newReasoningScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	s := e.sessions.GetOrCreateActive(key)

	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", s, e.sessions, nil, "", key)
	live := state.agentSession.(*controllableAgentSession)

	// Pin an effort without going through /reasoning (e.g. restored from disk):
	// the live process was started with the default, so it must be recycled.
	s.SetReasoningEffort("medium")
	e.getOrCreateInteractiveStateWith(key, p, "ctx", s, e.sessions, nil, "", key)

	if !isClosed(live.closed) {
		t.Fatal("live process started with another effort was reused")
	}
	if got := agent.startsWithEffort(); len(got) != 1 || got[0].effort != "medium" {
		t.Fatalf("effort starts = %+v, want one start with medium", got)
	}

	// The pin is unchanged now: the recycled process must be reused.
	state = e.getOrCreateInteractiveStateWith(key, p, "ctx", s, e.sessions, nil, "", key)
	recycled := state.agentSession.(*controllableAgentSession)
	e.getOrCreateInteractiveStateWith(key, p, "ctx", s, e.sessions, nil, "", key)
	if isClosed(recycled.closed) {
		t.Fatal("process started with the pinned effort was recycled again")
	}
	if got := agent.startsWithEffort(); len(got) != 1 {
		t.Fatalf("effort starts = %+v, want still one", got)
	}
}

func TestReasoningScopeSession_PinnedModelAndEffortStartTogether(t *testing.T) {
	e, p, agent := newReasoningScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	s := e.sessions.GetOrCreateActive(key)
	s.SetModel("gpt-4.1")
	s.SetReasoningEffort("high")

	e.getOrCreateInteractiveStateWith(key, p, "ctx", s, e.sessions, nil, "", key)

	if got := agent.startsWithEffort(); len(got) != 1 || got[0].effort != "high" || got[0].model != "gpt-4.1" {
		t.Fatalf("effort starts = %+v, want one start with model gpt-4.1 and effort high", got)
	}
}

func TestReasoningScopeSession_DuringTurnDefersRestart(t *testing.T) {
	e, p, _ := newReasoningScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	if _, ok := session.TryLock(); !ok {
		t.Fatal("could not lock session")
	}
	as := newControllableSession("live")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: as, busySession: session, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	e.cmdReasoning(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"2"})

	if isClosed(as.closed) {
		t.Fatal("session-scoped /reasoning closed the agent session mid-turn")
	}
	if session.GetReasoningEffort() != "medium" {
		t.Fatalf("session effort = %q, want medium", session.GetReasoningEffort())
	}
	if want := e.i18n.Tf(MsgReasoningSessionChangeQueued, "medium"); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}
}

func TestReasoningScopeSession_InvalidEffortKeepsSession(t *testing.T) {
	e, p, _ := newReasoningScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)

	e.cmdReasoning(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"turbo"})

	if session.GetReasoningEffort() != "" {
		t.Fatalf("session effort = %q, want unpinned", session.GetReasoningEffort())
	}
	if want := e.reasoningUsage([]string{"low", "medium", "high"}); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want usage %q", p.getSent(), want)
	}
}

func TestReasoningScopeSession_CardActionPinsSession(t *testing.T) {
	e, _, agent := newReasoningScopeTestEngine(ModelScopeSession)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID("agent-session", "test")

	e.executeCardAction("/reasoning", "3", key)

	if got := session.GetReasoningEffort(); got != "high" {
		t.Fatalf("session effort = %q, want high", got)
	}
	if got := agent.GetReasoningEffort(); got != "" {
		t.Fatalf("agent default effort = %q, want unchanged", got)
	}
	if got := session.GetAgentSessionID(); got != "agent-session" {
		t.Fatalf("agent session id = %q, want preserved", got)
	}
	card := e.renderReasoningCardFor(agent, e.sessions, key)
	if card == nil || !strings.Contains(fmt.Sprintf("%+v", card.Elements), e.i18n.Tf(MsgReasoningCurrent, "high")) {
		t.Fatalf("reasoning card does not show the session effort as current")
	}
}

func TestReasoningScopeGlobal_DefaultSwitchesAgent(t *testing.T) {
	e, p, agent := newReasoningScopeTestEngine("")
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)

	e.cmdReasoning(p, &Message{SessionKey: key, ReplyCtx: "ctx"}, []string{"high"})

	if got := agent.GetReasoningEffort(); got != "high" {
		t.Fatalf("agent effort = %q, want high", got)
	}
	if got := session.GetReasoningEffort(); got != "" {
		t.Fatalf("global scope pinned session effort %q", got)
	}
	if want := e.i18n.Tf(MsgReasoningChanged, "high"); !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want %q", p.getSent(), want)
	}
	e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	if got := agent.startsWithEffort(); len(got) != 0 {
		t.Fatalf("global scope started with a per-session effort: %+v", got)
	}
}

func TestSessionReasoningEffortSurvivesSaveAndLoad(t *testing.T) {
	path := t.TempDir() + "/sessions.json"
	sm := NewSessionManager(path)
	s := sm.GetOrCreateActive("test:user1")
	s.SetReasoningEffort(" High ")
	sm.Save()

	loaded := NewSessionManager(path)
	got := loaded.FindByID(loaded.ActiveSessionID("test:user1"))
	if got == nil || got.GetReasoningEffort() != "high" {
		t.Fatalf("reloaded effort = %+v, want high", got)
	}
}
