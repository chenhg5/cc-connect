//go:build windows

package claudecode

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/chenhg5/cc-connect/internal/taskkill"
)

// createNoWindow creates a Windows console application without a visible
// console window and without attaching it to the parent's console.
// Mirrors agent/codex/proc_windows.go.
const createNoWindow uint32 = 0x08000000

// prepareCmdForKill puts the spawned child into a new process group with its
// own hidden console so that taskkill /T can later terminate the entire
// descendant tree and console Ctrl+C broadcasts aimed at cc-connect's console
// cannot reach the agent child (or its supervisor). Without CREATE_NO_WINDOW,
// a child spawned with CREATE_NEW_PROCESS_GROUP alone still shares its
// parent's console. Stdio communication is unaffected because agent sessions
// use stdin/stdout pipes, and taskkill /T targets the process tree rather than
// console control signals.
//
// Mirrors the pattern used by agent/codex/proc_windows.go.
func prepareCmdForKill(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow
}

// taskkillCommand builds a taskkill /T invocation that does not attach to or
// open a visible console window. Mirrors agent/codex/proc_windows.go.
func taskkillCommand(pid int, force bool) *exec.Cmd {
	args := []string{"/T"}
	if force {
		args = append(args, "/F")
	}
	args = append(args, "/PID", strconv.Itoa(pid))
	command := exec.Command("taskkill", args...)
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return command
}

// signalProcessGroup is a graceful best-effort equivalent of forceKillCmd
// on Windows: taskkill without /F asks the target to close cleanly. Falls
// back to cmd.Process.Signal if taskkill is unavailable.
func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	killCmd := taskkillCommand(cmd.Process.Pid, false)
	output, err := killCmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if taskkill.IsNotRunning(err) {
		return nil
	}
	if killErr := cmd.Process.Signal(sig); killErr == nil || errors.Is(killErr, os.ErrProcessDone) {
		return nil
	}
	return fmt.Errorf("taskkill failed: %w: %s", err, processKillOutput(output))
}

// forceKillCmd taskkill /T /F's the entire descendant tree rooted at cmd.
func forceKillCmd(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	killCmd := taskkillCommand(cmd.Process.Pid, true)
	output, err := killCmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if taskkill.IsNotRunning(err) {
		return nil
	}
	if killErr := cmd.Process.Kill(); killErr == nil || errors.Is(killErr, os.ErrProcessDone) {
		return nil
	} else {
		return fmt.Errorf("taskkill failed: %w: %s; process kill fallback failed: %w", err, processKillOutput(output), killErr)
	}
}

func processKillOutput(output []byte) string {
	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return "(empty output)"
	}
	return trimmed
}
