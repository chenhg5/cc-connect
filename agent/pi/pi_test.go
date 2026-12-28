package pi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/testutil/logbuf"
)

func TestStateProbeLogsDoNotExposeRawResponse(t *testing.T) {
	const secret = "PI-PROBE-SENTINEL"
	var logs logbuf.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	s := &piSession{}
	s.handleEvent(map[string]any{"type": "response", "id": stateProbeID, "success": false, "error": secret, "preview": secret})
	s.handleEvent(map[string]any{"type": "response", "id": stateProbeID, "success": true, "preview": secret})
	s.handleEvent(map[string]any{"type": "response", "id": stateProbeID, "success": true, "data": map[string]any{"preview": secret}})
	s.handleEvent(map[string]any{"type": "unexpected", "preview": secret})
	if strings.Contains(logs.String(), secret) {
		t.Fatal("Pi state probe or unknown event log exposed response data")
	}
}

// ── normalizeMode ────────────────────────────────────────────

func TestNormalizeMode(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", "default"},
		{"default", "default"},
		{"yolo", "yolo"},
		{"YOLO", "yolo"},
		{"bypass", "yolo"},
		{"auto-approve", "yolo"},
		{"  Yolo  ", "yolo"},
		{"  Bypass ", "yolo"},
		{"unknown", "default"},
		{"something", "default"},
	}
	for _, tt := range tests {
		if got := normalizeMode(tt.in); got != tt.want {
			t.Errorf("normalizeMode(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// ── Agent constructor ────────────────────────────────────────

func TestNew_DefaultValues(t *testing.T) {
	// Isolate from real settings.json so we test pure defaults.
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	t.Cleanup(func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	})
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())

	// Use a command that exists on all systems.
	ag, err := New(map[string]any{"cmd": "echo"})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	a := ag.(*Agent)
	if a.workDir != "." {
		t.Errorf("workDir = %q, want \".\"", a.workDir)
	}
	if a.model != "" {
		t.Errorf("model = %q, want empty", a.model)
	}
	if a.mode != "default" {
		t.Errorf("mode = %q, want \"default\"", a.mode)
	}
	if a.cmd != "echo" {
		t.Errorf("cmd = %q, want \"echo\"", a.cmd)
	}
}

func TestNew_CustomOptions(t *testing.T) {
	ag, err := New(map[string]any{
		"cmd":      "echo",
		"work_dir": "/tmp",
		"model":    "qwen3.5-plus",
		"mode":     "yolo",
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	a := ag.(*Agent)
	if a.workDir != "/tmp" {
		t.Errorf("workDir = %q", a.workDir)
	}
	if a.model != "qwen3.5-plus" {
		t.Errorf("model = %q", a.model)
	}
	if a.mode != "yolo" {
		t.Errorf("mode = %q", a.mode)
	}
}

func TestWorkspaceAgentOptions_RpcPropagates(t *testing.T) {
	// Regression test: rpc must propagate to per-workspace agents
	// reconstructed by the engine in multi-workspace mode. Without
	// WorkspaceAgentOptions(), engine.go's getOrCreateWorkspaceAgent
	// would silently drop `rpc = true` and the per-workspace agent
	// would default to JSON mode.
	a := &Agent{rpc: true, cmd: "echo", thinking: "high"}
	got := a.WorkspaceAgentOptions()

	if got["rpc"] != true {
		t.Errorf("expected rpc=true in snapshot, got %v", got["rpc"])
	}
	if got["thinking"] != "high" {
		t.Errorf("expected thinking=high in snapshot, got %v", got["thinking"])
	}
	if _, ok := got["work_dir"]; ok {
		t.Errorf("work_dir must not be in snapshot (engine sets it per-workspace)")
	}
}

func TestWorkspaceAgentOptions_DefaultsOmitted(t *testing.T) {
	// Default cmd ("pi") and unset rpc/thinking should be omitted so the
	// snapshot is a minimal delta on top of the project-level opts.
	a := &Agent{cmd: "pi", rpc: false, thinking: ""}
	got := a.WorkspaceAgentOptions()

	if _, ok := got["cmd"]; ok {
		t.Errorf("default cmd should be omitted, got %v", got["cmd"])
	}
	if _, ok := got["rpc"]; ok {
		t.Errorf("rpc=false should be omitted, got %v", got["rpc"])
	}
	if _, ok := got["thinking"]; ok {
		t.Errorf("empty thinking should be omitted, got %v", got["thinking"])
	}
}

func TestNew_CmdNotFound(t *testing.T) {
	_, err := New(map[string]any{"cmd": "nonexistent-binary-xyz-12345"})
	if err == nil {
		t.Fatal("expected error for missing binary")
	}
	if !strings.Contains(err.Error(), "not found in PATH") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestNew_DefaultCmd(t *testing.T) {
	// When cmd is not specified, it defaults to "pi".
	// This will fail if pi is not installed, which is expected in CI.
	_, err := New(map[string]any{"cmd": ""})
	if err == nil {
		// pi is installed — verify the cmd was set
		return
	}
	if !strings.Contains(err.Error(), "'pi' not found") {
		t.Errorf("unexpected error: %v", err)
	}
}

// ── Agent interface methods ──────────────────────────────────

func TestAgent_NameAndDisplay(t *testing.T) {
	a := &Agent{cmd: "pi"}
	if a.Name() != "pi" {
		t.Errorf("Name() = %q", a.Name())
	}
	if a.CLIBinaryName() != "pi" {
		t.Errorf("CLIBinaryName() = %q", a.CLIBinaryName())
	}
	if a.CLIDisplayName() != "Pi" {
		t.Errorf("CLIDisplayName() = %q", a.CLIDisplayName())
	}
}

func TestAgent_ModelGetSet(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	a := &Agent{}
	if a.GetModel() != "" {
		t.Errorf("initial model = %q", a.GetModel())
	}
	a.SetModel("gpt-4o")
	if a.GetModel() != "gpt-4o" {
		t.Errorf("after SetModel = %q", a.GetModel())
	}
}

func TestAgent_ModeGetSet(t *testing.T) {
	a := &Agent{mode: "default"}
	if a.GetMode() != "default" {
		t.Errorf("initial mode = %q", a.GetMode())
	}
	a.SetMode("yolo")
	if a.GetMode() != "yolo" {
		t.Errorf("after SetMode(yolo) = %q", a.GetMode())
	}
	a.SetMode("bypass")
	if a.GetMode() != "yolo" {
		t.Errorf("after SetMode(bypass) = %q", a.GetMode())
	}
	a.SetMode("unknown")
	if a.GetMode() != "default" {
		t.Errorf("after SetMode(unknown) = %q", a.GetMode())
	}
}

func TestAgent_AvailableModels(t *testing.T) {
	a := &Agent{}
	// Without settings.json, should return nil (no error logged — just empty).
	models := a.AvailableModels(context.Background())
	if models == nil {
		// No settings file — acceptable in test environments.
		return
	}
	// If settings.json exists with enabledModels, should return them.
	for _, m := range models {
		if m.Name == "" {
			t.Errorf("model with empty Name: %+v", m)
		}
	}
}

func TestAgent_AvailableModels_FallsBackToStore(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)

	// settings.json with empty enabledModels → readSettingsModels returns empty.
	settings := map[string]any{"enabledModels": []string{}}
	data, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), data, 0o644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	// models-store.json with two models.
	store := map[string]any{
		"deepseek": map[string]any{
			"models": []any{
				map[string]any{"id": "deepseek-chat", "name": "DeepSeek Chat"},
				map[string]any{"id": "deepseek-reasoner", "name": "DeepSeek Reasoner"},
			},
		},
	}
	sdata, _ := json.Marshal(store)
	if err := os.WriteFile(filepath.Join(tmpDir, "models-store.json"), sdata, 0o644); err != nil {
		t.Fatalf("write models-store.json: %v", err)
	}

	a := &Agent{}
	models := a.AvailableModels(context.Background())
	if len(models) != 2 {
		t.Fatalf("AvailableModels() = %d models, want 2 (fallback to models-store.json)", len(models))
	}
	if models[0].Name != "deepseek/deepseek-chat" || models[1].Name != "deepseek/deepseek-reasoner" {
		t.Errorf("AvailableModels() = %+v, want store models in sorted order", models)
	}
}

// TestAgent_AvailableModels_ExpandsEnabledModelGlobs is the regression test
// for the bug where settings.json's enabledModels (a *scope pattern* list in
// pi's --models format) was surfaced verbatim as if each entry were a model ID.
// The /model card therefore offered literal "workbuddy/*" and "chunfeng/*"
// entries, and selecting one passed --model workbuddy/* to pi, which resolved
// it to the bogus model ID "*" and failed upstream.
func TestAgent_AvailableModels_ExpandsEnabledModelGlobs(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)

	writeJSON := func(name string, v any) {
		t.Helper()
		data, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(tmpDir, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeJSON("settings.json", map[string]any{
		"enabledModels":   []string{"workbuddy/*", "chunfeng/*"},
		"defaultProvider": "workbuddy",
		"defaultModel":    "cn:auto",
	})
	writeJSON("models.json", map[string]any{
		"providers": map[string]any{
			"workbuddy": map[string]any{"models": []any{
				map[string]any{"id": "cn:auto", "name": "Auto", "contextWindow": 256000},
				map[string]any{"id": "cn:glm-5.3", "name": "GLM-5.3", "contextWindow": 1000000},
			}},
			"chunfeng": map[string]any{"models": []any{
				map[string]any{"id": "gpt-6-astra", "name": "gpt-6-astra"},
			}},
			// Not matched by any pattern -> must be excluded from the card.
			"other": map[string]any{"models": []any{
				map[string]any{"id": "hidden-model", "name": "Hidden"},
			}},
		},
	})

	a := &Agent{}
	got := a.AvailableModels(context.Background())
	want := []core.ModelOption{
		{Name: "workbuddy/cn:auto", Alias: "Auto", Desc: "cn:auto"},
		{Name: "workbuddy/cn:glm-5.3", Alias: "GLM-5.3", Desc: "cn:glm-5.3"},
		{Name: "chunfeng/gpt-6-astra", Alias: "gpt-6-astra", Desc: "gpt-6-astra"},
	}
	if len(got) != len(want) {
		t.Fatalf("AvailableModels() = %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	// No entry may carry a glob or a bare "*" alias any more.
	for _, m := range got {
		if strings.ContainsAny(m.Name, "*?[") || m.Alias == "*" {
			t.Errorf("model entry still contains a glob pattern: %+v", m)
		}
	}
}

// TestAvailableModels_KeepsUnresolvablePattern covers the fallback: a pattern
// that matches nothing stays visible so a custom/typo'd model is still
// selectable and the user can see what they configured.
func TestAvailableModels_KeepsUnresolvablePattern(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	data, _ := json.Marshal(map[string]any{
		"enabledModels": []string{"my-provider/my-custom-model"},
	})
	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), data, 0o644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	a := &Agent{}
	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "my-provider/my-custom-model" {
		t.Fatalf("AvailableModels() = %+v, want the unresolvable pattern kept verbatim", got)
	}
}

// TestLoadModelsContextWindows_IncludesStoreModels guards the context-window
// lookup: it used to read only models.json, so every models-store.json model
// fell back to a hardcoded 200K even when the catalog declared 1M.
func TestLoadModelsContextWindows_IncludesStoreModels(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	writeJSON := func(name string, v any) {
		t.Helper()
		data, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(tmpDir, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeJSON("models-store.json", map[string]any{
		"deepseek": map[string]any{"models": []any{
			map[string]any{"id": "deepseek-flash", "name": "DeepSeek Flash", "contextWindow": 1000000},
		}},
	})
	writeJSON("models.json", map[string]any{
		"providers": map[string]any{
			"workbuddy": map[string]any{"models": []any{
				map[string]any{"id": "cn:auto", "name": "Auto", "contextWindow": 256000},
			}},
		},
	})

	got := loadModelsContextWindows()
	// Short-ID and provider-qualified keys both resolve; the model event from
	// pi carries the bare ID, so the short key is the one that is hit.
	for key, want := range map[string]int{
		"deepseek-flash":          1000000,
		"deepseek/deepseek-flash": 1000000,
		"cn:auto":                 256000,
		"workbuddy/cn:auto":       256000,
	} {
		if got[key] != want {
			t.Errorf("modelsCW[%q] = %d, want %d", key, got[key], want)
		}
	}
}

func TestReadSettingsModels(t *testing.T) {
	// Save and restore settings path.
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	t.Cleanup(func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	})

	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)

	// No settings.json -> error.
	_, err := readSettingsModels()
	if err == nil {
		t.Error("expected error for missing settings.json")
	}

	// Write settings.json with enabledModels.
	settings := map[string]any{
		"enabledModels": []string{
			"provider-a/family-a/model-alpha",
			"provider-a/family-a/model-beta",
			"provider-b/family-b/model-gamma",
		},
		"defaultModel":    "family-a/model-beta",
		"defaultProvider": "provider-a",
	}
	data, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), data, 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	models, err := readSettingsModels()
	if err != nil {
		t.Fatalf("readSettingsModels() error = %v", err)
	}
	if len(models) != 3 {
		t.Fatalf("got %d models, want 3", len(models))
	}

	tests := []struct {
		name  string
		alias string
	}{
		{"provider-a/family-a/model-alpha", "model-alpha"},
		{"provider-a/family-a/model-beta", "model-beta"},
		{"provider-b/family-b/model-gamma", "model-gamma"},
	}
	for i, tt := range tests {
		if models[i].Name != tt.name {
			t.Errorf("models[%d].Name = %q, want %q", i, models[i].Name, tt.name)
		}
		if models[i].Alias != tt.alias {
			t.Errorf("models[%d].Alias = %q, want %q", i, models[i].Alias, tt.alias)
		}
	}
}

func TestReadModelCatalog(t *testing.T) {
	write := func(t *testing.T, name string, v any) {
		t.Helper()
		data, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(os.Getenv("PI_CODING_AGENT_DIR"), name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	t.Run("missing files returns empty catalog", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		if got := readModelCatalog(); len(got) != 0 {
			t.Errorf("readModelCatalog() = %+v, want empty", got)
		}
	})

	t.Run("store entries are sorted and carry context windows", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		write(t, "models-store.json", map[string]any{
			"openai": map[string]any{"models": []any{
				map[string]any{"id": "gpt-4", "name": "GPT-4"},
				map[string]any{"id": "gpt-4o", "name": "GPT-4o", "contextWindow": 128000},
			}},
			"deepseek": map[string]any{"models": []any{
				map[string]any{"id": "deepseek-flash", "name": "DeepSeek Flash", "contextWindow": 1000000},
			}},
		})
		got := readModelCatalog()
		want := []piModel{
			{Provider: "deepseek", ID: "deepseek-flash", Name: "DeepSeek Flash", ContextWindow: 1000000},
			{Provider: "openai", ID: "gpt-4", Name: "GPT-4"},
			{Provider: "openai", ID: "gpt-4o", Name: "GPT-4o", ContextWindow: 128000},
		}
		if len(got) != len(want) {
			t.Fatalf("got %d models, want %d: %+v", len(got), len(want), got)
		}
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("empty id model is skipped", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		write(t, "models-store.json", map[string]any{
			"openai": map[string]any{"models": []any{
				map[string]any{"id": "", "name": "Empty"},
				map[string]any{"id": "gpt-4", "name": "GPT-4"},
			}},
		})
		got := readModelCatalog()
		if len(got) != 1 || got[0].ID != "gpt-4" {
			t.Fatalf("readModelCatalog() = %+v, want only openai/gpt-4", got)
		}
	})

	t.Run("models.json custom provider is included", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		write(t, "models-store.json", map[string]any{
			"deepseek": map[string]any{"models": []any{
				map[string]any{"id": "deepseek-flash", "name": "DeepSeek Flash", "contextWindow": 1000000},
			}},
		})
		write(t, "models.json", map[string]any{
			"providers": map[string]any{
				"workbuddy": map[string]any{"models": []any{
					map[string]any{"id": "cn:auto", "name": "Auto", "contextWindow": 256000},
				}},
			},
		})
		got := readModelCatalog()
		if len(got) != 2 {
			t.Fatalf("got %d models, want 2 (store + models.json): %+v", len(got), got)
		}
		// Sorted: deepseek < workbuddy.
		if got[1].Provider != "workbuddy" || got[1].ID != "cn:auto" || got[1].Name != "Auto" {
			t.Errorf("got[1] = %+v, want workbuddy/cn:auto", got[1])
		}
	})

	t.Run("models.json overrides store entry and fills missing metadata", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		write(t, "models-store.json", map[string]any{
			"deepseek": map[string]any{"models": []any{
				map[string]any{"id": "deepseek-flash", "name": "Store Name", "contextWindow": 1000000},
			}},
		})
		// Same provider/id: models.json wins, and its empty name/contextWindow
		// fall back to the store's values instead of zeroing them.
		write(t, "models.json", map[string]any{
			"providers": map[string]any{
				"deepseek": map[string]any{"models": []any{
					map[string]any{"id": "deepseek-flash"},
				}},
			},
		})
		got := readModelCatalog()
		if len(got) != 1 {
			t.Fatalf("got %d models, want 1: %+v", len(got), got)
		}
		if got[0].Name != "Store Name" || got[0].ContextWindow != 1000000 {
			t.Errorf("got[0] = %+v, want store name and context window preserved", got[0])
		}
	})

	t.Run("malformed json is ignored", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		if err := os.WriteFile(filepath.Join(os.Getenv("PI_CODING_AGENT_DIR"), "models-store.json"), []byte("{invalid json"), 0o644); err != nil {
			t.Fatalf("write models-store.json: %v", err)
		}
		if got := readModelCatalog(); len(got) != 0 {
			t.Errorf("readModelCatalog() = %+v, want empty for malformed models-store.json", got)
		}
	})
}

func TestGlobMatch(t *testing.T) {
	tests := []struct {
		pattern, s string
		want       bool
	}{
		{"workbuddy/*", "workbuddy/cn:auto", true},
		{"workbuddy/*", "chunfeng/gpt-5.5", false},
		{"*", "workbuddy/cn:auto", true},
		{"*gpt*", "chunfeng/gpt-5.5", true},
		{"WORKBUDDY/*", "workbuddy/cn:auto", true},
		{"workbuddy/cn:?", "workbuddy/cn:auto", false},
		{"workbuddy/cn:[ag]*", "workbuddy/cn:auto", true},
		{"workbuddy/cn:[!ag]*", "workbuddy/cn:auto", false},
		{"[", "workbuddy/cn:auto", false},
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash", true},
		{"workbuddy/cn:*", "workbuddy/cn:deepseek-v4.1-flash", true},
		{"", "workbuddy/cn:auto", false},
		{"*", "", true},
	}
	for _, tt := range tests {
		if got := globMatch(tt.pattern, tt.s); got != tt.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", tt.pattern, tt.s, got, tt.want)
		}
	}
}

