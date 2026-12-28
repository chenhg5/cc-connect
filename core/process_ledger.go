package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	processLedgerVersion = 1
	processLedgerDirName = "process-ledger"
	orphanPollAttempts   = 100
	orphanPollInterval   = 10 * time.Millisecond
)

// ProcessIdentity uniquely identifies an OS process incarnation so a recycled
// PID can never be mistaken for the recorded process.
type ProcessIdentity struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
}

// ChildProcessIdentity identifies a tracked child/descendant process along with
// its process group ID.
type ChildProcessIdentity struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
	PGID      int    `json:"pgid"`
}

// OwnershipRecord is the durable cross-crash process ownership record written
// under <data_dir>/process-ledger/<record_id>.json.
type OwnershipRecord struct {
	Version    int                    `json:"version"`
	RecordID   string                 `json:"record_id"`
	InstanceID string                 `json:"instance_id"`
	Project    string                 `json:"project"`
	Hostname   string                 `json:"hostname"`
	BootID     string                 `json:"boot_id"`
	DataDir    string                 `json:"data_dir"`
	SessionKey string                 `json:"session_key,omitempty"`
	ScopeUnit  string                 `json:"scope_unit,omitempty"`
	CgroupPath string                 `json:"cgroup_path,omitempty"`
	Owner      ProcessIdentity        `json:"owner"`
	Processes  []ChildProcessIdentity `json:"processes"`
	CreatedAt  string                 `json:"created_at"`
	UpdatedAt  string                 `json:"updated_at"`
}

// OrphanProcessRecord describes a dead-owner ledger record and any verified
// live processes attributed to it, surfaced in GET /sessions/resources.
type OrphanProcessRecord struct {
	RecordID   string                 `json:"record_id"`
	SessionKey string                 `json:"session_key,omitempty"`
	ScopeUnit  string                 `json:"scope_unit,omitempty"`
	CgroupPath string                 `json:"cgroup_path,omitempty"`
	Owner      ProcessIdentity        `json:"owner"`
	BootID     string                 `json:"boot_id"`
	Processes  []ChildProcessIdentity `json:"processes"`
	LivePIDs   []int                  `json:"live_pids"`
	UpdatedAt  string                 `json:"updated_at"`
}

// OrphanCleanupReport summarizes one ReapOrphans / CleanupOrphans pass.
type OrphanCleanupReport struct {
	HasOtherLiveOwner bool     `json:"has_other_live_owner"`
	ScannedRecords    int      `json:"scanned_records"`
	CleanedRecords    int      `json:"cleaned_records"`
	KilledPIDs        []int    `json:"killed_pids"`
	StoppedScopes     []string `json:"stopped_scopes,omitempty"`
	SkippedReusedPIDs []int    `json:"skipped_reused_pids,omitempty"`
	FailedRecords     int      `json:"failed_records"`
	Errors            []string `json:"errors,omitempty"`
}

// ledgerRecordEntry serializes disk writes and deletes for a single record
// while keeping lock acquisition strictly ordered: entry.ioMu -> l.mu.
type ledgerRecordEntry struct {
	ioMu         sync.Mutex
	rec          *OwnershipRecord
	rev          uint64
	persistedRev uint64
	deleted      bool
}

// ProcessLedger maintains atomic per-spawn ownership records across crashes.
type ProcessLedger struct {
	dir        string
	dataDir    string
	project    string
	hostname   string
	bootID     string
	instanceID string
	owner      ProcessIdentity
	ownerFile  string

	mu           sync.Mutex
	records      map[string]*ledgerRecordEntry // recordID -> entry
	bySessionKey map[string]string             // sessionKey -> latest recordID
	closed       bool

	// Overridable callbacks for scope/cgroup teardown & tests.
	stopScopeFn     func(unit string) error
	killScopeFn     func(unit string) error
	killCgroupFn    func(cgroupRel string) error
	killProcFn      func(pid int, expectedStart string) error
	persistRecordFn func(rec *OwnershipRecord) error
}

