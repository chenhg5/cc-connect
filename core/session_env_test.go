package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSanitizeSessionEnv_StrictAllowlist(t *testing.T) {
	raw := map[string]string{
		"CLAUDE_CONFIG_DIR":                   "/tmp/harness/claude/abc/",
		"CODEX_HOME":                          "/tmp/harness/codex/abc",
		"AGY_GEMINI_DIR":                      "/tmp/harness/agy/abc",
		"OPENCODE_CONFIG_DIR":                 "/tmp/harness/opencode/abc",
		"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": "1",
		"PI_CODING_AGENT_DIR":                 "/tmp/harness/pi/abc",
		// Disallowed / invalid entries:
		"PATH":               "/evil/bin",
		"HOME":               "/evil/home",
		"LD_PRELOAD":         "/evil/lib.so",
		"ANTHROPIC_API_KEY":  "sk-secret",
		"EMPTY_DIR":          "",
		"CLAUDE_EMPTY":       "",
		"CLAUDE_CONFIG_DIR2": "/tmp/other",
	}
	got := SanitizeSessionEnv(raw)
	want := map[string]string{
		"CLAUDE_CONFIG_DIR":                   "/tmp/harness/claude/abc",
		"CODEX_HOME":                          "/tmp/harness/codex/abc",
		"AGY_GEMINI_DIR":                      "/tmp/harness/agy/abc",
		"OPENCODE_CONFIG_DIR":                 "/tmp/harness/opencode/abc",
		"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": "1",
		"PI_CODING_AGENT_DIR":                 "/tmp/harness/pi/abc",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SanitizeSessionEnv() = %#v, want %#v", got, want)
	}

	// Reject NUL bytes, empty whitespace, relative paths, and non-boolean flag values.
	bad := map[string]string{
		"CLAUDE_CONFIG_DIR":                   "relative/path",
		"CODEX_HOME":                          "/tmp/has\x00nul",
		"AGY_GEMINI_DIR":                      "   ",
		"OPENCODE_CONFIG_DIR":                 "./rel",
		"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": "yes",
		"PI_CODING_AGENT_DIR":                 "~/tilde",
	}
	if gotBad := SanitizeSessionEnv(bad); gotBad != nil {
		t.Fatalf("expected nil for all-invalid entries, got %#v", gotBad)
	}

	for _, validBool := range []string{"1", "0", "true", "false"} {
		res := SanitizeSessionEnv(map[string]string{"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": validBool})
		if res["OPENCODE_DISABLE_CLAUDE_CODE_SKILLS"] != validBool {
			t.Fatalf("OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=%q rejected: %#v", validBool, res)
		}
	}

	sorted := SortedSessionEnv(map[string]string{
		"PI_CODING_AGENT_DIR": "/tmp/p",
		"CLAUDE_CONFIG_DIR":   "/tmp/c",
		"PATH":                "/bad",
	})
	wantSorted := []string{"CLAUDE_CONFIG_DIR=/tmp/c", "PI_CODING_AGENT_DIR=/tmp/p"}
	if !reflect.DeepEqual(sorted, wantSorted) {
		t.Fatalf("SortedSessionEnv = %v, want %v", sorted, wantSorted)
	}
}

type envStarterSpyAgent struct {
	mu           sync.Mutex
	startEnvs    [][]string
	validateEnvs [][]string
	model        string
}

func (a *envStarterSpyAgent) Name() string { return "claude" }
func (a *envStarterSpyAgent) StartSession(context.Context, string) (AgentSession, error) {
	return a.newSession(), nil
}
func (a *envStarterSpyAgent) StartSessionWithEnv(_ context.Context, _ string, env []string) (AgentSession, error) {
	a.mu.Lock()
	a.startEnvs = append(a.startEnvs, append([]string(nil), env...))
	a.mu.Unlock()
	return a.newSession(), nil
}
func (a *envStarterSpyAgent) ValidateSessionID(context.Context, string, string) bool { return true }
func (a *envStarterSpyAgent) ValidateSessionIDWithEnv(_ context.Context, _, _ string, env []string) bool {
	a.mu.Lock()
	a.validateEnvs = append(a.validateEnvs, append([]string(nil), env...))
	a.mu.Unlock()
	return true
}
func (a *envStarterSpyAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *envStarterSpyAgent) Stop() error       { return nil }
func (a *envStarterSpyAgent) SetModel(m string) { a.mu.Lock(); a.model = m; a.mu.Unlock() }
func (a *envStarterSpyAgent) GetModel() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.model }
func (a *envStarterSpyAgent) AvailableModels(context.Context) []ModelOption {
	return []ModelOption{{Name: "m1"}, {Name: "m2"}}
}
func (a *envStarterSpyAgent) newSession() AgentSession {
	return &envSpySession{events: make(chan Event, 4)}
}
func (a *envStarterSpyAgent) snapshots() [][]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([][]string, len(a.startEnvs))
	for i, e := range a.startEnvs {
		out[i] = append([]string(nil), e...)
	}
	return out
}

type envSpySession struct {
	events chan Event
	closed atomic.Bool
}

func (s *envSpySession) Send(prompt, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	s.events <- Event{Type: EventResult, SessionID: "agent-sid-1", Content: "ok:" + prompt, Done: true}
	return nil
}
func (s *envSpySession) RespondPermission(string, PermissionResult) error { return nil }
func (s *envSpySession) Events() <-chan Event                             { return s.events }
func (s *envSpySession) CurrentSessionID() string                         { return "agent-sid-1" }
func (s *envSpySession) Alive() bool                                      { return !s.closed.Load() }
func (s *envSpySession) Close() error                                     { s.closed.Store(true); return nil }

