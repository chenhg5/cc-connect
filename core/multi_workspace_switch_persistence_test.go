package core

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Multi-workspace model/provider switching regression tests.
//
// The reported bug: in a group chat under multi-workspace mode, switching the
// model and provider had no effect on the conversation even though the state
// file was updated.
//
// Root causes locked down here:
//  1. SessionManager.saveLocked dropped Session.ActiveProvider from its
//     snapshot copy, so a /provider switch lived only in memory and was gone
//     after any reload (process restart, workspace idle reap).
//  2. The /provider card action (act:/provider <name>) and the /provider card
//     renderer always read the global agent, so in a group chat bound to a
//     workspace the switch landed on the wrong agent.

// wsSwitchProbeAgent is a ProviderSwitcher + ModelSwitcher + GetWorkDir agent
// that records, at every StartSession, the model and active provider the engine
// actually handed it. That is the "what the conversation really runs with"
// observation point for these tests.
type wsSwitchProbeAgent struct {
	mu        sync.Mutex
	name      string
	workDir   string
	model     string
	providers []ProviderConfig
	activeIdx int
	starts    []wsSwitchProbeStart
}

type wsSwitchProbeStart struct {
	Model    string
	Provider string
}

func newWSSwitchProbeAgent(name string, opts map[string]any) *wsSwitchProbeAgent {
	a := &wsSwitchProbeAgent{name: name, activeIdx: -1}
	if wd, ok := opts["work_dir"].(string); ok {
		a.workDir = wd
	}
	if m, ok := opts["model"].(string); ok {
		a.model = m
	}
	return a
}

func (a *wsSwitchProbeAgent) Name() string { return a.name }
func (a *wsSwitchProbeAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *wsSwitchProbeAgent) Stop() error { return nil }

func (a *wsSwitchProbeAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	a.mu.Lock()
	activeName := ""
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		activeName = a.providers[a.activeIdx].Name
	}
	a.starts = append(a.starts, wsSwitchProbeStart{Model: a.model, Provider: activeName})
	a.mu.Unlock()
	return newResultAgentSession("done"), nil
}

func (a *wsSwitchProbeAgent) GetWorkDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.workDir
}
func (a *wsSwitchProbeAgent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
}
func (a *wsSwitchProbeAgent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}
func (a *wsSwitchProbeAgent) AvailableModels(context.Context) []ModelOption {
	return []ModelOption{
		{Name: "gpt-4.1", Alias: "gpt"},
		{Name: "gpt-4.1-mini", Alias: "mini"},
		{Name: "claude-opus-4", Alias: "opus"},
	}
}
func (a *wsSwitchProbeAgent) SetProviders(providers []ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = providers
	if a.activeIdx >= len(a.providers) {
		a.activeIdx = -1
	}
}
func (a *wsSwitchProbeAgent) ListProviders() []ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]ProviderConfig, len(a.providers))
	copy(out, a.providers)
	return out
}
func (a *wsSwitchProbeAgent) GetActiveProvider() *ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	p := a.providers[a.activeIdx]
	return &p
}
func (a *wsSwitchProbeAgent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if name == "" {
		a.activeIdx = -1
		return true
	}
	for i := range a.providers {
		if a.providers[i].Name == name {
			a.activeIdx = i
			return true
		}
	}
	return false
}
func (a *wsSwitchProbeAgent) lastStart() (wsSwitchProbeStart, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.starts) == 0 {
		return wsSwitchProbeStart{}, false
	}
	return a.starts[len(a.starts)-1], true
}

// wsSwitchFixture wires a multi-workspace engine for a group chat bound to one
// workspace directory.
type wsSwitchFixture struct {
	t           *testing.T
	p           *stubPlatformEngine
	e           *Engine
	normalized  string
	sessionKey  string
	globalAgent *wsSwitchProbeAgent
}

