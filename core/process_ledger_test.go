package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testLongSleepCmd(t *testing.T) *exec.Cmd {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "ping -n 30 127.0.0.1 >NUL")
	} else {
		cmd = exec.Command("sleep", "30")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start canary sleep: %v", err)
	}
	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waitDone
	})
	return cmd
}

func testDeadProcessIdentity(t *testing.T) ProcessIdentity {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit 0")
	} else {
		cmd = exec.Command("sh", "-c", "exit 0")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start exited dummy: %v", err)
	}
	pid := cmd.Process.Pid
	startTime, ok := ledgerProcStartTime(pid)
	if !ok || startTime == "" {
		startTime = "1"
	}
	_ = cmd.Wait()
	// Wait until PID no longer has that start time (defends against fast wait).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !ledgerIdentityMatches(ProcessIdentity{PID: pid, StartTime: startTime}) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ProcessIdentity{PID: pid, StartTime: startTime}
}

func processStillAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		return ledgerPIDExists(pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	if err != nil {
		return false
	}
	return ledgerPIDExists(pid)
}

func TestProcessLedgerSerializeAndAtomicWrite(t *testing.T) {
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	ownerPath := filepath.Join(canonicalDataDir(dataDir), processLedgerDirName, ledger.ownerFile+".json")
	rawOwner, err := os.ReadFile(ownerPath)
	if err != nil {
		t.Fatalf("owner marker missing: %v", err)
	}
	var ownerRec OwnershipRecord
	if err := json.Unmarshal(rawOwner, &ownerRec); err != nil {
		t.Fatalf("unmarshal owner marker: %v", err)
	}
	if ownerRec.Version != processLedgerVersion || ownerRec.Owner.PID != os.Getpid() || ownerRec.BootID != currentBootID() {
		t.Fatalf("unexpected owner record: %+v", ownerRec)
	}

	sessionKey := "feishu:oc_test:root:om_atomic"
	recID, err := ledger.BeginSpawn(sessionKey, "cc-connect-test.scope", "")
	if err != nil || recID == "" {
		t.Fatalf("BeginSpawn failed: recID=%q err=%v", recID, err)
	}
	recPath := filepath.Join(canonicalDataDir(dataDir), processLedgerDirName, recID+".json")
	if _, err := os.Stat(recPath); err != nil {
		t.Fatalf("pre-spawn record not written atomically: %v", err)
	}

	child := testLongSleepCmd(t)
	if err := ledger.RecordSpawned(recID, sessionKey, child.Process.Pid, "", ""); err != nil {
		t.Fatalf("RecordSpawned: %v", err)
	}
	extra := testLongSleepCmd(t)
	if err := ledger.UpdateSessionProcesses(sessionKey, []int{child.Process.Pid, extra.Process.Pid}); err != nil {
		t.Fatalf("UpdateSessionProcesses: %v", err)
	}

	rawRec, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("read record after updates: %v", err)
	}
	var got OwnershipRecord
	if err := json.Unmarshal(rawRec, &got); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if got.SessionKey != sessionKey || got.ScopeUnit != "cc-connect-test.scope" {
		t.Fatalf("unexpected metadata: %+v", got)
	}
	if len(got.Processes) != 2 {
		t.Fatalf("want 2 unique child identities, got %+v", got.Processes)
	}

	ledger.ReleaseSession(sessionKey)
	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Fatalf("ReleaseSession did not remove record file: err=%v", err)
	}
}

