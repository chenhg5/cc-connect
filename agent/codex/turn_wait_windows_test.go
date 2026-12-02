package codex

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"github.com/chenhg5/cc-connect/core"
)

func TestCodexExecEarlyResumeLeavesWindowsLauncherAlive(t *testing.T) {
	cs, workDir, rollout := newExitFixture(t, "retained", "0.172.0", true)
	// Warm up the process/pipe runtime before comparing resource counts.
	sendExitFixture(t, cs, "second")
	waitForTurnExitEvent(t, cs, core.EventResult)
	waitForCodexTurnIdle(t, cs)
	if err := os.WriteFile(rollout, []byte(exitFixtureRollout), 0o600); err != nil {
		t.Fatal(err)
	}

	beforeHandles, beforeGoroutines := windowsProcessHandleCount(t), runtime.NumGoroutine()
	for _, stream := range []string{"stdout", "stderr", "both-1", "both-2", "both-3"} {
		sendExitFixture(t, cs, stream)
		waitForTurnExitEvent(t, cs, core.EventResult)
		waitForCodexTurnIdle(t, cs)
	}
	assertExitRollout(t, rollout, false)
	afterHandles, afterGoroutines := windowsProcessHandleCount(t), runtime.NumGoroutine()
	t.Logf("parent handles %d -> %d, goroutines %d -> %d", beforeHandles, afterHandles, beforeGoroutines, afterGoroutines)
	if afterHandles > beforeHandles+2 || afterGoroutines > beforeGoroutines+1 {
		t.Fatal("repeated retained pipes left parent handles or goroutines")
	}

	sendExitFixture(t, cs, "second")
	waitForTurnExitEvent(t, cs, core.EventResult)
	waitForCodexTurnIdle(t, cs)
	assertExitRollout(t, rollout, true)
	for _, stream := range []string{"stdout", "stderr", "both-1", "both-2", "both-3"} {
		waitForFileEquals(t, filepath.Join(workDir, "holder-"+stream), "alive")
	}
	releaseExitFixture(t, workDir)
	for _, stream := range []string{"stdout", "stderr", "both-1", "both-2", "both-3"} {
		waitForFileEquals(t, filepath.Join(workDir, "launcher-"+stream), "done")
		waitForFileEquals(t, filepath.Join(workDir, "holder-"+stream), "done")
	}
}

func windowsProcessHandleCount(t *testing.T) uint32 {
	t.Helper()
	getCount := syscall.NewLazyDLL("kernel32.dll").NewProc("GetProcessHandleCount")
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		t.Fatal(err)
	}
	var count uint32
	if ok, _, err := getCount.Call(uintptr(process), uintptr(unsafe.Pointer(&count))); ok == 0 {
		t.Fatal(err)
	}
	return count
}
