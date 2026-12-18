//go:build darwin

package core

import (
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

func collectSessionProcessTree(
	harnessPid int,
	extraPids []int,
	_ string,
	_, _, _ string,
) []SessionProcessInfo {
	seen := make(map[int]bool)
	if harnessPid > 1 {
		seen[harnessPid] = true
	}
	for _, pid := range extraPids {
		if pid > 1 {
			seen[pid] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}

	outBytes, err := exec.Command("/bin/ps", "-ax", "-o", "pid=,ppid=,pgid=,rss=,state=,command=").Output()
	if err != nil {
		return nil
	}
	type psProc struct {
		pid  int
		ppid int
		pgid int
		rss  uint64
		st   string
		argv []string
	}
	byPID := make(map[int]psProc)
	byPPID := make(map[int][]int)
	for _, line := range strings.Split(string(outBytes), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		rssKB, _ := strconv.ParseUint(fields[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || pid <= 1 {
			continue
		}
		byPID[pid] = psProc{
			pid:  pid,
			ppid: ppid,
			pgid: pgid,
			rss:  rssKB * 1024,
			st:   fields[4],
			argv: append([]string(nil), fields[5:]...),
		}
		byPPID[ppid] = append(byPPID[ppid], pid)
	}

	var queue []int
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
		p, ok := byPID[pid]
		if !ok {
			continue
		}
		st, _ := ledgerProcStartTime(pid)
		cmd := formatDiagnosticCommand("", p.argv)
		out = append(out, SessionProcessInfo{
			PID:       pid,
			PPID:      p.ppid,
			PGID:      p.pgid,
			StartTime: st,
			Command:   cmd,
			State:     p.st,
			AnonBytes: p.rss,
			Role:      classifyProcessRoleFromArgv(pid, harnessPid, "", p.argv),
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