func TestSplitThinkingSuffix(t *testing.T) {
	tests := []struct {
		in, base, level string
	}{
		{"workbuddy/*:high", "workbuddy/*", "high"},
		{"workbuddy/cn:auto", "workbuddy/cn:auto", ""}, // "auto" is not a level
		{"workbuddy/*:HIGH", "workbuddy/*", "HIGH"},
		{"deepseek/deepseek-v4-pro:max", "deepseek/deepseek-v4-pro", "max"},
		{"workbuddy/*:bogus", "workbuddy/*:bogus", ""},
		{"workbuddy/*:", "workbuddy/*:", ""},
		{"nosuffix", "nosuffix", ""},
	}
	for _, tt := range tests {
		base, level := splitThinkingSuffix(tt.in)
		if base != tt.base || level != tt.level {
			t.Errorf("splitThinkingSuffix(%q) = (%q, %q), want (%q, %q)", tt.in, base, level, tt.base, tt.level)
		}
	}
}

func TestMatchModelPattern(t *testing.T) {
	catalog := []piModel{
		{Provider: "workbuddy", ID: "cn:auto", Name: "Auto", ContextWindow: 256000},
		{Provider: "workbuddy", ID: "cn:glm-5.3", Name: "GLM-5.3", ContextWindow: 1000000},
		{Provider: "workbuddy", ID: "global:gpt-6-astra", Name: "GPT-6-Astra"},
		{Provider: "chunfeng", ID: "gpt-6-astra", Name: "gpt-6-astra"},
		{Provider: "deepseek", ID: "deepseek-v4-pro", Name: "DeepSeek V4 Pro"},
	}
	names := func(ms []piModel) []string {
		out := make([]string, 0, len(ms))
		for _, m := range ms {
			out = append(out, m.Provider+"/"+m.ID)
		}
		return out
	}

	tests := []struct {
		pattern string
		want    []string
	}{
		// The reported regression: enabledModels globs must expand.
		{"workbuddy/*", []string{
			"workbuddy/cn:auto", "workbuddy/cn:glm-5.3", "workbuddy/global:gpt-6-astra",
		}},
		{"chunfeng/*", []string{"chunfeng/gpt-6-astra"}},
		// Exact canonical and bare-id references.
		{"workbuddy/cn:auto", []string{"workbuddy/cn:auto"}},
		{"deepseek-v4-pro", []string{"deepseek/deepseek-v4-pro"}},
		// Bare "gpt-6-astra" resolves uniquely: chunfeng's ID matches exactly,
		// while workbuddy's is "global:gpt-6-astra".
		{"gpt-6-astra", []string{"chunfeng/gpt-6-astra"}},
		// Fuzzy: matches ID substring.
		{"workbuddy/glm", []string{"workbuddy/cn:glm-5.3"}},
		// Fuzzy also matches the display name.
		{"Auto", []string{"workbuddy/cn:auto"}},
		// Thinking suffix is stripped before matching.
		{"workbuddy/*:high", []string{
			"workbuddy/cn:auto", "workbuddy/cn:glm-5.3", "workbuddy/global:gpt-6-astra",
		}},
		// A colon inside the ID is not a thinking level.
		{"workbuddy/cn:auto:high", []string{"workbuddy/cn:auto"}},
		{"nothing-matches", nil},
		{"", nil},
	}
	for _, tt := range tests {
		got := names(matchModelPattern(tt.pattern, catalog))
		if len(got) != len(tt.want) {
			t.Errorf("matchModelPattern(%q) = %v, want %v", tt.pattern, got, tt.want)
			continue
		}
		for i := range tt.want {
			if got[i] != tt.want[i] {
				t.Errorf("matchModelPattern(%q) = %v, want %v", tt.pattern, got, tt.want)
				break
			}
		}
	}
}

func TestResolveModelRef(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	data, _ := json.Marshal(map[string]any{
		"providers": map[string]any{
			"workbuddy": map[string]any{"models": []any{
				map[string]any{"id": "cn:auto", "name": "Auto"},
			}},
		},
	})
	if err := os.WriteFile(filepath.Join(tmpDir, "models.json"), data, 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}

	tests := []struct{ in, want string }{
		// The config value from the bug report: pi accepts it via fuzzy match,
		// but the canonical spelling is what the /model card shows.
		{"workbuddy/auto", "workbuddy/cn:auto"},
		{"workbuddy/cn:auto", "workbuddy/cn:auto"},
		{"auto", "workbuddy/cn:auto"},
		// Unresolvable references pass through so custom model IDs keep working.
		{"workbuddy/brand-new-model", "workbuddy/brand-new-model"},
		{"", ""},
	}
	for _, tt := range tests {
		if got, _ := resolveModelRef(tt.in); got != tt.want {
			t.Errorf("resolveModelRef(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCatalogOptions_AliasCollision(t *testing.T) {
	// Two providers expose the same display name — the alias must not be
	// ambiguous, otherwise /model switch by alias picks the wrong provider.
	got := catalogOptions([]piModel{
		{Provider: "workbuddy", ID: "global:gpt-6-astra", Name: "GPT-6-Astra"},
		{Provider: "chunfeng", ID: "gpt-6-astra", Name: "gpt-6-astra"},
		{Provider: "workbuddy", ID: "cn:auto", Name: "Auto"},
	})
	if len(got) != 3 {
		t.Fatalf("got %d options, want 3", len(got))
	}
	if got[0].Alias != "global:gpt-6-astra" {
		t.Errorf("colliding alias should fall back to the bare ID, got %q", got[0].Alias)
	}
	if got[1].Alias != "gpt-6-astra" {
		t.Errorf("colliding alias should fall back to the bare ID, got %q", got[1].Alias)
	}
	if got[2].Alias != "Auto" {
		t.Errorf("unique alias should stay the display name, got %q", got[2].Alias)
	}
}

func TestReadDefaultModel(t *testing.T) {
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	t.Cleanup(func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	})

	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)

	// No file -> error.
	_, err := readDefaultModel()
	if err == nil {
		t.Error("expected error for missing settings.json")
	}

	// Write with both defaultProvider and defaultModel.
	settings := map[string]any{
		"defaultModel":    "family-a/model-beta",
		"defaultProvider": "provider-a",
	}
	data, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), data, 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	model, err := readDefaultModel()
	if err != nil {
		t.Fatalf("readDefaultModel() error = %v", err)
	}
	if model != "family-a/model-beta" {
		t.Errorf("defaultModel = %q, want %q", model, "family-a/model-beta")
	}

	// With model without provider prefix and defaultProvider set.
	settings2 := map[string]any{
		"defaultModel":    "gpt-4o",
		"defaultProvider": "provider-b",
	}
	data2, _ := json.Marshal(settings2)
	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), data2, 0o644); err != nil {
		t.Fatalf("write settings2: %v", err)
	}

	model2, _ := readDefaultModel()
	if model2 != "provider-b/gpt-4o" {
		t.Errorf("qualified defaultModel = %q, want %q", model2, "provider-b/gpt-4o")
	}
}

func TestPiSettingsDir(t *testing.T) {
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	defer func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	}()

	// With env var set.
	t.Setenv("PI_CODING_AGENT_DIR", "/custom/pi/path")
	if d := piSettingsDir(); d != "/custom/pi/path" {
		t.Errorf("piSettingsDir() = %q, want /custom/pi/path", d)
	}

	// Unset env var -> default.
	_ = os.Unsetenv("PI_CODING_AGENT_DIR")
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".pi", "agent")
	if d := piSettingsDir(); d != want {
		t.Errorf("piSettingsDir() = %q, want %q", d, want)
	}
}