func newWSSwitchFixture(t *testing.T, agentName, channelID string) *wsSwitchFixture {
	t.Helper()
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		return newWSSwitchProbeAgent(agentName, opts), nil
	})

	p := &stubPlatformEngine{n: "plain"}
	global := newWSSwitchProbeAgent(agentName, map[string]any{})
	global.SetProviders([]ProviderConfig{
		{Name: "openai", Model: "gpt-4.1-mini"},
		{Name: "azure", Model: "gpt-4.1"},
	})
	global.SetActiveProvider("openai")

	e := NewEngine("test", global, []Platform{p},
		filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	e.SetProjectStateStore(NewProjectStateStore(
		filepath.Join(t.TempDir(), "projects", "test.state.json")))
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))

	normalized := normalizeWorkspacePath(t.TempDir())
	e.workspaceBindings.Bind("project:test", channelID, "chan", normalized)

	return &wsSwitchFixture{
		t:           t,
		p:           p,
		e:           e,
		normalized:  normalized,
		sessionKey:  "plain:" + channelID + ":ou_user1",
		globalAgent: global,
	}
}

func (f *wsSwitchFixture) send(content string) {
	f.t.Helper()
	f.p.clearSent()
	f.e.ReceiveMessage(f.p, &Message{
		SessionKey: f.sessionKey,
		Platform:   "plain",
		UserID:     "ou_user1",
		Content:    content,
		ReplyCtx:   "ctx",
	})
	waitForPlatformSend(f.p, 1, 3*time.Second)
	f.flushSaves()
}

// flushSaves waits for any background session write to land. Turns may persist
// via SaveAsync, so a test that reloads the store right after a reply would
// otherwise race the writer. Version-agnostic: on a tree without async saves
// this is a no-op.
func (f *wsSwitchFixture) flushSaves() {
	f.t.Helper()
	flush := func(sm *SessionManager) {
		if sm == nil {
			return
		}
		if flusher, ok := any(sm).(interface{ FlushAsyncSave() }); ok {
			flusher.FlushAsyncSave()
		}
	}
	flush(f.e.sessions)
	if ws := f.e.workspacePool.Get(f.normalized); ws != nil {
		ws.mu.Lock()
		sm := ws.sessions
		ws.mu.Unlock()
		flush(sm)
	}
}

