package rovo

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestRovoDefaults(t *testing.T) {
	// Only the ACP factory's executable lookup needs a file on PATH.
	dir := t.TempDir()
	bin := "rovo"
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, bin), nil, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	for _, opts := range []map[string]any{nil, {"cmd": " ", "display_name": " "}, {"cmd": "rovo acp"}} {
		a, err := core.CreateAgent("rovo", opts)
		if err != nil {
			t.Fatal(err)
		}
		if a.Name() != "rovo" {
			t.Fatalf("agent name = %q", a.Name())
		}
		info := a.(core.AgentDoctorInfo)
		if info.CLIBinaryName() != "rovo" || info.CLIDisplayName() != "Rovo" {
			t.Fatalf("unexpected doctor info: %s / %s", info.CLIBinaryName(), info.CLIDisplayName())
		}
		got := a.(core.WorkspaceAgentOptionSnapshotter).WorkspaceAgentOptions()
		cmd, prefix := core.ParseCmdOpts(got, "")
		args, _ := got["args"].([]string)
		if cmd != "rovo" || !reflect.DeepEqual(append(prefix, args...), []string{"acp"}) {
			t.Fatalf("expected rovo acp, got %v", got)
		}
		if _, ok := opts["args"]; ok {
			t.Fatal("factory mutated project options")
		}
	}
}

func TestRovoOverrides(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a, err := core.CreateAgent("rovo", map[string]any{
		"cmd":          []any{bin},
		"args":         []any{"acp", "--config-file", "my config.yml"},
		"display_name": "Team Rovo",
		"work_dir":     dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := a.(core.WorkspaceAgentOptionSnapshotter).WorkspaceAgentOptions()
	want := []string{"acp", "--config-file", "my config.yml"}
	if cmd, _ := core.ParseCmdOpts(got, ""); cmd != bin || !reflect.DeepEqual(got["args"], want) || got["display_name"] != "Team Rovo" {
		t.Fatalf("lost ACP options: %v", got)
	}
	if got := a.(core.WorkDirSwitcher).GetWorkDir(); got != dir {
		t.Fatalf("work_dir = %q, want %q", got, dir)
	}
}

func TestRovoMissingCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := core.CreateAgent("rovo", nil); err == nil || !strings.Contains(err.Error(), "rovo") || !strings.Contains(err.Error(), "PATH") {
		t.Fatalf("expected missing rovo error, got %v", err)
	}
}

func TestRovoWorkspaceCommand(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cmd  []any
		want []string
	}{
		{"inline subcommand", []any{bin, "acp"}, []string{"acp"}},
		{"wrapper", []any{bin, "run", "path with spaces/rovo"}, []string{"run", "path with spaces/rovo", "acp"}},
		{"inline flags", []any{bin, "acp", "--site-url", "example"}, []string{"acp", "--site-url", "example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{"cmd": tc.cmd}
			for range 2 {
				a, err := core.CreateAgent("rovo", opts)
				if err != nil {
					t.Fatal(err)
				}
				opts = a.(core.WorkspaceAgentOptionSnapshotter).WorkspaceAgentOptions()
				cmd, prefix := core.ParseCmdOpts(opts, "")
				args, _ := opts["args"].([]string)
				if got := append(prefix, args...); cmd != bin || !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("workspace command = %q %q, want %q %q", cmd, got, bin, tc.want)
				}
			}
		})
	}
}
