//go:build linux

package codex

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSharedAppServer_ThreadActivityAndKill(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")

	if act := a.ThreadActivity(); act.Active || len(act.Pids) != 0 {
		t.Fatalf("idle thread activity = %+v", act)
	}
	text := turnText(t, a, "spawn-marked")
	a.shared.scanMu.Lock()
	a.shared.scan = nil // activity may lag a fresh spawn by sharedScanMaxAge
	a.shared.scanMu.Unlock()
	child, err := strconv.Atoi(strings.TrimPrefix(text, "spawned "))
	if err != nil {
		t.Fatalf("spawn reply %q", text)
	}
	actA := a.ThreadActivity()
	if !actA.Active || len(actA.Pids) != 1 || actA.Pids[0] != child {
		t.Fatalf("a activity = %+v, want child %d", actA, child)
	}
	if actB := b.ThreadActivity(); actB.Active {
		t.Fatalf("b inherited a's child: %+v", actB)
	}
	pid := a.SharedHarnessPID()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "thread child killed", func() bool { return !processAlive(child) || isZombie(child) })
	if !processAlive(pid) {
		t.Fatal("killing a thread killed the shared process")
	}

	// A child no thread owns makes every thread active.
	text = turnText(t, b, "spawn-unmarked")
	orphan, _ := strconv.Atoi(strings.TrimPrefix(text, "spawned "))
	b.shared.scanMu.Lock()
	b.shared.scan = nil
	b.shared.scanMu.Unlock()
	defer func() { _ = syscall.Kill(orphan, syscall.SIGKILL) }()
	actB := b.ThreadActivity()
	if !actB.Active || !strings.Contains(strings.Join(actB.Reasons, ","), fmt.Sprintf("shared_child_unattributed:sleep pid=%d", orphan)) {
		t.Fatalf("b activity with unattributed child = %+v", actB)
	}
}

func TestSharedAppServer_KillVerifiesStartIdentity(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start canary: %v", err)
	}
	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-waitDone
	})
	canaryPID := cmd.Process.Pid
	_, _, _, _, canaryStart, ok := readProcStat(canaryPID)
	if !ok || canaryStart == "" {
		t.Fatalf("readProcStat(%d) failed", canaryPID)
	}

	// Verify listProcesses carries start time from /proc/<pid>/stat.
	procs, err := listProcesses()
	if err != nil {
		t.Fatalf("listProcesses: %v", err)
	}
	var gotStart string
	for _, p := range procs {
		if p.pid == canaryPID {
			gotStart = p.start
			break
		}
	}
	if gotStart != canaryStart {
		t.Fatalf("listProcesses start for pid %d = %q, want %q", canaryPID, gotStart, canaryStart)
	}

	staleStart := "1"
	if canaryStart == "1" {
		staleStart = "2"
	}
	newSession := func(start string) *appServerSession {
		const marker = "thread-marker-test"
		return &appServerSession{
			threadMarker: marker,
			shared: &sharedAppServer{
				listProcs: func() ([]sharedProcInfo, error) {
					return []sharedProcInfo{{
						pid:    canaryPID,
						ppid:   1,
						start:  start,
						comm:   "sleep",
						marker: marker,
					}}, nil
				},
			},
		}
	}

	assertCanaryAlive := func(label string) {
		t.Helper()
		select {
		case <-waitDone:
			t.Fatalf("%s: canary pid %d exited unexpectedly", label, canaryPID)
		case <-time.After(100 * time.Millisecond):
		}
		_, _, _, state, start, ok := readProcStat(canaryPID)
		if !ok || state == 'Z' || state == 'X' || start != canaryStart {
			t.Fatalf("%s: canary pid %d state=%c start=%q ok=%v, want alive start=%q", label, canaryPID, state, start, ok, canaryStart)
		}
	}

	// Replaced identity (PID reused by an unrelated process) must never be signalled.
	if err := newSession(staleStart).killSharedThreadProcesses(); err != nil {
		t.Fatalf("killSharedThreadProcesses(stale start) = %v, want nil", err)
	}
	assertCanaryAlive("stale start")

	// Missing start identity must refuse to send an unverified signal.
	if err := newSession("").killSharedThreadProcesses(); err == nil {
		t.Fatal("killSharedThreadProcesses(empty start) = nil, want error")
	}
	assertCanaryAlive("empty start")

	// Matching identity signals and kills the process.
	if err := newSession(canaryStart).killSharedThreadProcesses(); err != nil {
		t.Fatalf("killSharedThreadProcesses(matching start) = %v", err)
	}
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("canary pid %d survived killSharedThreadProcesses with matching start", canaryPID)
	}
}