// workspaceAgent returns the live per-workspace agent, or nil.
func (f *wsSwitchFixture) workspaceAgent() *wsSwitchProbeAgent {
	ws := f.e.workspacePool.Get(f.normalized)
	if ws == nil {
		return nil
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	a, _ := ws.agent.(*wsSwitchProbeAgent)
	return a
}

// waitForStart polls until the workspace agent has started at least n sessions
// and returns the most recent one.
func (f *wsSwitchFixture) waitForStart(n int) wsSwitchProbeStart {
	f.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if a := f.workspaceAgent(); a != nil {
			a.mu.Lock()
			starts := append([]wsSwitchProbeStart(nil), a.starts...)
			a.mu.Unlock()
			if len(starts) >= n {
				return starts[len(starts)-1]
			}
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out waiting for %d agent session start(s)", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestMultiWorkspace_GroupChatTextSwitchReachesConversation is the positive
// control: a text /provider and /model switch must be visible to the next
// conversation turn. This path already worked and must keep working.
func TestMultiWorkspace_GroupChatTextSwitchReachesConversation(t *testing.T) {
	f := newWSSwitchFixture(t, "ws-text-switch-probe", "oc_text_switch")

	f.send("hello")
	first := f.waitForStart(1)
	if first.Provider != "openai" {
		t.Fatalf("first turn provider = %q, want openai", first.Provider)
	}

	f.send("/provider switch azure")
	f.send("and now?")
	second := f.waitForStart(2)
	if second.Provider != "azure" {
		t.Fatalf("after /provider switch, provider = %q, want azure", second.Provider)
	}

	f.send("/model switch gpt")
	f.send("and now?")
	third := f.waitForStart(3)
	if third.Model != "gpt-4.1" {
		t.Fatalf("after /model switch, model = %q, want gpt-4.1", third.Model)
	}
}

// TestMultiWorkspace_ProviderCardActionTargetsWorkspaceAgent locks down the
// card path: act:/provider <name> must switch the workspace agent, not the
// global one.
func TestMultiWorkspace_ProviderCardActionTargetsWorkspaceAgent(t *testing.T) {
	f := newWSSwitchFixture(t, "ws-card-provider-probe", "oc_card_provider")

	// Force the workspace agent into existence, as a prior turn would.
	if _, _, err := f.e.getOrCreateWorkspaceAgent(f.normalized); err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	wsAgent := f.workspaceAgent()
	if wsAgent == nil {
		t.Fatal("workspace agent missing")
	}

	f.e.handleCardNavForUser("act:/provider azure", f.sessionKey, "ou_user1")

	if got := wsAgent.GetActiveProvider(); got == nil || got.Name != "azure" {
		t.Fatalf("workspace agent active provider = %v, want azure", got)
	}
	if got := f.globalAgent.GetActiveProvider(); got != nil && got.Name == "azure" {
		t.Fatalf("global agent was switched to azure; the card action leaked out of the workspace")
	}
}

// TestMultiWorkspace_ProviderCardShowsWorkspaceAgent locks down the renderer:
// the /provider card must describe the workspace agent's providers.
func TestMultiWorkspace_ProviderCardShowsWorkspaceAgent(t *testing.T) {
	f := newWSSwitchFixture(t, "ws-card-render-probe", "oc_card_render")

	wsAgentRaw, _, err := f.e.getOrCreateWorkspaceAgent(f.normalized)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	wsAgent, ok := wsAgentRaw.(*wsSwitchProbeAgent)
	if !ok {
		t.Fatalf("workspace agent type = %T", wsAgentRaw)
	}
	if !wsAgent.SetActiveProvider("azure") {
		t.Fatal("could not activate azure on the workspace agent")
	}

	card := f.e.renderProviderCard(wsAgent)
	if text := card.RenderText(); !strings.Contains(text, "azure") {
		t.Fatalf("provider card does not mention the workspace provider azure: %q", text)
	}
}

// TestMultiWorkspace_ProviderCardSwitchSurvivesWorkspaceRebuild locks down the
// card path's persistence: after act:/provider <name> switches the workspace
// agent, the choice must be recorded on the workspace session so a rebuild (idle
// reaper / restart) restores it instead of falling back to the global provider.
func TestMultiWorkspace_ProviderCardSwitchSurvivesWorkspaceRebuild(t *testing.T) {
	f := newWSSwitchFixture(t, "ws-card-reap-probe", "oc_card_reap")

	// Card action needs a live workspace agent, as a prior turn would create.
	if _, _, err := f.e.getOrCreateWorkspaceAgent(f.normalized); err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	f.e.handleCardNavForUser("act:/provider azure", f.sessionKey, "ou_user1")

	ws := f.e.workspacePool.Get(f.normalized)
	if ws == nil {
		t.Fatal("workspace state missing before rebuild")
	}
	f.e.interactiveMu.Lock()
	for k, st := range f.e.interactiveStates {
		if st != nil && st.workspaceDir == f.normalized {
			delete(f.e.interactiveStates, k)
		}
	}
	f.e.interactiveMu.Unlock()
	f.flushSaves()
	ws.mu.Lock()
	ws.agent = nil
	ws.sessions = nil
	ws.mu.Unlock()

	f.send("hello again")
	start := f.waitForStart(1)
	if start.Provider != "azure" {
		t.Fatalf("after workspace rebuild, provider = %q, want azure", start.Provider)
	}
}

// TestMultiWorkspace_SwitchSurvivesWorkspaceRebuild locks down the
// ActiveProvider persistence fix through the engine: when a workspace's agent
// and session manager are dropped and rebuilt from disk — which is what the
// idle reaper, and any process restart, cause — the next turn must still run
// the chosen provider.
func TestMultiWorkspace_SwitchSurvivesWorkspaceRebuild(t *testing.T) {
	f := newWSSwitchFixture(t, "ws-reap-switch-probe", "oc_reap_switch")

	f.send("/provider switch azure")
	f.send("hello")
	f.waitForStart(1)

	ws := f.e.workspacePool.Get(f.normalized)
	if ws == nil {
		t.Fatal("workspace state missing before rebuild")
	}
	// Drop the workspace agent, its session manager, and the live interactive
	// state — exactly what the idle reaper (and a process restart) leaves behind.
	f.e.interactiveMu.Lock()
	for k, st := range f.e.interactiveStates {
		if st != nil && st.workspaceDir == f.normalized {
			delete(f.e.interactiveStates, k)
		}
	}
	f.e.interactiveMu.Unlock()
	f.flushSaves()
	ws.mu.Lock()
	ws.agent = nil
	ws.sessions = nil
	ws.mu.Unlock()

	f.send("hello again")
	start := f.waitForStart(1)
	if start.Provider != "azure" {
		t.Fatalf("after workspace rebuild, provider = %q, want azure", start.Provider)
	}
}

// TestMultiWorkspace_SwitchSurvivesRestart locks down the same fix across a
// cc-connect restart: a fresh engine built from the persisted files must run
// the conversation with the model and provider the user switched to.
func TestMultiWorkspace_SwitchSurvivesRestart(t *testing.T) {
	const agentName = "ws-restart-switch-probe"

	sessionPath := filepath.Join(t.TempDir(), "sessions.json")
	statePath := filepath.Join(t.TempDir(), "projects", "test.state.json")
	bindingPath := filepath.Join(t.TempDir(), "bindings.json")
	baseDir := t.TempDir()
	p := &stubPlatformEngine{n: "plain"}

	newEngine := func() *Engine {
		global := newWSSwitchProbeAgent(agentName, map[string]any{})
		global.SetProviders([]ProviderConfig{
			{Name: "openai", Model: "gpt-4.1-mini"},
			{Name: "azure", Model: "gpt-4.1"},
		})
		global.SetActiveProvider("openai")
		e := NewEngine("test", global, []Platform{p}, sessionPath, LangEnglish)
		e.SetProjectStateStore(NewProjectStateStore(statePath))
		e.SetMultiWorkspace(baseDir, bindingPath)
		return e
	}
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		return newWSSwitchProbeAgent(agentName, opts), nil
	})

	normalized := normalizeWorkspacePath(t.TempDir())
	channelID := "oc_restart_switch"
	sessionKey := "plain:" + channelID + ":ou_user1"

	e1 := newEngine()
	e1.workspaceBindings.Bind("project:test", channelID, "chan", normalized)
	p.clearSent()
	e1.ReceiveMessage(p, &Message{SessionKey: sessionKey, Platform: "plain", UserID: "ou_user1",
		Content: "/model switch gpt", ReplyCtx: "ctx"})
	waitForPlatformSend(p, 1, 3*time.Second)
	p.clearSent()
	e1.ReceiveMessage(p, &Message{SessionKey: sessionKey, Platform: "plain", UserID: "ou_user1",
		Content: "/provider switch azure", ReplyCtx: "ctx"})
	waitForPlatformSend(p, 1, 3*time.Second)

	// Restart: a brand-new engine over the persisted state.
	e2 := newEngine()
	p.clearSent()
	e2.ReceiveMessage(p, &Message{SessionKey: sessionKey, Platform: "plain", UserID: "ou_user1",
		Content: "hello after restart", ReplyCtx: "ctx"})
	waitForPlatformSend(p, 1, 3*time.Second)

	ws := e2.workspacePool.Get(normalized)
	if ws == nil {
		t.Fatal("workspace agent was not created after restart")
	}
	ws.mu.Lock()
	wsAgent, _ := ws.agent.(*wsSwitchProbeAgent)
	ws.mu.Unlock()
	if wsAgent == nil {
		t.Fatal("workspace agent missing after restart")
	}

	var start wsSwitchProbeStart
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got, ok := wsAgent.lastStart(); ok {
			start = got
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no agent session start observed after restart")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if start.Model != "gpt-4.1" {
		t.Errorf("after restart model = %q, want gpt-4.1", start.Model)
	}
	if start.Provider != "azure" {
		t.Errorf("after restart provider = %q, want azure", start.Provider)
	}
}
