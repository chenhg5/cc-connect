package claudecode

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/internal/testutil/logbuf"
)

// Synthetic stand-in for hook output that must never reach a log. It is not a
// credential of any kind.
const hookStderrMarker = "synthetic-marker-value"

// failingHookCommand echoes the hook stdin — which carries tool input — to
// stderr and then fails, the way a misbehaving command hook does.
const failingHookCommand = "cat >&2; exit 1"

func TestRunHookCommandErrorOmitsHookStderr(t *testing.T) {
	_, err := runHookCommand(context.Background(), failingHookCommand, map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": hookStderrMarker},
	})
	if err == nil {
		t.Fatal("expected error for non-zero exit")
	}
	msg := err.Error()
	if strings.Contains(msg, hookStderrMarker) {
		t.Fatalf("hook error exposed hook stderr: %q", msg)
	}
	if !strings.Contains(msg, "exit status 1") {
		t.Errorf("hook error lost the exit status: %q", msg)
	}
	if !strings.Contains(msg, "stderr_len=") {
		t.Errorf("hook error lost the stderr length: %q", msg)
	}
	if strings.Contains(msg, "stderr_len=0)") {
		t.Errorf("hook error reported an empty stderr length: %q", msg)
	}
}

func TestTryHookWarningOmitsHookStderr(t *testing.T) {
	var logs logbuf.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	// Isolate from the developer's own Claude Code settings.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	dir := t.TempDir()
	claudeDir := filepath.Join(dir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := `{"hooks":{"PermissionRequest":[{"matcher":"*","hooks":[{"type":"command","command":"` +
		failingHookCommand + `"}]}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	r := newCCPermissionHookRunner(dir)
	hctx := hookContext{
		sessionID: "test-session",
		toolName:  "Bash",
		toolInput: map[string]any{"command": hookStderrMarker},
	}
	if _, ok := r.tryHook(context.Background(), hctx); ok {
		t.Fatal("expected fallthrough when the hook fails")
	}

	out := logs.String()
	if !strings.Contains(out, "ccHooks: hook command failed") {
		t.Fatalf("expected a hook failure warning, got %q", out)
	}
	if strings.Contains(out, hookStderrMarker) {
		t.Fatalf("hook failure warning exposed hook stderr: %q", out)
	}
	if !strings.Contains(out, "exit status 1") {
		t.Errorf("hook failure warning lost the exit status: %q", out)
	}
	if !strings.Contains(out, "stderr_len=") {
		t.Errorf("hook failure warning lost the stderr length: %q", out)
	}
}