func TestProcessLedgerPIDReuseProtectionAndBootID(t *testing.T) {
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	canary := testLongSleepCmd(t)
	canaryPID := canary.Process.Pid
	canaryStart, ok := ledgerProcStartTime(canaryPID)
	if !ok || canaryStart == "" {
		t.Fatalf("could not read canary start time")
	}
	deadOwner := testDeadProcessIdentity(t)

	// Case 1: Matching boot_id + dead owner, but child start_time mismatches live canary.
	reusedRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-dead-reused",
		InstanceID: "dead-instance-1",
		Project:    "test-proj",
		Hostname:   ledger.hostname,
		BootID:     ledger.bootID,
		DataDir:    ledger.dataDir,
		SessionKey: "feishu:oc:root:om_reused",
		Owner:      deadOwner,
		Processes: []ChildProcessIdentity{{
			PID:       canaryPID,
			StartTime: canaryStart + "-mismatch",
			PGID:      ledgerProcPGID(canaryPID),
		}},
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	body, _ := json.Marshal(reusedRec)
	reusedPath := filepath.Join(ledger.dir, reusedRec.RecordID+".json")
	if err := writeAtomicFile(ledger.dir, reusedRec.RecordID+".json", body); err != nil {
		t.Fatalf("write forged reused record: %v", err)
	}

	// Case 2: Matching exact (pid, start_time) of canary, but previous boot_id.
	oldBootRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-old-boot",
		InstanceID: "dead-instance-2",
		Project:    "test-proj",
		Hostname:   ledger.hostname,
		BootID:     "different-boot-id-0000",
		DataDir:    ledger.dataDir,
		SessionKey: "feishu:oc:root:om_oldboot",
		Owner:      deadOwner,
		Processes: []ChildProcessIdentity{{
			PID:       canaryPID,
			StartTime: canaryStart,
			PGID:      ledgerProcPGID(canaryPID),
		}},
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	body2, _ := json.Marshal(oldBootRec)
	oldBootPath := filepath.Join(ledger.dir, oldBootRec.RecordID+".json")
	if err := writeAtomicFile(ledger.dir, oldBootRec.RecordID+".json", body2); err != nil {
		t.Fatalf("write old boot record: %v", err)
	}

	// InspectOrphans must ignore previous-boot record & mismatch live PID must not be listed in live_pids.
	inspected := ledger.InspectOrphans()
	for _, o := range inspected {
		if slices.Contains(o.LivePIDs, canaryPID) {
			t.Fatalf("InspectOrphans marked mismatched/old-boot canary PID %d as live orphan: %+v", canaryPID, o)
		}
	}

	report := ledger.ReapOrphans(context.Background())
	if !processStillAlive(canaryPID) {
		t.Fatalf("canary pid %d was killed despite start_time / boot_id mismatch", canaryPID)
	}
	if slices.Contains(report.KilledPIDs, canaryPID) {
		t.Fatalf("report claimed kill of mismatched canary pid %d: %+v", canaryPID, report)
	}
	if !slices.Contains(report.SkippedReusedPIDs, canaryPID) {
		t.Fatalf("expected skipped_reused_pids to contain %d, got %+v", canaryPID, report)
	}
	if report.CleanedRecords != 2 {
		t.Fatalf("expected 2 obsolete records cleaned, got %+v", report)
	}
	if _, err := os.Stat(reusedPath); !os.IsNotExist(err) {
		t.Fatalf("reused record file still exists")
	}
	if _, err := os.Stat(oldBootPath); !os.IsNotExist(err) {
		t.Fatalf("old boot record file still exists")
	}
}

