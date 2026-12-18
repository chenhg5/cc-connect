//go:build linux

package core

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var cgroupFSRoot = "/sys/fs/cgroup"

type procDescInfo struct {
	pid int
}

func procStartTime(pid int) (start uint64, zombie, ok bool) {
	if pid <= 0 {
		return 0, false, false
	}
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false, false
	}
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return 0, false, false
	}
	fields := strings.Fields(string(raw[i+1:]))
	if len(fields) < 20 {
		return 0, false, false
	}
	if fields[0] == "Z" {
		return 0, true, true
	}
	v, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || v == 0 {
		return 0, false, false
	}
	return v, false, true
}

func readCgroupUint(path string) (uint64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	return v, err == nil
}

func cgroupOOM(cgroup string) (kills, own uint64) {
	raw, err := os.ReadFile(filepath.Join(cgroupFSRoot, cgroup, "memory.events"))
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			kills, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		} else if v, ok := strings.CutPrefix(line, "oom "); ok {
			own, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		}
	}
	return kills, own
}

func noteCgroupOOM(_ string, _ bool) {}

func writeCgroupFile(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o644)
}

func readCgroupProcs(dir string) ([]int, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, field := range strings.Fields(string(raw)) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func removeCgroupTree(dir string) error {
	var dirs []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	if len(dirs) == 0 {
		return fs.ErrNotExist
	}
	var lastErr error
	for i := len(dirs) - 1; i >= 0; i-- {
		if rerr := os.Remove(dirs[i]); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			lastErr = rerr
		}
	}
	return lastErr
}

func scanProcDescendants(root int) ([]procDescInfo, error) {
	if root <= 0 {
		return nil, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	byPPID := make(map[int][]int)
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 1 {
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
		if len(fields) < 4 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid <= 0 {
			continue
		}
		byPPID[ppid] = append(byPPID[ppid], pid)
	}
	var out []procDescInfo
	seen := map[int]bool{root: true}
	queue := []int{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range byPPID[cur] {
			if seen[child] {
				continue
			}
			seen[child] = true
			out = append(out, procDescInfo{pid: child})
			queue = append(queue, child)
		}
	}
	return out, nil
}

func pidTaggedForSession(pid int, sessionKey, project, dataDir string) bool {
	if pid <= 1 || sessionKey == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return false
	}
	var key, proj, dir string
	for _, item := range bytes.Split(raw, []byte{0}) {
		kv := string(item)
		if v, ok := strings.CutPrefix(kv, "CC_ACTIVITY_KEY="); ok {
			key = v
		} else if v, ok := strings.CutPrefix(kv, "CC_PROJECT="); ok {
			proj = v
		} else if v, ok := strings.CutPrefix(kv, "CC_DATA_DIR="); ok {
			dir = v
		}
	}
	if key != sessionKey {
		return false
	}
	if project != "" && proj != "" && proj != project {
		return false
	}
	if dataDir != "" && dir != "" && canonicalDataDir(dir) != canonicalDataDir(dataDir) {
		return false
	}
	return true
}
