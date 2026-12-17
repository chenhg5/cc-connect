package core

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type namedTestAgent struct {
	name string
}

func (a *namedTestAgent) Name() string { return a.name }
func (a *namedTestAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	return &stubAgentSession{}, nil
}
func (a *namedTestAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) { return nil, nil }
func (a *namedTestAgent) Stop() error                                                { return nil }

// mockChannelResolver implements both Platform and ChannelNameResolver.
type mockChannelResolver struct {
	name  string
	names map[string]string
}

func (m *mockChannelResolver) Name() string {
	if m.name != "" {
		return m.name
	}
	return "mock"
}
func (m *mockChannelResolver) Start(MessageHandler) error                     { return nil }
func (m *mockChannelResolver) Reply(_ context.Context, _ any, _ string) error { return nil }
func (m *mockChannelResolver) Send(_ context.Context, _ any, _ string) error  { return nil }
func (m *mockChannelResolver) Stop() error                                    { return nil }
func (m *mockChannelResolver) ResolveChannelName(channelID string) (string, error) {
	if name, ok := m.names[channelID]; ok {
		return name, nil
	}
	return "", fmt.Errorf("unknown channel %s", channelID)
}

func newTestEngineWithMultiWorkspace(t *testing.T, baseDir string) *Engine {
	t.Helper()
	tmpDir := t.TempDir()
	bindingPath := filepath.Join(tmpDir, "bindings.json")
	e := NewEngine("test", nil, nil, "", LangEnglish)
	e.SetMultiWorkspace(baseDir, bindingPath)
	return e
}

func newTestEngineWithMultiWorkspaceAgent(t *testing.T, baseDir string) *Engine {
	t.Helper()
	tmpDir := t.TempDir()
	bindingPath := filepath.Join(tmpDir, "bindings.json")
	sessionPath := filepath.Join(tmpDir, "sessions.json")
	agentName := "shared-binding-test-agent"
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		return &namedTestAgent{name: agentName}, nil
	})
	e := NewEngine("test", &namedTestAgent{name: agentName}, nil, sessionPath, LangEnglish)
	e.SetMultiWorkspace(baseDir, bindingPath)
	return e
}