func TestProcessLedgerReapOrphansDeadOwnerAndDetachedGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell grandchild spawn test")
	}
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	canary := testLongSleepCmd(t)
	canaryPID := canary.Process.Pid

	sessionKey := "feishu:oc_reap:root:om_grandchild"
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	// Keep the root alive when the reaper kills the grandchild first. Otherwise
	// wait can return and the shell can exit before its own PID is signalled.
	script := "sleep 30 & echo $! > " + strconv.Quote(pidFile) + "; wait; exec sleep 30"
	child := exec.Command("sh", "-c", script)
	child.Env = append(os.Environ(),
		"CC_PROJECT=test-proj",
		"CC_ACTIVITY_KEY="+sessionKey,
		"CC_DATA_DIR="+canonicalDataDir(dataDir),
	)
	if err := child.Start(); err != nil {
		t.Fatalf("start child shell: %v", err)
	}
	waitDone := make(chan struct{})
	go func() {
		_ = child.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		if child.Process != nil {
			_ = child.Process.Kill()
		}
		<-waitDone
	})

	// Wait for grandchild PID file.
	var grandchildPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && p > 1 {
				grandchildPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if grandchildPID <= 1 {
		t.Fatalf("grandchild failed to record PID")
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(grandchildPID); err == nil {
			_ = p.Kill()
		}
	})

	childStart, ok := ledgerProcStartTime(child.Process.Pid)
	if !ok || childStart == "" {
		t.Fatalf("failed to read child start time")
	}
	deadOwner := testDeadProcessIdentity(t)

	orphanRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-dead-orphan",
		InstanceID: "dead-owner-9",
		Project:    "test-proj",
		Hostname:   ledger.hostname,
		BootID:     ledger.bootID,
		DataDir:    ledger.dataDir,
		SessionKey: sessionKey,
		Owner:      deadOwner,
		Processes: []ChildProcessIdentity{{
			PID:       child.Process.Pid,
			StartTime: childStart,
			PGID:      ledgerProcPGID(child.Process.Pid),
		}},
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	raw, _ := json.Marshal(orphanRec)
	orphanPath := filepath.Join(ledger.dir, orphanRec.RecordID+".json")
	if err := writeAtomicFile(ledger.dir, orphanRec.RecordID+".json", raw); err != nil {
		t.Fatalf("write orphan record: %v", err)
	}

	report := ledger.ReapOrphans(context.Background())

	if !slices.Contains(report.KilledPIDs, child.Process.Pid) {
		t.Fatalf("expected child pid %d in killed_pids: %+v", child.Process.Pid, report)
	}
	if !slices.Contains(report.KilledPIDs, grandchildPID) {
		t.Fatalf("expected grandchild pid %d in killed_pids: %+v", grandchildPID, report)
	}
	if report.CleanedRecords != 1 || report.FailedRecords != 0 {
		t.Fatalf("expected CleanedRecords=1 FailedRecords=0, got %+v", report)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan record file was not deleted after kill confirmation")
	}
	// Confirm both orphan and grandchild exited cleanly, while canary survived.
	waitDead := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDead) {
		if !processStillAlive(child.Process.Pid) && !processStillAlive(grandchildPID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if processStillAlive(child.Process.Pid) || processStillAlive(grandchildPID) {
		t.Fatalf("orphan processes survived reap: child=%v grandchild=%v",
			processStillAlive(child.Process.Pid), processStillAlive(grandchildPID))
	}
	if !processStillAlive(canaryPID) {
		t.Fatalf("unrelated canary pid %d was killed during orphan reap", canaryPID)
	}
}

func TestProcessLedgerHasOtherLiveOwner(t *testing.T) {
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	if ledger.HasOtherLiveOwner() {
		t.Fatalf("expected false with only self owner")
	}

	peerProc := testLongSleepCmd(t)
	peerStart, ok := ledgerProcStartTime(peerProc.Process.Pid)
	if !ok {
		t.Fatalf("read peer start time failed")
	}
	peerRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "owner-peer-live",
		InstanceID: "peer-instance",
		Project:    "test-proj",
		Hostname:   ledger.hostname,
		BootID:     ledger.bootID,
		DataDir:    ledger.dataDir,
		Owner:      ProcessIdentity{PID: peerProc.Process.Pid, StartTime: peerStart},
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	body, _ := json.Marshal(peerRec)
	if err := writeAtomicFile(ledger.dir, peerRec.RecordID+".json", body); err != nil {
		t.Fatalf("write peer owner record: %v", err)
	}

	if !ledger.HasOtherLiveOwner() {
		t.Fatalf("expected true with live peer owner")
	}
	report := ledger.ReapOrphans(context.Background())
	if !report.HasOtherLiveOwner {
		t.Fatalf("expected ReapOrphans to report HasOtherLiveOwner=true")
	}
	if !processStillAlive(peerProc.Process.Pid) {
		t.Fatalf("live peer owner should never be killed")
	}
}

func TestProcessLedgerProtectsLiveOwnerSameSessionKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX env-tag scan test")
	}
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	sharedSessionKey := "feishu:oc_shared:root:om_topic"

	// Healthy new session spawned by the current live owner under the same session_key.
	liveChild := exec.Command("sleep", "30")
	liveChild.Env = append(os.Environ(),
		"CC_PROJECT=test-proj",
		"CC_ACTIVITY_KEY="+sharedSessionKey,
		"CC_DATA_DIR="+canonicalDataDir(dataDir),
	)
	if err := liveChild.Start(); err != nil {
		t.Fatalf("start live child: %v", err)
	}
	liveDone := make(chan struct{})
	go func() {
		_ = liveChild.Wait()
		close(liveDone)
	}()
	t.Cleanup(func() {
		if liveChild.Process != nil {
			_ = liveChild.Process.Kill()
		}
		<-liveDone
	})
	recID, err := ledger.BeginSpawn(sharedSessionKey, "", "")
	if err != nil {
		t.Fatalf("BeginSpawn: %v", err)
	}
	if err := ledger.RecordSpawned(recID, sharedSessionKey, liveChild.Process.Pid, "", ""); err != nil {
		t.Fatalf("RecordSpawned: %v", err)
	}

	// Previously retained dead-owner orphan record sharing the exact same session_key.
	deadOwner := testDeadProcessIdentity(t)
	oldOrphan := testLongSleepCmd(t)
	oldStart, ok := ledgerProcStartTime(oldOrphan.Process.Pid)
	if !ok {
		t.Fatalf("read old orphan start time")
	}
	deadRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-stale-same-key",
		InstanceID: "dead-owner-prev",
		Project:    "test-proj",
		Hostname:   ledger.hostname,
		BootID:     ledger.bootID,
		DataDir:    ledger.dataDir,
		SessionKey: sharedSessionKey,
		Owner:      deadOwner,
		Processes: []ChildProcessIdentity{{
			PID:       oldOrphan.Process.Pid,
			StartTime: oldStart,
			PGID:      ledgerProcPGID(oldOrphan.Process.Pid),
		}},
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	body, _ := json.Marshal(deadRec)
	if err := writeAtomicFile(ledger.dir, deadRec.RecordID+".json", body); err != nil {
		t.Fatalf("write dead record: %v", err)
	}

	report := ledger.ReapOrphans(context.Background())
	if !slices.Contains(report.KilledPIDs, oldOrphan.Process.Pid) {
		t.Fatalf("expected old orphan %d killed, got %+v", oldOrphan.Process.Pid, report)
	}
	if slices.Contains(report.KilledPIDs, liveChild.Process.Pid) {
		t.Fatalf("healthy live-owner child %d was killed across shared session_key: %+v", liveChild.Process.Pid, report)
	}
	if !processStillAlive(liveChild.Process.Pid) {
		t.Fatalf("liveChild %d died during orphan reap", liveChild.Process.Pid)
	}
}