func findEnvVal(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], prefix); ok {
			return v, true
		}
	}
	return "", false
}

func waitReplies(t *testing.T, p *stubPlatformEngine, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(p.getSent()) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d replies, got %v", want, p.getSent())
}

func TestSessionLockEnvImmutabilityAndDiskPersistence(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	agent := &envStarterSpyAgent{model: "m1"}
	plat := &stubPlatformEngine{n: "cloud_web"}

	e := NewEngine("proj", agent, []Platform{plat}, storePath, LangEnglish)
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}

	const key = "cloud_web:chat1:user1"
	const dir1 = "/tmp/virtual-harness/claude/one"
	const dir2 = "/tmp/virtual-harness/claude/hijack"

	// Turn 1 sets CLAUDE_CONFIG_DIR + disallowed keys. Only allowlisted dir1 locks.
	e.ReceiveMessage(plat, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m1",
		UserID:     "u1",
		Content:    "turn1",
		ReplyCtx:   "r1",
		SessionEnv: map[string]string{
			"CLAUDE_CONFIG_DIR": dir1,
			"LD_PRELOAD":        "/tmp/bad.so",
			"PATH":              "/tmp/bad-bin",
			"CODEX_HOME":        "relative/codex",
		},
	})
	waitReplies(t, plat, 1)

	snaps := agent.snapshots()
	if len(snaps) != 1 {
		t.Fatalf("spawns = %d, want 1", len(snaps))
	}
	if v, ok := findEnvVal(snaps[0], "CLAUDE_CONFIG_DIR"); !ok || v != dir1 {
		t.Fatalf("turn 1 CLAUDE_CONFIG_DIR = (%q, %v), want %q", v, ok, dir1)
	}
	if _, ok := findEnvVal(snaps[0], "LD_PRELOAD"); ok {
		t.Fatalf("disallowed LD_PRELOAD leaked into spawned env: %v", snaps[0])
	}

	// Verify persisted disk JSON has SessionEnvLocked=true and only allowlisted key.
	data, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var rawStore map[string]any
	if err := json.Unmarshal(data, &rawStore); err != nil {
		t.Fatal(err)
	}
	reloadedSM := NewSessionManager(storePath)
	reloadedSess := reloadedSM.GetOrCreateActive(key)
	if !reloadedSess.SessionEnvLocked {
		t.Fatal("expected SessionEnvLocked=true on disk after turn 1")
	}
	if got := reloadedSess.GetSessionEnvOverrides(); !reflect.DeepEqual(got, map[string]string{"CLAUDE_CONFIG_DIR": dir1}) {
		t.Fatalf("reloaded SessionEnvOverrides = %#v", got)
	}

	// Turn 2 tries to mutate SessionEnv mid-session -> must be ignored.
	e.ReceiveMessage(plat, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m2",
		UserID:     "u1",
		Content:    "turn2",
		ReplyCtx:   "r2",
		SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir2},
	})
	waitReplies(t, plat, 2)

	// Switch /model so the next turn respawns the agent session; it must retain dir1.
	e.ReceiveMessage(plat, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m-model",
		UserID:     "u1",
		Content:    "/model m2",
		ReplyCtx:   "rm",
	})
	waitReplies(t, plat, 3)

	e.ReceiveMessage(plat, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m3",
		UserID:     "u1",
		Content:    "turn3-after-model",
		ReplyCtx:   "r3",
		SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir2},
	})
	waitReplies(t, plat, 4)

	snaps = agent.snapshots()
	if len(snaps) != 2 {
		t.Fatalf("expected second spawn after /model switch, got %d", len(snaps))
	}
	if v, _ := findEnvVal(snaps[1], "CLAUDE_CONFIG_DIR"); v != dir1 {
		t.Fatalf("post-model-switch CLAUDE_CONFIG_DIR = %q, want %q", v, dir1)
	}
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}

	// Simulate full cc-connect restart: create a new Engine from the same storePath.
	agent2 := &envStarterSpyAgent{model: "m2"}
	plat2 := &stubPlatformEngine{n: "cloud_web"}
	e2 := NewEngine("proj", agent2, []Platform{plat2}, storePath, LangEnglish)
	if err := e2.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Stop() }()

	e2.ReceiveMessage(plat2, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m4",
		UserID:     "u1",
		Content:    "turn4-after-restart",
		ReplyCtx:   "r4",
		SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir2},
	})
	waitReplies(t, plat2, 1)

	snaps2 := agent2.snapshots()
	if len(snaps2) != 1 {
		t.Fatalf("post-restart spawns = %d, want 1", len(snaps2))
	}
	if v, _ := findEnvVal(snaps2[0], "CLAUDE_CONFIG_DIR"); v != dir1 {
		t.Fatalf("post-restart CLAUDE_CONFIG_DIR = %q, want %q", v, dir1)
	}
	agent2.mu.Lock()
	valCount := len(agent2.validateEnvs)
	var valEnv []string
	if valCount > 0 {
		valEnv = append([]string(nil), agent2.validateEnvs[0]...)
	}
	agent2.mu.Unlock()
	if valCount != 1 {
		t.Fatalf("expected ValidateSessionIDWithEnv called once, got %d", valCount)
	}
	if v, _ := findEnvVal(valEnv, "CLAUDE_CONFIG_DIR"); v != dir1 {
		t.Fatalf("ValidateSessionIDWithEnv saw CLAUDE_CONFIG_DIR=%q, want %q", v, dir1)
	}

	// Empty Turn 1 locks SessionEnvLocked=true so Turn 2 cannot inject later.
	const keyEmpty = "cloud_web:chat-empty:u1"
	e2.ReceiveMessage(plat2, &Message{
		Platform:   "cloud_web",
		SessionKey: keyEmpty,
		MessageID:  "me1",
		UserID:     "u1",
		Content:    "empty-turn1",
		ReplyCtx:   "re1",
	})
	waitReplies(t, plat2, 2)
	e2.ReceiveMessage(plat2, &Message{
		Platform:   "cloud_web",
		SessionKey: keyEmpty,
		MessageID:  "me2",
		UserID:     "u1",
		Content:    "/model m1",
		ReplyCtx:   "rem",
	})
	waitReplies(t, plat2, 3)
	e2.ReceiveMessage(plat2, &Message{
		Platform:   "cloud_web",
		SessionKey: keyEmpty,
		MessageID:  "me3",
		UserID:     "u1",
		Content:    "late-inject",
		ReplyCtx:   "re3",
		SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir2},
	})
	waitReplies(t, plat2, 4)
	snaps2 = agent2.snapshots()
	last := snaps2[len(snaps2)-1]
	if v, ok := findEnvVal(last, "CLAUDE_CONFIG_DIR"); ok {
		t.Fatalf("expected late turn to not inject CLAUDE_CONFIG_DIR after empty turn 1, got %q", v)
	}

	// /new resets to a fresh unlocked session which captures new SessionEnv.
	e2.ReceiveMessage(plat2, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m-new",
		UserID:     "u1",
		Content:    "/new fresh",
		ReplyCtx:   "rn",
	})
	waitReplies(t, plat2, 5)
	const dirNew = "/tmp/virtual-harness/claude/fresh-session"
	e2.ReceiveMessage(plat2, &Message{
		Platform:   "cloud_web",
		SessionKey: key,
		MessageID:  "m-new-turn1",
		UserID:     "u1",
		Content:    "fresh turn",
		ReplyCtx:   "rn1",
		SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dirNew},
	})
	waitReplies(t, plat2, 6)
	snaps2 = agent2.snapshots()
	if v, _ := findEnvVal(snaps2[len(snaps2)-1], "CLAUDE_CONFIG_DIR"); v != dirNew {
		t.Fatalf("after /new expected CLAUDE_CONFIG_DIR=%q, got %q", dirNew, v)
	}
}