func isZombie(pid int) bool {
	_, _, _, state, _, ok := readProcStat(pid)
	return ok && state == 'Z'
}

func TestBuildSharedSnapshotDeepProcessChain(t *testing.T) {
	const depth = 150
	marker := "thread-deep-marker"
	root := 1000
	procs := make([]sharedProcInfo, 0, depth+3)
	procs = append(procs, sharedProcInfo{pid: root, ppid: 1, pgid: root, comm: "codex"})
	procs = append(procs, sharedProcInfo{pid: root + 1, ppid: root, pgid: 2000, comm: "sh", marker: marker})
	for i := 2; i <= depth; i++ {
		procs = append(procs, sharedProcInfo{pid: root + i, ppid: root + i - 1, pgid: 2000, comm: "git"})
	}
	procs = append(procs, sharedProcInfo{pid: 9001, ppid: 9002, pgid: 9001, comm: "loopA"})
	procs = append(procs, sharedProcInfo{pid: 9002, ppid: 9001, pgid: 9001, comm: "loopB"})

	snap := &sharedProcSnapshot{root: root, procs: make(map[int]*sharedProcInfo)}
	buildSharedSnapshot(snap, procs)

	deepest := snap.procs[root+depth]
	if deepest == nil || deepest.owner != marker {
		t.Fatalf("deepest pid %d owner = %+v, want %q", root+depth, deepest, marker)
	}
	if len(snap.threadProcesses(marker)) != depth {
		t.Fatalf("threadProcesses len = %d, want %d", len(snap.threadProcesses(marker)), depth)
	}
	if snap.procs[9001].owner != "" || snap.procs[9002].owner != "" {
		t.Fatalf("cycle nodes unexpectedly attributed: %+v %+v", snap.procs[9001], snap.procs[9002])
	}
}

func TestSharedAppServer_KillThreadOwnedProcessGroup(t *testing.T) {
	marker := "thread-pgid-kill-test"
	td := t.TempDir()
	grandFile := filepath.Join(td, "grand.pid")
	script := fmt.Sprintf("sleep 60 &\necho $! > %q\nwait\n", grandFile)

	owned := exec.Command("sh", "-c", script)
	owned.Env = append(os.Environ(), sharedThreadMarkerEnv+"="+marker)
	owned.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := owned.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-owned.Process.Pid, syscall.SIGKILL)
		_ = owned.Wait()
	}()

	var grandPID int
	waitFor(t, "grandchild pid recorded", func() bool {
		raw, err := os.ReadFile(grandFile)
		if err != nil {
			return false
		}
		grandPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return grandPID > 0
	})

	unrelated := exec.Command("sleep", "60")
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-unrelated.Process.Pid, syscall.SIGKILL)
		_ = unrelated.Wait()
	}()

	s := &appServerSession{
		shared:       &sharedAppServer{},
		threadMarker: marker,
	}
	if err := s.killSharedThreadProcesses(); err != nil {
		t.Fatalf("killSharedThreadProcesses: %v", err)
	}
	waitFor(t, "owned leader exited", func() bool { return !processAlive(owned.Process.Pid) || isZombie(owned.Process.Pid) })
	waitFor(t, "owned grandchild exited", func() bool { return !processAlive(grandPID) || isZombie(grandPID) })
	if !processAlive(unrelated.Process.Pid) || isZombie(unrelated.Process.Pid) {
		t.Fatalf("unrelated process group %d was killed", unrelated.Process.Pid)
	}
}