func TestPiSessionDir_WindowsPathEncoding(t *testing.T) {
	// piSessionDir relies on filepath.Abs to resolve the input, then replaces
	// the OS-specific path separators and colon with "-" to produce a single
	// path-component directory name. The exact encoded name varies by platform
	// (e.g. "D:/project" → "D:\project" on Windows, "<cwd>/D:/project" on Linux),
	// so we compute the expected value dynamically from filepath.Abs and the
	// same replace logic used by the implementation.

	inputs := []struct {
		name    string
		workDir string
	}{
		{name: "Windows drive path", workDir: "D:/project"},
		{name: "Windows deep path", workDir: "D:\\project\\open-source"},
		{name: "Windows C: drive", workDir: "C:/Users/test"},
		{name: "Unix absolute path", workDir: "/home/user/project"},
		{name: "Unix path with spaces", workDir: "/home/user/my project"},
		{name: "Unix deep path", workDir: "/var/log/app/2025"},
		{name: "relative path", workDir: "."},
		{name: "empty string", workDir: ""},
	}

	for _, tt := range inputs {
		t.Run(tt.name, func(t *testing.T) {
			dir := piSessionDir(tt.workDir)
			if dir == "" {
				t.Fatal("piSessionDir() returned empty string")
			}

			home, _ := os.UserHomeDir()
			wantPrefix := filepath.Join(home, ".pi", "agent", "sessions")
			if !strings.HasPrefix(dir, wantPrefix) {
				t.Errorf("piSessionDir() = %q, want prefix %q", dir, wantPrefix)
			}

			encoded := filepath.Base(dir)

			// Structural invariants (the bug we fixed).
			if strings.Contains(encoded, ":") {
				t.Errorf("encoded dir %q contains colon", encoded)
			}
			if strings.Contains(encoded, "\\") {
				t.Errorf("encoded dir %q contains backslash", encoded)
			}
			if !strings.HasPrefix(encoded, "--") || !strings.HasSuffix(encoded, "--") {
				t.Errorf("encoded dir %q should be wrapped with --", encoded)
			}

			// Compute expected from filepath.Abs + encoding logic.
			absDir, err := filepath.Abs(tt.workDir)
			if err != nil {
				t.Fatalf("filepath.Abs(%q): %v", tt.workDir, err)
			}
			safe := strings.ReplaceAll(absDir, "/", "-")
			safe = strings.ReplaceAll(safe, "\\", "-")
			safe = strings.ReplaceAll(safe, ":", "-")
			wantEncoded := "--" + strings.TrimPrefix(safe, "-") + "--"

			if encoded != wantEncoded {
				t.Errorf("encoded dir = %q, want %q", encoded, wantEncoded)
			}
		})
	}
}

func TestSettingsPath(t *testing.T) {
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	defer func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	}()

	t.Setenv("PI_CODING_AGENT_DIR", "/custom")
	if p := settingsPath(); p != "/custom/settings.json" {
		t.Errorf("settingsPath() = %q, want /custom/settings.json", p)
	}
}

func TestAgent_SetSessionEnv(t *testing.T) {
	a := &Agent{}
	a.SetSessionEnv([]string{"FOO=bar", "BAZ=qux"})
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.sessionEnv) != 2 {
		t.Errorf("sessionEnv len = %d, want 2", len(a.sessionEnv))
	}
}

func TestAgent_ListSessions(t *testing.T) {
	// Use a temp dir so we don't pick up real Pi sessions from the machine.
	a := &Agent{workDir: t.TempDir()}
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Errorf("ListSessions() error = %v", err)
	}
	if sessions != nil {
		t.Errorf("ListSessions() = %v, want nil", sessions)
	}
}

func TestAgent_Stop(t *testing.T) {
	a := &Agent{}
	if err := a.Stop(); err != nil {
		t.Errorf("Stop() error = %v", err)
	}
}

func TestAgent_PermissionModes(t *testing.T) {
	a := &Agent{}
	modes := a.PermissionModes()
	if len(modes) != 2 {
		t.Fatalf("PermissionModes() len = %d, want 2", len(modes))
	}
	if modes[0].Key != "default" {
		t.Errorf("modes[0].Key = %q", modes[0].Key)
	}
	if modes[1].Key != "yolo" {
		t.Errorf("modes[1].Key = %q", modes[1].Key)
	}
}

func TestAgent_MemoryFiles(t *testing.T) {
	a := &Agent{workDir: "/tmp/test-project"}
	proj := a.ProjectMemoryFile()
	if !strings.HasSuffix(proj, "AGENTS.md") {
		t.Errorf("ProjectMemoryFile() = %q, want suffix AGENTS.md", proj)
	}
	if !strings.Contains(proj, "test-project") {
		t.Errorf("ProjectMemoryFile() = %q, want to contain work_dir", proj)
	}

	global := a.GlobalMemoryFile()
	if !strings.HasSuffix(global, filepath.Join(".pi", "agent", "AGENTS.md")) {
		t.Errorf("GlobalMemoryFile() = %q", global)
	}
}

func TestAgent_StartSession(t *testing.T) {
	a := &Agent{cmd: "echo", workDir: "/tmp", model: "test-model", mode: "yolo"}
	a.SetSessionEnv([]string{"TEST_VAR=1"})

	sess, err := a.StartSession(context.Background(), "resume-123")
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	defer sess.Close()

	ps := sess.(*piSession)
	if ps.cmd != "echo" {
		t.Errorf("cmd = %q", ps.cmd)
	}
	if ps.model != "test-model" {
		t.Errorf("model = %q", ps.model)
	}
	if ps.mode != "yolo" {
		t.Errorf("mode = %q", ps.mode)
	}
	if ps.CurrentSessionID() != "resume-123" {
		t.Errorf("sessionID = %q, want resume-123", ps.CurrentSessionID())
	}
	if !ps.Alive() {
		t.Error("session should be alive")
	}
	// CC_PERMISSION_MODE 必须被注入，permission-gate 扩展才能感知全自动模式。
	found := false
	for _, e := range ps.extraEnv {
		if e == "CC_PERMISSION_MODE=yolo" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("extraEnv = %v, want CC_PERMISSION_MODE=yolo", ps.extraEnv)
	}
}

func TestAgent_StartSession_NoModeNoEnv(t *testing.T) {
	a := &Agent{cmd: "echo", workDir: "/tmp"} // mode 为空

	sess, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	ps := sess.(*piSession)
	for _, e := range ps.extraEnv {
		if len(e) >= len("CC_PERMISSION_MODE=") && e[:len("CC_PERMISSION_MODE=")] == "CC_PERMISSION_MODE=" {
			t.Errorf("extraEnv = %v, CC_PERMISSION_MODE should be absent when mode is empty", ps.extraEnv)
		}
	}
}

func TestAgent_StartSession_UserOverrideWins(t *testing.T) {
	// 回归保护：引擎注入的 CC_PERMISSION_MODE 必须追加在 configEnv/sessionEnv
	// 之后，这样用户显式设置的 CC_PERMISSION_MODE 排在前面、优先生效（getenv
	// 返回第一个匹配项）。若未来重构把它提前，引擎值会反过来覆盖用户的显式设置。
	a := &Agent{cmd: "echo", workDir: "/tmp", mode: "yolo"}
	a.SetSessionEnv([]string{"CC_PERMISSION_MODE=default"})

	sess, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	ps := sess.(*piSession)
	userIdx, engineIdx := -1, -1
	for i, e := range ps.extraEnv {
		switch e {
		case "CC_PERMISSION_MODE=default":
			userIdx = i
		case "CC_PERMISSION_MODE=yolo":
			engineIdx = i
		}
	}
	if userIdx == -1 || engineIdx == -1 {
		t.Fatalf("extraEnv = %v, want both user (default) and engine (yolo) CC_PERMISSION_MODE entries", ps.extraEnv)
	}
	if userIdx > engineIdx {
		t.Errorf("user CC_PERMISSION_MODE at %d must precede engine value at %d so user override wins", userIdx, engineIdx)
	}
}

// ── extractToolInput ─────────────────────────────────────────

