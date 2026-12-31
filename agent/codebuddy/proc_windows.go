//go:build windows

package codebuddy

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// prepareCmdForKill is a no-op on Windows; taskkill /T handles the tree.
func prepareCmdForKill(cmd *exec.Cmd) {}

// signalProcessGroup terminates the process tree with taskkill /T (SIGTERM
// has no direct Windows equivalent).
func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return killTree(cmd.Process.Pid)
}

// forceKillCmd force-terminates the process tree (taskkill /T /F).
func forceKillCmd(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return killTree(cmd.Process.Pid)
}

func killTree(pid int) error {
	pidStr := strconv.Itoa(pid)
	for _, args := range [][]string{
		{"taskkill", "/T", "/F", "/PID", pidStr},
		{"taskkill", "/T", "/F", "/PID", pidStr},
	} {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := cmd.Run(); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}