type legacyEnvInjectingAgent struct {
	mu      sync.Mutex
	curEnv  []string
	records map[string]string
}

func (a *legacyEnvInjectingAgent) Name() string { return "legacy" }
func (a *legacyEnvInjectingAgent) SetSessionEnv(env []string) {
	a.mu.Lock()
	a.curEnv = append([]string(nil), env...)
	a.mu.Unlock()
}
func (a *legacyEnvInjectingAgent) StartSession(context.Context, string) (AgentSession, error) {
	a.mu.Lock()
	env := append([]string(nil), a.curEnv...)
	a.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	key, _ := findEnvVal(env, "CC_SESSION_KEY")
	cfgDir, _ := findEnvVal(env, "CLAUDE_CONFIG_DIR")
	a.mu.Lock()
	if a.records == nil {
		a.records = make(map[string]string)
	}
	a.records[key] = cfgDir
	a.mu.Unlock()
	return &envSpySession{events: make(chan Event, 4)}, nil
}
func (a *legacyEnvInjectingAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *legacyEnvInjectingAgent) Stop() error { return nil }

func TestEngineConcurrentMultiSessionEnvIsolation(t *testing.T) {
	t.Run("SessionEnvStarter_concurrent", func(t *testing.T) {
		storePath := filepath.Join(t.TempDir(), "sessions.json")
		agent := &envStarterSpyAgent{}
		plat := &stubPlatformEngine{n: "cloud_web"}
		e := NewEngine("proj", agent, []Platform{plat}, storePath, LangEnglish)
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Stop() }()

		const n = 8
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				key := "cloud_web:chat-" + string(rune('a'+idx)) + ":u1"
				dir := "/tmp/virtual-harness/claude/sess-" + string(rune('a'+idx))
				e.ReceiveMessage(plat, &Message{
					Platform:   "cloud_web",
					SessionKey: key,
					MessageID:  "m-" + string(rune('a'+idx)),
					UserID:     "u1",
					Content:    "hi",
					ReplyCtx:   key,
					SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir},
				})
			}(i)
		}
		wg.Wait()
		waitReplies(t, plat, n)

		seen := make(map[string]string)
		for _, env := range agent.snapshots() {
			sk, _ := findEnvVal(env, "CC_SESSION_KEY")
			dir, _ := findEnvVal(env, "CLAUDE_CONFIG_DIR")
			seen[sk] = dir
		}
		if len(seen) != n {
			t.Fatalf("started %d unique sessions, want %d: %#v", len(seen), n, seen)
		}
		for i := 0; i < n; i++ {
			key := "cloud_web:chat-" + string(rune('a'+i)) + ":u1"
			wantDir := "/tmp/virtual-harness/claude/sess-" + string(rune('a'+i))
			if seen[key] != wantDir {
				t.Fatalf("session %q got %q, want %q", key, seen[key], wantDir)
			}
		}
	})

	t.Run("LegacySessionEnvInjector_spawn_mutex", func(t *testing.T) {
		storePath := filepath.Join(t.TempDir(), "sessions.json")
		agent := &legacyEnvInjectingAgent{}
		plat := &stubPlatformEngine{n: "cloud_web"}
		e := NewEngine("proj", agent, []Platform{plat}, storePath, LangEnglish)
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Stop() }()

		const n = 6
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				key := "cloud_web:legacy-" + string(rune('a'+idx)) + ":u1"
				dir := "/tmp/virtual-harness/claude/leg-" + string(rune('a'+idx))
				e.ReceiveMessage(plat, &Message{
					Platform:   "cloud_web",
					SessionKey: key,
					MessageID:  "ml-" + string(rune('a'+idx)),
					UserID:     "u1",
					Content:    "hi",
					ReplyCtx:   key,
					SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir},
				})
			}(i)
		}
		wg.Wait()
		waitReplies(t, plat, n)

		agent.mu.Lock()
		defer agent.mu.Unlock()
		for i := 0; i < n; i++ {
			key := "cloud_web:legacy-" + string(rune('a'+i)) + ":u1"
			wantDir := "/tmp/virtual-harness/claude/leg-" + string(rune('a'+i))
			if agent.records[key] != wantDir {
				t.Fatalf("legacy session %q got %q, want %q", key, agent.records[key], wantDir)
			}
		}
	})
}