func TestProcessLedgerConcurrentWritesNoStaleOverwrite(t *testing.T) {
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	sessionKey := "feishu:oc_conc:root:om_1"
	recID, err := ledger.BeginSpawn(sessionKey, "", "")
	if err != nil {
		t.Fatalf("BeginSpawn: %v", err)
	}
	recPath := filepath.Join(canonicalDataDir(dataDir), processLedgerDirName, recID+".json")

	p1 := testLongSleepCmd(t)
	p2 := testLongSleepCmd(t)

	writeStarted := make(chan struct{})
	releaseFirstWrite := make(chan struct{})
	var callNum int
	var callMu sync.Mutex

	ledger.persistRecordFn = func(rec *OwnershipRecord) error {
		callMu.Lock()
		callNum++
		n := callNum
		callMu.Unlock()
		if n == 1 {
			close(writeStarted)
			<-releaseFirstWrite
		}
		body, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return writeAtomicFile(ledger.dir, rec.RecordID+".json", body)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := ledger.UpdateSessionProcesses(sessionKey, []int{p1.Process.Pid}); err != nil {
			t.Errorf("first UpdateSessionProcesses: %v", err)
		}
	}()

	<-writeStarted
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := ledger.UpdateSessionProcesses(sessionKey, []int{p2.Process.Pid}); err != nil {
			t.Errorf("second UpdateSessionProcesses: %v", err)
		}
	}()
	// Give the second writer time to enqueue its update while write 1 is blocked.
	time.Sleep(30 * time.Millisecond)
	close(releaseFirstWrite)
	wg.Wait()

	raw, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("read final ledger record: %v", err)
	}
	var got OwnershipRecord
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal final ledger record: %v", err)
	}
	gotPIDs := make([]int, 0, len(got.Processes))
	for _, p := range got.Processes {
		gotPIDs = append(gotPIDs, p.PID)
	}
	if !slices.Contains(gotPIDs, p1.Process.Pid) || !slices.Contains(gotPIDs, p2.Process.Pid) {
		t.Fatalf("stale write overwrote newer process list: got %v, want %d and %d", gotPIDs, p1.Process.Pid, p2.Process.Pid)
	}
}

