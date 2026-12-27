//go:build windows

package core

import (
	"sort"
	"unsafe"

	"golang.org/x/sys/windows"
)

func collectSessionProcessTree(
	harnessPid int,
	extraPids []int,
	_ string,
	_, _, _ string,
) []SessionProcessInfo {
	seen := make(map[uint32]bool)
	if harnessPid > 1 {
		seen[uint32(harnessPid)] = true
	}
	for _, pid := range extraPids {
		if pid > 1 {
			seen[uint32(pid)] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}

	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	type winProc struct {
		pid  uint32
		ppid uint32
		exe  string
	}
	byPID := make(map[uint32]winProc)
	byPPID := make(map[uint32][]uint32)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err == nil {
		for {
			exe := windows.UTF16ToString(entry.ExeFile[:])
			byPID[entry.ProcessID] = winProc{pid: entry.ProcessID, ppid: entry.ParentProcessID, exe: exe}
			byPPID[entry.ParentProcessID] = append(byPPID[entry.ParentProcessID], entry.ProcessID)
			if err := windows.Process32Next(snap, &entry); err != nil {
				break
			}
		}
	}

	var queue []uint32
	for pid := range seen {
		queue = append(queue, pid)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, kid := range byPPID[cur] {
			if !seen[kid] {
				seen[kid] = true
				queue = append(queue, kid)
			}
		}
	}

	var out []SessionProcessInfo
	for pid := range seen {
		st, ok := ledgerProcStartTime(int(pid))
		if !ok {
			continue
		}
		meta := byPID[pid]
		cmd := meta.exe
		if cmd == "" {
			cmd = "process"
		}
		out = append(out, SessionProcessInfo{
			PID:       int(pid),
			PPID:      int(meta.ppid),
			PGID:      int(pid),
			StartTime: st,
			Command:   cmd,
			State:     "R",
			Role:      classifyProcessRoleFromArgv(int(pid), harnessPid, cmd, nil),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].PID == harnessPid) != (out[j].PID == harnessPid) {
			return out[i].PID == harnessPid
		}
		return out[i].PID < out[j].PID
	})
	return out
}