func TestMultiWorkspaceResolution_ConventionMatch(t *testing.T) {
	baseDir := t.TempDir()
	channelName := "my-project"
	channelID := "C001"

	// Create a directory matching the channel name
	if err := os.MkdirAll(filepath.Join(baseDir, channelName), 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	p := &mockChannelResolver{names: map[string]string{channelID: channelName}}

	ws, name, err := e.resolveWorkspace(p, channelID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != channelName {
		t.Errorf("expected channel name %q, got %q", channelName, name)
	}
	// resolveWorkspace returns normalizeWorkspacePath'd result; use it for comparison
	expectedWS := normalizeWorkspacePath(filepath.Join(baseDir, channelName))
	if ws != expectedWS {
		t.Errorf("expected workspace %q, got %q", expectedWS, ws)
	}

	// Verify auto-binding was persisted
	b := e.workspaceBindings.Lookup("project:test", workspaceChannelKey(p.Name(), channelID))
	if b == nil {
		t.Fatal("expected binding to be created by convention match")
	}
	if b.Workspace != expectedWS {
		t.Errorf("binding workspace = %q, want %q", b.Workspace, expectedWS)
	}
}

func TestMultiWorkspaceResolution_NoMatch(t *testing.T) {
	baseDir := t.TempDir() // empty directory — no convention match possible

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	p := &mockChannelResolver{names: map[string]string{"C002": "nonexistent-project"}}

	ws, name, err := e.resolveWorkspace(p, "C002")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ws != "" {
		t.Errorf("expected empty workspace, got %q", ws)
	}
	if name != "nonexistent-project" {
		t.Errorf("expected channel name %q, got %q", "nonexistent-project", name)
	}
}

func TestMultiWorkspaceResolution_ExistingBinding(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C003"
	channelName := "bound-channel"

	// Create the workspace directory the binding points to
	wsDir := filepath.Join(baseDir, "some-workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind("project:test", channelID, channelName, wsDir)

	// Platform that does NOT know this channel — binding should still work
	p := &mockChannelResolver{names: map[string]string{}}

	ws, name, err := e.resolveWorkspace(p, channelID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// resolveWorkspace normalizes the path
	expectedWS := normalizeWorkspacePath(wsDir)
	if ws != expectedWS {
		t.Errorf("expected workspace %q, got %q", expectedWS, ws)
	}
	if name != channelName {
		t.Errorf("expected channel name %q, got %q", channelName, name)
	}
}

func TestMultiWorkspaceResolution_SharedBinding(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C003S"
	channelName := "shared-channel"

	wsDir := filepath.Join(baseDir, "shared-workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, channelID, channelName, wsDir)

	p := &mockChannelResolver{names: map[string]string{}}

	ws, name, err := e.resolveWorkspace(p, channelID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expectedWS := normalizeWorkspacePath(wsDir)
	if ws != expectedWS {
		t.Errorf("expected workspace %q, got %q", expectedWS, ws)
	}
	if name != channelName {
		t.Errorf("expected channel name %q, got %q", channelName, name)
	}
}

func TestMultiWorkspaceResolution_SharedBindingDoesNotCrossPlatforms(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C003X"

	wsDir := filepath.Join(baseDir, "shared-workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, workspaceChannelKey("mock-a", channelID), "shared-channel", wsDir)

	pA := &mockChannelResolver{name: "mock-a", names: map[string]string{}}
	pB := &mockChannelResolver{name: "mock-b", names: map[string]string{}}

	ws, _, err := e.resolveWorkspace(pA, channelID)
	if err != nil {
		t.Fatalf("unexpected error for matching platform: %v", err)
	}
	if ws != normalizeWorkspacePath(wsDir) {
		t.Fatalf("expected shared binding for matching platform, got %q", ws)
	}

	ws, name, err := e.resolveWorkspace(pB, channelID)
	if err != nil {
		t.Fatalf("unexpected error for other platform: %v", err)
	}
	if ws != "" || name != "" {
		t.Fatalf("expected no shared binding for other platform, got workspace=%q channelName=%q", ws, name)
	}
}

func TestMultiWorkspaceResolution_MissingDirRemovesBinding(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C004"
	channelName := "stale-channel"
	missingDir := filepath.Join(baseDir, "deleted-workspace")

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind("project:test", channelID, channelName, missingDir)

	p := &mockChannelResolver{names: map[string]string{}}

	ws, name, err := e.resolveWorkspace(p, channelID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ws != "" {
		t.Errorf("expected empty workspace for missing dir, got %q", ws)
	}
	if name != channelName {
		t.Errorf("expected channel name %q, got %q", channelName, name)
	}

	// Verify binding was removed
	if b := e.workspaceBindings.Lookup("project:test", channelID); b != nil {
		t.Error("expected binding to be removed after missing directory")
	}
}

func TestMultiWorkspaceResolution_MissingDirKeepsSharedBinding(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C004S"
	channelName := "shared-stale-channel"
	missingDir := filepath.Join(baseDir, "deleted-shared-workspace")

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, channelID, channelName, missingDir)

	p := &mockChannelResolver{names: map[string]string{}}

	ws, name, err := e.resolveWorkspace(p, channelID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ws != "" {
		t.Errorf("expected empty workspace for missing dir, got %q", ws)
	}
	if name != channelName {
		t.Errorf("expected channel name %q, got %q", channelName, name)
	}
	if b := e.workspaceBindings.Lookup(sharedWorkspaceBindingsKey, channelID); b == nil {
		t.Error("expected shared binding to remain after missing directory")
	}
}

func TestInteractiveKeyForSessionKey_MissingSharedBindingFallsBack(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C005SM"
	missingDir := filepath.Join(baseDir, "missing-shared-workspace")

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, channelID, "shared-channel", missingDir)

	sessionKey := "mock:" + channelID + ":user"
	if got := e.interactiveKeyForSessionKey(sessionKey); got != sessionKey {
		t.Fatalf("interactiveKeyForSessionKey() = %q, want %q", got, sessionKey)
	}
}

func TestInteractiveKeyForSessionKey_SharedBinding(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C005S"
	wsDir := filepath.Join(baseDir, "shared-workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspace(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, channelID, "shared-channel", wsDir)

	sessionKey := "mock:" + channelID + ":user"
	want := normalizeWorkspacePath(wsDir) + ":" + sessionKey
	if got := e.interactiveKeyForSessionKey(sessionKey); got != want {
		t.Fatalf("interactiveKeyForSessionKey() = %q, want %q", got, want)
	}
}

func TestSessionContextForKey_MissingSharedBindingFallsBack(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C006SM"
	missingDir := filepath.Join(baseDir, "missing-shared-workspace")

	e := newTestEngineWithMultiWorkspaceAgent(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, channelID, "shared-channel", missingDir)

	agent, sessions := e.sessionContextForKey("mock:" + channelID + ":user")
	if agent != e.agent {
		t.Fatal("expected base agent for missing shared binding")
	}
	if sessions != e.sessions {
		t.Fatal("expected base session manager for missing shared binding")
	}
	if got := e.workspacePool.Get(normalizeWorkspacePath(missingDir)); got != nil {
		t.Fatal("did not expect workspace pool entry for missing shared binding")
	}
}

func TestSessionContextForKey_SharedBinding(t *testing.T) {
	baseDir := t.TempDir()
	channelID := "C006S"
	wsDir := filepath.Join(baseDir, "shared-workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspaceAgent(t, baseDir)
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, channelID, "shared-channel", wsDir)

	agent, sessions := e.sessionContextForKey("mock:" + channelID + ":user")
	if agent == nil {
		t.Fatal("expected workspace agent, got nil")
	}
	if agent == e.agent {
		t.Fatal("expected workspace-specific agent, got base agent")
	}
	if sessions == nil {
		t.Fatal("expected workspace session manager, got nil")
	}
	if sessions == e.sessions {
		t.Fatal("expected workspace session manager, got base session manager")
	}
	if got := e.workspacePool.Get(normalizeWorkspacePath(wsDir)); got == nil || got.agent == nil || got.sessions == nil {
		t.Fatal("expected workspace pool entry to be created for shared binding")
	}
}

func TestGetOrCreateWorkspaceAgent_InvalidatesStaleSessionIDs(t *testing.T) {
	baseDir := t.TempDir()
	dataDir := t.TempDir()
	sessionPath := filepath.Join(dataDir, "sessions.json")
	bindingPath := filepath.Join(dataDir, "bindings.json")
	agentName := "test-multiworkspace-invalidate-agent"

	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		return &namedTestAgent{name: agentName}, nil
	})

	e := NewEngine("test", &namedTestAgent{name: agentName}, nil, sessionPath, LangEnglish)
	e.SetMultiWorkspace(baseDir, bindingPath)

	workspaceDir := normalizeWorkspacePath(filepath.Join(baseDir, "workspace"))
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}

	h := sha256.Sum256([]byte(workspaceDir))
	workspaceSessionPath := filepath.Join(dataDir, fmt.Sprintf("%s_ws_%x.json", e.name, h[:4]))
	t.Cleanup(func() {
		_ = os.Remove(workspaceSessionPath)
	})

	store := NewSessionManager(workspaceSessionPath)
	stale := store.GetOrCreateActive("feishu:channel1:user1")
	stale.SetAgentSessionID("old-claudecode-session", "claudecode")
	keep := store.NewSession("feishu:channel1:user1", "keep")
	keep.SetAgentSessionID("keep-opencode-session", agentName)
	store.Save()

	agent, sessions, err := e.getOrCreateWorkspaceAgent(workspaceDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	if agent == nil || sessions == nil {
		t.Fatalf("expected workspace agent and session manager, got agent=%v sessions=%v", agent, sessions)
	}

	loadedStale := sessions.FindByID(stale.ID)
	if loadedStale == nil {
		t.Fatalf("stale session %q not loaded", stale.ID)
	}
	if got := loadedStale.AgentSessionID; got != "" {
		t.Fatalf("stale session id = %q, want cleared", got)
	}
	if got := loadedStale.AgentType; got != agentName {
		t.Fatalf("stale session agent type = %q, want %q", got, agentName)
	}

	loadedKeep := sessions.FindByID(keep.ID)
	if loadedKeep == nil {
		t.Fatalf("kept session %q not loaded", keep.ID)
	}
	if got := loadedKeep.AgentSessionID; got != "keep-opencode-session" {
		t.Fatalf("kept session id = %q, want preserved", got)
	}
	if got := loadedKeep.AgentType; got != agentName {
		t.Fatalf("kept session agent type = %q, want %q", got, agentName)
	}

	reloaded := NewSessionManager(workspaceSessionPath)
	reloadedStale := reloaded.FindByID(stale.ID)
	if reloadedStale == nil {
		t.Fatalf("stale session %q not persisted", stale.ID)
	}
	if got := reloadedStale.AgentSessionID; got != "" {
		t.Fatalf("persisted stale session id = %q, want cleared", got)
	}
	if got := reloadedStale.AgentType; got != agentName {
		t.Fatalf("persisted stale session agent type = %q, want %q", got, agentName)
	}
}

func TestExtractRepoName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"https://github.com/org/my-repo.git", "my-repo"},
		{"https://github.com/org/my-repo", "my-repo"},
		{"git@github.com:org/my-repo.git", "my-repo"},
		{"git@github.com:org/my-repo", "my-repo"},
		{"https://gitlab.com/group/subgroup/project.git", "project"},
		{"ssh://git@github.com/org/repo.git", "repo"},
		{"https://github.com/org/repo", "repo"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := extractRepoName(tt.input)
			if got != tt.want {
				t.Errorf("extractRepoName(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestLooksLikeGitURL(t *testing.T) {
	valid := []string{
		"https://github.com/org/repo",
		"http://github.com/org/repo",
		"git@github.com:org/repo.git",
		"ssh://git@github.com/org/repo",
	}
	for _, s := range valid {
		if !looksLikeGitURL(s) {
			t.Errorf("looksLikeGitURL(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"not-a-url",
		"ftp://files.example.com/repo",
		"/local/path/to/repo",
		"",
		"github.com/org/repo",
	}
	for _, s := range invalid {
		if looksLikeGitURL(s) {
			t.Errorf("looksLikeGitURL(%q) = true, want false", s)
		}
	}
}

func TestLooksLikeLocalDir(t *testing.T) {
	valid := []string{
		"/absolute/path",
		"/root",
		"/.cache",
		"~",
		"~/home/project",
		"./relative",
		"../parent",
		"my-project",
		"byted-sheet",
	}
	for _, s := range valid {
		if !looksLikeLocalDir(s) {
			t.Errorf("looksLikeLocalDir(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		"https://github.com/org/repo",
		"git@github.com:org/repo.git",
		"ssh://git@github.com/org/repo",
		"http://example.com",
		"/new",
		"/list",
		"/dir",
		"/help",
		"/workspace bind my-project",
		"/stop",
	}
	for _, s := range invalid {
		if looksLikeLocalDir(s) {
			t.Errorf("looksLikeLocalDir(%q) = true, want false", s)
		}
	}
}

func TestWorkspaceInitFlow_SlashCommandCleansUpExistingFlow(t *testing.T) {
	baseDir := t.TempDir()
	e := newTestEngineWithMultiWorkspace(t, baseDir)
	p := &mockChannelResolver{names: map[string]string{"C010": "test-channel"}}

	channelID := "C010"
	channelKey := workspaceChannelKey(p.Name(), channelID)

	// Seed a flow in "awaiting_url" state to simulate a prior regular message
	// that triggered the init flow.
	e.initFlowsMu.Lock()
	e.initFlows[channelKey] = &workspaceInitFlow{
		state:       "awaiting_url",
		channelName: "test-channel",
	}
	e.initFlowsMu.Unlock()

	msg := &Message{SessionKey: "mock:" + channelID + ":user1", Content: "/workspace bind my-project"}

	consumed := e.handleWorkspaceInitFlow(p, msg, "test-channel")
	if consumed {
		t.Fatal("expected handleWorkspaceInitFlow to return false for slash command, but it returned true")
	}

	// Verify the flow was cleaned up.
	e.initFlowsMu.Lock()
	_, stillExists := e.initFlows[channelKey]
	e.initFlowsMu.Unlock()
	if stillExists {
		t.Error("expected init flow to be deleted after slash command, but it still exists")
	}
}

func TestMigrateLegacyWorkspaceBindings_CopiesProjectAndSharedDefaults(t *testing.T) {
	baseDir := t.TempDir()
	e := newTestEngineWithMultiWorkspace(t, baseDir)
	oldKey := workspaceChannelKey("feishu", "oc_chat")
	newKey := workspaceChannelKey("feishu", "oc_chat:topic:om_root")
	e.workspaceBindings.Bind("project:test", oldKey, "topic-group", "/workspace/project")
	e.workspaceBindings.Bind(sharedWorkspaceBindingsKey, oldKey, "topic-group", "/workspace/shared")

	e.migrateLegacyWorkspaceBindings(&Message{
		Platform:         "feishu",
		ChannelKey:       "oc_chat:topic:om_root",
		LegacyChannelKey: "oc_chat",
	})

	for _, projectKey := range []string{"project:test", sharedWorkspaceBindingsKey} {
		if b := e.workspaceBindings.Lookup(projectKey, oldKey); b == nil {
			t.Fatalf("%s chat default binding was not preserved", projectKey)
		}
		if b := e.workspaceBindings.Lookup(projectKey, newKey); b == nil {
			t.Fatalf("%s topic binding did not inherit the default", projectKey)
		}
	}
}

// runAsTestAgent is a stub agent that reports run_as_user and run_as_env
// via the interface methods getOrCreateWorkspaceAgent uses for propagation.
// It exists specifically to test TestMultiWorkspaceAgent_PropagatesRunAsUser
// below — a regression guard for the bug discovered on 2026-04-08 where
// multi-workspace mode silently dropped run_as_user between the parent
// (project-level) agent and per-workspace agent instances, causing all
// coding sessions to run as the supervisor user instead of the configured
// target user.
type runAsTestAgent struct {
	*namedTestAgent
	runAsUser string
	runAsEnv  []string
}

func (a *runAsTestAgent) GetRunAsUser() string { return a.runAsUser }
func (a *runAsTestAgent) GetRunAsEnv() []string {
	if len(a.runAsEnv) == 0 {
		return nil
	}
	out := make([]string, len(a.runAsEnv))
	copy(out, a.runAsEnv)
	return out
}

// TestMultiWorkspaceAgent_PropagatesRunAsUser is a regression guard for the
// bug where Engine.getOrCreateWorkspaceAgent constructed per-workspace agents
// with a fresh opts map that lost the run_as_user and run_as_env fields from
// the parent project's agent options.
//
// Before the fix: per-workspace agents were created with opts containing
// only work_dir/model/mode. The project-level run_as_user injected into
// proj.Agent.Options by cmd/cc-connect/main.go was not propagated, so
// spawned sessions used the legacy (supervisor-user) path despite the
// preflight saying otherwise.
//
// After the fix: getOrCreateWorkspaceAgent asserts on the parent agent's
// GetRunAsUser() and GetRunAsEnv() interface methods (same pattern as
// GetModel/GetMode) and copies both into the workspace opts.
//
// See docs/spikes/2026-04-08-spike-3-4-results.md and
// docs/plans/2026-04-08-diderot-master-plan.md in the partseeker/data-worklog
// repo for the context that motivated this fix.
func TestMultiWorkspaceAgent_PropagatesRunAsUser(t *testing.T) {
	baseDir := t.TempDir()
	workspaceDir := filepath.Join(baseDir, "loader")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}

	agentName := "runas-propagation-test-agent"
	var capturedOpts []map[string]any
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		// Copy the opts map since the caller may reuse it.
		snapshot := make(map[string]any, len(opts))
		for k, v := range opts {
			snapshot[k] = v
		}
		capturedOpts = append(capturedOpts, snapshot)
		return &runAsTestAgent{
			namedTestAgent: &namedTestAgent{name: agentName},
			runAsUser:      "partseeker-coder",
			runAsEnv:       []string{"CUSTOM_VAR", "ANOTHER_VAR"},
		}, nil
	})

	// Parent agent: reports run_as_user = "partseeker-coder" and a two-entry
	// run_as_env extension. The per-workspace agent must inherit both.
	parent := &runAsTestAgent{
		namedTestAgent: &namedTestAgent{name: agentName},
		runAsUser:      "partseeker-coder",
		runAsEnv:       []string{"CUSTOM_VAR", "ANOTHER_VAR"},
	}
	e := NewEngine("test", parent, nil, "", LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))

	// Trigger per-workspace agent creation via the path the production
	// code uses when a message arrives for a resolved workspace.
	_, _, err := e.getOrCreateWorkspaceAgent(workspaceDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}

	if len(capturedOpts) != 1 {
		t.Fatalf("expected exactly 1 CreateAgent call, got %d", len(capturedOpts))
	}
	opts := capturedOpts[0]

	gotUser, _ := opts["run_as_user"].(string)
	if gotUser != "partseeker-coder" {
		t.Errorf("run_as_user propagated to workspace opts = %q, want %q", gotUser, "partseeker-coder")
	}

	gotEnv, _ := opts["run_as_env"].([]string)
	wantEnv := []string{"CUSTOM_VAR", "ANOTHER_VAR"}
	if len(gotEnv) != len(wantEnv) {
		t.Fatalf("run_as_env length = %d, want %d; got = %v", len(gotEnv), len(wantEnv), gotEnv)
	}
	for i := range wantEnv {
		if gotEnv[i] != wantEnv[i] {
			t.Errorf("run_as_env[%d] = %q, want %q", i, gotEnv[i], wantEnv[i])
		}
	}

	// work_dir is still propagated (regression guard for the existing
	// behaviour the fix must not break).
	if gotDir, _ := opts["work_dir"].(string); gotDir != workspaceDir {
		t.Errorf("work_dir propagated = %q, want %q", gotDir, workspaceDir)
	}
}

// TestMultiWorkspaceAgent_NoPropagationWhenParentHasNoRunAs verifies that
// workspace agents do not get spurious run_as_user or run_as_env entries
// when the parent agent does not report them. This is the "isolation not
// configured" path — the vast majority of cc-connect deployments, which
// must remain unchanged.
func TestMultiWorkspaceAgent_NoPropagationWhenParentHasNoRunAs(t *testing.T) {
	baseDir := t.TempDir()
	workspaceDir := filepath.Join(baseDir, "loader")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}

	agentName := "runas-none-test-agent"
	var capturedOpts []map[string]any
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		snapshot := make(map[string]any, len(opts))
		for k, v := range opts {
			snapshot[k] = v
		}
		capturedOpts = append(capturedOpts, snapshot)
		return &namedTestAgent{name: agentName}, nil
	})

	// Parent agent is the plain namedTestAgent with no GetRunAsUser method.
	// The interface assertion in getOrCreateWorkspaceAgent must skip silently.
	parent := &namedTestAgent{name: agentName}
	e := NewEngine("test", parent, nil, "", LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))

	_, _, err := e.getOrCreateWorkspaceAgent(workspaceDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}

	if len(capturedOpts) != 1 {
		t.Fatalf("expected exactly 1 CreateAgent call, got %d", len(capturedOpts))
	}
	opts := capturedOpts[0]

	if _, exists := opts["run_as_user"]; exists {
		t.Errorf("run_as_user should not be present in opts when parent has no isolation; got %v", opts["run_as_user"])
	}
	if _, exists := opts["run_as_env"]; exists {
		t.Errorf("run_as_env should not be present in opts when parent has no isolation; got %v", opts["run_as_env"])
	}
}

// TestCommandContextWithWorkspace_BoundChannel exercises the helper that
// executeSkill / executeCustomCommand use to route slash commands to the
// per-channel workspace agent. The previous implementation always handed
// back the global e.agent, so any /bug, /mode, custom command etc. would
// run in the project-default work_dir even if the user had bound the
// channel via /workspace bind.
func TestCommandContextWithWorkspace_BoundChannel(t *testing.T) {
	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "bound-workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspaceAgent(t, baseDir)
	channelID := "C-bound"
	channelKey := "test-platform:" + channelID
	e.workspaceBindings.Bind("project:test", channelKey, "bound-channel", wsDir)

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{
		Platform:   "test-platform",
		ChannelKey: channelID,
		SessionKey: channelKey + ":U-001",
	}

	agent, sessions, interactiveKey, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agent == nil || sessions == nil {
		t.Fatalf("expected non-nil workspace agent/sessions, got agent=%v sessions=%v", agent, sessions)
	}
	if agent == e.agent {
		t.Errorf("agent should be a workspace-scoped agent, but got the global e.agent")
	}
	if sessions == e.sessions {
		t.Errorf("sessions should be a workspace-scoped manager, but got the global e.sessions")
	}
	wantWS := normalizeWorkspacePath(wsDir)
	if workspaceDir != wantWS {
		t.Errorf("workspaceDir = %q, want %q", workspaceDir, wantWS)
	}
	wantKey := wantWS + ":" + msg.SessionKey
	if interactiveKey != wantKey {
		t.Errorf("interactiveKey = %q, want %q", interactiveKey, wantKey)
	}
}

// TestCommandContextWithWorkspace_UnboundChannelFallsBack guards the
// fallback path: when no binding exists for the channel, the helper must
// keep returning the global agent/sessions and an empty workspaceDir so
// behaviour outside multi-workspace bindings is unchanged.
func TestCommandContextWithWorkspace_UnboundChannelFallsBack(t *testing.T) {
	baseDir := t.TempDir()
	e := newTestEngineWithMultiWorkspaceAgent(t, baseDir)

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{
		Platform:   "test-platform",
		ChannelKey: "C-unbound",
		SessionKey: "test-platform:C-unbound:U-001",
	}

	agent, sessions, interactiveKey, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agent != e.agent {
		t.Errorf("expected global e.agent when no binding exists, got different agent")
	}
	if sessions != e.sessions {
		t.Errorf("expected global e.sessions when no binding exists, got different manager")
	}
	if workspaceDir != "" {
		t.Errorf("expected empty workspaceDir when unbound, got %q", workspaceDir)
	}
	if interactiveKey != msg.SessionKey {
		t.Errorf("expected interactiveKey to equal sessionKey when unbound, got %q want %q", interactiveKey, msg.SessionKey)
	}
}

// newTestEngineWithMultiWorkspaceRunAsAgent builds a multi-workspace engine
// whose agent reports a run_as_user, exercising the OS-isolation code paths.
func newTestEngineWithMultiWorkspaceRunAsAgent(t *testing.T, baseDir, runAsUser string) *Engine {
	t.Helper()
	tmpDir := t.TempDir()
	bindingPath := filepath.Join(tmpDir, "bindings.json")
	sessionPath := filepath.Join(tmpDir, "sessions.json")
	agent := &runAsTestAgent{namedTestAgent: &namedTestAgent{name: "runas-lookup-agent"}, runAsUser: runAsUser}
	e := NewEngine("test", agent, nil, sessionPath, LangEnglish)
	e.SetMultiWorkspace(baseDir, bindingPath)
	return e
}

// TestLookupEffectiveBinding_RunAsUserKeepsInaccessibleWorkspace is a
// regression guard for the bug where a bound workspace was silently dropped
// under run_as_user. The supervisor process runs as a different user than the
// agent, so os.Stat on the target user's private workspace returns EACCES (or,
// here, the directory simply isn't visible to the supervisor). The old code
// treated any stat error as "directory missing" and called Unbind(),
// permanently losing the user's /ws binding even though the agent — running as
// the target user — could access the workspace fine.
//
// With isolation active, lookupEffectiveWorkspaceBinding must skip the
// supervisor-side existence check entirely: the binding stays usable and is
// never unbound.
func TestLookupEffectiveBinding_RunAsUserKeepsInaccessibleWorkspace(t *testing.T) {
	baseDir := t.TempDir()
	// Deliberately point at a path the supervisor can't stat as existing.
	// Under real run_as_user this is the target user's private home; here a
	// non-existent path stands in for "stat fails from the supervisor".
	workspace := normalizeWorkspacePath(filepath.Join(baseDir, "private", "loader"))

	e := newTestEngineWithMultiWorkspaceRunAsAgent(t, baseDir, "deploybot")
	channelID := "C-isolated"
	channelKey := workspaceChannelKey("test", channelID)
	e.workspaceBindings.Bind("project:test", channelKey, "loader", workspace)

	b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey)
	if b == nil {
		t.Fatal("binding was dropped under run_as_user; expected it to survive")
	}
	if !usable {
		t.Errorf("expected binding to be usable under run_as_user despite supervisor-side stat failure")
	}
	if b.Workspace != workspace {
		t.Errorf("workspace = %q, want %q", b.Workspace, workspace)
	}

	// The binding must still be persisted — not Unbind()'d.
	if got := e.workspaceBindings.Lookup("project:test", channelKey); got == nil {
		t.Fatal("binding was unbound under run_as_user; it must be preserved")
	}
}

// TestLookupEffectiveBinding_NoIsolationUnbindsMissing preserves the original
// behavior when isolation is NOT active: a genuinely missing workspace
// directory is unbound so stale bindings don't linger.
func TestLookupEffectiveBinding_NoIsolationUnbindsMissing(t *testing.T) {
	baseDir := t.TempDir()
	missing := normalizeWorkspacePath(filepath.Join(baseDir, "gone"))

	e := newTestEngineWithMultiWorkspaceAgent(t, baseDir) // namedTestAgent: no run_as_user
	channelID := "C-missing"
	channelKey := workspaceChannelKey("test", channelID)
	e.workspaceBindings.Bind("project:test", channelKey, "gone", missing)

	_, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey)
	if usable {
		t.Errorf("expected missing workspace to be unusable without isolation")
	}
	if got := e.workspaceBindings.Lookup("project:test", channelKey); got != nil {
		t.Errorf("expected missing workspace binding to be unbound without isolation, got %+v", got)
	}
}

// namedProviderAgent is a provider-capable test agent that reports the name it
// was registered under, so multi-workspace agent factories resolve.
type namedProviderAgent struct {
	stubProviderAgent
	name string
}

// gotoTestAgentSeq keeps every registered test agent name unique, so parallel
// tests never collide in the global agent registry.
var gotoTestAgentSeq int64

func (a *namedProviderAgent) Name() string { return a.name }

// ProviderScopedModelNames mirrors opencode: models are stored with their
// provider prefix ("aiapi/glm-5.3"), which is what /providergoto resolves to.
func (a *namedProviderAgent) ProviderScopedModelNames() bool { return true }

// /providergoto inside a workspace chat is workspace-level, like the native /model
// command: the choice lives on the workspace, so every chat bound to it follows
// (and a later switch in any of them moves them all). It must not leak into the
// project config — that was the reported bug, where the switch survived as the
// project default while the chat's own session stayed provider-less.
func TestCmdGoto_WorkspaceChatSetsWorkspaceProvider(t *testing.T) {
	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "goto-ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, newAgent := registerGotoTestAgent(t)
	e := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
	statePath := filepath.Join(t.TempDir(), "project.state.json")
	e.SetProjectStateStore(NewProjectStateStore(statePath))

	var projectSaves []string
	e.SetProviderSaveFunc(func(name string) error {
		projectSaves = append(projectSaves, name)
		return nil
	})

	channelID := "C-goto"
	channelKey := "test-platform:" + channelID
	e.workspaceBindings.Bind("project:test", channelKey, "goto-ws", wsDir)

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{Platform: "test-platform", ChannelKey: channelID, SessionKey: channelKey + ":U-001", ReplyCtx: "ctx"}

	e.cmdProviderGoto(p, msg, []string{"aiapi"})

	wantWS := normalizeWorkspacePath(wsDir)
	if got := e.projectState.WorkspaceProviderOverride(wantWS); got != "aiapi" {
		t.Fatalf("workspace provider override = %q, want aiapi", got)
	}
	if len(projectSaves) != 0 {
		t.Fatalf("project-level provider saves = %v, want none for a workspace chat", projectSaves)
	}

	_, sessions, _, _, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		t.Fatalf("commandContextWithWorkspace: %v", err)
	}
	if got := sessions.GetOrCreateActive(msg.SessionKey).GetActiveProvider(); got != "" {
		t.Fatalf("session-level provider = %q, want empty (the workspace level applies)", got)
	}

	// A later chat in the same workspace follows the same choice, and so does a
	// freshly created workspace agent (pool eviction / daemon restart).
	second := &Message{Platform: "test-platform", ChannelKey: channelID, SessionKey: channelKey + ":U-002", ReplyCtx: "ctx"}
	secondAgent, _, _, _, err := e.commandContextWithWorkspace(p, second)
	if err != nil {
		t.Fatalf("second chat context: %v", err)
	}
	if got := secondAgent.(ProviderSwitcher).GetActiveProvider(); got == nil || got.Name != "aiapi" {
		t.Fatalf("second chat provider = %+v, want aiapi from the workspace override", got)
	}

	restarted := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions2.json"), LangEnglish)
	restarted.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings2.json"))
	restarted.SetProjectStateStore(NewProjectStateStore(statePath))
	wsAgent, _, err := restarted.getOrCreateWorkspaceAgent(wantWS)
	if err != nil {
		t.Fatalf("reloaded workspace agent: %v", err)
	}
	if got := wsAgent.(ProviderSwitcher).GetActiveProvider(); got == nil || got.Name != "aiapi" {
		t.Fatalf("reloaded workspace provider = %+v, want aiapi", got)
	}
}

