//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package core

import "os/exec"

// Keep CommandContext's direct-process cancellation where a private process
// group is unavailable.
func configureHookProcess(_ *exec.Cmd) {}