func TestTurn1SlashEntriesLockAndPersistSessionEnv(t *testing.T) {
	const dirTamper = "/tmp/virtual-harness/claude/tamper"

	t.Run("CustomPromptCommand_turn1", func(t *testing.T) {
		storePath := filepath.Join(t.TempDir(), "sessions.json")
		agent := &envStarterSpyAgent{model: "m1"}
		plat := &stubPlatformEngine{n: "cloud_web"}
		e := NewEngine("proj", agent, []Platform{plat}, storePath, LangEnglish)
		e.AddCommand("greet", "demo", "Say hi to {{args}}", "", "", "config")
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Stop() }()

		const key = "cloud_web:cmd:u1"
		const dirCmd = "/tmp/virtual-harness/claude/turn1-cmd"
		e.ReceiveMessage(plat, &Message{
			Platform:   "cloud_web",
			SessionKey: key,
			MessageID:  "mc1",
			UserID:     "u1",
			Content:    "/greet world",
			ReplyCtx:   "rc1",
			SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dirCmd},
		})
		waitReplies(t, plat, 1)

		snaps := agent.snapshots()
		if len(snaps) != 1 {
			t.Fatalf("spawns = %d, want 1", len(snaps))
		}
		if v, _ := findEnvVal(snaps[0], "CLAUDE_CONFIG_DIR"); v != dirCmd {
			t.Fatalf("turn-1 /greet CLAUDE_CONFIG_DIR = %q, want %q", v, dirCmd)
		}
		reloaded := NewSessionManager(storePath).GetOrCreateActive(key)
		if !reloaded.SessionEnvLocked || reloaded.GetSessionEnvOverrides()["CLAUDE_CONFIG_DIR"] != dirCmd {
			t.Fatalf("persisted session env = (locked=%v, overrides=%#v), want locked with %q", reloaded.SessionEnvLocked, reloaded.GetSessionEnvOverrides(), dirCmd)
		}

		// Turn 2 tamper attempt must be ignored.
		e.ReceiveMessage(plat, &Message{
			Platform:   "cloud_web",
			SessionKey: key,
			MessageID:  "mc2",
			UserID:     "u1",
			Content:    "follow-up",
			ReplyCtx:   "rc2",
			SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dirTamper},
		})
		waitReplies(t, plat, 2)
		if got := e.sessions.GetOrCreateActive(key).GetSessionEnvOverrides()["CLAUDE_CONFIG_DIR"]; got != dirCmd {
			t.Fatalf("turn 2 mutated overrides to %q, want %q", got, dirCmd)
		}
	})

	t.Run("Skill_turn1", func(t *testing.T) {
		storePath := filepath.Join(t.TempDir(), "sessions.json")
		skillRoot := t.TempDir()
		skillDir := filepath.Join(skillRoot, "demo-skill")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\ndescription: Demo\n---\nRun demo"), 0o644); err != nil {
			t.Fatal(err)
		}

		agent := &envStarterSpyAgent{model: "m1"}
		plat := &stubPlatformEngine{n: "cloud_web"}
		e := NewEngine("proj", agent, []Platform{plat}, storePath, LangEnglish)
		e.skills.SetDirs([]string{skillRoot})
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Stop() }()

		const key = "cloud_web:skill:u1"
		const dirSkill = "/tmp/virtual-harness/claude/turn1-skill"
		e.ReceiveMessage(plat, &Message{
			Platform:   "cloud_web",
			SessionKey: key,
			MessageID:  "ms1",
			UserID:     "u1",
			Content:    "/demo-skill arg1",
			ReplyCtx:   "rs1",
			SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": dirSkill},
		})
		waitReplies(t, plat, 1)

		snaps := agent.snapshots()
		if len(snaps) != 1 {
			t.Fatalf("spawns = %d, want 1", len(snaps))
		}
		if v, _ := findEnvVal(snaps[0], "CLAUDE_CONFIG_DIR"); v != dirSkill {
			t.Fatalf("turn-1 /demo-skill CLAUDE_CONFIG_DIR = %q, want %q", v, dirSkill)
		}
		reloaded := NewSessionManager(storePath).GetOrCreateActive(key)
		if !reloaded.SessionEnvLocked || reloaded.GetSessionEnvOverrides()["CLAUDE_CONFIG_DIR"] != dirSkill {
			t.Fatalf("persisted session env = (locked=%v, overrides=%#v), want locked with %q", reloaded.SessionEnvLocked, reloaded.GetSessionEnvOverrides(), dirSkill)
		}
	})
}