// /providergoto <provider>/<model> in a workspace chat records the model on the
// workspace too (same granularity as /model) instead of writing it into the
// provider definition in the project config, which would change it for every
// workspace at once.
func TestCmdGoto_WorkspaceChatRecordsModelOnWorkspace(t *testing.T) {
	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "goto-ws-model")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, newAgent := registerGotoTestAgent(t)
	e := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
	e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.state.json")))

	var modelSaves []string
	e.SetProviderModelSaveFunc(func(provider, model string) error {
		modelSaves = append(modelSaves, provider+"="+model)
		return nil
	})

	channelID := "C-goto-model"
	channelKey := "test-platform:" + channelID
	e.workspaceBindings.Bind("project:test", channelKey, "goto-ws-model", wsDir)

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{Platform: "test-platform", ChannelKey: channelID, SessionKey: channelKey + ":U-001", ReplyCtx: "ctx"}

	e.cmdProviderGoto(p, msg, []string{"aiapi/glm-5.3"})

	wantWS := normalizeWorkspacePath(wsDir)
	if got := e.projectState.WorkspaceModelOverride(wantWS); got != "aiapi/glm-5.3" {
		t.Fatalf("workspace model override = %q, want aiapi/glm-5.3", got)
	}
	// The provider the model was picked for is recorded with it, which is what lets a
	// rebuilt agent tell whether it may pin that model on its active provider.
	if got := e.projectState.WorkspaceModelProvider(wantWS); got != "aiapi" {
		t.Fatalf("recorded model provider = %q, want aiapi", got)
	}
	if len(modelSaves) != 0 {
		t.Fatalf("provider-model config saves = %v, want none for a workspace chat", modelSaves)
	}
}

