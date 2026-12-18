//go:build !windows

package core

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// processGone reports whether pid has exited (missing, or a zombie waiting to
// be reaped by init).
func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return os.IsNotExist(err)
	}
	// Field 3 (state) follows the ")" that closes the command name.
	if i := strings.LastIndexByte(string(stat), ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] == 'Z'
	}
	return false
}

func TestApplyPromptContextTimeoutKillsChildProcesses(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	e := newTestEngine()
	// The shell starts a long-running child and waits on it; the timeout must
	// take the child down too, not only sh.
	mustSetPromptContext(t, e, `sleep 30 & echo $! > '`+pidFile+`'; wait`, 300*time.Millisecond)

	if got := e.applyPromptContext("hello", "hello", "u1", "Alice", "telegram", "k", "c"); got != "hello" {
		t.Fatalf("applyPromptContext() = %q, want original content", got)
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad child pid %q: %v", raw, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	deadline := time.Now().Add(2 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("child process %d still running after the prompt context timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