func TestExtractToolInput(t *testing.T) {
	tests := []struct {
		name string
		item map[string]any
		want string
	}{
		{"nil arguments", map[string]any{}, ""},
		{"description", map[string]any{"arguments": map[string]any{"description": "List files"}}, "List files"},
		{"command", map[string]any{"arguments": map[string]any{"command": "ls -la"}}, "ls -la"},
		{"file_path", map[string]any{"arguments": map[string]any{"file_path": "/tmp/foo.go"}}, "/tmp/foo.go"},
		{"pattern", map[string]any{"arguments": map[string]any{"pattern": "*.go"}}, "*.go"},
		{"query", map[string]any{"arguments": map[string]any{"query": "find errors"}}, "find errors"},
		{"description takes priority", map[string]any{"arguments": map[string]any{
			"description": "desc", "command": "cmd",
		}}, "desc"},
		{"fallback to json", map[string]any{"arguments": map[string]any{"foo": "bar"}}, `{"foo":"bar"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractToolInput(tt.item)
			if got != tt.want {
				t.Errorf("extractToolInput() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractToolInput_LongFallbackTruncated(t *testing.T) {
	longVal := strings.Repeat("x", 300)
	item := map[string]any{"arguments": map[string]any{"data": longVal}}
	got := extractToolInput(item)
	if len(got) > 210 { // 200 + "..."
		t.Errorf("expected truncated output, got len=%d", len(got))
	}
	if !strings.HasSuffix(got, "...") {
		t.Error("expected '...' suffix")
	}
}

// ── truncStr ─────────────────────────────────────────────────

func TestTruncStr(t *testing.T) {
	tests := []struct {
		in       string
		max      int
		want     string
		wantSame bool
	}{
		{"hello", 10, "hello", true},
		{"hello", 5, "hello", true},
		{"hello", 3, "hel...", false},
		{"", 5, "", true},
		{"日本語テスト", 3, "日本語...", false},
		{"日本語テスト", 10, "日本語テスト", true},
	}
	for _, tt := range tests {
		got := truncStr(tt.in, tt.max)
		if got != tt.want {
			t.Errorf("truncStr(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
	}
}

// ── saveImagesToDisk ─────────────────────────────────────────

func TestSaveImagesToDisk(t *testing.T) {
	attachDir := filepath.Join(t.TempDir(), ".cc-connect", "attachments", "pi-test")
	images := []core.ImageAttachment{
		{MimeType: "image/png", Data: []byte("png-data"), FileName: "test.png"},
		{MimeType: "image/jpeg", Data: []byte("jpg-data")},
		{MimeType: "image/gif", Data: []byte("gif-data")},
		{MimeType: "image/webp", Data: []byte("webp-data")},
		{MimeType: "image/bmp", Data: []byte("bmp-data")}, // unknown mime → .png default
	}

	paths := saveImagesToDisk(attachDir, images)
	if len(paths) != 5 {
		t.Fatalf("got %d paths, want 5", len(paths))
	}

	// First file should use the provided filename.
	if filepath.Base(paths[0]) != "test.png" {
		t.Errorf("paths[0] base = %q, want test.png", filepath.Base(paths[0]))
	}

	// Check extensions of auto-named files.
	if !strings.HasSuffix(paths[1], ".jpg") {
		t.Errorf("jpeg path = %q, want .jpg suffix", paths[1])
	}
	if !strings.HasSuffix(paths[2], ".gif") {
		t.Errorf("gif path = %q, want .gif suffix", paths[2])
	}
	if !strings.HasSuffix(paths[3], ".webp") {
		t.Errorf("webp path = %q, want .webp suffix", paths[3])
	}
	if !strings.HasSuffix(paths[4], ".png") {
		t.Errorf("unknown mime path = %q, want .png suffix", paths[4])
	}

	// Verify file contents.
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "png-data" {
		t.Errorf("file content = %q", data)
	}
}

func TestSaveImagesToDisk_Empty(t *testing.T) {
	paths := saveImagesToDisk(t.TempDir(), nil)
	if len(paths) != 0 {
		t.Errorf("expected empty, got %d", len(paths))
	}
}

// TestSaveImagesToDisk_RejectsPathTraversal is a regression test for a path
// traversal vulnerability in saveImagesToDisk: the user-supplied
// ImageAttachment.FileName (sourced from IM upload metadata) was passed
// directly to filepath.Join, so a malicious uploader could escape the
// attachments directory by using `../` segments. This mirrors the same
// issue and fix in core.SaveFilesToDisk.
func TestSaveImagesToDisk_RejectsPathTraversal(t *testing.T) {
	workDir := t.TempDir()
	attachDir := filepath.Join(workDir, ".cc-connect", "attachments")

	images := []core.ImageAttachment{
		// Two levels up — escapes attachments/ and .cc-connect/.
		{MimeType: "image/png", Data: []byte("payload"), FileName: "../../escape.png"},
		// Three levels up — would land outside workDir entirely.
		{MimeType: "image/png", Data: []byte("payload"), FileName: "../../../way-up.png"},
		// Windows-style separators must also be stripped on Linux.
		{MimeType: "image/png", Data: []byte("payload"), FileName: `..\..\winescape.png`},
		// Plain name still works.
		{MimeType: "image/png", Data: []byte("payload"), FileName: "ok.png"},
		// "." sanitizes to empty so the generated-name fallback kicks in,
		// not a write to the attachments directory itself.
		{MimeType: "image/png", Data: []byte("payload"), FileName: "."},
	}

	paths := saveImagesToDisk(attachDir, images)

	// Every returned path must live inside attachDir.
	for _, p := range paths {
		if !strings.HasPrefix(p, attachDir+string(filepath.Separator)) {
			t.Errorf("saveImagesToDisk wrote outside attachments dir: %q (attachDir=%q)", p, attachDir)
		}
	}

	// Walk workDir and assert no file exists outside attachDir.
	if err := filepath.Walk(workDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if !strings.HasPrefix(path, attachDir+string(filepath.Separator)) {
			t.Errorf("found stray attachment outside attachments dir: %q", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk: %v", err)
	}

	// Sanity: legitimate "ok.png" must still have been saved.
	if _, err := os.Stat(filepath.Join(attachDir, "ok.png")); err != nil {
		t.Errorf("legitimate ok.png not saved: %v", err)
	}
}

func TestSanitizePiAttachmentName(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"image.png", "image.png"},
		{"subdir/file.png", "file.png"},
		{"../../escape.png", "escape.png"},
		{`..\..\winescape.png`, "winescape.png"},
		{"/etc/passwd", "passwd"},
		{"..", ""},
		{".", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := sanitizePiAttachmentName(tt.in)
			if got != tt.want {
				t.Errorf("sanitizePiAttachmentName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// ── cleanAttachments ─────────────────────────────────────────

func TestCleanAttachments(t *testing.T) {
	tmpDir := t.TempDir()
	attachDir := filepath.Join(tmpDir, ".cc-connect", "attachments")
	os.MkdirAll(attachDir, 0o755)

	// Create some files.
	os.WriteFile(filepath.Join(attachDir, "old1.png"), []byte("data"), 0o644)
	os.WriteFile(filepath.Join(attachDir, "old2.jpg"), []byte("data"), 0o644)

	// Verify files exist.
	entries, _ := os.ReadDir(attachDir)
	if len(entries) != 2 {
		t.Fatalf("expected 2 files, got %d", len(entries))
	}

	cleanAttachments(attachDir)

	// Directory should be removed.
	if _, err := os.Stat(attachDir); !os.IsNotExist(err) {
		t.Errorf("expected attachments dir removed after clean, got err=%v", err)
	}
}

func TestCleanAttachments_NonexistentDir(t *testing.T) {
	// Should not panic or error on non-existent directory.
	cleanAttachments("/nonexistent/path/xyz")
}

func TestPiSessionAttachmentDirsAreIsolated(t *testing.T) {
	workDir := t.TempDir()
	s1, err := newPiSession(context.Background(), "pi", nil, workDir, "", "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := newPiSession(context.Background(), "pi", nil, workDir, "", "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s1.attachDir == s2.attachDir {
		t.Fatalf("expected distinct attachment dirs, got %q", s1.attachDir)
	}

	if err := os.MkdirAll(s1.attachDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s2.attachDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s1.attachDir, "one.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s2.attachDir, "two.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}

	cleanAttachments(s1.attachDir)

	if _, err := os.Stat(filepath.Join(s2.attachDir, "two.txt")); err != nil {
		t.Fatalf("cleaning one session removed another session's attachment: %v", err)
	}
}

func newTestSession(opts ...bool) *piSession {
	ctx, cancel := context.WithCancel(context.Background())
	rpc := len(opts) > 0 && opts[0]
	rpcReady := make(chan struct{})
	close(rpcReady) // pre-closed: no real RPC process to wait for
	s := &piSession{
		events:        make(chan core.Event, 64),
		ctx:           ctx,
		cancel:        cancel,
		rpc:           rpc,
		rpcReady:      rpcReady,
		extPending:    make(map[string]string),
		extPendingRev: make(map[string]string),
		extMethod:     make(map[string]string),
	}
	s.alive.Store(true)
	return s
}

// openPromptedRPCTurn marks the state a user prompt owns before its first
// events arrive, so handleEvent scenarios exercise the prompted terminal
// contract rather than unsolicited extension activity (which emits no
// terminal event at all).
func openPromptedRPCTurn(s *piSession) {
	s.rpcLifecycleMu.Lock()
	s.rpcGeneration++
	s.rpcTurnPending = true
	s.rpcLifecycleMu.Unlock()
}

func drainEvents(s *piSession) []core.Event {
	var evts []core.Event
	for {
		select {
		case e := <-s.events:
			evts = append(evts, e)
		default:
			return evts
		}
	}
}

func TestHandleEvent_Session(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "session", "id": "sess-abc-123"})
	if s.CurrentSessionID() != "sess-abc-123" {
		t.Errorf("sessionID = %q", s.CurrentSessionID())
	}
}

func TestHandleEvent_SessionEmptyID(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "session", "id": ""})
	if s.CurrentSessionID() != "" {
		t.Errorf("sessionID = %q, want empty", s.CurrentSessionID())
	}
}

func TestHandleEvent_SessionNoID(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "session"})
	if s.CurrentSessionID() != "" {
		t.Errorf("sessionID = %q, want empty", s.CurrentSessionID())
	}
}

func TestHandleEvent_LifecycleEventsNoOp(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	// agent_start, turn_start, turn_end, message_start are no-ops
	// RPC completion is emitted separately at agent_settled.
	for _, evType := range []string{"agent_start", "turn_start", "turn_end", "message_start"} {
		s.handleEvent(map[string]any{"type": evType})
	}
	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events, got %d", len(evts))
	}
}

func TestHandleEvent_AgentSettledEmitsResult(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	openPromptedRPCTurn(s)
	s.handleEvent(map[string]any{"type": "agent_start"})
	s.handleEvent(map[string]any{"type": "agent_end", "messages": []any{}})
	if evts := drainEvents(s); len(evts) != 0 {
		t.Fatalf("agent_end must not end the logical turn, got %#v", evts)
	}
	s.handleEvent(map[string]any{"type": "agent_settled"})
	evts := drainEvents(s)
	if len(evts) != 1 || evts[0].Type != core.EventResult || !evts[0].Done {
		t.Fatalf("expected one completed result from agent_settled, got %#v", evts)
	}
}

// ── handleEvent: agent_end willRetry (transient error auto-retry) ──
//
// Pi auto-retries transient provider failures (e.g. HTTP 429) inside the
// same turn: it emits agent_end with willRetry=true, then re-runs the agent
// loop. Closing the turn on the first agent_end (or on the intermediate
// message_end error) makes the engine report a failure that Pi is about to
// recover from, and the retry outcome is dropped as stale events.

func TestHandleEvent_AgentEndWillRetryKeepsTurnOpen(t *testing.T) {
	s := newTestSession(true) // rpc=true
	defer s.cancel()

	openPromptedRPCTurn(s)
	s.handleEvent(map[string]any{"type": "agent_start"})

	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":         "assistant",
			"errorMessage": "429 rate_limit_error",
		},
	})
	s.handleEvent(map[string]any{"type": "agent_end", "willRetry": true, "messages": []any{}})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Fatalf("willRetry agent_end must not close the turn, got %d events: %#v", len(evts), evts)
	}
	if s.pendingErr == "" {
		t.Error("pendingErr must be retained while Pi is retrying")
	}
}

func TestHandleEvent_AgentSettledFlushesPendingError(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	openPromptedRPCTurn(s)
	s.handleEvent(map[string]any{"type": "agent_start"})
	s.handleEvent(map[string]any{
		"type":    "message_end",
		"message": map[string]any{"role": "assistant", "errorMessage": "429 rate_limit_error"},
	})
	s.handleEvent(map[string]any{"type": "agent_end", "willRetry": false, "messages": []any{}})
	if evts := drainEvents(s); len(evts) != 0 {
		t.Fatalf("agent_end must retain a potentially recoverable error, got %#v", evts)
	}
	s.handleEvent(map[string]any{"type": "agent_settled"})
	evts := drainEvents(s)
	if len(evts) != 1 || evts[0].Type != core.EventError {
		t.Fatalf("expected one terminal EventError, got %#v", evts)
	}
	if evts[0].Error == nil || !strings.Contains(evts[0].Error.Error(), "429") {
		t.Errorf("error = %v, want deferred 429", evts[0].Error)
	}
	if s.pendingErr != "" {
		t.Errorf("pendingErr must be cleared after flush, got %q", s.pendingErr)
	}
}

func TestHandleEvent_AgentEndRetrySuccessDropsPendingError(t *testing.T) {
	s := newTestSession(true) // rpc=true
	defer s.cancel()

	openPromptedRPCTurn(s)
	s.handleEvent(map[string]any{"type": "agent_start"})

	// Transient 429 -> Pi retries (willRetry) -> retry succeeds.
	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":         "assistant",
			"errorMessage": "429 rate_limit_error",
		},
	})
	s.handleEvent(map[string]any{"type": "agent_end", "willRetry": true, "messages": []any{}})
	s.handleEvent(map[string]any{"type": "agent_start"})
	s.handleEvent(map[string]any{
		"type":    "message_end",
		"message": map[string]any{"role": "assistant"},
	})
	s.handleEvent(map[string]any{"type": "agent_end", "willRetry": false, "messages": []any{}})
	s.handleEvent(map[string]any{"type": "agent_settled"})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("expected only EventResult after successful retry, got %d events: %#v", len(evts), evts)
	}
	if evts[0].Type != core.EventResult {
		t.Errorf("expected EventResult, got %s", evts[0].Type)
	}
}

func TestHandleEvent_UnhandledType(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "unknown_event"})
	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events, got %d", len(evts))
	}
}

// ── handleEvent: compaction_* ─────────────────────────────────
//
// Compaction events describe an internal operation, not the end of an RPC
// prompt. Only agent_settled or a handled prompt response may end that turn.

func TestHandleEvent_CompactionStartNoEvent(t *testing.T) {
	s := newTestSession(true) // rpc=true
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type":   "compaction_start",
		"reason": "manual",
	})
	// compaction_start is observable-only; no event is emitted.
	if got := drainEvents(s); len(got) != 0 {
		t.Fatalf("compaction_start must not emit any event, got %d: %#v", len(got), got)
	}
}

func TestHandleEvent_CompactionEndDoesNotEmitResultInRPCMode(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active_%v", active), func(t *testing.T) {
			s := newTestSession(true)
			defer s.cancel()
			if active {
				s.handleEvent(map[string]any{"type": "agent_start"})
			}
			s.handleEvent(map[string]any{"type": "compaction_end", "aborted": false})
			if evts := drainEvents(s); len(evts) != 0 {
				t.Fatalf("compaction_end must not end a prompt, got %#v", evts)
			}
		})
	}
}

func TestHandleEvent_CompactionEndJSONModeNoEvent(t *testing.T) {
	// JSON mode relies on process exit as the turn-end marker; the
	// compaction_end handler is intentionally a no-op there.
	s := newTestSession(false) // rpc=false
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type":    "compaction_end",
		"aborted": false,
	})
	if got := drainEvents(s); len(got) != 0 {
		t.Fatalf("compaction_end in json mode must not emit EventResult, got %d: %#v", len(got), got)
	}
}

func TestHandleEvent_CompactionEndWithErrorMessageJSONModeEmitsError(t *testing.T) {
	s := newTestSession(false)
	defer s.cancel()

	const message = "Compaction failed: Nothing to compact (session too small)"
	s.handleEvent(map[string]any{"type": "compaction_end", "aborted": false, "errorMessage": message})
	evts := drainEvents(s)
	if len(evts) != 1 || evts[0].Type != core.EventError {
		t.Fatalf("expected one JSON-mode compaction error, got %#v", evts)
	}
	if evts[0].Error == nil || evts[0].Error.Error() != message {
		t.Errorf("EventError message not preserved verbatim: %v", evts[0].Error)
	}
}

func TestHandleEvent_CompactionEndWithErrorMessageRPCModeKeepsTurnOpen(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	openPromptedRPCTurn(s)
	s.handleEvent(map[string]any{"type": "agent_start"})
	s.handleEvent(map[string]any{"type": "compaction_end", "aborted": false,
		"errorMessage": "Auto-compaction failed: provider overloaded"})
	if evts := drainEvents(s); len(evts) != 0 {
		t.Fatalf("a recoverable RPC compaction error must not end the prompt, got %#v", evts)
	}
	s.handleEvent(map[string]any{"type": "agent_end"})
	s.handleEvent(map[string]any{"type": "agent_settled"})
	if evts := drainEvents(s); len(evts) != 1 || evts[0].Type != core.EventResult {
		t.Fatalf("the eventual prompt outcome must remain successful, got %#v", evts)
	}
}

func TestHandleEvent_CompactionEndEmptyErrorMessageDoesNotEmitError(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "compaction_end", "aborted": false, "errorMessage": ""})
	if evts := drainEvents(s); len(evts) != 0 {
		t.Fatalf("empty errorMessage must not emit a terminal, got %#v", evts)
	}
}

// ── handleMessageUpdate: text_delta ──────────────────────────

func TestHandleMessageUpdate_TextDelta(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":  "text_delta",
			"delta": "Hello world",
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].Type != core.EventText || evts[0].Content != "Hello world" {
		t.Errorf("event = %+v", evts[0])
	}
}

func TestHandleMessageUpdate_TextDeltaEmpty(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":  "text_delta",
			"delta": "",
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for empty delta, got %d", len(evts))
	}
}

// ── handleMessageUpdate: thinking accumulation ───────────────

func TestHandleMessageUpdate_ThinkingAccumulation(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	// Multiple thinking deltas should be accumulated.
	s.handleEvent(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "Let me "},
	})
	s.handleEvent(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "think about "},
	})
	s.handleEvent(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "this."},
	})

	// No events should be emitted yet.
	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Fatalf("expected no events before thinking_end, got %d", len(evts))
	}

	// thinking_end triggers the accumulated event.
	s.handleEvent(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "thinking_end"},
	})

	evts = drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].Type != core.EventThinking {
		t.Errorf("type = %s, want EventThinking", evts[0].Type)
	}
	if evts[0].Content != "Let me think about this." {
		t.Errorf("content = %q", evts[0].Content)
	}
}

func TestHandleMessageUpdate_ThinkingEndEmpty(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	// thinking_end with no prior deltas should not emit.
	s.handleEvent(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "thinking_end"},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for empty thinking, got %d", len(evts))
	}
}

func TestHandleMessageUpdate_ThinkingDeltaEmpty(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	// Empty deltas should not grow the buffer.
	s.handleEvent(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": ""},
	})

	if s.thinkingBuf.Len() != 0 {
		t.Errorf("thinkingBuf.Len() = %d, want 0", s.thinkingBuf.Len())
	}
}

// ── handleMessageUpdate: toolcall_end ────────────────────────

func TestHandleMessageUpdate_ToolcallEnd(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(1),
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "..."},
					map[string]any{
						"type":      "toolCall",
						"name":      "bash",
						"arguments": map[string]any{"command": "ls -la"},
					},
				},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].Type != core.EventToolUse {
		t.Errorf("type = %s", evts[0].Type)
	}
	if evts[0].ToolName != "bash" {
		t.Errorf("toolName = %q", evts[0].ToolName)
	}
	if evts[0].ToolInput != "ls -la" {
		t.Errorf("toolInput = %q", evts[0].ToolInput)
	}
}

func TestHandleMessageUpdate_ToolcallEnd_UsesPartialFallback(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(0),
			"partial": map[string]any{
				"content": []any{
					map[string]any{
						"type":      "toolCall",
						"name":      "read",
						"arguments": map[string]any{"file_path": "/tmp/foo.txt"},
					},
				},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].ToolName != "read" || evts[0].ToolInput != "/tmp/foo.txt" {
		t.Errorf("event = %+v", evts[0])
	}
}

// TestHandleMessageUpdate_ToolcallEnd_DirectToolCall covers the pi v0.84.0
// breaking change: message_update emits only assistantMessageEvent deltas,
// with the cumulative message and assistantMessageEvent.partial removed.
// toolcall_end now carries the complete toolCall object; without the
// toolCall branch, EventToolUse is never emitted and tool calls are lost.
func TestHandleMessageUpdate_ToolcallEnd_DirectToolCall(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type": "toolcall_end",
			"toolCall": map[string]any{
				"type":      "toolCall",
				"name":      "read",
				"arguments": map[string]any{"file_path": "/tmp/foo.txt"},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].Type != core.EventToolUse || evts[0].ToolName != "read" || evts[0].ToolInput != "/tmp/foo.txt" {
		t.Errorf("event = %+v", evts[0])
	}
}

// TestHandleMessageUpdate_ToolcallEnd_CoexistsWithPartial pins the dedup
// semantics: on v0.83.0 the wire carried BOTH toolCall and partial (they
// reference the same finalized content block). The fast path must win and
// emit exactly one EventToolUse — a future refactor that removes the early
// return would double-emit, and one that breaks the fast path would emit 0.
func TestHandleMessageUpdate_ToolcallEnd_CoexistsWithPartial(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(0),
			"toolCall": map[string]any{
				"type":      "toolCall",
				"name":      "read",
				"arguments": map[string]any{"file_path": "/tmp/foo.txt"},
			},
			"partial": map[string]any{
				"content": []any{
					map[string]any{
						"type":      "toolCall",
						"name":      "bash",
						"arguments": map[string]any{"command": "ls"},
					},
				},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want exactly 1 (no double-emit)", len(evts))
	}
	if evts[0].Type != core.EventToolUse || evts[0].ToolName != "read" || evts[0].ToolInput != "/tmp/foo.txt" {
		t.Errorf("event = %+v (want the toolCall fast-path event, not the partial one)", evts[0])
	}
}

// TestHandleMessageUpdate_ToolcallEnd_NonToolCallType exercises the
// toolCall-present-but-wrong-type path: it must fall through to the
// message/partial snapshot path rather than emit from the toolCall fast
// path. The partial carries a real toolCall so the fixture can observe the
// fall-through — an unconditional early return (the M1 bug) would emit 0.
func TestHandleMessageUpdate_ToolcallEnd_NonToolCallType(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(0),
			"toolCall": map[string]any{
				"type": "text",
				"text": "hello",
			},
			"partial": map[string]any{
				"content": []any{
					map[string]any{
						"type":      "toolCall",
						"name":      "read",
						"arguments": map[string]any{"file_path": "/tmp/foo.txt"},
					},
				},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1 from the message/partial fallback", len(evts))
	}
	if evts[0].Type != core.EventToolUse || evts[0].ToolName != "read" || evts[0].ToolInput != "/tmp/foo.txt" {
		t.Errorf("event = %+v (want the partial-path event)", evts[0])
	}
}

func TestHandleMessageUpdate_ToolcallEnd_NonToolCallItem(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(0),
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "text", "text": "hello"},
				},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for non-toolCall item, got %d", len(evts))
	}
}

func TestHandleMessageUpdate_ToolcallEnd_OutOfBoundsIndex(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(5),
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "toolCall", "name": "bash"},
				},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for out-of-bounds index, got %d", len(evts))
	}
}

func TestHandleMessageUpdate_ToolcallEnd_NilMessage(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type": "toolcall_end",
			// no "message" or "partial"
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events, got %d", len(evts))
	}
}

func TestHandleMessageUpdate_NilAssistantEvent(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "message_update"})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events, got %d", len(evts))
	}
}

func TestHandleMessageUpdate_UnknownSubType(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type": "some_unknown_delta",
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for unknown sub-type, got %d", len(evts))
	}
}

// ── handleMessageEnd ─────────────────────────────────────────

func TestHandleMessageEnd_ToolResult(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":     "toolResult",
			"toolName": "bash",
			"content": []any{
				map[string]any{"type": "text", "text": "file1.go\nfile2.go"},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].Type != core.EventToolResult {
		t.Errorf("type = %s", evts[0].Type)
	}
	if evts[0].ToolName != "bash" {
		t.Errorf("toolName = %q", evts[0].ToolName)
	}
	if evts[0].Content != "file1.go\nfile2.go" {
		t.Errorf("content = %q", evts[0].Content)
	}
}

func TestHandleMessageEnd_ToolResultLongOutput(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	longOutput := strings.Repeat("x", 600)
	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":     "toolResult",
			"toolName": "bash",
			"content": []any{
				map[string]any{"type": "text", "text": longOutput},
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if len(evts[0].Content) > 510 {
		t.Errorf("content should be truncated, got len=%d", len(evts[0].Content))
	}
}

func TestHandleMessageEnd_ToolResultEmptyContent(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":     "toolResult",
			"toolName": "bash",
			"content":  []any{},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("got %d events, want 1", len(evts))
	}
	if evts[0].Content != "" {
		t.Errorf("content = %q, want empty", evts[0].Content)
	}
}

func TestHandleMessageEnd_AssistantError(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":         "assistant",
			"errorMessage": "400 model not supported",
		},
	})

	// Errors are deferred (buffered in pendingErr) so transient provider
	// failures that Pi auto-retries are not surfaced mid-turn. The agent_end
	// handler flushes the buffer once the turn truly ends.
	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Fatalf("expected no immediate events for assistant error, got %d", len(evts))
	}
	if s.pendingErr != "400 model not supported" {
		t.Errorf("pendingErr = %q, want %q", s.pendingErr, "400 model not supported")
	}
}

func TestHandleMessageEnd_AssistantNoError(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role": "assistant",
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for assistant without error, got %d", len(evts))
	}
}

func TestHandleMessageEnd_NilMessage(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{"type": "message_end"})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events, got %d", len(evts))
	}
}

func TestHandleMessageEnd_UserRole(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role": "user",
		},
	})

	evts := drainEvents(s)
	if len(evts) != 0 {
		t.Errorf("expected no events for user role, got %d", len(evts))
	}
}

// newFakeRPCSession creates a piSession backed by a shell script that mimics
// the Pi RPC protocol: it writes a session event on startup and stays alive
// reading stdin until killed.
func newFakeRPCSession(t *testing.T, sessionID, cmd, workDir string) *piSession {
	t.Helper()
	var rpcCmd []string
	if cmd == "" {
		// Default: use a minimal RPC script
		script := fmt.Sprintf(
			`echo '{"type":"session","id":"%s"}' && while IFS= read -r _; do :; done`,
			sessionID,
		)
		rpcCmd = []string{"sh", "-c", script}
	} else {
		rpcCmd = strings.Fields(cmd)
	}

	s := &piSession{
		cmd:           rpcCmd[0],
		workDir:       workDir,
		events:        make(chan core.Event, 64),
		extraEnv:      nil,
		modelsCW:      nil,
		rpcReady:      make(chan struct{}),
		rpc:           true,
		extPending:    make(map[string]string),
		extPendingRev: make(map[string]string),
		extMethod:     make(map[string]string),
		attachDir:     filepath.Join(workDir, ".cc-connect", "attachments", "pi-"+sessionID),
	}
	s.alive.Store(true)
	s.ctx, s.cancel = context.WithCancel(context.Background())

	// Spawn the fake RPC process
	execCmd := exec.CommandContext(s.ctx, rpcCmd[0], rpcCmd[1:]...)
	execCmd.Dir = s.workDir
	stdinPipe, err := execCmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	s.rpcStdin = stdinPipe
	s.rpcCmd = execCmd

	stdout, err := execCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	execCmd.Stderr = &s.stderrBuf

	if err := execCmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	s.wg.Add(1)
	go s.readLoopRPC(stdout)

	// Wait for ready
	select {
	case <-s.rpcReady:
	case <-time.After(5 * time.Second):
		t.Fatal("fake RPC did not become ready within 5s")
	}

	return s
}

// ── piSession lifecycle ──────────────────────────────────────

// newFakeRPCSessionRealistic creates a piSession backed by a fake pi script
// that mimics the *actual* Pi RPC protocol observed in the pi source tree:
// it pushes a non-session event (extension_ui_request) on stdout first, then
// reads stdin and replies to {"type":"get_state"} with the canonical
// {"type":"response", "command":"get_state", "data":{"sessionId":...}} shape.
//
// This is the protocol real pi uses today; the legacy "session" push event
// is NOT part of it, so tests built on the old newFakeRPCSession would not
// have caught the missing-session-id bug.
//
// newFakeRPCSessionRealistic exercises the full startRPC → writeRPCCommand →
// readLoopRPC → handleEvent → close(rpcReady) chain by going through
// newPiSession, so callers can observe what the engine sees.
func newFakeRPCSessionRealistic(t *testing.T, sessionID string) *piSession {
	t.Helper()
	// Write the script to a temp file so we don't have to fight shell
	// quoting inside Go string literals.
	scriptPath := filepath.Join(t.TempDir(), "fake-pi.sh")
	// Push a non-session event first, then loop reading stdin. When we see
	// the get_state probe we respond with a real get_state response.
	scriptBody := fmt.Sprintf(`#!/bin/sh
echo '{"type":"extension_ui_request","id":"ext-init","method":"setStatus","statusKey":"plan-mode"}'
while IFS= read -r line; do
    case "$line" in
        *get_state*)
            cat <<EOF
{"id":"cc-connect-state-probe","type":"response","command":"get_state","success":true,"data":{"sessionId":"%s","sessionFile":"/tmp/fake.jsonl"}}
EOF
            ;;
    esac
done
`, sessionID)
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake script: %v", err)
	}

	s, err := newPiSession(context.Background(), scriptPath, nil, t.TempDir(), "", "", "", true, "", nil)
	if err != nil {
		t.Fatalf("newPiSession (realistic fake): %v", err)
	}
	return s
}

func TestPiSession_RPC_StartupProbeStoresSessionID(t *testing.T) {
	// Regression: real Pi does not push a "session" event on stdout — only
	// extension_ui_request events arrive first. Session id is only available
	// via the response to the get_state command that startRPC writes. Before
	// this fix CurrentSessionID() would stay empty even after rpcReady fired,
	// because rpcReady was closed on the first line (which was the
	// extension_ui_request), before the get_state response arrived.
	s := newFakeRPCSessionRealistic(t, "session-from-get-state")
	defer s.Close()

	if got := s.CurrentSessionID(); got != "session-from-get-state" {
		t.Errorf("CurrentSessionID() = %q, want %q (get_state probe did not populate session id)", got, "session-from-get-state")
	}
}

func TestPiSession_RPC_StartupProbe_HandlesFailureResponse(t *testing.T) {
	// Pi may respond to get_state with success=false (e.g. protocol error).
	// handleEvent must log a warning and leave sessionID empty instead of
	// panicking or storing junk. rpcReady therefore does not close, and the
	// constructor returns the standard 30s "did not become ready" error.
	scriptPath := filepath.Join(t.TempDir(), "fake-pi.sh")
	scriptBody := `#!/bin/sh
echo '{"type":"extension_ui_request","id":"ext-init","method":"setStatus","statusKey":"plan-mode"}'
while IFS= read -r line; do
    case "$line" in
        *get_state*)
            echo '{"id":"cc-connect-state-probe","type":"response","command":"get_state","success":false,"error":"session not available"}'
            ;;
    esac
done
`
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake script: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	s, err := newPiSession(ctx, scriptPath, nil, t.TempDir(), "", "", "", true, "", nil)
	if err == nil {
		defer func() { _ = s.Close() }()
		t.Fatalf("newPiSession succeeded (id=%q); failure response should leave session id empty and time out", s.CurrentSessionID())
	}
	if !strings.Contains(err.Error(), "did not become ready") &&
		!strings.Contains(err.Error(), "context cancelled") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestPiSession_RPC_StartupProbe_DoesNotCloseOnExtensionUI(t *testing.T) {
	// Variant: the fake pi script emits extension_ui_request events forever
	// without ever responding to get_state. rpcReady must NOT close (the
	// session id never arrives), and the constructor must time out instead
	// of returning early with an empty id.
	scriptPath := filepath.Join(t.TempDir(), "fake-pi.sh")
	scriptBody := `#!/bin/sh
i=0
echo '{"type":"extension_ui_request","id":"e0","method":"setStatus","statusKey":"plan-mode"}'
while IFS= read -r line; do
    i=$((i+1))
    echo "{\"type\":\"extension_ui_request\",\"id\":\"e$i\",\"method\":\"setStatus\",\"statusKey\":\"plan-mode\"}"
done
`
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake script: %v", err)
	}

	// Bound the wait: if the fix is wrong (rpcReady closed too early on the
	// extension_ui_request), newPiSession returns within milliseconds with
	// CurrentSessionID()=="". A correct fix keeps rpcReady open until the
	// get_state response arrives, which never does here, so we hit a
	// timeout — but well before the default 30s.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	s, err := newPiSession(ctx, scriptPath, nil, t.TempDir(), "", "", "", true, "", nil)
	elapsed := time.Since(start)
	if err == nil {
		defer func() { _ = s.Close() }()
		t.Fatalf("newPiSession succeeded (id=%q) after %v; should have waited for get_state", s.CurrentSessionID(), elapsed)
	}
	// The error message is either the 30s timeout ("did not become ready")
	// or our 3s ctx cancellation ("context cancelled") — both are valid
	// proofs that rpcReady did not close prematurely on the first line.
	if !strings.Contains(err.Error(), "did not become ready") &&
		!strings.Contains(err.Error(), "context cancelled") {
		t.Errorf("unexpected error: %v", err)
	}
	if elapsed > 4*time.Second {
		t.Errorf("newPiSession took %v; rpcReady should not have closed on the extension_ui_request first line", elapsed)
	}
}

func TestPiSession_NewWithResumeID(t *testing.T) {
	s := newFakeRPCSession(t, "test-sess-id", "", t.TempDir())
	defer func() { _ = s.Close() }()

	if s.CurrentSessionID() != "test-sess-id" {
		t.Errorf("sessionID = %q, want %q", s.CurrentSessionID(), "test-sess-id")
	}
}

func TestPiSession_ContinueSessionTreatedAsFresh(t *testing.T) {
	// ContinueSession ("__continue__") is a sentinel used by the engine to tell
	// Claude Code to pick up the latest CLI session via --continue. Agents that
	// don't support --continue must treat it as "" (fresh session), otherwise
	// they pass the literal "__continue__" as a session ID which always fails.
	s, err := newPiSession(context.Background(), "echo", nil, "/tmp", "", "default", "", false, core.ContinueSession, nil)
	if err != nil {
		t.Fatalf("newPiSession: %v", err)
	}
	defer s.Close()
	if !s.Alive() {
		t.Error("expected session to be alive")
	}
}

func TestPiSession_NewWithoutResumeID(t *testing.T) {
	s := newFakeRPCSession(t, "fresh-sess", "", t.TempDir())
	defer s.Close()
	if s.CurrentSessionID() != "fresh-sess" {
		t.Errorf("sessionID = %q, want %q", s.CurrentSessionID(), "fresh-sess")
	}
}

func TestPiSession_SendWhenClosed(t *testing.T) {
	s, _ := newPiSession(context.Background(), "echo", nil, "/tmp", "", "default", "", false, "", nil)
	s.Close()

	err := s.Send("hello", "", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("expected 'closed' error, got %v", err)
	}
}

func TestPiSession_RespondPermission(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	if err := s.RespondPermission("id", core.PermissionResult{}); err != nil {
		t.Errorf("RespondPermission() error = %v", err)
	}
}

// ── forwardSelect / forwardConfirm: Questions wiring ────────

func TestForwardSelect_PopulatesQuestions(t *testing.T) {
	s := newTestSession(true) // rpc mode
	defer s.cancel()

	s.forwardSelect("sel-1", map[string]any{
		"title":   "Pick a color",
		"options": []any{"Red", "Green", "Blue"},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evts))
	}
	evt := evts[0]
	if evt.Type != core.EventPermissionRequest {
		t.Fatalf("expected EventPermissionRequest, got %s", evt.Type)
	}
	if evt.ToolName != "extension_select" {
		t.Errorf("ToolName = %q, want extension_select", evt.ToolName)
	}
	if len(evt.Questions) != 1 {
		t.Fatalf("expected 1 question, got %d", len(evt.Questions))
	}
	q := evt.Questions[0]
	if q.Question != "Pick a color" {
		t.Errorf("Question = %q, want %q", q.Question, "Pick a color")
	}
	if q.MultiSelect {
		t.Error("MultiSelect should be false for select")
	}
	if len(q.Options) != 3 {
		t.Fatalf("expected 3 options, got %d", len(q.Options))
	}
	wantLabels := []string{"Red", "Green", "Blue"}
	for i, opt := range q.Options {
		if opt.Label != wantLabels[i] {
			t.Errorf("option[%d].Label = %q, want %q", i, opt.Label, wantLabels[i])
		}
	}
}

func TestForwardSelect_EmptyTitleUsesDefault(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	s.forwardSelect("sel-2", map[string]any{
		"options": []any{"only"},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evts))
	}
	if evts[0].Questions[0].Question != "Select an option" {
		t.Errorf("Question = %q, want %q", evts[0].Questions[0].Question, "Select an option")
	}
}

// TestForwardSelect_ObjectOptionsExtractsLabelAndDescription verifies that
// extension_select options sent as objects (with both label and description)
// are forwarded to the engine as UserQuestionOption{Label, Description},
// not silently dropped. Regression guard for the bug where the cc-connect
// TUI showed option descriptions but the Feishu card rendered label-only
// because forwardSelect only handled string-form options.
func TestForwardSelect_ObjectOptionsExtractsLabelAndDescription(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	s.forwardSelect("sel-3", map[string]any{
		"title": "Pick a database",
		"options": []any{
			map[string]any{
				"label":       "PostgreSQL",
				"description": "Recommended for production",
			},
			map[string]any{
				"label":       "SQLite",
				"description": "Lightweight file-based",
			},
			map[string]any{
				"label":       "MySQL",
				"description": "Popular open-source",
			},
		},
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evts))
	}
	evt := evts[0]
	if evt.ToolName != "extension_select" {
		t.Fatalf("ToolName = %q, want extension_select", evt.ToolName)
	}
	if len(evt.Questions) != 1 {
		t.Fatalf("expected 1 question, got %d", len(evt.Questions))
	}
	q := evt.Questions[0]
	if q.Question != "Pick a database" {
		t.Errorf("Question = %q, want %q", q.Question, "Pick a database")
	}

	want := []core.UserQuestionOption{
		{Label: "PostgreSQL", Description: "Recommended for production"},
		{Label: "SQLite", Description: "Lightweight file-based"},
		{Label: "MySQL", Description: "Popular open-source"},
	}
	if len(q.Options) != len(want) {
		t.Fatalf("expected %d options, got %d", len(want), len(q.Options))
	}
	for i, opt := range q.Options {
		if opt.Label != want[i].Label {
			t.Errorf("option[%d].Label = %q, want %q", i, opt.Label, want[i].Label)
		}
		if opt.Description != want[i].Description {
			t.Errorf("option[%d].Description = %q, want %q",
				i, opt.Description, want[i].Description)
		}
	}
}

// TestForwardConfirm_RoutesAsRegularPermission verifies that extension_confirm
// is forwarded as a regular permission request (no Questions field) so the
// engine renders an Allow/Deny card rather than a Yes/No question card. This
// matches the UX of other agents' permission prompts.
func TestForwardConfirm_RoutesAsRegularPermission(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	s.forwardConfirm("cfm-1", map[string]any{
		"title":   "Allow rm -rf?",
		"message": "This is destructive",
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evts))
	}
	evt := evts[0]
	if evt.Type != core.EventPermissionRequest {
		t.Fatalf("Type = %s, want EventPermissionRequest", evt.Type)
	}
	if evt.ToolName != "extension_confirm" {
		t.Errorf("ToolName = %q, want extension_confirm", evt.ToolName)
	}
	if len(evt.Questions) != 0 {
		t.Errorf("Questions = %d, want 0 (extension_confirm must NOT route through AskUserQuestion)", len(evt.Questions))
	}
	if evt.ToolInput != "Allow rm -rf?: This is destructive" {
		t.Errorf("ToolInput = %q, want %q", evt.ToolInput, "Allow rm -rf?: This is destructive")
	}
	raw := evt.ToolInputRaw
	if raw["title"] != "Allow rm -rf?" || raw["message"] != "This is destructive" || raw["method"] != "confirm" {
		t.Errorf("ToolInputRaw = %v, want title/message/method set", raw)
	}
}

func TestForwardConfirm_MessageOnly(t *testing.T) {
	s := newTestSession(true)
	defer s.cancel()

	s.forwardConfirm("cfm-2", map[string]any{
		"message": "Allow this?",
	})

	evts := drainEvents(s)
	if len(evts) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evts))
	}
	evt := evts[0]
	if evt.ToolName != "extension_confirm" {
		t.Errorf("ToolName = %q, want extension_confirm", evt.ToolName)
	}
	if len(evt.Questions) != 0 {
		t.Errorf("Questions = %d, want 0", len(evt.Questions))
	}
	if evt.ToolInput != ": Allow this?" {
		t.Errorf("ToolInput = %q, want %q", evt.ToolInput, ": Allow this?")
	}
}

// ── lastAskQuestionAnswer helper ───────────────────────────

func TestLastAskQuestionAnswer(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]any
		want string
	}{
		{"nil", nil, ""},
		{"no answers key", map[string]any{"foo": "bar"}, ""},
		{"empty answers", map[string]any{"answers": map[string]any{}}, ""},
		{"single answer", map[string]any{"answers": map[string]any{"Q?": "Yes"}}, "Yes"},
		{"multiple answers returns any value", map[string]any{"answers": map[string]any{"Q1?": "A", "Q2?": "B"}}, ""},
		{"non-string value ignored", map[string]any{"answers": map[string]any{"Q?": 42}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := lastAskQuestionAnswer(tt.in)
			if tt.name == "multiple answers returns any value" {
				// Map iteration is non-deterministic; the function logs a
				// warning and returns the first string value found.
				if got != "A" && got != "B" {
					t.Errorf("got %q, want A or B", got)
				}
				return
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPiSession_Events(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	ch := s.Events()
	if ch == nil {
		t.Fatal("Events() returned nil")
	}
}

func TestPiSession_Close(t *testing.T) {
	s, _ := newPiSession(context.Background(), "echo", nil, "/tmp", "", "default", "", false, "", nil)

	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if s.Alive() {
		t.Error("session should not be alive after Close()")
	}
}

// ── Full event stream simulation ─────────────────────────────

func TestHandleEvent_FullConversation(t *testing.T) {
	s := newTestSession(true) // RPC completes at agent_settled.
	defer s.cancel()

	openPromptedRPCTurn(s)
	// Simulate a full pi conversation: session → thinking → text → tool → tool result → text → done
	events := []map[string]any{
		{"type": "session", "id": "conv-123"},
		{"type": "agent_start"},
		{"type": "turn_start"},
		{"type": "message_start"},
		{"type": "message_update", "assistantMessageEvent": map[string]any{
			"type": "thinking_delta", "delta": "I need to ",
		}},
		{"type": "message_update", "assistantMessageEvent": map[string]any{
			"type": "thinking_delta", "delta": "list files.",
		}},
		{"type": "message_update", "assistantMessageEvent": map[string]any{
			"type": "thinking_end",
		}},
		{"type": "message_update", "assistantMessageEvent": map[string]any{
			"type":         "toolcall_end",
			"contentIndex": float64(1),
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "thinking"},
					map[string]any{"type": "toolCall", "name": "bash", "arguments": map[string]any{"command": "ls"}},
				},
			},
		}},
		{"type": "message_end", "message": map[string]any{
			"role": "assistant", "stopReason": "toolUse",
		}},
		{"type": "message_end", "message": map[string]any{
			"role": "toolResult", "toolName": "bash",
			"content": []any{map[string]any{"type": "text", "text": "file1.go"}},
		}},
		{"type": "turn_end"},
		{"type": "turn_start"},
		{"type": "message_update", "assistantMessageEvent": map[string]any{
			"type": "text_delta", "delta": "Here are your files.",
		}},
		{"type": "message_end", "message": map[string]any{
			"role": "assistant", "stopReason": "stop",
		}},
		{"type": "turn_end"},
		{"type": "agent_end"},
		{"type": "agent_settled"},
	}

	for _, ev := range events {
		s.handleEvent(ev)
	}

	evts := drainEvents(s)

	// Expected: thinking(accumulated), tool_use, tool_result, text, result(agent_settled)
	if len(evts) != 5 {
		var types []string
		for _, e := range evts {
			types = append(types, string(e.Type))
		}
		t.Fatalf("got %d events %v, want 5 (thinking, tool_use, tool_result, text, result)", len(evts), types)
	}

	if evts[0].Type != core.EventThinking || evts[0].Content != "I need to list files." {
		t.Errorf("evts[0] = %+v, want EventThinking(I need to list files.)", evts[0])
	}
	if evts[1].Type != core.EventToolUse || evts[1].ToolName != "bash" {
		t.Errorf("evts[1] = %+v, want EventToolUse(bash)", evts[1])
	}
	if evts[2].Type != core.EventToolResult || evts[2].Content != "file1.go" {
		t.Errorf("evts[2] = %+v, want EventToolResult(file1.go)", evts[2])
	}
	if evts[3].Type != core.EventText || evts[3].Content != "Here are your files." {
		t.Errorf("evts[3] = %+v, want EventText(Here are your files.)", evts[3])
	}
	if evts[4].Type != core.EventResult || !evts[4].Done {
		t.Errorf("evts[4] = %+v, want EventResult{Done:true}", evts[4])
	}

	if s.CurrentSessionID() != "conv-123" {
		t.Errorf("sessionID = %q", s.CurrentSessionID())
	}
}

// ── readLoop with real process ───────────────────────────────

func TestPiSession_ReadLoopWithEcho(t *testing.T) {
	// Feed a complete Pi RPC run through the real JSONL reader.
	sessionJSON, _ := json.Marshal(map[string]any{"type": "session", "id": "echo-sess"})
	textJSON, _ := json.Marshal(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "hi"},
	})
	agentStartJSON, _ := json.Marshal(map[string]any{"type": "agent_start"})
	agentEndJSON, _ := json.Marshal(map[string]any{"type": "agent_end"})
	agentSettledJSON, _ := json.Marshal(map[string]any{"type": "agent_settled"})

	// Build one long string with all events separated by newlines
	allData := string(sessionJSON) + "\n" + string(agentStartJSON) + "\n" + string(textJSON) + "\n" + string(agentEndJSON) + "\n" + string(agentSettledJSON) + "\n"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s := &piSession{
		cmd:           "echo",
		workDir:       t.TempDir(),
		rpc:           true,
		events:        make(chan core.Event, 64),
		rpcReady:      make(chan struct{}),
		extPending:    make(map[string]string),
		extPendingRev: make(map[string]string),
		extMethod:     make(map[string]string),
	}
	s.alive.Store(true)
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.modelsCW = nil
	// The fed transcript is a complete user-prompt run, so open the turn
	// ownership a real prompt ACK would establish before its events.
	openPromptedRPCTurn(s)

	// Create a pipe and feed the data through it
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	go func() {
		_, _ = w.Write([]byte(allData))
		_ = w.Close()
	}()

	// Prevent close from trying to kill a process
	s.rpcCmd = nil

	s.wg.Add(1)
	go s.readLoopRPC(r)

	// Wait for session event
	select {
	case <-s.rpcReady:
	case <-ctx.Done():
		t.Fatal("rpcReady timeout")
	}

	// Collect events with timeout
	var evts []core.Event
loop:
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				break loop
			}
			evts = append(evts, ev)
			if ev.Type == core.EventResult {
				break loop
			}
		case <-ctx.Done():
			t.Fatal("timeout waiting for events")
		}
	}

	s.cancel()
	s.wg.Wait()

	// Should have at least a text event and a result event (from agent_settled).
	hasText := false
	hasResult := false
	for _, ev := range evts {
		if ev.Type == core.EventText && ev.Content == "hi" {
			hasText = true
		}
		if ev.Type == core.EventResult {
			hasResult = true
		}
	}
	if !hasText {
		t.Error("missing text event")
	}
	if !hasResult {
		t.Error("missing result event (from agent_settled)")
	}
	if s.CurrentSessionID() != "echo-sess" {
		t.Errorf("sessionID = %q, want echo-sess", s.CurrentSessionID())
	}
}

// ── loadModelsContextWindows ─────────────────────────────────

func TestLoadModelsContextWindows(t *testing.T) {
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	t.Cleanup(func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	})

	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)

	modelsJSON := map[string]any{
		"providers": map[string]any{
			"provider-a": map[string]any{
				"models": []any{
					map[string]any{"id": "model-alpha", "contextWindow": float64(128_000)},
					map[string]any{"id": "model-beta", "contextWindow": float64(200_000)},
				},
			},
			"provider-b": map[string]any{
				"models": []any{
					map[string]any{"id": "model-gamma", "contextWindow": float64(1_000_000)},
				},
			},
		},
	}
	data, _ := json.Marshal(modelsJSON)
	if err := os.WriteFile(filepath.Join(tmpDir, "models.json"), data, 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}

	m := loadModelsContextWindows()
	if m == nil {
		t.Fatal("loadModelsContextWindows returned nil")
	}

	// Bare IDs.
	if m["model-alpha"] != 128_000 {
		t.Errorf("model-alpha = %d, want 128_000", m["model-alpha"])
	}
	if m["model-beta"] != 200_000 {
		t.Errorf("model-beta = %d, want 200_000", m["model-beta"])
	}
	if m["model-gamma"] != 1_000_000 {
		t.Errorf("model-gamma = %d, want 1_000_000", m["model-gamma"])
	}

	// Fully-qualified provider/ID.
	if m["provider-a/model-alpha"] != 128_000 {
		t.Errorf("provider-a/model-alpha = %d, want 128_000", m["provider-a/model-alpha"])
	}
	if m["provider-b/model-gamma"] != 1_000_000 {
		t.Errorf("provider-b/model-gamma = %d, want 1_000_000", m["provider-b/model-gamma"])
	}
}

func TestLoadModelsContextWindows_FileNotFound(t *testing.T) {
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	t.Cleanup(func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	})

	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	// No models.json written.

	m := loadModelsContextWindows()
	if m != nil {
		t.Errorf("expected nil for missing models.json, got %v", m)
	}
}

func TestLoadModelsContextWindows_MalformedJSON(t *testing.T) {
	savedEnv := os.Getenv("PI_CODING_AGENT_DIR")
	t.Cleanup(func() {
		if savedEnv != "" {
			_ = os.Setenv("PI_CODING_AGENT_DIR", savedEnv)
		} else {
			_ = os.Unsetenv("PI_CODING_AGENT_DIR")
		}
	})

	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	if err := os.WriteFile(filepath.Join(tmpDir, "models.json"), []byte("{invalid"), 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}

	m := loadModelsContextWindows()
	if m != nil {
		t.Errorf("expected nil for malformed JSON, got %v", m)
	}
}

// ── handleAgentEnd ───────────────────────────────────────────

func TestHandleAgentEnd(t *testing.T) {
	s := newTestSession()
	defer s.cancel()
	s.modelsCW = map[string]int{
		"test-model":               200_000,
		"test-provider/test-model": 200_000,
	}

	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "hello"},
				},
			},
			map[string]any{
				"role":  "assistant",
				"model": "test-model",
				"content": []any{
					map[string]any{"type": "text", "text": "hi there"},
				},
				"usage": map[string]any{
					"input":      float64(5000),
					"output":     float64(300),
					"cacheRead":  float64(40000),
					"cacheWrite": float64(2000),
				},
			},
		},
	})

	usage := s.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil after agent_end with usage")
	}

	// UsedTokens = input + cacheWrite + cacheRead (mirrors claudecode pattern).
	wantUsed := 5000 + 2000 + 40000 // 47000
	if usage.UsedTokens != wantUsed {
		t.Errorf("UsedTokens = %d, want %d", usage.UsedTokens, wantUsed)
	}
	// TotalTokens = UsedTokens + output.
	wantTotal := wantUsed + 300 // 47300
	if usage.TotalTokens != wantTotal {
		t.Errorf("TotalTokens = %d, want %d", usage.TotalTokens, wantTotal)
	}
	if usage.InputTokens != 5000 {
		t.Errorf("InputTokens = %d, want 5000", usage.InputTokens)
	}
	if usage.OutputTokens != 300 {
		t.Errorf("OutputTokens = %d, want 300", usage.OutputTokens)
	}
	if usage.CachedInputTokens != 40000 {
		t.Errorf("CachedInputTokens = %d, want 40000", usage.CachedInputTokens)
	}
	if usage.CacheCreationInputTokens != 2000 {
		t.Errorf("CacheCreationInputTokens = %d, want 2000", usage.CacheCreationInputTokens)
	}
	if usage.ContextWindow != 200_000 {
		t.Errorf("ContextWindow = %d, want 200_000", usage.ContextWindow)
	}
}

func TestHandleAgentEnd_NoMessages(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type":     "agent_end",
		"messages": []any{},
	})

	if s.GetContextUsage() != nil {
		t.Error("GetContextUsage should be nil when agent_end has no messages")
	}
}

func TestHandleAgentEnd_NoAssistantMessage(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "hello"},
				},
			},
		},
	})

	if s.GetContextUsage() != nil {
		t.Error("GetContextUsage should be nil when no assistant message exists")
	}
}

func TestHandleAgentEnd_NoUsage(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role":  "assistant",
				"model": "test-model",
				"content": []any{
					map[string]any{"type": "text", "text": "hi"},
				},
				// no "usage" key
			},
		},
	})

	if s.GetContextUsage() != nil {
		t.Error("GetContextUsage should be nil when assistant message has no usage")
	}
}

func TestHandleAgentEnd_FallbackContextWindow(t *testing.T) {
	s := newTestSession()
	defer s.cancel()
	// Empty modelsCW (no entry for "unknown-model").
	s.modelsCW = map[string]int{}

	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role":  "assistant",
				"model": "unknown-model",
				"usage": map[string]any{
					"input":      float64(1000),
					"output":     float64(100),
					"cacheRead":  float64(0),
					"cacheWrite": float64(0),
				},
			},
		},
	})

	usage := s.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil")
	}
	if usage.ContextWindow != 200_000 {
		t.Errorf("ContextWindow = %d, want 200_000 (fallback)", usage.ContextWindow)
	}
}

func TestHandleAgentEnd_NilModelsCW(t *testing.T) {
	s := newTestSession()
	defer s.cancel()
	// modelsCW is nil (not loaded).
	s.modelsCW = nil

	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role":  "assistant",
				"model": "any-model",
				"usage": map[string]any{
					"input":      float64(500),
					"output":     float64(50),
					"cacheRead":  float64(0),
					"cacheWrite": float64(0),
				},
			},
		},
	})

	usage := s.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil")
	}
	if usage.ContextWindow != 200_000 {
		t.Errorf("ContextWindow = %d, want 200_000 (nil-map fallback)", usage.ContextWindow)
	}
}

// ── GetContextUsage ──────────────────────────────────────────

func TestGetContextUsage_NilBeforeAgentEnd(t *testing.T) {
	s := newTestSession()
	defer s.cancel()

	if usage := s.GetContextUsage(); usage != nil {
		t.Errorf("GetContextUsage should be nil before any agent_end, got %+v", usage)
	}
}

func TestGetContextUsage_ReturnsCopy(t *testing.T) {
	s := newTestSession()
	defer s.cancel()
	s.modelsCW = map[string]int{"m": 100_000}

	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role":  "assistant",
				"model": "m",
				"usage": map[string]any{
					"input":      float64(100),
					"output":     float64(50),
					"cacheRead":  float64(0),
					"cacheWrite": float64(0),
				},
			},
		},
	})

	u1 := s.GetContextUsage()
	u2 := s.GetContextUsage()
	if u1 == u2 {
		t.Error("GetContextUsage should return different pointers (copy)")
	}
	if u1.UsedTokens != u2.UsedTokens {
		t.Error("copies should have same values")
	}
}

func TestHandleAgentEnd_WalksBackwardsForLastAssistant(t *testing.T) {
	s := newTestSession()
	defer s.cancel()
	s.modelsCW = map[string]int{"model-a": 100_000, "model-b": 200_000}

	// Two assistant messages — only the last one's usage should be captured.
	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role":  "assistant",
				"model": "model-a",
				"usage": map[string]any{
					"input":  float64(100),
					"output": float64(10),
				},
			},
			map[string]any{
				"role":  "assistant",
				"model": "model-b",
				"usage": map[string]any{
					"input":      float64(8000),
					"output":     float64(500),
					"cacheRead":  float64(3000),
					"cacheWrite": float64(1000),
				},
			},
		},
	})

	usage := s.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil")
	}
	// Should use model-b (last assistant), not model-a.
	if usage.ContextWindow != 200_000 {
		t.Errorf("ContextWindow = %d, want 200_000 (from model-b)", usage.ContextWindow)
	}
	if usage.InputTokens != 8000 {
		t.Errorf("InputTokens = %d, want 8000 (from model-b)", usage.InputTokens)
	}
	if usage.OutputTokens != 500 {
		t.Errorf("OutputTokens = %d, want 500 (from model-b)", usage.OutputTokens)
	}
}

func TestHandleAgentEnd_SkipsAssistantWithoutUsage(t *testing.T) {
	s := newTestSession()
	defer s.cancel()
	s.modelsCW = map[string]int{"real-model": 500_000}

	// First assistant has no usage, second has usage — walk backwards should
	// skip the first and pick the second.
	s.handleEvent(map[string]any{
		"type": "agent_end",
		"messages": []any{
			map[string]any{
				"role":  "assistant",
				"model": "no-usage-model",
				// no "usage"
			},
			map[string]any{
				"role":  "assistant",
				"model": "real-model",
				"usage": map[string]any{
					"input":      float64(3000),
					"output":     float64(200),
					"cacheRead":  float64(1000),
					"cacheWrite": float64(500),
				},
			},
		},
	})

	usage := s.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil — should have found the second assistant")
	}
	if usage.ContextWindow != 500_000 {
		t.Errorf("ContextWindow = %d, want 500_000", usage.ContextWindow)
	}
	if usage.InputTokens != 3000 {
		t.Errorf("InputTokens = %d, want 3000", usage.InputTokens)
	}
}

// ── model catalog merge (models.json + models-store.json) ────

// writePiModelFiles writes settings.json (optional, nil to skip),
// models.json (custom providers) and models-store.json (catalog) into a
// fresh temp PI_CODING_AGENT_DIR.
func writePiModelFiles(t *testing.T, settings, custom, store any) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	write := func(name string, v any) {
		if v == nil {
			return
		}
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write("settings.json", settings)
	write("models.json", custom)
	write("models-store.json", store)
}

// glmTeamProvider mimics the user's custom models.json provider
// "zai-coding-team" (GLM models where only low/high/max are mapped).
func glmTeamProvider() map[string]any {
	return map[string]any{
		"name":    "ZAI Coding Plan (Team)",
		"baseUrl": "https://open.bigmodel.cn/api/coding/paas/v4",
		"api":     "openai-completions",
		"models": []any{
			map[string]any{
				"id":        "glm-5.3",
				"name":      "GLM-5.3 (Team)",
				"reasoning": true,
				"thinkingLevelMap": map[string]any{
					"off": nil, "minimal": nil, "low": "low",
					"medium": nil, "high": "high", "xhigh": nil, "max": "max",
				},
				"contextWindow": 1000000,
			},
			map[string]any{
				"id":               "glm-5.3-flash",
				"name":             "GLM-5.3-Flash (Team)",
				"reasoning":        true,
				"thinkingLevelMap": map[string]any{"low": "low", "high": "high", "max": "max"},
			},
		},
	}
}

// TestAvailableModels_MergesCustomProviders is a regression test for the bug
// where the /model list only read models-store.json, so user-defined
// providers from models.json (e.g. a second GLM provider "zai-coding-team"
// next to the catalog's "zai-coding-cn") were missing entirely.
func TestAvailableModels_MergesCustomProviders(t *testing.T) {
	writePiModelFiles(t,
		map[string]any{"enabledModels": []string{}},
		map[string]any{"providers": map[string]any{"zai-coding-team": glmTeamProvider()}},
		map[string]any{
			"zai-coding-cn": map[string]any{
				"models": []any{map[string]any{"id": "glm-5.3", "name": "GLM-5.3"}},
			},
			"deepseek": map[string]any{
				"models": []any{map[string]any{"id": "deepseek-flash", "name": "DeepSeek V4.1 Flash"}},
			},
		},
	)

	a := &Agent{}
	models := a.AvailableModels(context.Background())
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.Name
	}
	for _, want := range []string{"zai-coding-team/glm-5.3", "zai-coding-team/glm-5.3-flash", "zai-coding-cn/glm-5.3", "deepseek/deepseek-flash"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("AvailableModels() missing %q, got %v", want, names)
		}
	}
}

// TestAvailableModels_CustomOverridesCatalogModel verifies custom models.json
// defs replace same-id catalog entries instead of duplicating them.
func TestAvailableModels_CustomOverridesCatalogModel(t *testing.T) {
	writePiModelFiles(t,
		map[string]any{"enabledModels": []string{}},
		map[string]any{"providers": map[string]any{
			"deepseek": map[string]any{"models": []any{
				map[string]any{"id": "deepseek-flash", "name": "Custom Flash"},
			}},
		}},
		map[string]any{
			"deepseek": map[string]any{"models": []any{
				map[string]any{"id": "deepseek-flash", "name": "Catalog Flash"},
				map[string]any{"id": "deepseek-v4-pro", "name": "DeepSeek V4 Pro"},
			}},
		},
	)

	a := &Agent{}
	models := a.AvailableModels(context.Background())
	if len(models) != 2 {
		t.Fatalf("AvailableModels() = %+v, want 2 models", models)
	}
	byName := map[string]core.ModelOption{}
	for _, m := range models {
		byName[m.Name] = m
	}
	if got := byName["deepseek/deepseek-flash"]; got.Alias != "Custom Flash" {
		t.Errorf("deepseek/deepseek-flash Alias = %q, want custom override %q", got.Alias, "Custom Flash")
	}
	if _, ok := byName["deepseek/deepseek-v4-pro"]; !ok {
		t.Errorf("AvailableModels() missing catalog model deepseek/deepseek-v4-pro: %+v", models)
	}
}

// ── model-aware reasoning efforts ────────────────────────────

// TestAvailableReasoningEfforts_DeepSeekFlashIncludesMax is a regression
// test for the bug where /reasoning hardcoded
// ["off","minimal","low","medium","high","xhigh"] for every model: it lacked
// "max" entirely and ignored the per-model thinkingLevelMap that pi-ai's
// getSupportedThinkingLevels uses. deepseek-flash maps low/high/max, so the
// offered levels must be exactly off/low/high/max.
func TestAvailableReasoningEfforts_DeepSeekFlashIncludesMax(t *testing.T) {
	writePiModelFiles(t,
		nil,
		nil,
		map[string]any{
			"deepseek": map[string]any{"models": []any{
				map[string]any{
					"id":        "deepseek-flash",
					"name":      "DeepSeek V4.1 Flash",
					"reasoning": true,
					"thinkingLevelMap": map[string]any{
						"minimal": nil, "low": "low", "medium": nil, "high": "high", "max": "max",
					},
				},
			}},
		},
	)

	a := &Agent{}
	a.SetModel("deepseek/deepseek-flash")

	want := []string{"off", "low", "high", "max"}
	got := a.AvailableReasoningEfforts()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("AvailableReasoningEfforts() = %v, want %v", got, want)
	}
}

func TestAvailableReasoningEfforts_ModelAware(t *testing.T) {
	tests := []struct {
		name  string
		model string
		want  []string
	}{
		{
			// glm-5.3 maps only low/high/max; off is explicitly null.
			name:  "glm explicit null off unsupported",
			model: "zai-coding-team/glm-5.3",
			want:  []string{"low", "high", "max"},
		},
		{
			name:  "non-reasoning model only off",
			model: "deepseek/cheap-chat",
			want:  []string{"off"},
		},
		{
			name:  "reasoning without map defaults without xhigh/max",
			model: "other/r1",
			want:  []string{"off", "minimal", "low", "medium", "high"},
		},
		{
			name:  "unknown model falls back to full list",
			model: "foo/bar",
			want:  []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"},
		},
		{
			name:  "thinking suffix is stripped",
			model: "zai-coding-team/glm-5.3:high",
			want:  []string{"low", "high", "max"},
		},
	}

	writePiModelFiles(t,
		nil,
		map[string]any{"providers": map[string]any{"zai-coding-team": glmTeamProvider()}},
		map[string]any{
			"deepseek": map[string]any{"models": []any{
				map[string]any{"id": "cheap-chat", "name": "Cheap Chat"},
			}},
			"other": map[string]any{"models": []any{
				map[string]any{"id": "r1", "name": "R1", "reasoning": true},
			}},
		},
	)

	a := &Agent{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a.SetModel(tt.model)
			got := a.AvailableReasoningEfforts()
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Fatalf("AvailableReasoningEfforts(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// TestSupportedThinkingLevels_BareIDPrefersDefaultProvider verifies a bare
// model id resolves against settings.json defaultProvider first, so both
// GLM providers' identically-named models stay distinguishable.
func TestSupportedThinkingLevels_BareIDPrefersDefaultProvider(t *testing.T) {
	writePiModelFiles(t,
		map[string]any{"defaultProvider": "zai-coding-team"},
		map[string]any{"providers": map[string]any{"zai-coding-team": glmTeamProvider()}},
		map[string]any{
			"zai-coding-cn": map[string]any{"models": []any{
				map[string]any{
					"id": "glm-5.3", "name": "GLM-5.3", "reasoning": true,
					"thinkingLevelMap": map[string]any{
						"off": "off", "minimal": "minimal", "low": "low",
						"medium": "medium", "high": "high",
					},
				},
			}},
		},
	)

	provider, m, ok := lookupModelDef("glm-5.3")
	if !ok {
		t.Fatal("lookupModelDef(glm-5.3) not found")
	}
	if provider != "zai-coding-team" {
		t.Fatalf("lookupModelDef resolved provider %q, want zai-coding-team (defaultProvider)", provider)
	}
	if got := thinkingLevelsForDef(m); fmt.Sprint(got) != fmt.Sprint([]string{"low", "high", "max"}) {
		t.Fatalf("levels = %v, want [low high max]", got)
	}
}

// ── model reference ":<thinking>" suffix ─────────────────────

// writeSuffixCatalog writes a models.json with one reasoning model and one
// model whose ID itself ends in a thinking-level name.
func writeSuffixCatalog(t *testing.T) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", tmpDir)
	data, _ := json.Marshal(map[string]any{
		"providers": map[string]any{
			"acme": map[string]any{"models": []any{
				map[string]any{"id": "deep", "reasoning": true},
				map[string]any{"id": "turbo:max", "reasoning": true, "thinkingLevelMap": map[string]any{"max": "max"}},
			}},
		},
	})
	if err := os.WriteFile(filepath.Join(tmpDir, "models.json"), data, 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}
}

// Regression test: a model reference such as "provider/model:high" was
// canonicalised to "provider/model" and the ":high" suffix was silently
// dropped, so pi ran at its default thinking level instead of "high".
func TestModelRefThinkingSuffix(t *testing.T) {
	writeSuffixCatalog(t)

	tests := []struct {
		name         string
		opts         map[string]any
		wantModel    string
		wantThinking string
	}{
		{"qualified suffix", map[string]any{"model": "acme/deep:high"}, "acme/deep", "high"},
		{"bare id suffix", map[string]any{"model": "deep:Medium"}, "acme/deep", "medium"},
		{"explicit thinking wins", map[string]any{"model": "acme/deep:high", "thinking": "low"}, "acme/deep", "low"},
		{"no suffix", map[string]any{"model": "acme/deep"}, "acme/deep", ""},
		// A colon that is part of the model ID is not a suffix.
		{"level-named id", map[string]any{"model": "acme/turbo:max"}, "acme/turbo:max", ""},
		// Unresolvable references are passed to pi verbatim; pi parses the
		// suffix itself.
		{"unresolvable", map[string]any{"model": "other/custom:high"}, "other/custom:high", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts["cmd"] = "echo"
			ag, err := New(tt.opts)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			a := ag.(*Agent)
			if got := a.GetModel(); got != tt.wantModel {
				t.Errorf("GetModel() = %q, want %q", got, tt.wantModel)
			}
			if got := a.GetReasoningEffort(); got != tt.wantThinking {
				t.Errorf("GetReasoningEffort() = %q, want %q", got, tt.wantThinking)
			}
			sess, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatalf("StartSession() error = %v", err)
			}
			t.Cleanup(func() {
				if err := sess.Close(); err != nil {
					t.Errorf("Close() error = %v", err)
				}
			})
			ps := sess.(*piSession)
			if ps.model != tt.wantModel || ps.thinking != tt.wantThinking {
				t.Errorf("session model/thinking = %q/%q, want %q/%q", ps.model, ps.thinking, tt.wantModel, tt.wantThinking)
			}
		})
	}
}

func TestSetModelThinkingSuffix(t *testing.T) {
	writeSuffixCatalog(t)

	a := &Agent{thinking: "low"}
	// A suffix on the newly selected model is the latest explicit choice.
	a.SetModel("acme/deep:high")
	if a.GetModel() != "acme/deep" || a.GetReasoningEffort() != "high" {
		t.Fatalf("after SetModel(acme/deep:high): model/thinking = %q/%q, want acme/deep/high", a.GetModel(), a.GetReasoningEffort())
	}
	// Switching without a suffix keeps the current level.
	a.SetModel("acme/deep")
	if a.GetModel() != "acme/deep" || a.GetReasoningEffort() != "high" {
		t.Fatalf("after SetModel(acme/deep): model/thinking = %q/%q, want acme/deep/high", a.GetModel(), a.GetReasoningEffort())
	}
}

func TestAttachmentDir_PiUsesCustomDirAndPropagates(t *testing.T) {
	workDir := t.TempDir()
	attachDir := filepath.Join(t.TempDir(), "pi-attachments")
	ag, err := New(map[string]any{
		"cmd":            "echo",
		"work_dir":       workDir,
		"attachment_dir": attachDir,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a := ag.(*Agent)
	if got := a.WorkspaceAgentOptions()["attachment_dir"]; got != attachDir {
		t.Fatalf("WorkspaceAgentOptions()[attachment_dir] = %v, want %q", got, attachDir)
	}
	sess, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	ps := sess.(*piSession)
	wantPrefix := attachDir + string(filepath.Separator) + "pi_"
	if !strings.HasPrefix(ps.attachDir, wantPrefix) {
		t.Fatalf("piSession.attachDir = %q, want prefix %q", ps.attachDir, wantPrefix)
	}
}