// The model a workspace chat picked has to be the one its agent still runs after the
// pool evicted and rebuilt it: every provider-aware transport prefers the active
// provider's model, so the rebuild pins the stored model on that provider entry.
func TestCmdGoto_WorkspaceModelSurvivesAgentRecreation(t *testing.T) {
	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "goto-ws-rebuild")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, newAgent := registerGotoTestAgent(t)
	e := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
	e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.state.json")))

	channelID := "C-goto-rebuild"
	channelKey := "test-platform:" + channelID
	e.workspaceBindings.Bind("project:test", channelKey, "goto-ws-rebuild", wsDir)

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{Platform: "test-platform", ChannelKey: channelID, SessionKey: channelKey + ":U-001", ReplyCtx: "ctx"}

	e.cmdProviderGoto(p, msg, []string{"aiapi/glm-5.3"})

	// The idle reaper drops the workspace agent; the next message rebuilds it.
	wantWS := normalizeWorkspacePath(wsDir)
	ws := e.workspacePool.GetOrCreate(wantWS)
	ws.mu.Lock()
	ws.agent = nil
	ws.sessions = nil
	ws.mu.Unlock()

	rebuiltRaw, _, err := e.getOrCreateWorkspaceAgent(wantWS)
	if err != nil {
		t.Fatalf("rebuild workspace agent: %v", err)
	}
	switcher, ok := rebuiltRaw.(ProviderSwitcher)
	if !ok {
		t.Fatalf("rebuilt workspace agent type = %T, want a ProviderSwitcher", rebuiltRaw)
	}
	active := switcher.GetActiveProvider()
	if active == nil || active.Name != "aiapi" {
		t.Fatalf("rebuilt active provider = %+v, want the workspace provider override aiapi", active)
	}
	if active.Model != "aiapi/glm-5.3" {
		t.Fatalf("rebuilt provider model = %q, want the model this workspace picked", active.Model)
	}
}