func TestProcessLedgerConcurrentWriteAndReleaseNoResurrect(t *testing.T) {
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	sessionKey := "feishu:oc_rel:root:om_2"
	recID, err := ledger.BeginSpawn(sessionKey, "", "")
	if err != nil {
		t.Fatalf("BeginSpawn: %v", err)
	}
	recPath := filepath.Join(canonicalDataDir(dataDir), processLedgerDirName, recID+".json")
	p1 := testLongSleepCmd(t)

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	ledger.persistRecordFn = func(rec *OwnershipRecord) error {
		close(writeStarted)
		<-releaseWrite
		body, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return writeAtomicFile(ledger.dir, rec.RecordID+".json", body)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = ledger.UpdateSessionProcesses(sessionKey, []int{p1.Process.Pid})
	}()

	<-writeStarted
	wg.Add(1)
	go func() {
		defer wg.Done()
		ledger.ReleaseSession(sessionKey)
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseWrite)
	wg.Wait()

	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Fatalf("released ledger record file was resurrected by in-flight write: err=%v", err)
	}
}

func TestProcessLedgerRetainsRecordWhenKillScopeFails(t *testing.T) {
	dataDir := t.TempDir()
	ledger, err := NewProcessLedger(dataDir, "test-proj")
	if err != nil {
		t.Fatalf("NewProcessLedger: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })

	failScope := true
	ledger.killScopeFn = func(unit string) error {
		if failScope {
			return errors.New("dbus unavailable")
		}
		return nil
	}

	deadOwner := testDeadProcessIdentity(t)
	scopeRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-scope-fail",
		InstanceID: "dead-owner-scope",
		Project:    "test-proj",
		Hostname:   ledger.hostname,
		BootID:     ledger.bootID,
		DataDir:    ledger.dataDir,
		SessionKey: "feishu:oc_scope:root:om_fail",
		ScopeUnit:  "cc-connect-fail.scope",
		Owner:      deadOwner,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	raw, _ := json.Marshal(scopeRec)
	recPath := filepath.Join(ledger.dir, scopeRec.RecordID+".json")
	if err := writeAtomicFile(ledger.dir, scopeRec.RecordID+".json", raw); err != nil {
		t.Fatalf("write scope record: %v", err)
	}

	rep1 := ledger.ReapOrphans(context.Background())
	if rep1.FailedRecords != 1 || rep1.CleanedRecords != 0 || len(rep1.Errors) == 0 {
		t.Fatalf("expected FailedRecords=1 when killScopeFn fails, got %+v", rep1)
	}
	if _, err := os.Stat(recPath); err != nil {
		t.Fatalf("ledger record should be retained for retry on scope failure: %v", err)
	}

	failScope = false
	rep2 := ledger.ReapOrphans(context.Background())
	if rep2.FailedRecords != 0 || rep2.CleanedRecords != 1 {
		t.Fatalf("expected CleanedRecords=1 once killScopeFn succeeds, got %+v", rep2)
	}
	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Fatalf("ledger record should be removed after scope kill succeeds: err=%v", err)
	}
}

func TestEngineStart_DefaultUnsetDoesNoLedgerOrOrphanReap(t *testing.T) {
	// 1. Fresh installation: SetDataDir + Start + Stop with EnableProcessIsolation
	// unset must not create a runtime coordinator or process-ledger directory.
	freshDir := t.TempDir()
	freshEngine := NewEngine("proj-fresh-default", &stubAgent{}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangEnglish)
	freshEngine.SetDataDir(freshDir)
	if freshEngine.runtimeCoord() != nil {
		t.Fatalf("SetDataDir created runtimeCoord without EnableProcessIsolation")
	}
	if lookupRuntimeCoord("proj-fresh-default") != nil {
		t.Fatalf("SetDataDir registered runtimeCoord without EnableProcessIsolation")
	}
	if err := freshEngine.Start(); err != nil {
		t.Fatalf("fresh Engine.Start: %v", err)
	}
	if freshEngine.runtimeCoord() != nil {
		t.Fatalf("Engine.Start created runtimeCoord without EnableProcessIsolation")
	}
	freshLedgerDir := filepath.Join(canonicalDataDir(freshDir), processLedgerDirName)
	if _, err := os.Stat(freshLedgerDir); !os.IsNotExist(err) {
		t.Fatalf("expected no process-ledger directory created by default, stat err=%v", err)
	}
	if err := freshEngine.Stop(); err != nil {
		t.Fatalf("fresh Engine.Stop: %v", err)
	}

	// 2. Existing dataDir with a pre-seeded orphan record pointing to a live
	// benign child process: Start() and Stop() with EnableProcessIsolation unset
	// must leave the ledger untouched and never signal the live process.
	tmpDir := t.TempDir()
	canonDir := canonicalDataDir(tmpDir)
	ledgerDir := filepath.Join(canonDir, processLedgerDirName)

	child := testLongSleepCmd(t)
	childStart, ok := ledgerProcStartTime(child.Process.Pid)
	if !ok || childStart == "" {
		t.Fatalf("read child start time failed")
	}
	hostname, _ := os.Hostname()
	deadOwner := testDeadProcessIdentity(t)

	orphanRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-preseeded-orphan",
		InstanceID: "dead-owner-preseeded",
		Project:    "proj-default-unset",
		Hostname:   hostname,
		BootID:     currentBootID(),
		DataDir:    canonDir,
		SessionKey: "feishu:oc_default:root:om_1",
		Owner:      deadOwner,
		Processes: []ChildProcessIdentity{{
			PID:       child.Process.Pid,
			StartTime: childStart,
			PGID:      ledgerProcPGID(child.Process.Pid),
		}},
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	seededBytes, err := json.Marshal(orphanRec)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicFile(ledgerDir, orphanRec.RecordID+".json", seededBytes); err != nil {
		t.Fatalf("seed orphan record: %v", err)
	}
	orphanPath := filepath.Join(ledgerDir, orphanRec.RecordID+".json")

	e := NewEngine("proj-default-unset", &stubAgent{}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangEnglish)
	e.SetDataDir(tmpDir)
	if e.runtimeCoord() != nil {
		t.Fatalf("expected runtimeCoord() == nil when EnableProcessIsolation is unset")
	}
	if err := e.Start(); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	if e.runtimeCoord() != nil {
		t.Fatalf("expected runtimeCoord() == nil after Engine.Start when unset")
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("Engine.Stop: %v", err)
	}

	if !processStillAlive(child.Process.Pid) {
		t.Fatalf("live child pid %d was signaled/killed despite EnableProcessIsolation unset", child.Process.Pid)
	}
	entries, err := os.ReadDir(ledgerDir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", ledgerDir, err)
	}
	if len(entries) != 1 || entries[0].Name() != orphanRec.RecordID+".json" {
		names := make([]string, 0, len(entries))
		for _, ent := range entries {
			names = append(names, ent.Name())
		}
		t.Fatalf("expected ledger directory to contain only pre-seeded file, got %v", names)
	}
	gotBytes, err := os.ReadFile(orphanPath)
	if err != nil {
		t.Fatalf("read pre-seeded orphan record after Start/Stop: %v", err)
	}
	if string(gotBytes) != string(seededBytes) {
		t.Fatalf("pre-seeded orphan record was modified when EnableProcessIsolation was unset")
	}
}

func TestEngineStart_OptInEnableProcessIsolationReapsOrphans(t *testing.T) {
	for _, tc := range []struct {
		name             string
		enableBeforeData bool
	}{
		{name: "SetDataDir then EnableProcessIsolation", enableBeforeData: false},
		{name: "EnableProcessIsolation then SetDataDir", enableBeforeData: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			canonDir := canonicalDataDir(tmpDir)
			ledgerDir := filepath.Join(canonDir, processLedgerDirName)

			orphan := testLongSleepCmd(t)
			orphanStart, ok := ledgerProcStartTime(orphan.Process.Pid)
			if !ok || orphanStart == "" {
				t.Fatalf("read orphan start time failed")
			}
			canary := testLongSleepCmd(t)
			hostname, _ := os.Hostname()
			deadOwner := testDeadProcessIdentity(t)

			orphanRec := OwnershipRecord{
				Version:    processLedgerVersion,
				RecordID:   "spawn-optin-orphan",
				InstanceID: "dead-owner-optin",
				Project:    "proj-optin",
				Hostname:   hostname,
				BootID:     currentBootID(),
				DataDir:    canonDir,
				SessionKey: "feishu:oc_optin:root:om_1",
				Owner:      deadOwner,
				Processes: []ChildProcessIdentity{{
					PID:       orphan.Process.Pid,
					StartTime: orphanStart,
					PGID:      ledgerProcPGID(orphan.Process.Pid),
				}},
				CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
				UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}
			raw, _ := json.Marshal(orphanRec)
			if err := writeAtomicFile(ledgerDir, orphanRec.RecordID+".json", raw); err != nil {
				t.Fatalf("seed orphan record: %v", err)
			}

			e := NewEngine("proj-optin", &stubAgent{}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			if tc.enableBeforeData {
				e.EnableProcessIsolation()
				if e.runtimeCoord() != nil {
					t.Fatalf("expected runtimeCoord nil until SetDataDir is called")
				}
				e.SetDataDir(tmpDir)
			} else {
				e.SetDataDir(tmpDir)
				if e.runtimeCoord() != nil {
					t.Fatalf("expected runtimeCoord nil before EnableProcessIsolation")
				}
				e.EnableProcessIsolation()
			}

			if e.runtimeCoord() == nil || e.runtimeCoord().ledger == nil {
				t.Fatalf("expected runtimeCoord and ledger to be initialized once opted in")
			}
			// Idempotent repeated call should keep the same coordinator.
			firstRC := e.runtimeCoord()
			e.EnableProcessIsolation()
			if e.runtimeCoord() != firstRC {
				t.Fatalf("expected repeated EnableProcessIsolation to keep existing runtimeCoord")
			}

			if err := e.Start(); err != nil {
				t.Fatalf("Engine.Start: %v", err)
			}

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if !processStillAlive(orphan.Process.Pid) {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if processStillAlive(orphan.Process.Pid) {
				t.Fatalf("expected opted-in Engine.Start to reap orphan pid %d", orphan.Process.Pid)
			}
			if _, err := os.Stat(filepath.Join(ledgerDir, orphanRec.RecordID+".json")); !os.IsNotExist(err) {
				t.Fatalf("expected orphan record to be cleaned after reap, err=%v", err)
			}
			if !processStillAlive(canary.Process.Pid) {
				t.Fatalf("unrelated canary pid %d was killed during opt-in reap", canary.Process.Pid)
			}
		})
	}
}
