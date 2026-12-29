package core

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestLaneStore_ImplicitForegroundLane(t *testing.T) {
	sm := NewSessionManager("")
	const base = "test:user"

	lane := sm.ForegroundLane(base)
	if lane == nil || lane.ID != 1 || lane.Key != base {
		t.Fatalf("ForegroundLane() = %+v, want implicit lane 1 keyed by base", lane)
	}
	if lanes := sm.LanesFor(base); lanes != nil {
		t.Fatalf("LanesFor() = %v, want nil before the first /bg", lanes)
	}
	if !sm.LaneIsForeground(base) {
		t.Fatal("base chat should be foreground before the first /bg")
	}
}

func TestLaneStore_RotateAndSwap(t *testing.T) {
	sm := NewSessionManager("")
	const base = "test:user"

	old, newLane, err := sm.RotateForeground(base, "", "default", LaneStatusRunning, "task one", "", 3)
	if err != nil {
		t.Fatalf("RotateForeground: %v", err)
	}
	if old.ID != 1 || old.Key != base || old.Status != LaneStatusRunning {
		t.Fatalf("old lane = %+v", old)
	}
	if newLane.ID != 2 || newLane.Key != LaneKeyForID(base, 2) {
		t.Fatalf("new lane = %+v", newLane)
	}
	if sm.LaneIsForeground(base) {
		t.Fatal("lane 1 must no longer be foreground")
	}
	if got := sm.ForegroundLane(base); got.ID != 2 {
		t.Fatalf("ForegroundLane() = %+v, want lane 2", got)
	}
	if session := sm.ActiveSession(newLane.Key); session == nil {
		t.Fatal("RotateForeground must eagerly create the new lane's Session")
	}
	if !sm.LaneByID(base, 1).Status.Active() {
		t.Fatal("lane 1 should remain active (running) in the background")
	}

	// The cap counts only active background lanes.
	if _, _, err := sm.RotateForeground(base, "", "default", LaneStatusRunning, "task two", "", 1); !errors.Is(err, ErrBackgroundLimit) {
		t.Fatalf("second rotation error = %v, want ErrBackgroundLimit", err)
	}

	prev, target, err := sm.SwapForeground(base, 1, sm.ForegroundLane(base), 3)
	if err != nil {
		t.Fatalf("SwapForeground: %v", err)
	}
	if prev.ID != 2 || target.ID != 1 {
		t.Fatalf("swap = prev %d target %d, want 2/1", prev.ID, target.ID)
	}
	if !sm.LaneIsForeground(base) {
		t.Fatal("lane 1 should be foreground after swap")
	}
	if _, _, err := sm.SwapForeground(base, 1, sm.ForegroundLane(base), 3); !errors.Is(err, ErrLaneAlreadyCurrent) {
		t.Fatalf("swap to current error = %v, want ErrLaneAlreadyCurrent", err)
	}
	if _, _, err := sm.SwapForeground(base, 99, sm.ForegroundLane(base), 3); !errors.Is(err, ErrLaneNotFound) {
		t.Fatalf("swap to missing lane error = %v, want ErrLaneNotFound", err)
	}
}

// TestLaneStore_RotateRejectsStaleForeground covers the concurrent-/bg race:
// a caller that verified lane 1 as foreground must not rotate after another
// /bg already moved the foreground pointer.
func TestLaneStore_RotateRejectsStaleForeground(t *testing.T) {
	const base = "test:user"
	sm := NewSessionManager("")

	_, newLane, err := sm.RotateForeground(base, base, "default", LaneStatusRunning, "q1", "", 3)
	if err != nil {
		t.Fatalf("first rotation: %v", err)
	}
	if newLane.ID != 2 {
		t.Fatalf("new lane ID = %d, want 2", newLane.ID)
	}
	if _, _, err := sm.RotateForeground(base, base, "default", LaneStatusRunning, "stale", "", 3); !errors.Is(err, ErrForegroundChanged) {
		t.Fatalf("stale rotation error = %v, want ErrForegroundChanged", err)
	}
	if got := sm.ForegroundLane(base).Key; got != newLane.Key {
		t.Fatalf("foreground changed by rejected rotation: %q", got)
	}
	if _, _, err := sm.RotateForeground(base, newLane.Key, "default", LaneStatusRunning, "q2", "", 3); err != nil {
		t.Fatalf("rotation from current foreground: %v", err)
	}
}

func TestLaneStore_UnlimitedAndDisabledCaps(t *testing.T) {
	const base = "test:user"
	sm := NewSessionManager("")

	// 0 disables /bg: even the first rotation is rejected.
	if _, _, err := sm.RotateForeground(base, "", "default", LaneStatusRunning, "q", "", 0); !errors.Is(err, ErrBackgroundLimit) {
		t.Fatalf("maxBackground=0 error = %v, want ErrBackgroundLimit", err)
	}
	if lanes := sm.LanesFor(base); lanes != nil {
		t.Fatalf("rejected rotation created lanes: %+v", lanes)
	}

	// -1 means unlimited: rotate more than the default cap allows.
	for i := 0; i < 10; i++ {
		if _, _, err := sm.RotateForeground(base, "", "default", LaneStatusRunning, fmt.Sprintf("q%d", i), "", -1); err != nil {
			t.Fatalf("unlimited rotation %d: %v", i, err)
		}
	}
	// Lane 1 plus ten new lanes.
	if got := sm.LaneCount(base); got != 11 {
		t.Fatalf("LaneCount = %d, want 11 after unlimited rotations", got)
	}
}