// A provider-only /providergoto means "run this provider's default model". Keeping the
// model picked on the previous provider would hand it to the new endpoint after
// the next rebuild — the exact wrong-model-against-the-wrong-base_url failure
// this feature exists to avoid — so the override is cleared with the switch.
func TestCmdGoto_ProviderOnlySwitchDropsStaleWorkspaceModel(t *testing.T) {
	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "goto-ws-provider-only")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, newAgent := registerGotoTestAgent(t)
	e := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
	e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.state.json")))

	channelID := "C-goto-provider-only"
	channelKey := "test-platform:" + channelID
	e.workspaceBindings.Bind("project:test", channelKey, "goto-ws-provider-only", wsDir)

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{Platform: "test-platform", ChannelKey: channelID, SessionKey: channelKey + ":U-001", ReplyCtx: "ctx"}

	wantWS := normalizeWorkspacePath(wsDir)

	e.cmdProviderGoto(p, msg, []string{"aiapi/glm-5.3"})
	if got := e.projectState.WorkspaceModelOverride(wantWS); got != "aiapi/glm-5.3" {
		t.Fatalf("workspace model override after /providergoto aiapi/glm-5.3 = %q", got)
	}

	// Switch provider without a model: the stale model must not survive.
	e.cmdProviderGoto(p, msg, []string{"chatgpt"})
	if got := e.projectState.WorkspaceModelOverride(wantWS); got != "" {
		t.Fatalf("workspace model override after /providergoto chatgpt = %q, want cleared", got)
	}
	if got := e.projectState.WorkspaceModelProvider(wantWS); got != "" {
		t.Fatalf("recorded model provider after /providergoto chatgpt = %q, want cleared", got)
	}
	if got := e.projectState.WorkspaceProviderOverride(wantWS); got != "chatgpt" {
		t.Fatalf("workspace provider override = %q, want chatgpt", got)
	}

	// Rebuild (idle reap) and make sure the new provider runs its own model.
	ws := e.workspacePool.GetOrCreate(wantWS)
	ws.mu.Lock()
	ws.agent = nil
	ws.sessions = nil
	ws.mu.Unlock()

	rebuiltRaw, _, err := e.getOrCreateWorkspaceAgent(wantWS)
	if err != nil {
		t.Fatalf("rebuild workspace agent: %v", err)
	}
	switcher, ok := rebuiltRaw.(ProviderSwitcher)
	if !ok {
		t.Fatalf("rebuilt workspace agent type = %T, want a ProviderSwitcher", rebuiltRaw)
	}
	active := switcher.GetActiveProvider()
	if active == nil || active.Name != "chatgpt" {
		t.Fatalf("rebuilt active provider = %+v, want chatgpt", active)
	}
	if active.Model != "gpt-5.6-sol" {
		t.Fatalf("rebuilt provider model = %q, want the chatgpt default gpt-5.6-sol", active.Model)
	}
	for _, prov := range switcher.ListProviders() {
		if prov.Name == "chatgpt" && strings.Contains(prov.Model, "glm-5.3") {
			t.Fatalf("chatgpt entry carries the previous provider's model: %q", prov.Model)
		}
	}
}

