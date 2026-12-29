package core

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestUpstreamProcessDiagnosticsAndSignalEndpoints(t *testing.T) {
	dataDir := t.TempDir()
	sockDir, err := os.MkdirTemp("/tmp", "ccup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDataDir(dataDir)
	e.EnableProcessIsolation()
	t.Cleanup(func() { _ = e.Stop() })

	srv, err := NewAPIServer(sockDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop() })
	srv.RegisterEngine("test", e)

	rc := e.runtimeCoord()
	child := testLongSleepCmd(t)
	childStart, _ := ledgerProcStartTime(child.Process.Pid)
	sessionKey := "feishu:oc_up:root:om_1"
	recID, err := rc.ledger.BeginSpawn(sessionKey, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.ledger.RecordSpawned(recID, sessionKey, child.Process.Pid, "", ""); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/processes/diagnostics?project=test", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	var diag ProcessDiagnosticsReport
	if err := json.Unmarshal(rec.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	if len(diag.Sessions) != 1 || len(diag.Sessions[0].Processes) == 0 {
		t.Fatalf("unexpected diagnostics: %+v", diag)
	}

	// Mismatched start_time -> 409 and process survives.
	badBody, _ := json.Marshal(SignalProcessRequest{
		Project:    "test",
		SessionKey: sessionKey,
		PID:        child.Process.Pid,
		StartTime:  childStart + "-mismatch",
		Signal:     "SIGKILL",
	})
	badReq := httptest.NewRequest(http.MethodPost, "/processes/signal", bytes.NewReader(badBody))
	badRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusConflict || !processStillAlive(child.Process.Pid) {
		t.Fatalf("expected 409 and alive child, got code=%d alive=%v", badRec.Code, processStillAlive(child.Process.Pid))
	}

	// Matching (pid, start_time) -> 200.
	okBody, _ := json.Marshal(SignalProcessRequest{
		Project:    "test",
		SessionKey: sessionKey,
		PID:        child.Process.Pid,
		StartTime:  childStart,
		Signal:     "SIGKILL",
	})
	okReq := httptest.NewRequest(http.MethodPost, "/processes/signal", bytes.NewReader(okBody))
	okRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("signal status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	var sigRes SignalProcessResult
	if err := json.Unmarshal(okRec.Body.Bytes(), &sigRes); err != nil {
		t.Fatal(err)
	}
	if !sigRes.Signaled || !slices.Contains(sigRes.PIDs, child.Process.Pid) {
		t.Fatalf("unexpected SignalProcessResult: %+v", sigRes)
	}
}

func TestProcessRuntimeEndpoints_DefaultUnsetDisabled(t *testing.T) {
	dataDir := t.TempDir()
	canonDir := canonicalDataDir(dataDir)
	sockDir, err := os.MkdirTemp("/tmp", "ccup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	child := testLongSleepCmd(t)
	childStart, ok := ledgerProcStartTime(child.Process.Pid)
	if !ok || childStart == "" {
		t.Fatalf("read child start time failed")
	}
	hostname, _ := os.Hostname()
	deadOwner := testDeadProcessIdentity(t)
	ledgerDir := filepath.Join(canonDir, processLedgerDirName)
	orphanRec := OwnershipRecord{
		Version:    processLedgerVersion,
		RecordID:   "spawn-disabled-orphan",
		InstanceID: "dead-inst-disabled",
		Project:    "test-disabled",
		Hostname:   hostname,
		BootID:     currentBootID(),
		DataDir:    canonDir,
		SessionKey: "feishu:oc_dis:root:om_1",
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
	if err := writeAtomicFile(ledgerDir, orphanRec.RecordID+".json", raw); err != nil {
		t.Fatalf("seed orphan record: %v", err)
	}

	e := NewEngine("test-disabled", &stubAgent{}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangEnglish)
	e.SetDataDir(dataDir)
	t.Cleanup(func() { _ = e.Stop() })

	if e.runtimeCoord() != nil {
		t.Fatalf("expected runtimeCoord() == nil when EnableProcessIsolation is unset")
	}

	srv, err := NewAPIServer(sockDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop() })
	srv.RegisterEngine("test-disabled", e)

	// GET /processes/diagnostics returns disabled/empty report without touching ledger.
	diagReq := httptest.NewRequest(http.MethodGet, "/processes/diagnostics?project=test-disabled", nil)
	diagRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(diagRec, diagReq)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	var diag ProcessDiagnosticsReport
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	if diag.IsolationMode != string(IsolationDisabled) || len(diag.Sessions) != 0 || len(diag.Orphans) != 0 {
		t.Fatalf("unexpected diagnostics when disabled: %+v", diag)
	}

	// POST /processes/cleanup-orphans does not reap when process isolation is unset.
	cleanBody, _ := json.Marshal(CleanupOrphansRequest{Project: "test-disabled"})
	cleanReq := httptest.NewRequest(http.MethodPost, "/processes/cleanup-orphans", bytes.NewReader(cleanBody))
	cleanRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(cleanRec, cleanReq)
	if cleanRec.Code != http.StatusOK {
		t.Fatalf("cleanup-orphans status=%d body=%s", cleanRec.Code, cleanRec.Body.String())
	}
	var cleanRep OrphanCleanupReport
	if err := json.Unmarshal(cleanRec.Body.Bytes(), &cleanRep); err != nil {
		t.Fatal(err)
	}
	if cleanRep.ScannedRecords != 0 || cleanRep.CleanedRecords != 0 || len(cleanRep.KilledPIDs) != 0 {
		t.Fatalf("unexpected cleanup report when disabled: %+v", cleanRep)
	}

	// POST /processes/signal returns 404 and leaves child alive.
	sigBody, _ := json.Marshal(SignalProcessRequest{
		Project:    "test-disabled",
		SessionKey: orphanRec.SessionKey,
		PID:        child.Process.Pid,
		StartTime:  childStart,
		Signal:     "SIGKILL",
	})
	sigReq := httptest.NewRequest(http.MethodPost, "/processes/signal", bytes.NewReader(sigBody))
	sigRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(sigRec, sigReq)
	if sigRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when disabled, got %d body=%s", sigRec.Code, sigRec.Body.String())
	}

	if !processStillAlive(child.Process.Pid) {
		t.Fatalf("child process %d was signaled despite process isolation unset", child.Process.Pid)
	}
	if _, err := os.Stat(filepath.Join(ledgerDir, orphanRec.RecordID+".json")); err != nil {
		t.Fatalf("pre-seeded orphan record was modified/removed when disabled: %v", err)
	}

	// PrepareSessionSpawn is also a safe no-op when process isolation is unset.
	done := PrepareSessionSpawn(exec.Command("dummy"), []string{"CC_ACTIVITY_KEY=" + orphanRec.SessionKey, "CC_PROJECT=test-disabled"})
	done()
	entries, err := os.ReadDir(ledgerDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != orphanRec.RecordID+".json" {
		t.Fatalf("expected only pre-seeded file in ledger dir, got %v", entries)
	}
}
