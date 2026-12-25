//go:build unix

package codex

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A child process can inherit codex exec's stdout after codex itself exits.
// The completed turn must release its writer before that unrelated child exits.
func TestIssue2470_CompletedTurnWithInheritedStdoutAllowsNextSend(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(workDir, "child.pid")
	startsFile := filepath.Join(workDir, "starts.txt")
	script := `#!/bin/sh
prompt=$(cat)
printf '%s\n' "$prompt" >> "$CODEX_STARTS_FILE"
if [ "$prompt" = first ]; then
  sleep 30 &
  echo $! > "$CODEX_CHILD_PID_FILE"
fi
printf '%s\n' '{"type":"thread.started","thread_id":"issue-2470-thread"}'
printf '%s\n' '{"type":"turn.completed"}'
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_CHILD_PID_FILE", pidFile)
	t.Setenv("CODEX_STARTS_FILE", startsFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cs, err := newCodexSession(context.Background(), "codex", nil, workDir, "", "", "", "issue-2470-thread", "", nil, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	if err := cs.Send("first", "", nil, nil); err != nil {
		t.Fatalf("first Send: %v", err)
	}
	waitForDoneResult(t, cs.Events())
	waitForFileContains(t, pidFile, "")
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(childPID, syscall.SIGKILL) }()

	followup := make(chan error, 1)
	go func() { followup <- cs.Send("second", "", nil, nil) }()
	select {
	case err := <-followup:
		if err != nil {
			t.Fatalf("second Send: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("second Send remained blocked after turn.completed while a child held stdout")
	}
	waitForFileLines(t, startsFile, 2)
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("background child was killed while releasing the completed turn: %v", err)
	}
	waitForDoneResult(t, cs.Events())
}

func TestIssue2470_StuckCodexProcessDoesNotKillBackgroundChild(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(workDir, "child.pid")
	startsFile := filepath.Join(workDir, "starts.txt")
	script := `#!/bin/sh
prompt=$(cat)
printf '%s\n' "$prompt" >> "$CODEX_STARTS_FILE"
if [ "$prompt" = first ]; then
  sleep 30 &
  echo $! > "$CODEX_CHILD_PID_FILE"
fi
printf '%s\n' '{"type":"turn.completed"}'
if [ "$prompt" = first ]; then sleep 30; fi
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_CHILD_PID_FILE", pidFile)
	t.Setenv("CODEX_STARTS_FILE", startsFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldGrace, oldWait := codexTurnEOFGrace, codexTurnProcessWaitTimeout
	codexTurnEOFGrace = 50 * time.Millisecond
	codexTurnProcessWaitTimeout = 100 * time.Millisecond
	defer func() {
		codexTurnEOFGrace, codexTurnProcessWaitTimeout = oldGrace, oldWait
	}()
	cs, err := newCodexSession(context.Background(), "codex", nil, workDir, "", "", "", "thread-stuck", "", nil, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	if err := cs.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitForDoneResult(t, cs.Events())
	waitForFileContains(t, pidFile, "")
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(childPID, syscall.SIGKILL) }()

	followup := make(chan error, 1)
	go func() { followup <- cs.Send("second", "", nil, nil) }()
	select {
	case err := <-followup:
		if err != nil {
			t.Fatalf("second Send: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Send blocked after bounded direct-process cleanup")
	}
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("background child was killed with codex process: %v", err)
	}
	waitForFileLines(t, startsFile, 2)
	waitForDoneResult(t, cs.Events())
}