// modelAwareGotoAgent behaves like the provider-aware transports (claudecode,
// opencode, codex, …): the active provider's model wins and the agent's own model
// is only the fallback. A provider-capable stub without a model cannot show a
// wrong-model rebuild at all, because nothing is ever installed on it.
type modelAwareGotoAgent struct {
	namedProviderAgent
	model string
}

func (a *modelAwareGotoAgent) SetModel(model string) { a.model = model }

func (a *modelAwareGotoAgent) GetModel() string {
	idx := -1
	for i := range a.providers {
		if a.providers[i].Name == a.active {
			idx = i
		}
	}
	return GetProviderModel(a.providers, idx, a.model)
}

func (a *modelAwareGotoAgent) AvailableModels(context.Context) []ModelOption { return nil }

// effectiveModel is what StartSession would hand to the transport.
func (a *modelAwareGotoAgent) effectiveModel() string {
	if active := a.GetActiveProvider(); active != nil && active.Model != "" {
		return active.Model
	}
	return a.model
}

// gotoModelAgent is what the rebuilt-agent test needs: an agent whose effective
// model follows the transports' precedence.
type gotoModelAgent interface {
	Agent
	effectiveModel() string
}

// registerGotoModelAgent registers a provider-capable test agent that keeps a
// model of its own. With mirror set, SetModel also writes through to the active
// provider entry, the way the kimi transport behaves.
func registerGotoModelAgent(t *testing.T, mirror bool, providers []ProviderConfig, active, model string) func() gotoModelAgent {
	t.Helper()
	agentName := fmt.Sprintf("ws-goto-model-agent-%d", atomic.AddInt64(&gotoTestAgentSeq, 1))
	newAgent := func() gotoModelAgent {
		base := modelAwareGotoAgent{
			namedProviderAgent: namedProviderAgent{
				stubProviderAgent: stubProviderAgent{providers: providers, active: active},
				name:              agentName,
			},
			model: model,
		}
		if mirror {
			return &mirroringGotoAgent{modelAwareGotoAgent: base}
		}
		return &base
	}
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) { return newAgent(), nil })
	return newAgent
}

