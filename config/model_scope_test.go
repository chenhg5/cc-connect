package config

import (
	"fmt"
	"strings"
	"testing"
)

const projectModelScopeFixture = `
[[projects]]
name = "beta"
%s

[projects.agent]
type = "codex"

[projects.agent.options]
work_dir = "/tmp/beta"

[[projects.platforms]]
type = "telegram"

[projects.platforms.options]
bot_token = "token_xxx"
`

func TestLoad_ModelScope(t *testing.T) {
	for _, tc := range []struct {
		line string
		want string
	}{
		{"", ""},
		{`model_scope = "global"`, "global"},
		{`model_scope = "session"`, "session"},
		{`model_scope = "Session"`, "Session"},
	} {
		cfg, err := Load(writeConfigFixture(t, fmt.Sprintf(projectModelScopeFixture, tc.line)))
		if err != nil {
			t.Fatalf("%q: Load returned error: %v", tc.line, err)
		}
		if got := cfg.Projects[0].ModelScope; got != tc.want {
			t.Fatalf("%q: model_scope = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestLoad_RejectsInvalidModelScope(t *testing.T) {
	_, err := Load(writeConfigFixture(t, fmt.Sprintf(projectModelScopeFixture, `model_scope = "workspace"`)))
	if err == nil {
		t.Fatal("expected error for invalid model_scope")
	}
	if !strings.Contains(err.Error(), "model_scope") {
		t.Fatalf("error = %q, want model_scope validation", err.Error())
	}
}
