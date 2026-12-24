//go:build linux

package core

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func currentBootID() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func ledgerProcStartTime(pid int) (string, bool) {
	start, zombie, ok := procStartTime(pid)
	if !ok || zombie || start == 0 {
		return "", false
	}
	return strconv.FormatUint(start, 10), true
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
	_, zombie, ok := procStartTime(pid)
	return ok && !zombie
}

func ledgerIdentityMatches(expected ProcessIdentity) bool {
	if expected.PID <= 0 || expected.StartTime == "" {
		return false
	}
	got, ok := ledgerProcStartTime(expected.PID)
	return ok && got == expected.StartTime
}

func parseStartTicks(s string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return v
}

// collectVerifiedOrphanTargets gathers live descendants (leaves first) rooted at
// root (or members of its dedicated process group / session activity tag) that
// were started at or after root.StartTime, preventing PID-reuse false kills.
func collectVerifiedOrphanTargets(root ChildProcessIdentity, sessionKey, project, dataDir string, selfPID int, protectedPIDs map[int]bool, allowEnvTag bool) []ProcessIdentity {
	rootStart := parseStartTicks(root.StartTime)
	if rootStart == 0 {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	type procSnap struct {
		pid   int
		ppid  int
		pgid  int
		start uint64
	}
	byPID := make(map[int]procSnap)
	byPPID := make(map[int][]int)
	selfPGID := ledgerProcPGID(selfPID)
	ownGroup := root.PGID == root.PID && root.PGID > 1 && root.PGID != selfPGID

	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "stat"))
		if err != nil {
			continue
		}
		i := bytes.LastIndexByte(raw, ')')
		if i < 0 {
			continue
		}
		fields := strings.Fields(string(raw[i+1:]))
		if len(fields) < 20 {
			continue
		}
		if fields[0] == "Z" || fields[0] == "X" {
			continue
		}
		ppid, err1 := strconv.Atoi(fields[1])
		pgid, err2 := strconv.Atoi(fields[2])
		start, err3 := strconv.ParseUint(fields[19], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || start == 0 {
			continue
		}
		snap := procSnap{pid: pid, ppid: ppid, pgid: pgid, start: start}
		byPID[pid] = snap
		byPPID[ppid] = append(byPPID[ppid], pid)
	}

	protected := expandProtectedPIDs(protectedPIDs, byPPID)
	if protected[root.PID] {
		return nil
	}

	// BFS from root.PID, accepting only children started >= parent start time.
	var ordered []ProcessIdentity
	seen := map[int]bool{root.PID: true}
	queue := []int{root.PID}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		parentStart := rootStart
		if p, ok := byPID[parent]; ok {
			parentStart = p.start
		}
		for _, child := range byPPID[parent] {
			if seen[child] || protected[child] {
				continue
			}
			cs := byPID[child]
			if cs.start < parentStart {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
			ordered = append(ordered, ProcessIdentity{
				PID:       child,
				StartTime: strconv.FormatUint(cs.start, 10),
			})
		}
	}

	// Include dedicated process-group members and (only when no live owner holds
	// the same session_key) session-tagged detached grandchildren started >= rootStart.
	for pid, snap := range byPID {
		if seen[pid] || protected[pid] || snap.start < rootStart {
			continue
		}
		match := ownGroup && snap.pgid == root.PGID
		if !match && allowEnvTag && sessionKey != "" && dataDir != "" {
			match = pidTaggedForSession(pid, sessionKey, project, dataDir)
		}
		if match {
			seen[pid] = true
			ordered = append(ordered, ProcessIdentity{
				PID:       pid,
				StartTime: strconv.FormatUint(snap.start, 10),
			})
		}
	}

	// Reverse so deepest leaves are signaled before parents.
	for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
		ordered[i], ordered[j] = ordered[j], ordered[i]
	}
	return ordered
}

// killVerifiedLedgerPID sends sig (or SIGKILL via killVerifiedLedgerPID) ONLY
// when pid's live start_time matches expectedStart. Uses pidfd_open +
// pidfd_send_signal on Linux 5.1+ to eliminate the read-to-signal TOCTOU race.
func killVerifiedLedgerPID(pid int, expectedStart string) error {
	return signalVerifiedLedgerPID(pid, expectedStart, syscall.SIGKILL)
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
	return signalVerifiedLedgerPID(pid, expectedStart, sig)
}

func signalVerifiedLedgerPID(pid int, expectedStart string, sig syscall.Signal) error {
	if pid <= 1 || expectedStart == "" {
		return fmt.Errorf("refusing unverified signal to pid %d", pid)
	}
	if !ledgerIdentityMatches(ProcessIdentity{PID: pid, StartTime: expectedStart}) {
		return nil
	}
	if fd, err := unix.PidfdOpen(pid, 0); err == nil {
		defer func() { _ = unix.Close(fd) }()
		if !ledgerIdentityMatches(ProcessIdentity{PID: pid, StartTime: expectedStart}) {
			return nil
		}
		err = unix.PidfdSendSignal(fd, sig, nil, 0)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if !errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.EPERM) {
			return fmt.Errorf("pidfd_send_signal %d: %w", pid, err)
		}
	}
	if !ledgerIdentityMatches(ProcessIdentity{PID: pid, StartTime: expectedStart}) {
		return nil
	}
	if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill %d: %w", pid, err)
	}
	return nil
}

// killSessionCgroupRel atomically kills and removes a delegated session cgroup
// identified by its relative cgroup v2 path (must live under a /sessions/ dir).
func killSessionCgroupRel(cgroupRel string) error {
	rawTrimmed := strings.TrimSpace(cgroupRel)
	if rawTrimmed == "" || strings.Contains(rawTrimmed, "..") {
		return fmt.Errorf("refusing non-session cgroup path %q", cgroupRel)
	}
	clean := filepath.Clean(rawTrimmed)
	if clean == "" || clean == "." || !strings.HasPrefix(clean, "/") ||
		strings.Contains(clean, "..") || !strings.Contains(clean, "/sessions/") ||
		strings.HasSuffix(clean, "/sessions") {
		return fmt.Errorf("refusing non-session cgroup path %q", cgroupRel)
	}
	root := filepath.Clean(cgroupFSRoot)
	dir := filepath.Join(root, clean)
	if !strings.HasPrefix(dir, root+"/") {
		return fmt.Errorf("cgroup path escapes root: %q", cgroupRel)
	}
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if kills, own := cgroupOOM(clean); kills > 0 {
		noteCgroupOOM(clean, own > 0)
	}
	if err := writeCgroupFile(filepath.Join(dir, "cgroup.kill"), "1"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cgroup.kill %s: %w", clean, err)
	}
	for range 200 {
		raw, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err == nil {
			if pop, ok := parseCgroupEventCounter(string(raw), "populated"); ok && pop == 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := removeCgroupTree(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if raw, rerr := os.ReadFile(filepath.Join(dir, "cgroup.events")); rerr == nil {
			if pop, ok := parseCgroupEventCounter(string(raw), "populated"); ok && pop > 0 {
				return fmt.Errorf("cgroup %s still populated after kill: %w", clean, err)
			}
		}
	}
	return nil
}