var ledgerDataDirLocks sync.Map // clean dataDir -> *sync.Mutex

func lockLedgerDataDir(dataDir string) func() {
	v, _ := ledgerDataDirLocks.LoadOrStore(dataDir, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func canonicalDataDir(dataDir string) string {
	cleaned := filepath.Clean(strings.TrimSpace(dataDir))
	if cleaned == "" || cleaned == "." {
		return ""
	}
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	return cleaned
}

func randomHexID(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// NewProcessLedger creates a process ownership ledger under <dataDir>/process-ledger
// and publishes this instance's owner marker immediately so concurrent instances
// do not tear down our shared slices while we are alive.
func NewProcessLedger(dataDir, project string) (*ProcessLedger, error) {
	canonDir := canonicalDataDir(dataDir)
	if canonDir == "" {
		return nil, errors.New("process ledger: data dir is empty")
	}
	hostname, _ := os.Hostname()
	selfPID := os.Getpid()
	ownerStart, ok := ledgerProcStartTime(selfPID)
	if !ok || ownerStart == "" {
		return nil, fmt.Errorf("process ledger: cannot read own start time for pid %d", selfPID)
	}
	instanceID := randomHexID(16)
	ledgerDir := filepath.Join(canonDir, processLedgerDirName)
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		return nil, fmt.Errorf("process ledger: create dir: %w", err)
	}

	l := &ProcessLedger{
		dir:          ledgerDir,
		dataDir:      canonDir,
		project:      project,
		hostname:     hostname,
		bootID:       currentBootID(),
		instanceID:   instanceID,
		owner:        ProcessIdentity{PID: selfPID, StartTime: ownerStart},
		ownerFile:    "owner-" + instanceID,
		records:      make(map[string]*ledgerRecordEntry),
		bySessionKey: make(map[string]string),
		killProcFn:   killVerifiedLedgerPID,
	}
	if err := l.writeOwnerMarker(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *ProcessLedger) writeOwnerMarker() error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rec := &OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   l.ownerFile,
		InstanceID: l.instanceID,
		Project:    l.project,
		Hostname:   l.hostname,
		BootID:     l.bootID,
		DataDir:    l.dataDir,
		Owner:      l.owner,
		Processes:  []ChildProcessIdentity{},
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	return l.persistRecord(rec)
}

func (l *ProcessLedger) persistRecord(rec *OwnershipRecord) error {
	if l == nil || rec == nil || rec.RecordID == "" {
		return nil
	}
	if fn := l.persistRecordFn; fn != nil {
		return fn(rec)
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	// Persist strictly on local disk without triggering inflightPusher, so
	// bot_only daemon auto_resume never misreads ledger records as inflight crashes.
	return writeAtomicFile(l.dir, rec.RecordID+".json", body)
}

func (l *ProcessLedger) flushEntry(entry *ledgerRecordEntry) error {
	if l == nil || entry == nil {
		return nil
	}
	entry.ioMu.Lock()
	defer entry.ioMu.Unlock()

	l.mu.Lock()
	if entry.deleted {
		recID := entry.rec.RecordID
		l.mu.Unlock()
		l.removeRecordFile(recID)
		return nil
	}
	if entry.persistedRev >= entry.rev {
		l.mu.Unlock()
		return nil
	}
	targetRev := entry.rev
	snapshot := cloneOwnershipRecord(entry.rec)
	l.mu.Unlock()

	if err := l.persistRecord(snapshot); err != nil {
		l.mu.Lock()
		deleted := entry.deleted
		l.mu.Unlock()
		if deleted {
			l.removeRecordFile(snapshot.RecordID)
			return nil
		}
		return err
	}

	l.mu.Lock()
	if entry.deleted {
		l.mu.Unlock()
		l.removeRecordFile(snapshot.RecordID)
		return nil
	}
	if targetRev > entry.persistedRev {
		entry.persistedRev = targetRev
	}
	l.mu.Unlock()
	return nil
}

func (l *ProcessLedger) removeRecordFile(recordID string) {
	if l == nil || recordID == "" {
		return
	}
	_ = os.Remove(filepath.Join(l.dir, recordID+".json"))
}

// BeginSpawn atomically writes a pre-spawn record before cmd.Start() executes.
func (l *ProcessLedger) BeginSpawn(sessionKey, scopeUnit, cgroupPath string) (string, error) {
	if l == nil {
		return "", nil
	}
	recordID := "spawn-" + l.instanceID[:12] + "-" + randomHexID(8)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rec := &OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   recordID,
		InstanceID: l.instanceID,
		Project:    l.project,
		Hostname:   l.hostname,
		BootID:     l.bootID,
		DataDir:    l.dataDir,
		SessionKey: sessionKey,
		ScopeUnit:  scopeUnit,
		CgroupPath: cgroupPath,
		Owner:      l.owner,
		Processes:  []ChildProcessIdentity{},
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	entry := &ledgerRecordEntry{rec: rec, rev: 1}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return "", errors.New("process ledger closed")
	}
	l.records[recordID] = entry
	if sessionKey != "" {
		l.bySessionKey[sessionKey] = recordID
	}
	l.mu.Unlock()

	if err := l.flushEntry(entry); err != nil {
		entry.ioMu.Lock()
		l.mu.Lock()
		entry.deleted = true
		delete(l.records, recordID)
		if sessionKey != "" && l.bySessionKey[sessionKey] == recordID {
			delete(l.bySessionKey, sessionKey)
		}
		l.mu.Unlock()
		l.removeRecordFile(recordID)
		entry.ioMu.Unlock()
		return "", err
	}
	return recordID, nil
}

// RecordSpawned captures the child's live (pid, start_time, pgid) and atomically
// writes the ownership record before returning.
func (l *ProcessLedger) RecordSpawned(recordID, sessionKey string, pid int, scopeUnit, cgroupPath string) error {
	if l == nil {
		return nil
	}
	if pid <= 1 {
		return fmt.Errorf("process ledger: invalid spawned pid %d", pid)
	}
	startTime, ok := ledgerProcStartTime(pid)
	if !ok || startTime == "" {
		return fmt.Errorf("process ledger: cannot read start time for pid %d", pid)
	}
	pgid := ledgerProcPGID(pid)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return errors.New("process ledger closed")
	}
	entry := l.records[recordID]
	if entry == nil {
		if recordID == "" {
			recordID = "spawn-" + l.instanceID[:12] + "-" + randomHexID(8)
		}
		rec := &OwnershipRecord{
			Version:    processLedgerVersion,
			RecordID:   recordID,
			InstanceID: l.instanceID,
			Project:    l.project,
			Hostname:   l.hostname,
			BootID:     l.bootID,
			DataDir:    l.dataDir,
			CreatedAt:  now,
		}
		entry = &ledgerRecordEntry{rec: rec}
		l.records[recordID] = entry
	}
	rec := entry.rec
	if sessionKey != "" {
		rec.SessionKey = sessionKey
		l.bySessionKey[sessionKey] = recordID
	}
	if scopeUnit != "" {
		rec.ScopeUnit = scopeUnit
	}
	if cgroupPath != "" {
		rec.CgroupPath = cgroupPath
	}
	rec.Owner = l.owner
	rec.UpdatedAt = now
	rec.Processes = mergeChildIdentities(rec.Processes, []ChildProcessIdentity{{
		PID:       pid,
		StartTime: startTime,
		PGID:      pgid,
	}})
	entry.rev++
	l.mu.Unlock()

	return l.flushEntry(entry)
}

// UpdateSessionProcesses appends newly observed child/grandchild PIDs for an
// active session so even reparented descendants are tracked across crashes.
func (l *ProcessLedger) UpdateSessionProcesses(sessionKey string, pids []int) error {
	if l == nil || sessionKey == "" || len(pids) == 0 {
		return nil
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	recordID := l.bySessionKey[sessionKey]
	if recordID == "" {
		l.mu.Unlock()
		return nil
	}
	entry := l.records[recordID]
	if entry == nil || entry.deleted || entry.rec == nil {
		l.mu.Unlock()
		return nil
	}
	rec := entry.rec
	existing := make(map[int]string, len(rec.Processes))
	for _, p := range rec.Processes {
		existing[p.PID] = p.StartTime
	}
	var added []ChildProcessIdentity
	for _, pid := range pids {
		if pid <= 1 || pid == l.owner.PID {
			continue
		}
		st, ok := ledgerProcStartTime(pid)
		if !ok || st == "" {
			continue
		}
		if existing[pid] == st {
			continue
		}
		added = append(added, ChildProcessIdentity{
			PID:       pid,
			StartTime: st,
			PGID:      ledgerProcPGID(pid),
		})
	}
	if len(added) == 0 {
		l.mu.Unlock()
		return nil
	}
	rec.Processes = mergeChildIdentities(rec.Processes, added)
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	entry.rev++
	l.mu.Unlock()
	return l.flushEntry(entry)
}

// ReleaseRecord removes a spawn record once its process tree is confirmed gone.
func (l *ProcessLedger) ReleaseRecord(recordID string) {
	if l == nil || recordID == "" {
		return
	}
	l.mu.Lock()
	entry := l.records[recordID]
	delete(l.records, recordID)
	if entry != nil && entry.rec != nil {
		entry.deleted = true
		if entry.rec.SessionKey != "" && l.bySessionKey[entry.rec.SessionKey] == recordID {
			delete(l.bySessionKey, entry.rec.SessionKey)
		}
	}
	l.mu.Unlock()
	if entry != nil {
		entry.ioMu.Lock()
		l.removeRecordFile(recordID)
		entry.ioMu.Unlock()
		return
	}
	l.removeRecordFile(recordID)
}

// ReleaseSession removes the latest spawn record bound to sessionKey.
func (l *ProcessLedger) ReleaseSession(sessionKey string) {
	if l == nil || sessionKey == "" {
		return
	}
	l.mu.Lock()
	var entries []*ledgerRecordEntry
	seen := make(map[string]bool)
	if id := l.bySessionKey[sessionKey]; id != "" {
		delete(l.bySessionKey, sessionKey)
		if entry := l.records[id]; entry != nil {
			entry.deleted = true
			entries = append(entries, entry)
			seen[id] = true
		}
		delete(l.records, id)
	}
	for id, entry := range l.records {
		if entry != nil && entry.rec != nil && entry.rec.SessionKey == sessionKey {
			entry.deleted = true
			delete(l.records, id)
			if !seen[id] {
				entries = append(entries, entry)
				seen[id] = true
			}
		}
	}
	l.mu.Unlock()
	for _, entry := range entries {
		entry.ioMu.Lock()
		if entry.rec != nil {
			l.removeRecordFile(entry.rec.RecordID)
		}
		entry.ioMu.Unlock()
	}
}

// RecordIDForSession returns the tracked ledger record ID for sessionKey, if any.
func (l *ProcessLedger) RecordIDForSession(sessionKey string) string {
	if l == nil || sessionKey == "" {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bySessionKey[sessionKey]
}

// SessionProcesses returns a copy of all child/descendant process identities
// recorded for sessionKey across this ledger instance.
func (l *ProcessLedger) SessionProcesses(sessionKey string) []ChildProcessIdentity {
	if l == nil || sessionKey == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []ChildProcessIdentity
	seen := make(map[int]bool)
	for _, entry := range l.records {
		if entry == nil || entry.deleted || entry.rec == nil || entry.rec.SessionKey != sessionKey {
			continue
		}
		for _, p := range entry.rec.Processes {
			if p.PID > 1 && !seen[p.PID] {
				seen[p.PID] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// Close removes the instance owner marker on graceful shutdown.
func (l *ProcessLedger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	ownerFile := l.ownerFile
	l.mu.Unlock()
	l.removeRecordFile(ownerFile)
}

// HasOtherLiveOwner reports whether another live cc-connect process currently
// owns records in the same dataDir and hostname.
func (l *ProcessLedger) HasOtherLiveOwner() bool {
	if l == nil {
		return false
	}
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		rec, err := readOwnershipRecord(filepath.Join(l.dir, ent.Name()))
		if err != nil {
			continue
		}
		if rec.Hostname != l.hostname || canonicalDataDir(rec.DataDir) != l.dataDir {
			continue
		}
		if rec.BootID == "" || rec.BootID != l.bootID {
			continue
		}
		if ledgerIdentityMatches(rec.Owner) && rec.Owner.PID != l.owner.PID {
			return true
		}
	}
	return false
}

// InspectOrphans lists dead-owner ledger records and any currently live verified
// orphan PIDs (strictly matching boot_id + start_time).
func (l *ProcessLedger) InspectOrphans() []OrphanProcessRecord {
	if l == nil {
		return nil
	}
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil
	}
	var out []OrphanProcessRecord
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		rec, err := readOwnershipRecord(filepath.Join(l.dir, ent.Name()))
		if err != nil {
			continue
		}
		if rec.Hostname != l.hostname || canonicalDataDir(rec.DataDir) != l.dataDir {
			continue
		}
		if rec.BootID == "" || rec.BootID != l.bootID {
			continue
		}
		if ledgerIdentityMatches(rec.Owner) {
			continue
		}
		var livePIDs []int
		for _, p := range rec.Processes {
			if p.PID <= 1 || p.PID == l.owner.PID || p.StartTime == "" {
				continue
			}
			if ledgerIdentityMatches(ProcessIdentity{PID: p.PID, StartTime: p.StartTime}) {
				livePIDs = append(livePIDs, p.PID)
			}
		}
		if len(livePIDs) == 0 && len(rec.Processes) == 0 && rec.ScopeUnit == "" && rec.CgroupPath == "" {
			continue
		}
		out = append(out, OrphanProcessRecord{
			RecordID:   rec.RecordID,
			SessionKey: rec.SessionKey,
			ScopeUnit:  rec.ScopeUnit,
			CgroupPath: rec.CgroupPath,
			Owner:      rec.Owner,
			BootID:     rec.BootID,
			Processes:  append([]ChildProcessIdentity(nil), rec.Processes...),
			LivePIDs:   livePIDs,
			UpdatedAt:  rec.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].RecordID < out[j].RecordID
	})
	return out
}

// ReapOrphans inspects all ledger files in dataDir, safely reaps any verified
// live processes belonging to dead owners (matching boot_id and start_time),
// and removes ledger files only after confirming their targets are gone.
func (l *ProcessLedger) ReapOrphans(ctx context.Context) OrphanCleanupReport {
	report := OrphanCleanupReport{KilledPIDs: []int{}}
	if l == nil {
		return report
	}
	defer lockLedgerDataDir(l.dataDir)()

	entries, err := os.ReadDir(l.dir)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return report
	}
	type deadLedgerEntry struct {
		path string
		name string
		rec  *OwnershipRecord
	}

	// Snapshot active spawns held by the current instance first so even pre-commit
	// live sessions are protected during scanning. Do not seed l.owner.PID itself
	// (we already guard pid == l.owner.PID explicitly) so live peer owners and
	// live recorded spawns form exact protected subtrees without blocking
	// orphan reaping when a test or process shares a parent.
	protectedPIDs := map[int]bool{}
	liveSessionKeys := map[string]bool{}
	l.mu.Lock()
	killScopeFn := l.killScopeFn
	stopScopeFn := l.stopScopeFn
	killCgroupFn := l.killCgroupFn
	killFn := l.killProcFn
	for _, entry := range l.records {
		if entry == nil || entry.deleted || entry.rec == nil {
			continue
		}
		liveRec := entry.rec
		if liveRec.SessionKey != "" {
			liveSessionKeys[liveRec.SessionKey] = true
		}
		for _, p := range liveRec.Processes {
			if p.PID > 1 && p.StartTime != "" && ledgerIdentityMatches(ProcessIdentity{PID: p.PID, StartTime: p.StartTime}) {
				protectedPIDs[p.PID] = true
			}
		}
	}
	l.mu.Unlock()
	if killFn == nil {
		killFn = killVerifiedLedgerPID
	}

	killedSeen := make(map[int]bool)
	reusedSeen := make(map[int]bool)
	var deadRecords []deadLedgerEntry

	// Pass 1: clean previous-boot files, gather live-owner protected PIDs and
	// occupied session_keys, and stage only confirmed dead-owner records.
	for _, ent := range entries {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		recordPath := filepath.Join(l.dir, ent.Name())
		rec, err := readOwnershipRecord(recordPath)
		if err != nil {
			// Incomplete or unknown records never authorize a signal.
			continue
		}
		report.ScannedRecords++
		if rec.Hostname != l.hostname || canonicalDataDir(rec.DataDir) != l.dataDir {
			continue
		}
		// Across a reboot, boot_id differs: never kill any PID from a previous boot;
		// just remove the obsolete ledger file.
		if rec.BootID == "" || rec.BootID != l.bootID {
			if err := os.Remove(recordPath); err == nil || errors.Is(err, os.ErrNotExist) {
				report.CleanedRecords++
			}
			continue
		}
		if ledgerIdentityMatches(rec.Owner) {
			if rec.Owner.PID != l.owner.PID {
				report.HasOtherLiveOwner = true
				protectedPIDs[rec.Owner.PID] = true
			}
			if rec.SessionKey != "" {
				liveSessionKeys[rec.SessionKey] = true
			}
			for _, p := range rec.Processes {
				if p.PID > 1 && p.StartTime != "" && ledgerIdentityMatches(ProcessIdentity{PID: p.PID, StartTime: p.StartTime}) {
					protectedPIDs[p.PID] = true
				}
			}
			continue
		}
		deadRecords = append(deadRecords, deadLedgerEntry{path: recordPath, name: ent.Name(), rec: rec})
	}

	// Pass 2: reap dead-owner records while never crossing into live-owner trees.
	for _, entry := range deadRecords {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		recordPath, rec := entry.path, entry.rec

		// Owner is dead and boot_id matches. Reap scope/cgroup and verified processes.
		survived := false
		if rec.ScopeUnit != "" {
			if killScopeFn != nil {
				if err := killScopeFn(rec.ScopeUnit); err != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("scope %s: %v", rec.ScopeUnit, err))
					survived = true
				} else {
					report.StoppedScopes = append(report.StoppedScopes, rec.ScopeUnit)
				}
			} else if stopScopeFn != nil {
				if err := stopScopeFn(rec.ScopeUnit); err != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("stop scope %s: %v", rec.ScopeUnit, err))
					survived = true
				} else {
					report.StoppedScopes = append(report.StoppedScopes, rec.ScopeUnit)
				}
			}
		}
		if rec.CgroupPath != "" && killCgroupFn != nil {
			if err := killCgroupFn(rec.CgroupPath); err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("cgroup %s: %v", rec.CgroupPath, err))
				survived = true
			}
		}

		allowEnvTag := rec.SessionKey == "" || !liveSessionKeys[rec.SessionKey]
		var targets []ProcessIdentity
		for _, proc := range rec.Processes {
			if proc.PID <= 1 || proc.PID == l.owner.PID || protectedPIDs[proc.PID] || proc.StartTime == "" {
				continue
			}
			expected := ProcessIdentity{PID: proc.PID, StartTime: proc.StartTime}
			if !ledgerIdentityMatches(expected) {
				if ledgerPIDExists(proc.PID) && !reusedSeen[proc.PID] {
					reusedSeen[proc.PID] = true
					report.SkippedReusedPIDs = append(report.SkippedReusedPIDs, proc.PID)
				}
				continue
			}
			// Collect verified descendants/session-tagged grandchildren before killing proc.
			descendants := collectVerifiedOrphanTargets(proc, rec.SessionKey, rec.Project, rec.DataDir, l.owner.PID, protectedPIDs, allowEnvTag)
			targets = append(targets, descendants...)
			targets = append(targets, expected)
		}

		seenTarget := make(map[int]bool, len(targets))
		for _, target := range targets {
			if target.PID <= 1 || target.PID == l.owner.PID || protectedPIDs[target.PID] || target.StartTime == "" || seenTarget[target.PID] {
				continue
			}
			seenTarget[target.PID] = true
			if !ledgerIdentityMatches(target) {
				continue
			}
			if err := killFn(target.PID, target.StartTime); err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("kill pid %d: %v", target.PID, err))
			} else if !killedSeen[target.PID] {
				killedSeen[target.PID] = true
				report.KilledPIDs = append(report.KilledPIDs, target.PID)
			}
		}

		// Confirm every targeted process actually exited before deleting the ledger file.
		for _, target := range targets {
			if target.PID <= 1 || target.PID == l.owner.PID || protectedPIDs[target.PID] || target.StartTime == "" {
				continue
			}
			stillAlive := false
			for attempt := 0; attempt < orphanPollAttempts; attempt++ {
				if !ledgerIdentityMatches(target) {
					stillAlive = false
					break
				}
				stillAlive = true
				time.Sleep(orphanPollInterval)
			}
			if stillAlive {
				survived = true
				break
			}
		}

		if survived {
			report.FailedRecords++
			slog.Warn("process ledger: orphan survived cleanup; retaining record",
				"record", entry.name, "session_key", rec.SessionKey)
			continue
		}
		if err := os.Remove(recordPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			report.FailedRecords++
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		report.CleanedRecords++
	}
	sort.Ints(report.KilledPIDs)
	sort.Ints(report.SkippedReusedPIDs)
	return report
}

