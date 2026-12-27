//go:build !linux && !windows && !darwin

package core

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
)

func currentBootID() string {
	return "posix"
}

func ledgerProcStartTime(_ int) (string, bool) {
	return "", false
}

func ledgerProcPGID(pid int) int {
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid <= 0 {
		return 0
	}
	return pgid
}

func ledgerPIDExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func ledgerIdentityMatches(_ ProcessIdentity) bool {
	return false
}

func collectVerifiedOrphanTargets(_ ChildProcessIdentity, _ string, _ string, _ string, _ int, _ map[int]bool, _ bool) []ProcessIdentity {
	return nil
}

func killVerifiedLedgerPID(pid int, expectedStart string) error {
	return sendVerifiedSignal(pid, expectedStart, "SIGKILL")
}

func sendVerifiedSignal(pid int, expectedStart, signal string) error {
	switch strings.ToUpper(strings.TrimSpace(signal)) {
	case "SIGTERM", "SIGKILL":
	default:
		return fmt.Errorf("unsupported signal %q", signal)
	}
	if pid <= 1 || expectedStart == "" {
		return fmt.Errorf("refusing unverified signal to pid %d", pid)
	}
	// On platforms where start_time cannot be re-verified from the kernel,
	// never issue a blind kill.
	return nil
}
