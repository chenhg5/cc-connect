//go:build linux

package codex

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/chenhg5/cc-connect/core"
)

// A process's environ only changes on exec, so its marker is read once per
// (pid, start time, comm): steady-state scans only read /proc/<pid>/stat. An
// exec keeping comm can leave a stale entry; an unmarked one only makes
// threads look active.
var procMarkerCache = struct {
	sync.Mutex
	m map[int]procMarker
}{m: make(map[int]procMarker)}

type procMarker struct {
	start, comm string
	marker      string
}

// listProcesses lists live processes with their thread marker. Processes of
// other users have no readable environ and so no marker; zombies and
// processes that exit mid-scan are skipped.
func listProcesses() ([]sharedProcInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("read /proc: %w", err)
	}
	procs := make([]sharedProcInfo, 0, len(entries))
	procMarkerCache.Lock()
	defer procMarkerCache.Unlock()
	live := make(map[int]procMarker, len(entries))
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		ppid, pgid, comm, state, start, ok := readProcStat(pid)
		if !ok || state == 'Z' || state == 'X' {
			continue
		}
		cached, hit := procMarkerCache.m[pid]
		if !hit || cached.start != start || cached.comm != comm {
			cached = procMarker{start: start, comm: comm, marker: readProcMarker(pid)}
		}
		live[pid] = cached
		procs = append(procs, sharedProcInfo{pid: pid, ppid: ppid, pgid: pgid, start: start, comm: comm, marker: cached.marker})
	}
	procMarkerCache.m = live
	return procs, nil
}

// readProcStat parses ppid, pgid, comm, state and start time; comm may hold
// spaces and parens.
func readProcStat(pid int) (ppid, pgid int, comm string, state byte, start string, ok bool) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, "", 0, "", false
	}
	open := bytes.IndexByte(raw, '(')
	closeIdx := bytes.LastIndexByte(raw, ')')
	if open < 0 || closeIdx < open {
		return 0, 0, "", 0, "", false
	}
	// After comm: state(3) ppid(4) pgrp(5) ... starttime(22), counted from field 3.
	fields := strings.Fields(string(raw[closeIdx+1:]))
	if len(fields) < 20 || len(fields[0]) == 0 {
		return 0, 0, "", 0, "", false
	}
	ppid, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, "", 0, "", false
	}
	pgid, err = strconv.Atoi(fields[2])
	if err != nil {
		pgid = 0
	}
	return ppid, pgid, string(raw[open+1 : closeIdx]), fields[0][0], fields[19], true
}

func readProcMarker(pid int) string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return ""
	}
	prefix := []byte(sharedThreadMarkerEnv + "=")
	for _, kv := range bytes.Split(raw, []byte{0}) {
		if bytes.HasPrefix(kv, prefix) {
			return string(kv[len(prefix):])
		}
	}
	return ""
}

// processExe is the base name of argv[0]; comm is truncated to 15 bytes.
func processExe(pid int) string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(raw) == 0 {
		return ""
	}
	if i := bytes.IndexByte(raw, 0); i >= 0 {
		raw = raw[:i]
	}
	return filepath.Base(string(raw))
}

func verifyProcessStart(pid int, expectedStart string) bool {
	if pid <= 0 || expectedStart == "" {
		return false
	}
	_, _, state, start, ok := func() (int, string, byte, string, bool) {
		ppid, _, comm, st, s, ok := readProcStat(pid)
		return ppid, comm, st, s, ok
	}()
	if !ok || state == 'Z' || state == 'X' {
		return false
	}
	return start == expectedStart
}

func termProcess(pid int, expectedStart string) error {
	if expectedStart == "" {
		return fmt.Errorf("refusing to signal pid %d without start-time identity", pid)
	}
	if !verifyProcessStart(pid, expectedStart) {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}

func killProcess(pid int, expectedStart string) error {
	return core.KillVerifiedPID(pid, expectedStart)
}

func termProcessGroup(pgid int) error {
	if pgid <= 1 {
		return nil
	}
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}

func killProcessGroup(pgid int) error {
	if pgid <= 1 {
		return nil
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}

func ownProcessGroup() int {
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		return 0
	}
	return pgid
}
