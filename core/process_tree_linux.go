//go:build linux

package core

import (
	"bufio"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func collectSessionProcessTree(
	harnessPid int,
	extraPids []int,
	cgroupRel string,
	sessionKey, project, dataDir string,
) []SessionProcessInfo {
	seen := make(map[int]bool)
	var pids []int
	addPID := func(pid int) {
		if pid > 1 && !seen[pid] {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}

	if harnessPid > 1 {
		addPID(harnessPid)
	}
	for _, pid := range extraPids {
		addPID(pid)
	}
	if cgroupRel != "" {
		cgDir := filepath.Join(cgroupFSRoot, cgroupRel)
		_ = filepath.WalkDir(cgDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if list, err := readCgroupProcs(path); err == nil {
				for _, pid := range list {
					addPID(pid)
				}
			}
			return nil
		})
	}
	if harnessPid > 1 {
		if desc, err := scanProcDescendants(harnessPid); err == nil {
			for _, d := range desc {
				addPID(d.pid)
			}
		}
	}
	if sessionKey != "" && dataDir != "" {
		if entries, err := os.ReadDir("/proc"); err == nil {
			for _, ent := range entries {
				pid, err := strconv.Atoi(ent.Name())
				if err != nil || pid <= 1 || seen[pid] {
					continue
				}
				if pidTaggedForSession(pid, sessionKey, project, dataDir) {
					addPID(pid)
				}
			}
		}
	}

	out := make([]SessionProcessInfo, 0, len(pids))
	for _, pid := range pids {
		if info, ok := readSessionProcessInfo(pid, harnessPid); ok {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].PID == harnessPid) != (out[j].PID == harnessPid) {
			return out[i].PID == harnessPid
		}
		return out[i].PID < out[j].PID
	})
	return out
}

func readSessionProcessInfo(pid, harnessPid int) (SessionProcessInfo, bool) {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	statRaw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return SessionProcessInfo{}, false
	}
	open := bytes.IndexByte(statRaw, '(')
	closeIdx := bytes.LastIndexByte(statRaw, ')')
	if open < 0 || closeIdx < open {
		return SessionProcessInfo{}, false
	}
	comm := string(statRaw[open+1 : closeIdx])
	fields := strings.Fields(string(statRaw[closeIdx+1:]))
	if len(fields) < 20 {
		return SessionProcessInfo{}, false
	}
	stateChar := fields[0]
	ppid, err1 := strconv.Atoi(fields[1])
	pgid, err2 := strconv.Atoi(fields[2])
	startTicks, err3 := strconv.ParseUint(fields[19], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || startTicks == 0 {
		return SessionProcessInfo{}, false
	}

	var argv []string
	if rawCmd, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil && len(rawCmd) > 0 {
		argv = strings.Split(strings.TrimRight(string(rawCmd), "\x00"), "\x00")
	}
	cmd := formatDiagnosticCommand(comm, argv)

	var anonBytes uint64
	if f, err := os.Open(filepath.Join(dir, "status")); err == nil {
		anonBytes = parseProcStatusAnonBytes(f)
		_ = f.Close()
	}

	return SessionProcessInfo{
		PID:       pid,
		PPID:      ppid,
		PGID:      pgid,
		StartTime: strconv.FormatUint(startTicks, 10),
		Command:   cmd,
		State:     stateChar,
		AnonBytes: anonBytes,
		Role:      classifyProcessRoleFromArgv(pid, harnessPid, comm, argv),
	}, true
}

// parseProcStatusAnonBytes reads RssAnon from /proc/<pid>/status when present;
// kernels without RssAnon (such as gVisor) fall back to VmRSS.
func parseProcStatusAnonBytes(r io.Reader) uint64 {
	var vmRSS uint64
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "RssAnon:"):
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				if kb, err := strconv.ParseUint(parts[1], 10, 64); err == nil {
					return kb * 1024
				}
			}
			return 0
		case strings.HasPrefix(line, "VmRSS:"):
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				if kb, err := strconv.ParseUint(parts[1], 10, 64); err == nil {
					vmRSS = kb * 1024
				}
			}
		}
	}
	return vmRSS
}