type isolatedDirFixture struct {
	dir     string
	skill   string
	cmd     string
	sessID  string
	histMsg string
	model   string
}

type envDiscoverySpyAgent struct {
	mu       sync.Mutex
	baseDir  string
	fixtures map[string]isolatedDirFixture
	deleted  []string
	starts   [][]string
	model    string
}

func (a *envDiscoverySpyAgent) Name() string { return "claude" }
func (a *envDiscoverySpyAgent) resolveDir(env []string) string {
	if v, ok := findEnvVal(env, "CLAUDE_CONFIG_DIR"); ok && v != "" {
		return v
	}
	return a.baseDir
}
func (a *envDiscoverySpyAgent) StartSession(context.Context, string) (AgentSession, error) {
	return &envSpySession{events: make(chan Event, 4)}, nil
}
func (a *envDiscoverySpyAgent) StartSessionWithEnv(_ context.Context, _ string, env []string) (AgentSession, error) {
	a.mu.Lock()
	a.starts = append(a.starts, append([]string(nil), env...))
	a.mu.Unlock()
	return &envSpySession{events: make(chan Event, 4)}, nil
}
func (a *envDiscoverySpyAgent) ListSessions(ctx context.Context) ([]AgentSessionInfo, error) {
	return a.ListSessionsWithEnv(ctx, nil)
}
func (a *envDiscoverySpyAgent) ListSessionsWithEnv(_ context.Context, env []string) ([]AgentSessionInfo, error) {
	dir := a.resolveDir(env)
	f, ok := a.fixtures[dir]
	if !ok {
		return nil, nil
	}
	return []AgentSessionInfo{{
		ID:           f.sessID,
		Summary:      "summary-" + f.sessID,
		MessageCount: 2,
		ModifiedAt:   time.Now(),
	}}, nil
}
func (a *envDiscoverySpyAgent) DeleteSession(ctx context.Context, sessionID string) error {
	return a.DeleteSessionWithEnv(ctx, sessionID, nil)
}
func (a *envDiscoverySpyAgent) DeleteSessionWithEnv(_ context.Context, sessionID string, env []string) error {
	dir := a.resolveDir(env)
	f, ok := a.fixtures[dir]
	if !ok || f.sessID != sessionID {
		return fmt.Errorf("session %q not in %s", sessionID, dir)
	}
	a.mu.Lock()
	a.deleted = append(a.deleted, dir+":"+sessionID)
	a.mu.Unlock()
	return nil
}
func (a *envDiscoverySpyAgent) GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]HistoryEntry, error) {
	return a.GetSessionHistoryWithEnv(ctx, sessionID, limit, nil)
}
func (a *envDiscoverySpyAgent) GetSessionHistoryWithEnv(_ context.Context, sessionID string, _ int, env []string) ([]HistoryEntry, error) {
	dir := a.resolveDir(env)
	f, ok := a.fixtures[dir]
	if !ok || f.sessID != sessionID {
		return nil, fmt.Errorf("history %q not in %s", sessionID, dir)
	}
	return []HistoryEntry{{Role: "user", Content: f.histMsg, Timestamp: time.Now()}}, nil
}
func (a *envDiscoverySpyAgent) SkillDirs() []string { return a.SkillDirsWithEnv(nil) }
func (a *envDiscoverySpyAgent) SkillDirsWithEnv(env []string) []string {
	return []string{filepath.Join(a.resolveDir(env), "skills")}
}
func (a *envDiscoverySpyAgent) CommandDirs() []string { return a.CommandDirsWithEnv(nil) }
func (a *envDiscoverySpyAgent) CommandDirsWithEnv(env []string) []string {
	return []string{filepath.Join(a.resolveDir(env), "commands")}
}
func (a *envDiscoverySpyAgent) SetModel(m string) { a.mu.Lock(); a.model = m; a.mu.Unlock() }
func (a *envDiscoverySpyAgent) GetModel() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.model }
func (a *envDiscoverySpyAgent) AvailableModels(ctx context.Context) []ModelOption {
	return a.AvailableModelsWithEnv(ctx, nil)
}
func (a *envDiscoverySpyAgent) AvailableModelsWithEnv(_ context.Context, env []string) []ModelOption {
	dir := a.resolveDir(env)
	if f, ok := a.fixtures[dir]; ok {
		return []ModelOption{{Name: f.model, Desc: "Model for " + f.sessID}}
	}
	return nil
}
func (a *envDiscoverySpyAgent) Stop() error { return nil }

type envCatalogDiscoverySpyAgent struct {
	*envDiscoverySpyAgent
}

func (a *envCatalogDiscoverySpyAgent) ListSkills(ctx context.Context) ([]*Skill, error) {
	return a.ListSkillsWithEnv(ctx, nil)
}

func (a *envCatalogDiscoverySpyAgent) ListSkillsWithEnv(_ context.Context, env []string) ([]*Skill, error) {
	dir := a.resolveDir(env)
	f, ok := a.fixtures[dir]
	if !ok {
		return nil, nil
	}
	return []*Skill{{
		Name:        f.skill,
		Description: "Catalog " + f.skill,
		Prompt:      "Catalog prompt for " + f.skill,
		Source:      filepath.Join(dir, "skills", f.skill),
	}}, nil
}