// mirroringGotoAgent keeps the agent's own model and the active provider's entry
// in sync, the way kimi does (SetModel writes through to the provider entry). It
// is the family where clearing the agent's model can throw away a model the
// provider was configured with, so it can catch an over-eager clear that the
// other fixtures cannot see.
type mirroringGotoAgent struct {
	modelAwareGotoAgent
}

func (a *mirroringGotoAgent) SetModel(model string) {
	a.model = model
	for i := range a.providers {
		if a.providers[i].Name == a.active {
			a.providers[i].Model = model
		}
	}
}

// "/providergoto <provider>" asks for that provider's configured default. On an agent that
// mirrors its model onto the provider entry, clearing the model unconditionally
// answers with an empty model instead.
func TestApplyGoto_ProviderOnlyKeepsConfiguredModelOnMirroringAgent(t *testing.T) {
	providers := func() []ProviderConfig {
		return []ProviderConfig{
			{Name: "aiapi", Model: "glm-5.3"},
			{Name: "chatgpt", Model: "gpt-5.6-sol"},
		}
	}
	project := &mirroringGotoAgent{modelAwareGotoAgent{
		namedProviderAgent: namedProviderAgent{
			stubProviderAgent: stubProviderAgent{providers: providers(), active: "chatgpt"},
			name:              "mirroring-goto-project",
		},
		model: "gpt-5.6-sol",
	}}
	e := NewEngine("test", project, nil, "", LangEnglish)
	workspaceAgent := &mirroringGotoAgent{modelAwareGotoAgent{
		namedProviderAgent: namedProviderAgent{
			stubProviderAgent: stubProviderAgent{providers: providers(), active: "chatgpt"},
			name:              "mirroring-goto-workspace",
		},
	}}

	e.applyGoto(workspaceAgent, e.sessions, workspaceAgent, "test:user1", "", "aiapi", "", false)

	if got := workspaceAgent.providers[0].Model; got != "glm-5.3" {
		t.Fatalf("provider entry model after provider-only /providergoto = %q, want the configured default glm-5.3", got)
	}
	if got := workspaceAgent.effectiveModel(); got != "glm-5.3" {
		t.Fatalf("agent runs model %q after provider-only /providergoto, want glm-5.3", got)
	}
}

