//go:build windows

package codex

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func supportsEarlyResume(ctx context.Context, command string, extraArgs []string, bin, dir string, env []string) bool {
	switch strings.ToLower(command) {
	case "", "codex", "codex.cmd", "codex.exe":
	default:
		return false
	}
	if len(extraArgs) != 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, bin, "--version")
	probe.Dir, probe.Env = dir, env
	prepareCmdForKill(probe)
	probe.WaitDelay = 250 * time.Millisecond
	output, err := probe.Output()
	return err == nil && hasExecWriterLock(string(output))
}

// Waiting on an owned handle in short polls lets us drop the wait without
// terminating a live process or leaving a goroutine blocked in Cmd.Wait.
func startTurnWait(cmd *exec.Cmd, earlyResume bool) (<-chan error, chan<- struct{}) {
	if !earlyResume {
		return waitForTurnProcess(cmd), nil
	}
	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		// A fast exit can race OpenProcess. Fall back to waiting normally.
		return waitForTurnProcess(cmd), nil
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		defer close(done)
		defer syscall.CloseHandle(handle)
		for {
			status, err := syscall.WaitForSingleObject(handle, 0)
			if err != nil || status == syscall.WAIT_OBJECT_0 {
				done <- cmd.Wait()
				return
			}
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return done, stop
}
