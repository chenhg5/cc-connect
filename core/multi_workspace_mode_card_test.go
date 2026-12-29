package core

import (
	"path/filepath"
	"strings"
	"testing"
)

// wsModeCardAgent is a ModeSwitcher + GetWorkDir agent that records its mode,
// so the /mode card tests can observe which agent the card acted on.
type wsModeCardAgent struct {
	stubModelModeAgent
	name    string
	workDir string
}

func (a *wsModeCardAgent) Name() string {
	if a.name != "" {
		return a.name
	}
	return a.stubModelModeAgent.Name()
}

func (a *wsModeCardAgent) GetWorkDir() string { return a.workDir }

func newWSModeCardAgent(name string, opts map[string]any) *wsModeCardAgent {
	a := &wsModeCardAgent{name: name, stubModelModeAgent: stubModelModeAgent{mode: "default"}}
	if wd, ok := opts["work_dir"].(string); ok {
		a.workDir = wd
	}
	if mode, ok := opts["mode"].(string); ok {
		a.mode = mode
	}
	return a
}

// newWSModeCardFixture wires a multi-workspace engine for a group chat bound to
// one workspace whose agent is in the given mode. The global agent stays in
// "default", so the two agents are distinguishable.
func newWSModeCardFixture(t *testing.T, agentName, channelID, wsMode string) (*Engine, *wsModeCardAgent, *wsModeCardAgent, string) {
	t.Helper()
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		return newWSModeCardAgent(agentName, opts), nil
	})

	p := &stubPlatformEngine{n: "plain"}
	globalAgent := newWSModeCardAgent(agentName, map[string]any{})
	e := NewEngine("test", globalAgent, []Platform{p},
		filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))

	wsDir := normalizeWorkspacePath(t.TempDir())
	e.workspaceBindings.Bind("project:test", channelID, "chan", wsDir)
	sessionKey := "plain:" + channelID + ":ou_user1"

	wsAgentRaw, _, err := e.getOrCreateWorkspaceAgent(wsDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	wsAgent, ok := wsAgentRaw.(*wsModeCardAgent)
	if !ok {
		t.Fatalf("workspace agent type = %T", wsAgentRaw)
	}
	wsAgent.SetMode(wsMode)
	return e, globalAgent, wsAgent, sessionKey
}

// TestMultiWorkspace_ModeCardActionTargetsWorkspaceAgent locks down the card
// path: act:/mode <key> must switch the workspace agent's mode, not the
// global one, and must not reset the global session manager's active session.
func TestMultiWorkspace_ModeCardActionTargetsWorkspaceAgent(t *testing.T) {
	e, globalAgent, wsAgent, sessionKey := newWSModeCardFixture(t, "ws-mode-card-probe", "oc_mode_card_group", "default")

	// Seed the global session with a session ID to prove the card action does
	// not reset the global session manager.
	globalSession := e.sessions.GetOrCreateActive(sessionKey)
	globalSession.SetAgentSessionID("global-session", "test")
	globalSession.AddHistory("user", "keep me")

	e.handleCardNavForUser("act:/mode yolo", sessionKey, "ou_user1")

	if got := wsAgent.GetMode(); got != "yolo" {
		t.Fatalf("workspace agent mode = %q, want yolo", got)
	}
	if got := globalAgent.GetMode(); got != "default" {
		t.Fatalf("global agent mode = %q, want default (card action leaked out of the workspace)", got)
	}
	if got := globalSession.GetAgentSessionID(); got != "global-session" {
		t.Fatalf("global session id = %q, want untouched", got)
	}
	if got := len(globalSession.GetHistory(0)); got != 1 {
		t.Fatalf("global session history len = %d, want 1 (untouched)", got)
	}
}

// TestMultiWorkspace_ModeCardShowsWorkspaceAgent locks down the renderer: the
// /mode card must describe the workspace agent's current mode, not the global
// agent's.
func TestMultiWorkspace_ModeCardShowsWorkspaceAgent(t *testing.T) {
	e, _, _, sessionKey := newWSModeCardFixture(t, "ws-mode-card-render-probe", "oc_mode_card_render", "yolo")

	card := e.handleCardNavForUser("nav:/mode", sessionKey, "ou_user1")
	if card == nil {
		t.Fatal("nav:/mode returned nil card")
	}
	text := card.RenderText()
	// The workspace agent is in yolo mode, so the card should mark yolo as the
	// current mode (▶) — not the global agent's default mode.
	if !strings.Contains(text, "▶ **YOLO**") {
		t.Fatalf("mode card does not mark the workspace agent's mode as current: %q", text)
	}
}
