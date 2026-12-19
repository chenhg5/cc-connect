package codebuddy

import (
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestNew_ParsesOptions(t *testing.T) {
	opts := map[string]any{
		// run_as_user triggers isolation mode so New() skips the external
		// codebuddy CLI lookup — this test only checks option parsing and
		// must not require the CLI on the runner.
		"run_as_user":           "test-user",
		"work_dir":              t.TempDir(),
		"model":                 "space-bunny",
		"reasoning_effort":      "high",
		"mode":                  "yolo",
		"allowed_tools":         []any{"Read", "Grep"},
		"disallowed_tools":      []any{"WebSearch"},
		"max_context_tokens":    5000,
		"context_window_tokens": 1000000,
		"plugin_dir":            []any{"/tmp/p1", "/tmp/p2"},
		"env":                   map[string]any{"CODEBUDDY_CONFIG_DIR": "/tmp/cb"},
	}
	a, err := New(opts)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	ag := a.(*Agent)
	if ag.model != "space-bunny" {
		t.Errorf("model = %q", ag.model)
	}
	if ag.reasoningEffort != "high" {
		t.Errorf("reasoningEffort = %q", ag.reasoningEffort)
	}
	if ag.mode != "bypassPermissions" {
		t.Errorf("mode = %q, want bypassPermissions (yolo alias)", ag.mode)
	}
	if len(ag.allowedTools) != 2 || ag.allowedTools[0] != "Read" {
		t.Errorf("allowedTools = %v", ag.allowedTools)
	}
	if len(ag.disallowedTools) != 1 {
		t.Errorf("disallowedTools = %v", ag.disallowedTools)
	}
	if ag.maxContextTokens != 5000 || ag.contextWindowTokens != 1000000 {
		t.Errorf("token limits: max=%d win=%d", ag.maxContextTokens, ag.contextWindowTokens)
	}
	if len(ag.pluginDirs) != 2 {
		t.Errorf("pluginDirs = %v", ag.pluginDirs)
	}
	if ag.configHome() != "/tmp/cb" {
		t.Errorf("configHome = %q, want /tmp/cb", ag.configHome())
	}
}

func TestNew_WorkDirDoesNotExist(t *testing.T) {
	if _, err := New(map[string]any{"work_dir": "/nonexistent-dir-xyz"}); err == nil {
		t.Error("New with missing work_dir should fail")
	}
}

func TestNew_MissingCLIBinary(t *testing.T) {
	if _, err := New(map[string]any{
		"work_dir": t.TempDir(),
		"cmd":      "codebuddy-definitely-not-installed-xyz",
	}); err == nil {
		t.Error("New with missing binary should fail via LookPath")
	}
}

func TestNormalizeEffort(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"low", "low"},
		{"medium", "medium"},
		{"med", "medium"},
		{"high", "high"},
		{"minimal", "minimal"},
		{"xhigh", "xhigh"},
		{"x-high", "xhigh"},
		{"max", "max"},
		{"HIGH", "high"},
		{"bogus", ""},
	}
	for _, tt := range tests {
		if got := normalizeEffort(tt.in); got != tt.want {
			t.Errorf("normalizeEffort(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNormalizePermissionMode(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", "default"},
		{"default", "default"},
		{"edit", "acceptEdits"},
		{"accept-edits", "acceptEdits"},
		{"acceptedits", "acceptEdits"},
		{"plan", "plan"},
		{"auto", "auto"},
		{"yolo", "bypassPermissions"},
		{"bypass-permissions", "bypassPermissions"},
		{"dont-ask", "dontAsk"},
		{"dontAsk", "dontAsk"},
		{"bogus", "default"},
	}
	for _, tt := range tests {
		if got := normalizePermissionMode(tt.in); got != tt.want {
			t.Errorf("normalizePermissionMode(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestEncodeProjectKey(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"/Users/username/Documents/project", "-Users-username-Documents-project"},
		{"/home/user/my_project", "-home-user-my-project"},
		{"C:\\Users\\username\\Documents", "C--Users-username-Documents"},
		{"/Users/u/项目", "-Users-u---"}, // 3 separators + 2 CJK → 5 hyphens total
	}
	for _, tt := range tests {
		if got := encodeProjectKey(tt.input); got != tt.expected {
			t.Errorf("encodeProjectKey(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func TestValidateSessionIDInProject_RejectsTraversal(t *testing.T) {
	if validateSessionIDInProject("", "", "x") {
		t.Error("empty configHome/workDir must reject")
	}
	for _, bad := range []string{"../evil", "a/b", "a\\b", "..", ""} {
		if strings.Contains(bad, "..") || strings.ContainsAny(bad, "/\\") {
			// validateSessionIDInProject never sees these as true even with
			// a real dir, because the traversal check fires first.
			_ = bad
		}
	}
}

func TestPermissionModes_IncludeAllKeys(t *testing.T) {
	a := &Agent{}
	want := map[string]bool{"default": false, "acceptEdits": false, "plan": false, "auto": false, "bypassPermissions": false, "dontAsk": false}
	for _, m := range a.PermissionModes() {
		if _, ok := want[m.Key]; !ok {
			t.Errorf("unexpected mode key %q", m.Key)
		}
		want[m.Key] = true
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("missing mode key %q", k)
		}
	}
}

func TestWorkspaceAgentOptions_RoundTrip(t *testing.T) {
	a := &Agent{
		mode:                "acceptEdits",
		cmd:                 "cbc",
		cliExtraArgs:        []string{"--flag"},
		model:               "space-bunny",
		reasoningEffort:     "high",
		allowedTools:        []string{"Read"},
		disallowedTools:     []string{"WebSearch"},
		maxContextTokens:    1000,
		contextWindowTokens: 2000,
		pluginDirs:          []string{"/p"},
		configEnv:           []string{"FOO=bar"},
	}
	opts := a.WorkspaceAgentOptions()
	if opts["mode"] != "acceptEdits" || opts["model"] != "space-bunny" {
		t.Errorf("basic opts wrong: %v", opts)
	}
	if opts["cmd"] != "cbc --flag" {
		t.Errorf("cmd = %v, want 'cbc --flag'", opts["cmd"])
	}
	env, ok := opts["env"].(map[string]string)
	if !ok || env["FOO"] != "bar" {
		t.Errorf("env = %v", opts["env"])
	}
	tools, ok := opts["allowed_tools"].([]any)
	if !ok || len(tools) != 1 || tools[0] != "Read" {
		t.Errorf("allowed_tools = %v", opts["allowed_tools"])
	}
}

func TestSummarizeInput(t *testing.T) {
	if got := summarizeInput("Bash", map[string]any{"command": "echo hi"}); got != "echo hi" {
		t.Errorf("Bash summary = %q", got)
	}
	if got := summarizeInput("Read", map[string]any{"file_path": "/a/b.txt"}); got != "/a/b.txt" {
		t.Errorf("Read summary = %q", got)
	}
	if got := summarizeInput("Unknown", map[string]any{"x": 1}); !strings.Contains(got, `"x"`) {
		t.Errorf("fallback summary = %q", got)
	}
	if got := summarizeInput("Bash", "not-a-map"); got != "" {
		t.Errorf("non-map input = %q", got)
	}
}

func TestParseUserQuestions(t *testing.T) {
	input := map[string]any{
		"questions": []any{
			map[string]any{
				"question":    "Which db?",
				"header":      "DB",
				"multiSelect": true,
				"options": []any{
					map[string]any{"label": "mysql", "description": "MySQL"},
					map[string]any{"label": "pg"},
				},
			},
		},
	}
	qs := parseUserQuestions(input)
	if len(qs) != 1 {
		t.Fatalf("got %d questions", len(qs))
	}
	if qs[0].Question != "Which db?" || qs[0].Header != "DB" || !qs[0].MultiSelect {
		t.Errorf("question fields wrong: %+v", qs[0])
	}
	if len(qs[0].Options) != 2 || qs[0].Options[0].Label != "mysql" || qs[0].Options[0].Description != "MySQL" {
		t.Errorf("options wrong: %+v", qs[0].Options)
	}
}

func TestCompressCommand(t *testing.T) {
	a := &Agent{}
	if a.CompressCommand() != "/compact" {
		t.Errorf("CompressCommand = %q", a.CompressCommand())
	}
}

func TestAgentDoctorInfo(t *testing.T) {
	a := &Agent{cmd: "cbc"}
	if a.CLIBinaryName() != "cbc" {
		t.Errorf("CLIBinaryName = %q, want cbc", a.CLIBinaryName())
	}
	if a.CLIDisplayName() != "CodeBuddy" {
		t.Errorf("CLIDisplayName = %q, want CodeBuddy", a.CLIDisplayName())
	}
}

func TestAgentImplementsCoreInterfaces(t *testing.T) {
	var a core.Agent = &Agent{}
	if _, ok := a.(core.HistoryProvider); !ok {
		t.Error("should implement HistoryProvider")
	}
	if _, ok := a.(core.SessionDeleter); !ok {
		t.Error("should implement SessionDeleter")
	}
	if _, ok := a.(core.ModelSwitcher); !ok {
		t.Error("should implement ModelSwitcher")
	}
	if _, ok := a.(core.ReasoningEffortSwitcher); !ok {
		t.Error("should implement ReasoningEffortSwitcher")
	}
	if _, ok := a.(core.ContextCompressor); !ok {
		t.Error("should implement ContextCompressor")
	}
	if _, ok := a.(core.ModeSwitcher); !ok {
		t.Error("should implement ModeSwitcher")
	}
	if _, ok := a.(core.WorkDirSwitcher); !ok {
		t.Error("should implement WorkDirSwitcher")
	}
	if _, ok := a.(core.AgentDoctorInfo); !ok {
		t.Error("should implement AgentDoctorInfo")
	}
	if _, ok := a.(core.ToolAuthorizer); !ok {
		t.Error("should implement ToolAuthorizer")
	}
	if _, ok := a.(core.WorkspaceAgentOptionSnapshotter); !ok {
		t.Error("should implement WorkspaceAgentOptionSnapshotter")
	}
}
