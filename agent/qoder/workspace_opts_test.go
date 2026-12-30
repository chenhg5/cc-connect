package qoder

import (
	"os"
	"reflect"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Multi-workspace mode rebuilds the agent from WorkspaceAgentOptions(). Without
// it the per-workspace qoder agent falls back to plain "qodercli" and loses the
// project's cmd, prefix args and env. Related to #1999.
func TestQoderWorkspaceAgent_PreservesProjectOptions(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	project, err := New(map[string]any{
		"cmd":   []string{bin, "--profile", "two words"},
		"env":   map[string]string{"QODER_TEST_VALUE": "a=b"},
		"model": "ultimate",
		"mode":  "yolo",
	})
	if err != nil {
		t.Fatalf("New(project): %v", err)
	}

	snapshotter, ok := project.(core.WorkspaceAgentOptionSnapshotter)
	if !ok {
		t.Fatal("qoder agent does not implement core.WorkspaceAgentOptionSnapshotter")
	}
	opts := snapshotter.WorkspaceAgentOptions()
	workspace := t.TempDir()
	opts["work_dir"] = workspace

	rebuilt, err := New(opts)
	if err != nil {
		t.Fatalf("New(workspace): %v", err)
	}
	got := rebuilt.(*Agent)

	if got.cmd != bin {
		t.Errorf("cmd = %q, want %q", got.cmd, bin)
	}
	if want := []string{"--profile", "two words"}; !reflect.DeepEqual(got.cliExtraArgs, want) {
		t.Errorf("cliExtraArgs = %q, want %q", got.cliExtraArgs, want)
	}
	if want := []string{"QODER_TEST_VALUE=a=b"}; !reflect.DeepEqual(got.configEnv, want) {
		t.Errorf("configEnv = %q, want %q", got.configEnv, want)
	}
	if got.model != "ultimate" || got.mode != "yolo" {
		t.Errorf("model, mode = %q, %q, want ultimate, yolo", got.model, got.mode)
	}
	if got.workDir != workspace {
		t.Errorf("workDir = %q, want %q", got.workDir, workspace)
	}
}

func TestQoderWorkspaceAgentOptions_OmitsEmptyFields(t *testing.T) {
	a := &Agent{cmd: "qodercli", mode: "default"}

	opts := a.WorkspaceAgentOptions()

	for _, key := range []string{"model", "env", "work_dir"} {
		if _, ok := opts[key]; ok {
			t.Errorf("opts[%q] should be omitted, got %v", key, opts[key])
		}
	}
}

func TestQoderWorkspaceAgentOptions_DoesNotAliasAgentState(t *testing.T) {
	a := &Agent{cmd: "qodercli", cliExtraArgs: []string{"--profile"}}

	opts := a.WorkspaceAgentOptions()
	opts["cmd"].([]string)[1] = "--changed"

	if a.cliExtraArgs[0] != "--profile" {
		t.Errorf("snapshot mutation leaked into agent: cliExtraArgs = %q", a.cliExtraArgs)
	}
}