func expandProtectedPIDs(seeds map[int]bool, byPPID map[int][]int) map[int]bool {
	out := make(map[int]bool, len(seeds))
	var queue []int
	for pid, ok := range seeds {
		if ok && pid > 1 {
			out[pid] = true
			queue = append(queue, pid)
		}
	}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range byPPID[parent] {
			if !out[child] {
				out[child] = true
				queue = append(queue, child)
			}
		}
	}
	return out
}

func readOwnershipRecord(path string) (*OwnershipRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec OwnershipRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.Version != processLedgerVersion || rec.RecordID == "" || rec.Owner.PID <= 0 || rec.Owner.StartTime == "" {
		return nil, errors.New("incomplete or unsupported ownership record")
	}
	for _, p := range rec.Processes {
		if p.PID < 2 || strings.TrimSpace(p.StartTime) == "" {
			return nil, errors.New("invalid child process identity")
		}
	}
	return &rec, nil
}

// KillVerifiedPID sends SIGKILL to pid only when its live process start time
// matches expectedStart. On Linux 5.1+ it pins the process with pidfd_open and
// signals it via pidfd_send_signal after verifying start time.
func KillVerifiedPID(pid int, expectedStart string) error {
	return killVerifiedLedgerPID(pid, expectedStart)
}

func cloneOwnershipRecord(rec *OwnershipRecord) *OwnershipRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.Processes = append([]ChildProcessIdentity(nil), rec.Processes...)
	return &cp
}

func mergeChildIdentities(existing, extra []ChildProcessIdentity) []ChildProcessIdentity {
	if len(extra) == 0 {
		return existing
	}
	out := make([]ChildProcessIdentity, 0, len(existing)+len(extra))
	seen := make(map[string]bool, len(existing)+len(extra))
	for _, item := range existing {
		k := strconv.Itoa(item.PID) + ":" + item.StartTime
		if !seen[k] {
			seen[k] = true
			out = append(out, item)
		}
	}
	for _, item := range extra {
		k := strconv.Itoa(item.PID) + ":" + item.StartTime
		if !seen[k] {
			seen[k] = true
			out = append(out, item)
		}
	}
	return out
}