func TestLaneStore_PersistsAndInterruptsOnReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	const base = "test:user"

	sm := NewSessionManager(path)
	old, newLane, err := sm.RotateForeground(base, "", "default", LaneStatusRunning, "long task", "/ws/a", 3)
	if err != nil {
		t.Fatalf("RotateForeground: %v", err)
	}
	if old.ID != 1 || newLane.ID != 2 {
		t.Fatalf("unexpected lanes: old=%d new=%d", old.ID, newLane.ID)
	}
	sm.SetLaneStatus(newLane.Key, LaneStatusWaitingPermission, "")
	sm.Save()

	reloaded := NewSessionManager(path)
	fg := reloaded.ForegroundLane(base)
	if fg == nil || fg.ID != 2 || fg.Key != newLane.Key {
		t.Fatalf("reloaded foreground = %+v, want lane 2 (%s)", fg, newLane.Key)
	}
	lane1 := reloaded.LaneByID(base, 1)
	if lane1 == nil {
		t.Fatal("lane 1 metadata missing after reload")
	}
	if lane1.Status != LaneStatusInterrupted {
		t.Fatalf("lane 1 status = %q, want interrupted", lane1.Status)
	}
	if lane1.Question != "long task" {
		t.Fatalf("lane 1 question = %q, want preserved", lane1.Question)
	}
	if fg.Status != LaneStatusInterrupted {
		t.Fatalf("foreground lane status = %q, want interrupted after restart", fg.Status)
	}
	if fg.Workspace != "/ws/a" {
		t.Fatalf("foreground lane workspace = %q, want /ws/a", fg.Workspace)
	}
}

func TestPruneDuplicateSessions_DoesNotTouchLaneBuckets(t *testing.T) {
	sm := NewSessionManager("")
	const base = "test:user"

	baseSession := sm.GetOrCreateActive(base)
	baseSession.AddHistory("user", "base question")
	baseSession.AddHistory("assistant", "base answer")

	laneKey := LaneKeyForID(base, 2)
	laneSession := sm.NewSession(laneKey, "task")
	laneSession.AddHistory("user", "lane question")
	laneSession.AddHistory("assistant", "lane answer")

	result := sm.PruneDuplicateSessions(true)
	if len(result.RemovedSessions) != 0 {
		t.Fatalf("prune removed %v, want lane sessions untouched", result.RemovedSessions)
	}
	if got := sm.ActiveSession(laneKey); got == nil || got.ID != laneSession.ID {
		t.Fatalf("lane session disappeared: %+v", got)
	}
	if got := sm.ActiveSession(base); got == nil || got.ID != baseSession.ID {
		t.Fatalf("base session disappeared: %+v", got)
	}
}

func TestLaneKeyHelpers(t *testing.T) {
	const base = "wecom:chat:user"
	if got := LaneKeyForID(base, 1); got != base {
		t.Fatalf("LaneKeyForID(1) = %q, want base key", got)
	}
	laneKey := LaneKeyForID(base, 7)
	if !IsLaneKey(laneKey) {
		t.Fatalf("IsLaneKey(%q) = false", laneKey)
	}
	if got := BaseKeyForLaneKey(laneKey); got != base {
		t.Fatalf("BaseKeyForLaneKey(%q) = %q, want %q", laneKey, got, base)
	}
	if got := parseLaneID(laneKey); got != 7 {
		t.Fatalf("parseLaneID(%q) = %d, want 7", laneKey, got)
	}
	// The lane marker deliberately contains no ':' so platform key parsers
	// never mistake it for a thread/user segment.
	if platform, _, _ := ParseSessionKey(laneKey); platform != "wecom" {
		t.Fatalf("ParseSessionKey(%q) platform = %q, want wecom", laneKey, platform)
	}
	if got := extractChannelID(laneKey); got != "chat" {
		t.Fatalf("extractChannelID(%q) = %q, want chat", laneKey, got)
	}

	// A base key that merely contains the marker must not be treated as a lane.
	for _, key := range []string{
		"matrix:#bg-dev:user",   // marker in the middle, non-numeric suffix
		"cloud-web:room#bg-x:u", // marker with a non-numeric suffix
		"custom:chat#bg-12x",    // trailing marker but non-numeric suffix
		"custom:chat#bg-",       // marker with no id
		"custom:chat",           // ordinary key
	} {
		if IsLaneKey(key) {
			t.Errorf("IsLaneKey(%q) = true, want false", key)
		}
		if got := BaseKeyForLaneKey(key); got != key {
			t.Errorf("BaseKeyForLaneKey(%q) = %q, want unchanged", key, got)
		}
	}
	// A numeric trailing marker is indistinguishable from a generated lane key;
	// adapters must not emit base keys with this suffix.
	if !IsLaneKey("custom:chat#bg-12") {
		t.Error("numeric trailing lane marker should be recognized")
	}
}
