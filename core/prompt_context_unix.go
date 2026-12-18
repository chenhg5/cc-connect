//go:build !windows

package core

import (
	"errors"
	"os/exec"
	"syscall"
)

// preparePromptContextCmd runs the prompt context command in its own process
// group and makes cancellation (timeout or engine shutdown) kill the whole
// group, so children started by the shell do not outlive the request.
func preparePromptContextCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
}
