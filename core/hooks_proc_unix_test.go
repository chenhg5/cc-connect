//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package core

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHookCommandTimeoutReclaimsProcessGroup(t *testing.T) {
	manager, pidsPath := blockingCommandHook(t, string(HookEventMessageReceived), 1)
	manager.Emit(HookEvent{Event: HookEventMessageReceived})
	shellPID, childPID := awaitHookProcesses(t, pidsPath)
	assertHookProcessesReaped(t, shellPID, childPID)
}

func TestHookCommandStopReclaimsProcessGroup(t *testing.T) {
	env := newCUJEnv(t)
	manager, pidsPath := blockingCommandHook(t, string(HookEventPermissionRequested), 15)
	env.engine.SetHooks(manager)
	env.agent.setNextSessionEvents([]Event{
		{Type: EventPermissionRequest, RequestID: "review", ToolName: "Read", ToolInput: "sample"},
	}, 0)

	env.userSends("tester", "read example")
	shellPID, childPID := awaitHookProcesses(t, pidsPath)
	env.userSends("tester", "/stop")
	assertHookProcessesReaped(t, shellPID, childPID)
}

func blockingCommandHook(t *testing.T, event string, timeout int) (*HookManager, string) {
	t.Helper()
	pidsPath := filepath.Join(t.TempDir(), "pids")
	command := fmt.Sprintf("sleep 30 & child=$!; printf '%%s %%s\\n' \"$$\" \"$child\" > %s; wait", shellQuote(pidsPath))
	return NewHookManager("test", []HookConfig{
		{Event: event, Type: "command", Command: command, Timeout: timeout, Async: boolPtr(false)},
	}, "sh", "-c", ""), pidsPath
}

func awaitHookProcesses(t *testing.T, pidsPath string) (int, int) {
	t.Helper()
	var shellPID, childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidsPath)
		if err == nil {
			if _, err := fmt.Sscan(string(data), &shellPID, &childPID); err == nil && shellPID > 1 && childPID > 1 {
				t.Cleanup(func() {
					for _, pid := range []int{childPID, shellPID} {
						if hookProcessRunning(pid) {
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					}
				})
				return shellPID, childPID
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("hook did not record the shell and child process IDs")
	return 0, 0
}

func assertHookProcessesReaped(t *testing.T, shellPID, childPID int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(shellPID, 0), syscall.ESRCH) && !hookProcessRunning(childPID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(shellPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("direct hook process was not reaped: %v", err)
	}
	if hookProcessRunning(childPID) {
		t.Error("command hook descendant is still running after its owner stopped or the hook timed out")
	}
}

func hookProcessRunning(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return false
	}
	// An orphan may briefly be a zombie until its new parent reaps it.
	status, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}
	return !strings.HasPrefix(strings.TrimSpace(string(status)), "Z")
}

func TestHookCommandCompletesNormally(t *testing.T) {
	path := filepath.Join(t.TempDir(), "completed")
	manager := NewHookManager("test", []HookConfig{
		{Event: string(HookEventMessageReceived), Type: "command", Command: "printf done > " + shellQuote(path), Timeout: 5, Async: boolPtr(false)},
	}, "sh", "-c", "")
	manager.Emit(HookEvent{Event: HookEventMessageReceived})
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "done" {
		t.Fatalf("completed hook wrote %q, error %v", data, err)
	}
}
