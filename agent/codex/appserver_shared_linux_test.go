//go:build linux

package codex

import (
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"testing"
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

func isZombie(pid int) bool {
	_, _, state, _, ok := readProcStat(pid)
	return ok && state == 'Z'
}
