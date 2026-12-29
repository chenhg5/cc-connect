//go:build darwin

package core

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func currentBootID() string {
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "kern.boottime").Output()
	if err != nil {
		return "darwin"
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "darwin"
	}
	return s
}

func ledgerProcStartTime(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	out, err := exec.Command("/bin/ps", "-o", "state=,lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return "", false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", false
	}
	if strings.HasPrefix(fields[0], "Z") {
		return "", false
	}
	return strings.Join(fields[1:], " "), true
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

func ledgerIdentityMatches(expected ProcessIdentity) bool {
	if expected.PID <= 0 || expected.StartTime == "" {
		return false
	}
	got, ok := ledgerProcStartTime(expected.PID)
	return ok && got == expected.StartTime
}

func collectVerifiedOrphanTargets(root ChildProcessIdentity, _ string, _ string, _ string, selfPID int, protectedPIDs map[int]bool, _ bool) []ProcessIdentity {
	if root.PID <= 1 {
		return nil
	}
	out, err := exec.Command("/bin/ps", "-ax", "-o", "pid=,ppid=,pgid=,state=,lstart=").Output()
	if err != nil {
		return nil
	}
	type snap struct {
		pid   int
		ppid  int
		pgid  int
		start string
	}
	byPPID := make(map[int][]int)
	byPID := make(map[int]snap)
	selfPGID := ledgerProcPGID(selfPID)
	ownGroup := root.PGID == root.PID && root.PGID > 1 && root.PGID != selfPGID

	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || pid <= 1 || pid == selfPID {
			continue
		}
		if strings.HasPrefix(fields[3], "Z") {
			continue
		}
		start := strings.Join(fields[4:], " ")
		byPID[pid] = snap{pid: pid, ppid: ppid, pgid: pgid, start: start}
		byPPID[ppid] = append(byPPID[ppid], pid)
	}

	protected := expandProtectedPIDs(protectedPIDs, byPPID)
	if protected[root.PID] {
		return nil
	}

	var ordered []ProcessIdentity
	seen := map[int]bool{root.PID: true}
	queue := []int{root.PID}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range byPPID[parent] {
			if seen[child] || protected[child] {
				continue
			}
			cs := byPID[child]
			seen[child] = true
			queue = append(queue, child)
			ordered = append(ordered, ProcessIdentity{PID: child, StartTime: cs.start})
		}
	}
	if ownGroup {
		for pid, s := range byPID {
			if !seen[pid] && !protected[pid] && s.pgid == root.PGID {
				seen[pid] = true
				ordered = append(ordered, ProcessIdentity{PID: pid, StartTime: s.start})
			}
		}
	}
	for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
		ordered[i], ordered[j] = ordered[j], ordered[i]
	}
	return ordered
}

func killVerifiedLedgerPID(pid int, expectedStart string) error {
	return sendVerifiedSignal(pid, expectedStart, "SIGKILL")
}

func sendVerifiedSignal(pid int, expectedStart, signal string) error {
	var sig syscall.Signal
	switch strings.ToUpper(strings.TrimSpace(signal)) {
	case "SIGTERM":
		sig = syscall.SIGTERM
	case "SIGKILL":
		sig = syscall.SIGKILL
	default:
		return fmt.Errorf("unsupported signal %q", signal)
	}
	if pid <= 1 || expectedStart == "" {
		return fmt.Errorf("refusing unverified signal to pid %d", pid)
	}
	if !ledgerIdentityMatches(ProcessIdentity{PID: pid, StartTime: expectedStart}) {
		return nil
	}
	if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill %d: %w", pid, err)
	}
	return nil
}
