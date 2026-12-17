//go:build unix

package antigravity

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAntigravitySession_CancelAllowsSIGTERMCleanup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()
	origGrace := agyKillGrace
	agyKillGrace = time.Second
	defer func() { agyKillGrace = origGrace }()

	// Keep the shell itself ready for TERM. A foreground sleep can defer the trap.
	script := `
trap 'sleep 0.15; echo done > cleaned; exit 0' TERM
echo ready
while :; do :; done
`
	s, err := newAntigravitySession(t.Context(), "/bin/sh", []string{"-c", script}, workDir, "", "", "yolo", "resume", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Send("hang", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-s.Events():
		if strings.TrimSpace(ev.Content) != "ready" {
			t.Fatalf("expected ready after installing trap, got %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SIGTERM trap")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(workDir, "cleaned")); err != nil || string(data) != "done\n" {
		t.Fatalf("SIGTERM cleanup did not finish before Close returned: %q, %v", data, err)
	}
}

func TestAntigravitySession_CancelKillsProcessGroup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()

	origGrace := agyKillGrace
	agyKillGrace = 150 * time.Millisecond
	defer func() { agyKillGrace = origGrace }()

	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	cmdPath := filepath.Join(t.TempDir(), "spawn-child.sh")
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > %q\nwait\n", childPIDFile)
	if err := os.WriteFile(cmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	s, err := newAntigravitySession(context.Background(), cmdPath, nil, workDir, "", "", "yolo", "", nil, 0)
	if err != nil {
		t.Fatalf("newAntigravitySession: %v", err)
	}

	if err := s.Send("hang", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(childPIDFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		_ = s.Close()
		t.Fatal("timed out waiting for background child pid")
	}

	_ = s.Close()

	// Grandchild process in the same process group must be gone promptly after Close().
	dead := false
	checkDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(checkDeadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			dead = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("grandchild pid %d survived session Close()", childPID)
	}
}
