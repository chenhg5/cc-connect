//go:build windows

package pi

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func prepareCmdForKill(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

// forceKillCmd delegates to exec.Cmd.Process.Kill on Windows.
// On Unix the build-constrained variant kills the process group.
// An already-exited child (e.g. pi shut down gracefully after stdin EOF
// and readLoopRPC raced us here) is not an error — same tolerance as the
// Unix variant — so the graceful path doesn't log spurious kill warnings.
func forceKillCmd(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}
