package mcode

import (
	"reflect"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestApplyDefaults_Empty(t *testing.T) {
	got := applyDefaults(nil)

	if got["cmd"] != "mcode" {
		t.Errorf("cmd = %v, want %q", got["cmd"], "mcode")
	}
	if want := []string{"acp"}; !reflect.DeepEqual(got["args"], want) {
		t.Errorf("args = %v, want %v", got["args"], want)
	}
	if got["display_name"] != "MiniMax Code" {
		t.Errorf("display_name = %v, want %q", got["display_name"], "MiniMax Code")
	}
}

func TestApplyDefaults_DoesNotMutateInput(t *testing.T) {
	in := map[string]any{"work_dir": "/tmp/ws"}
	_ = applyDefaults(in)
	if _, exists := in["cmd"]; exists {
		t.Errorf("input map was mutated: %v", in)
	}
}

func TestApplyDefaults_PreservesOverrides(t *testing.T) {
	in := map[string]any{
		"cmd":              "/custom/bin/mcode",
		"args":             []string{"acp", "--append-system-prompt", "concise"},
		"display_name":     "MiniMax Custom",
		"work_dir":         "/tmp/project",
		"mode":             "plan",
		"reasoning_effort": "high",
		"env":              map[string]any{"MINIMAX_DATA_DIR": "/tmp/mm"},
	}
	got := applyDefaults(in)

	if got["cmd"] != "/custom/bin/mcode" {
		t.Errorf("cmd = %v, want /custom/bin/mcode", got["cmd"])
	}
	if want := []string{"acp", "--append-system-prompt", "concise"}; !reflect.DeepEqual(got["args"], want) {
		t.Errorf("args = %v, want %v", got["args"], want)
	}
	if got["display_name"] != "MiniMax Custom" {
		t.Errorf("display_name = %v, want MiniMax Custom", got["display_name"])
	}
	if got["mode"] != "plan" {
		t.Errorf("mode = %v, want plan", got["mode"])
	}
	if got["reasoning_effort"] != "high" {
		t.Errorf("reasoning_effort = %v, want high", got["reasoning_effort"])
	}
}

func TestApplyDefaults_RespectsLegacyCommandKey(t *testing.T) {
	got := applyDefaults(map[string]any{
		"command": "/legacy/mcode",
		"args":    []string{},
	})
	if _, hasCmd := got["cmd"]; hasCmd {
		t.Errorf("cmd should not be injected when command is set: %v", got)
	}
	if got["command"] != "/legacy/mcode" {
		t.Errorf("command = %v, want /legacy/mcode", got["command"])
	}
	if want := []string{}; !reflect.DeepEqual(got["args"], want) {
		t.Errorf("args = %v, want empty slice", got["args"])
	}
}

func TestNew_NameAndDoctorInfo(t *testing.T) {
	ag, err := New(map[string]any{
		"cmd":      "true",
		"work_dir": t.TempDir(),
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	if ag.Name() != "mcode" {
		t.Errorf("Name() = %q, want %q", ag.Name(), "mcode")
	}

	doc, ok := ag.(core.AgentDoctorInfo)
	if !ok {
		t.Fatalf("Agent does not implement core.AgentDoctorInfo")
	}
	if doc.CLIDisplayName() != "MiniMax Code" {
		t.Errorf("CLIDisplayName() = %q, want %q", doc.CLIDisplayName(), "MiniMax Code")
	}
	if doc.CLIBinaryName() != "true" {
		t.Errorf("CLIBinaryName() = %q, want %q", doc.CLIBinaryName(), "true")
	}
}

func TestRegistryLookup(t *testing.T) {
	ag, err := core.CreateAgent("mcode", map[string]any{
		"cmd":      "true",
		"work_dir": t.TempDir(),
	})
	if err != nil {
		t.Fatalf("core.CreateAgent(mcode) error: %v", err)
	}
	if ag.Name() != "mcode" {
		t.Errorf("Name() = %q, want %q", ag.Name(), "mcode")
	}
}