// A rebuilt workspace agent inherits the project agent's model through the option
// snapshot and the fallback copy in getOrCreateWorkspaceAgent. That model belongs
// to the project's provider: once the workspace runs a different provider that has
// no default model, the inherited name is exactly the "model X against provider Y"
// failure the workspace override is resolved against — and it came back on every
// turn after a reap, while the live agent looked correct.
func TestCmdGoto_RebuildDoesNotInheritProjectModel(t *testing.T) {
	providers := func() []ProviderConfig {
		return []ProviderConfig{
			{Name: "aiapi", Models: []ModelOption{{Name: "aiapi/glm-5.3"}}},
			{Name: "chatgpt", Model: "gpt-5.6-sol"},
			{Name: "glm", Model: "glm-4.6"},
		}
	}

	// rebuildAfterGoto runs the given /providergoto arguments in a bound workspace chat,
	// drops the agent like the idle reaper does, and returns the rebuilt agent.
	rebuildAfterGoto := func(t *testing.T, mirror bool, args []string) gotoModelAgent {
		t.Helper()
		baseDir := t.TempDir()
		wsDir := filepath.Join(baseDir, "goto-ws-inherit")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		newAgent := registerGotoModelAgent(t, mirror, providers(), "chatgpt", "gpt-5.6-sol")
		e := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
		e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
		e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.state.json")))

		channelID := "C-goto-inherit"
		channelKey := "test-platform:" + channelID
		e.workspaceBindings.Bind("project:test", channelKey, "goto-ws-inherit", wsDir)

		p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
		msg := &Message{Platform: "test-platform", ChannelKey: channelID, SessionKey: channelKey + ":U-001", ReplyCtx: "ctx"}
		if len(args) > 0 {
			e.cmdProviderGoto(p, msg, args)
		}

		wantWS := normalizeWorkspacePath(wsDir)
		if ws := e.workspacePool.GetOrCreate(wantWS); ws != nil {
			ws.mu.Lock()
			ws.agent = nil
			ws.sessions = nil
			ws.mu.Unlock()
		}

		rebuiltRaw, _, err := e.getOrCreateWorkspaceAgent(wantWS)
		if err != nil {
			t.Fatalf("rebuild workspace agent: %v", err)
		}
		rebuilt, ok := rebuiltRaw.(gotoModelAgent)
		if !ok {
			t.Fatalf("rebuilt workspace agent type = %T", rebuiltRaw)
		}
		return rebuilt
	}

	t.Run("provider without a default model", func(t *testing.T) {
		rebuilt := rebuildAfterGoto(t, false, []string{"aiapi"})
		if got := rebuilt.effectiveModel(); got != "" {
			t.Fatalf("rebuilt agent runs model %q on aiapi, want the provider default", got)
		}
	})

	// The mirroring fixture is what makes this subtest bite: on the transports that
	// keep the provider entry in sync, clearing the model would erase the default.
	t.Run("provider with its own model keeps it", func(t *testing.T) {
		rebuilt := rebuildAfterGoto(t, true, []string{"glm"})
		if got := rebuilt.effectiveModel(); got != "glm-4.6" {
			t.Fatalf("rebuilt agent runs model %q on glm, want its configured default", got)
		}
	})

	t.Run("workspace still on the project provider", func(t *testing.T) {
		rebuilt := rebuildAfterGoto(t, false, nil)
		if got := rebuilt.effectiveModel(); got != "gpt-5.6-sol" {
			t.Fatalf("rebuilt agent runs model %q, want the inherited project model", got)
		}
	})
}

// Chats without a workspace keep the previous semantics: the provider is
// recorded on the session, and the project default is updated (the only
// persistence available without a workspace).
func TestCmdGoto_UnboundChatKeepsSessionSemantics(t *testing.T) {
	baseDir := t.TempDir()
	_, newAgent := registerGotoTestAgent(t)
	e := NewEngine("test", newAgent(), nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))
	e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.state.json")))

	var projectSaves []string
	e.SetProviderSaveFunc(func(name string) error {
		projectSaves = append(projectSaves, name)
		return nil
	})

	p := &mockChannelResolver{name: "test-platform", names: map[string]string{}}
	msg := &Message{Platform: "test-platform", ChannelKey: "C-unbound", SessionKey: "test-platform:C-unbound:U-001", ReplyCtx: "ctx"}

	e.cmdProviderGoto(p, msg, []string{"aiapi"})

	if got := e.sessions.GetOrCreateActive(msg.SessionKey).GetActiveProvider(); got != "aiapi" {
		t.Fatalf("session provider = %q, want aiapi", got)
	}
	if len(projectSaves) != 1 || projectSaves[0] != "aiapi" {
		t.Fatalf("project-level saves = %v, want one aiapi save", projectSaves)
	}
	if got := e.projectState.WorkspaceProviderOverride(""); got != "" {
		t.Fatalf("unexpected workspace override %q for an unbound chat", got)
	}
}

// registerGotoTestAgent registers a provider-capable test agent for the /providergoto
// workspace tests and returns its name plus a constructor.
func registerGotoTestAgent(t *testing.T) (string, func() *namedProviderAgent) {
	t.Helper()
	agentName := fmt.Sprintf("ws-goto-agent-%d", atomic.AddInt64(&gotoTestAgentSeq, 1))
	newAgent := func() *namedProviderAgent {
		return &namedProviderAgent{
			stubProviderAgent: stubProviderAgent{
				providers: []ProviderConfig{
					{Name: "aiapi", Model: "glm-5.3"},
					{Name: "chatgpt", Model: "gpt-5.6-sol"},
				},
				active: "chatgpt",
			},
			name: agentName,
		}
	}
	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) { return newAgent(), nil })
	return agentName, newAgent
}

// A workspace binding is keyed by the platform identifier the *message* carries
// — for a bridge adapter that is the registered adapter name ("live-goto2")
// while Platform.Name() reports the platform type ("bridge"). Resolution must
// try the message-derived key too, otherwise a channel bound through the message
// path can never be resolved back: every message fell into the workspace-init
// flow ("此频道未找到工作区…") instead of using its workspace.
func TestResolveWorkspaceForChannel_UsesMessageDerivedKey(t *testing.T) {
	baseDir := t.TempDir()
	wsDir := filepath.Join(baseDir, "bridge-ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestEngineWithMultiWorkspaceAgent(t, baseDir)
	channelID := "PROBE"
	// Bound the way the message path binds it: prefixed with msg.Platform.
	e.workspaceBindings.Bind("project:test", "live-goto2:"+channelID, "bridge-ws", wsDir)

	p := &mockChannelResolver{name: "bridge", names: map[string]string{}}
	msg := &Message{
		Platform:   "live-goto2",
		ChannelKey: channelID,
		SessionKey: "live-goto2:" + channelID + ":U-001",
	}

	// The platform-name lookup misses — the inconsistency this test documents.
	if ws, _, err := e.resolveWorkspace(p, channelID); err != nil || ws != "" {
		t.Fatalf("resolveWorkspace carried %q (err=%v), want the mismatch this test documents", ws, err)
	}

	wantWS := normalizeWorkspacePath(wsDir)
	if ws, _, err := e.resolveWorkspaceForChannel(p, channelID, e.effectiveWorkspaceChannelKey(msg)); err != nil || ws != wantWS {
		t.Fatalf("resolveWorkspaceForChannel = %q (err=%v), want %q", ws, err, wantWS)
	}

	// Same through the command context, which every command uses.
	agent, sessions, _, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		t.Fatalf("commandContextWithWorkspace: %v", err)
	}
	if agent == e.agent || sessions == e.sessions {
		t.Fatal("expected the workspace agent/sessions for a channel bound under the message platform name")
	}
	if workspaceDir != wantWS {
		t.Fatalf("workspaceDir = %q, want %q", workspaceDir, wantWS)
	}
}