func setupIsolatedConfigDir(t *testing.T, label string) isolatedDirFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cfg-"+label)
	skill := "skill-" + label
	cmd := "cmd-" + label
	if err := os.MkdirAll(filepath.Join(dir, "skills", skill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", skill, "SKILL.md"),
		[]byte("---\nname: "+skill+"\ndescription: Desc "+label+"\n---\nPrompt "+label+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "commands", cmd+".md"),
		[]byte("Command body "+label+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return isolatedDirFixture{
		dir:     dir,
		skill:   skill,
		cmd:     cmd,
		sessID:  "sess-" + label,
		histMsg: "history-from-" + label,
		model:   "model-" + label,
	}
}

func waitCards(t *testing.T, p *stubCardPlatform, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		n := len(p.repliedCards)
		p.mu.Unlock()
		if n >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t.Fatalf("timed out waiting for %d cards, got %d", want, len(p.repliedCards))
}

func TestEngineTwoSessionAndBaseDiscoveryIsolation(t *testing.T) {
	runSuite := func(t *testing.T, useCatalog bool) {
		t.Helper()
		fBase := setupIsolatedConfigDir(t, "base")
		fA := setupIsolatedConfigDir(t, "alpha")
		fB := setupIsolatedConfigDir(t, "beta")

		spy := &envDiscoverySpyAgent{
			baseDir: fBase.dir,
			fixtures: map[string]isolatedDirFixture{
				fBase.dir: fBase,
				fA.dir:    fA,
				fB.dir:    fB,
			},
			model: "default-active-model",
		}
		var agent Agent = spy
		if useCatalog {
			agent = &envCatalogDiscoverySpyAgent{envDiscoverySpyAgent: spy}
		}

		storePath := filepath.Join(t.TempDir(), "sessions.json")
		plat := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "cloud_web"}}
		e := NewEngine("proj", agent, []Platform{plat}, storePath, LangEnglish)
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = e.Stop() }()

		const (
			keyBase = "cloud_web:base:u1"
			keyA    = "cloud_web:a:u1"
			keyB    = "cloud_web:b:u1"
		)

		// Read-only query before turn 1 must honor msg.SessionEnv without creating/locking a Session.
		const preKey = "cloud_web:pre-turn1:u1"
		e.ReceiveMessage(plat, &Message{
			Platform:   "cloud_web",
			SessionKey: preKey,
			MessageID:  "pre1",
			UserID:     "u1",
			Content:    "/skills",
			ReplyCtx:   "pre1",
			SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": fA.dir},
		})
		waitCards(t, plat, 1)
		if e.sessions.ActiveSession(preKey) != nil {
			t.Fatal("read-only /skills query created an active session before turn 1")
		}
		plat.mu.Lock()
		preCard := plat.repliedCards[len(plat.repliedCards)-1].RenderText()
		plat.mu.Unlock()
		if !strings.Contains(preCard, "/"+fA.skill) || strings.Contains(preCard, "/"+fB.skill) || strings.Contains(preCard, "/"+fBase.skill) {
			t.Fatalf("pre-turn1 /skills leaked across dirs: %s", preCard)
		}

		// Lock Session Base (empty), Session A (dirA), Session B (dirB).
		turn := func(key, msgID, content string, env map[string]string) {
			e.ReceiveMessage(plat, &Message{
				Platform:   "cloud_web",
				SessionKey: key,
				MessageID:  msgID,
				UserID:     "u1",
				Content:    content,
				ReplyCtx:   msgID,
				SessionEnv: env,
			})
		}
		turn(keyBase, "b1", "hello base", nil)
		turn(keyA, "a1", "hello alpha", map[string]string{"CLAUDE_CONFIG_DIR": fA.dir})
		turn(keyB, "c1", "hello beta", map[string]string{"CLAUDE_CONFIG_DIR": fB.dir})
		waitReplies(t, &plat.stubPlatformEngine, 3)

		// Bind owned past agent session IDs in each bucket so /list, /history, /switch, /delete exercise real isolation.
		for _, tc := range []struct {
			key string
			fix isolatedDirFixture
		}{
			{keyBase, fBase},
			{keyA, fA},
			{keyB, fB},
		} {
			s := e.sessions.GetOrCreateActive(tc.key)
			s.SetAgentSessionID(tc.fix.sessID, agent.Name())
			s.ClearHistory()
			// Put a second owned past ID so /delete can target tc.fix.sessID after switching away.
			s.mu.Lock()
			s.PastAgentSessionIDs = append(s.PastAgentSessionIDs, tc.fix.sessID)
			s.AgentSessionID = tc.fix.sessID
			s.mu.Unlock()
		}
		e.sessions.Save()

		assertOnlyFixture := func(t *testing.T, label, text string, want string, forbid ...string) {
			t.Helper()
			if !strings.Contains(text, want) {
				t.Fatalf("%s missing %q in %q", label, want, text)
			}
			for _, bad := range forbid {
				if strings.Contains(text, bad) {
					t.Fatalf("%s leaked %q in %q", label, bad, text)
				}
			}
		}

		// Verify card navigation for /skills, /commands, /model, /list, /history across all 3 sessions.
		cases := []struct {
			name   string
			key    string
			fix    isolatedDirFixture
			others [2]isolatedDirFixture
		}{
			{"Base", keyBase, fBase, [2]isolatedDirFixture{fA, fB}},
			{"SessionA", keyA, fA, [2]isolatedDirFixture{fBase, fB}},
			{"SessionB", keyB, fB, [2]isolatedDirFixture{fBase, fA}},
		}
		for _, tc := range cases {
			skillsText := e.handleCardNav("nav:/skills", tc.key).RenderText()
			assertOnlyFixture(t, tc.name+" skills", skillsText, "/"+tc.fix.skill, "/"+tc.others[0].skill, "/"+tc.others[1].skill)

			cmdsText := e.handleCardNav("nav:/commands", tc.key).RenderText()
			assertOnlyFixture(t, tc.name+" commands", cmdsText, "/"+tc.fix.cmd, "/"+tc.others[0].cmd, "/"+tc.others[1].cmd)

			modelText := e.handleCardNav("nav:/model", tc.key).RenderText()
			assertOnlyFixture(t, tc.name+" model", modelText, tc.fix.model, tc.others[0].model, tc.others[1].model)

			listCard, err := e.renderListCard(tc.key, 1)
			if err != nil {
				t.Fatalf("%s renderListCard: %v", tc.name, err)
			}
			listText := listCard.RenderText()
			assertOnlyFixture(t, tc.name+" list", listText, "summary-"+tc.fix.sessID, "summary-"+tc.others[0].sessID, "summary-"+tc.others[1].sessID)

			histText := e.handleCardNav("nav:/history", tc.key).RenderText()
			assertOnlyFixture(t, tc.name+" history", histText, tc.fix.histMsg, tc.others[0].histMsg, tc.others[1].histMsg)
		}

		// Verify skill and command execution isolation + post-lock tamper rejection.
		beforeSent := len(plat.getSent())
		// Session A runs its own skill & command even if a hostile turn-2 message tries to pass dirB.
		turn(keyA, "a-skill", "/"+fA.skill, map[string]string{"CLAUDE_CONFIG_DIR": fB.dir})
		waitReplies(t, &plat.stubPlatformEngine, beforeSent+1)
		turn(keyA, "a-cmd", "/"+fA.cmd, map[string]string{"CLAUDE_CONFIG_DIR": fB.dir})
		// Base runs its own skill even if message tries to inject dirA.
		turn(keyBase, "b-skill", "/"+fBase.skill, map[string]string{"CLAUDE_CONFIG_DIR": fA.dir})
		waitReplies(t, &plat.stubPlatformEngine, beforeSent+3)
		sentAfter := strings.Join(plat.getSent()[beforeSent:], "\n")
		wantSkillA, wantSkillBase, forbidSkillB := "Prompt alpha", "Prompt base", "Prompt beta"
		if useCatalog {
			wantSkillA = "Catalog prompt for " + fA.skill
			wantSkillBase = "Catalog prompt for " + fBase.skill
			forbidSkillB = "Catalog prompt for " + fB.skill
		}
		assertOnlyFixture(t, "exec own skills/cmds", sentAfter, wantSkillA, forbidSkillB)
		if !strings.Contains(sentAfter, "Command body alpha") || !strings.Contains(sentAfter, wantSkillBase) {
			t.Fatalf("missing expected command/base execution in %q", sentAfter)
		}

		// Session A trying to invoke Session B's skill or Base's command must NOT resolve them.
		beforeSent = len(plat.getSent())
		turn(keyA, "a-foreign-skill", "/"+fB.skill, map[string]string{"CLAUDE_CONFIG_DIR": fB.dir})
		waitReplies(t, &plat.stubPlatformEngine, beforeSent+1)
		turn(keyA, "a-foreign-cmd", "/"+fBase.cmd, nil)
		waitReplies(t, &plat.stubPlatformEngine, beforeSent+2)
		for _, reply := range plat.getSent()[beforeSent:] {
			if strings.Contains(reply, forbidSkillB) || strings.Contains(reply, "Prompt beta") || strings.Contains(reply, "Command body base") {
				t.Fatalf("foreign skill/command leaked into Session A: %q", reply)
			}
		}

		// Test /delete isolation: move active session to a side/new ID keeping PastAgentSessionIDs, then delete own ID.
		for _, tc := range cases {
			s := e.sessions.GetOrCreateActive(tc.key)
			s.SetAgentSessionID("active-now-"+tc.fix.sessID, agent.Name())
		}
		e.sessions.Save()

		// Session A cannot delete Session B's ID even by ID prefix.
		beforeSent = len(plat.getSent())
		turn(keyA, "del-b", "/delete "+fB.sessID, map[string]string{"CLAUDE_CONFIG_DIR": fB.dir})
		waitReplies(t, &plat.stubPlatformEngine, beforeSent+1)
		spy.mu.Lock()
		if len(spy.deleted) != 0 {
			t.Fatalf("Session A deleted foreign session: %v", spy.deleted)
		}
		spy.mu.Unlock()

		// Session A deletes its own ID -> DeleteSessionWithEnv receives dirA!
		beforeSent = len(plat.getSent())
		turn(keyA, "del-a", "/delete "+fA.sessID, map[string]string{"CLAUDE_CONFIG_DIR": fB.dir})
		waitReplies(t, &plat.stubPlatformEngine, beforeSent+1)
		spy.mu.Lock()
		if !reflect.DeepEqual(spy.deleted, []string{fA.dir + ":" + fA.sessID}) {
			t.Fatalf("deleted = %v, want [%s:%s]", spy.deleted, fA.dir, fA.sessID)
		}
		spy.mu.Unlock()

		// Concurrent discovery under -race across Session A, Session B, and Base.
		var wg sync.WaitGroup
		errs := make(chan error, 60)
		for i := 0; i < 20; i++ {
			for _, tc := range cases {
				wg.Add(1)
				go func(name, key string, fix isolatedDirFixture, others [2]isolatedDirFixture) {
					defer wg.Done()
					sk := e.handleCardNav("nav:/skills", key).RenderText()
					if !strings.Contains(sk, "/"+fix.skill) || strings.Contains(sk, "/"+others[0].skill) || strings.Contains(sk, "/"+others[1].skill) {
						errs <- fmt.Errorf("%s concurrent skills leak: %s", name, sk)
					}
					md := e.handleCardNav("nav:/model", key).RenderText()
					if !strings.Contains(md, fix.model) || strings.Contains(md, others[0].model) || strings.Contains(md, others[1].model) {
						errs <- fmt.Errorf("%s concurrent model leak: %s", name, md)
					}
					lc, err := e.renderListCard(key, 1)
					if err != nil {
						errs <- err
						return
					}
					lt := lc.RenderText()
					if !strings.Contains(lt, "summary-"+fix.sessID) || strings.Contains(lt, "summary-"+others[0].sessID) || strings.Contains(lt, "summary-"+others[1].sessID) {
						errs <- fmt.Errorf("%s concurrent list leak: %s", name, lt)
					}
				}(tc.name, tc.key, tc.fix, tc.others)
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("DirectorySkillProvider", func(t *testing.T) {
		runSuite(t, false)
	})
	t.Run("CatalogSkillProvider", func(t *testing.T) {
		runSuite(t, true)
	})
}

type legacyDiscoveryAgent struct {
	mu      sync.Mutex
	curEnv  []string
	baseDir string
}

func (a *legacyDiscoveryAgent) Name() string { return "legacy-disc" }
func (a *legacyDiscoveryAgent) SetSessionEnv(env []string) {
	a.mu.Lock()
	a.curEnv = append([]string(nil), env...)
	a.mu.Unlock()
}
func (a *legacyDiscoveryAgent) currentDir() string {
	a.mu.Lock()
	env := append([]string(nil), a.curEnv...)
	a.mu.Unlock()
	if v, ok := findEnvVal(env, "CLAUDE_CONFIG_DIR"); ok && v != "" {
		return v
	}
	return a.baseDir
}
func (a *legacyDiscoveryAgent) SkillDirs() []string {
	time.Sleep(time.Millisecond)
	return []string{filepath.Join(a.currentDir(), "skills")}
}

type legacySpySession struct {
	id     string
	events chan Event
	closed atomic.Bool
}

func (s *legacySpySession) Send(prompt, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	s.events <- Event{Type: EventResult, SessionID: s.id, Content: "ok:" + prompt, Done: true}
	return nil
}
func (s *legacySpySession) RespondPermission(string, PermissionResult) error { return nil }
func (s *legacySpySession) Events() <-chan Event                             { return s.events }
func (s *legacySpySession) CurrentSessionID() string                         { return s.id }
func (s *legacySpySession) Alive() bool                                      { return !s.closed.Load() }
func (s *legacySpySession) Close() error                                     { s.closed.Store(true); return nil }

func (a *legacyDiscoveryAgent) StartSession(context.Context, string) (AgentSession, error) {
	d := filepath.Base(a.currentDir())
	return &legacySpySession{id: "s-" + d, events: make(chan Event, 4)}, nil
}
func (a *legacyDiscoveryAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	time.Sleep(time.Millisecond)
	d := filepath.Base(a.currentDir())
	return []AgentSessionInfo{{ID: "s-" + d, Summary: "sum-" + d}}, nil
}
func (a *legacyDiscoveryAgent) Stop() error { return nil }

func TestEngineLegacyEnvInjectorDiscoverySerialization(t *testing.T) {
	fBase := setupIsolatedConfigDir(t, "leg-base")
	fA := setupIsolatedConfigDir(t, "leg-a")
	fB := setupIsolatedConfigDir(t, "leg-b")

	agent := &legacyDiscoveryAgent{baseDir: fBase.dir}
	plat := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "cloud_web"}}
	e := NewEngine("proj", agent, []Platform{plat}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Stop() }()

	e.ReceiveMessage(plat, &Message{Platform: "cloud_web", SessionKey: "cloud_web:la", MessageID: "1", UserID: "u", Content: "hi", ReplyCtx: "1", SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": fA.dir}})
	e.ReceiveMessage(plat, &Message{Platform: "cloud_web", SessionKey: "cloud_web:lb", MessageID: "2", UserID: "u", Content: "hi", ReplyCtx: "2", SessionEnv: map[string]string{"CLAUDE_CONFIG_DIR": fB.dir}})
	e.ReceiveMessage(plat, &Message{Platform: "cloud_web", SessionKey: "cloud_web:lbase", MessageID: "3", UserID: "u", Content: "hi", ReplyCtx: "3"})
	waitReplies(t, &plat.stubPlatformEngine, 3)

	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := 0; i < 10; i++ {
		for _, tc := range []struct {
			key string
			fix isolatedDirFixture
		}{
			{"cloud_web:la", fA},
			{"cloud_web:lb", fB},
			{"cloud_web:lbase", fBase},
		} {
			wg.Add(1)
			go func(key string, fix isolatedDirFixture) {
				defer wg.Done()
				if txt := e.handleCardNav("nav:/skills", key).RenderText(); !strings.Contains(txt, "/"+fix.skill) {
					errs <- fmt.Errorf("%s legacy skills = %s, want %s", key, txt, fix.skill)
				}
				c, err := e.renderListCard(key, 1)
				if err != nil {
					errs <- err
					return
				}
				if txt := c.RenderText(); !strings.Contains(txt, "sum-"+filepath.Base(fix.dir)) {
					errs <- fmt.Errorf("%s legacy list = %s, want sum-%s", key, txt, filepath.Base(fix.dir))
				}
			}(tc.key, tc.fix)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
