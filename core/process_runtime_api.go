package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"sort"
	"strings"
)

// Sentinel errors for POST /processes/signal ownership and PID-reuse checks.
var (
	ErrProcessNotOwned         = errors.New("process is not owned by this session")
	ErrProcessIdentityMismatch = errors.New("process start_time does not match live process")
	ErrSessionNotLive          = errors.New("session is not live")
)

type SessionProcessDiagnostics struct {
	SessionKey    string               `json:"session_key"`
	ScopeUnit     string               `json:"scope_unit,omitempty"`
	ScopeStatus   string               `json:"scope_status"`
	IsolationMode string               `json:"isolation_mode"`
	OOMKilled     bool                 `json:"oom_killed,omitempty"`
	OOMKilledAt   string               `json:"oom_killed_at,omitempty"`
	Processes     []SessionProcessInfo `json:"processes,omitempty"`
}

type ProcessDiagnosticsReport struct {
	Project       string                      `json:"project"`
	IsolationMode string                      `json:"isolation_mode"`
	Sessions      []SessionProcessDiagnostics `json:"sessions"`
	Orphans       []OrphanProcessRecord       `json:"orphans,omitempty"`
	OOMEvents     []ScopeOOMEvent             `json:"oom_events,omitempty"`
}

type SignalProcessRequest struct {
	Project    string `json:"project,omitempty"`
	SessionKey string `json:"session_key"`
	PID        int    `json:"pid,omitempty"`
	StartTime  string `json:"start_time,omitempty"`
	Signal     string `json:"signal"`
	Reason     string `json:"reason,omitempty"`
}

type SignalProcessResult struct {
	Signaled   bool   `json:"signaled"`
	SessionKey string `json:"session_key"`
	Signal     string `json:"signal"`
	PIDs       []int  `json:"pids"`
}

type CleanupOrphansRequest struct {
	Project string `json:"project,omitempty"`
}

func spawnEnvMarker(env []string) (key, project string) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CC_ACTIVITY_KEY="); ok {
			key = v
		} else if v, ok := strings.CutPrefix(kv, "CC_SESSION_KEY="); ok && key == "" {
			key = v
		} else if v, ok := strings.CutPrefix(kv, "CC_PROJECT="); ok {
			project = v
		}
	}
	return key, project
}

// PrepareSessionSpawn writes an atomic pre-spawn ownership record and wraps
// cmd into a session transient scope when supported.
func PrepareSessionSpawn(cmd *exec.Cmd, sessionEnv []string) (done func()) {
	done = func() {}
	if cmd == nil {
		return done
	}
	key, project := spawnEnvMarker(sessionEnv)
	if key == "" {
		key, project = spawnEnvMarker(cmd.Env)
	}
	if key == "" {
		return done
	}
	rc := lookupRuntimeCoord(project)
	if rc == nil {
		return done
	}
	scopeUnit, _ := rc.currentScope().WrapCmd(key, cmd)
	var recordID string
	if rc.ledger != nil {
		recordID, _ = rc.ledger.BeginSpawn(key, scopeUnit, "")
	}
	pendingSpawnsMu.Lock()
	pendingSpawns[cmd] = &pendingSpawnEntry{
		coord:      rc,
		sessionKey: key,
		recordID:   recordID,
		scopeUnit:  scopeUnit,
	}
	pendingSpawnsMu.Unlock()
	return func() {
		finalizeUpstreamPendingSpawn(cmd, nil)
	}
}

// StartSpawn starts cmd and commits the live PID + start_time to the process ledger.
func StartSpawn(cmd *exec.Cmd, done func()) error {
	err := cmd.Start()
	finalizeUpstreamPendingSpawn(cmd, err)
	if done != nil {
		done()
	}
	return err
}

func finalizeUpstreamPendingSpawn(cmd *exec.Cmd, startErr error) {
	if cmd == nil {
		return
	}
	pendingSpawnsMu.Lock()
	entry := pendingSpawns[cmd]
	delete(pendingSpawns, cmd)
	pendingSpawnsMu.Unlock()
	if entry == nil {
		return
	}
	if startErr == nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		pid := cmd.Process.Pid
		if entry.coord != nil {
			entry.coord.clearSessionOOM(entry.sessionKey)
			entry.coord.currentScope().Hold(entry.sessionKey, entry.scopeUnit, pid)
			if entry.scopeUnit != "" {
				entry.coord.setSessionScopeUnit(entry.sessionKey, entry.scopeUnit)
			}
			if entry.coord.ledger != nil && entry.recordID != "" {
				_ = entry.coord.ledger.RecordSpawned(entry.recordID, entry.sessionKey, pid, entry.scopeUnit, "")
			}
		}
		return
	}
	if entry.coord != nil && entry.coord.ledger != nil && entry.recordID != "" {
		entry.coord.ledger.ReleaseRecord(entry.recordID)
	}
}

// ProcessDiagnostics returns process tree, scope/OOM state, and orphan ledger records.
func (e *Engine) ProcessDiagnostics() ProcessDiagnosticsReport {
	if e == nil {
		return ProcessDiagnosticsReport{
			IsolationMode: string(IsolationDisabled),
			Sessions:      []SessionProcessDiagnostics{},
		}
	}
	rc := e.runtimeCoord()
	rep := ProcessDiagnosticsReport{
		Project:       e.name,
		IsolationMode: string(rc.isolationMode()),
		Sessions:      []SessionProcessDiagnostics{},
	}
	if rc == nil || rc.ledger == nil {
		return rep
	}
	rep.Orphans = rc.ledger.InspectOrphans()
	rep.OOMEvents = rc.allOOMEvents()

	rc.ledger.mu.Lock()
	keys := make([]string, 0, len(rc.ledger.bySessionKey))
	for k := range rc.ledger.bySessionKey {
		keys = append(keys, k)
	}
	rc.ledger.mu.Unlock()
	sort.Strings(keys)

	for _, key := range keys {
		tracked := rc.ledger.SessionProcesses(key)
		extra := make([]int, 0, len(tracked))
		for _, p := range tracked {
			extra = append(extra, p.PID)
		}
		var rootPID int
		if len(extra) > 0 {
			rootPID = extra[0]
		}
		procs := collectSessionProcessTree(rootPID, extra, "", key, e.name, rc.dataDir)
		sd := SessionProcessDiagnostics{
			SessionKey:    key,
			ScopeUnit:     rc.sessionScopeUnit(key),
			ScopeStatus:   string(rc.scopeStatus(key, "")),
			IsolationMode: rep.IsolationMode,
			Processes:     procs,
		}
		if ev, ok := rc.sessionOOMInfo(key); ok {
			sd.OOMKilled = true
			sd.OOMKilledAt = ev.At
			sd.ScopeStatus = string(ScopeStatusOOMKilled)
		}
		rep.Sessions = append(rep.Sessions, sd)
	}
	return rep
}

// CleanupOrphans inspects and reaps dead-owner ledger records for this engine.
func (e *Engine) CleanupOrphans(ctx context.Context) OrphanCleanupReport {
	rc := e.runtimeCoord()
	if rc == nil || rc.ledger == nil {
		return OrphanCleanupReport{KilledPIDs: []int{}}
	}
	if ctx == nil {
		ctx = e.ctx
	}
	return rc.ledger.ReapOrphans(ctx)
}

// SignalSessionProcess sends SIGTERM or SIGKILL with ownership + start_time verification.
func (e *Engine) SignalSessionProcess(req SignalProcessRequest) (SignalProcessResult, error) {
	sig := strings.ToUpper(strings.TrimSpace(req.Signal))
	res := SignalProcessResult{
		SessionKey: req.SessionKey,
		Signal:     sig,
		PIDs:       []int{},
	}
	rc := e.runtimeCoord()
	owned := make(map[int]ProcessIdentity)
	if rc != nil && rc.ledger != nil {
		var extra []int
		for _, p := range rc.ledger.SessionProcesses(req.SessionKey) {
			owned[p.PID] = ProcessIdentity{PID: p.PID, StartTime: p.StartTime}
			extra = append(extra, p.PID)
		}
		var rootPID int
		if len(extra) > 0 {
			rootPID = extra[0]
		}
		for _, pr := range collectSessionProcessTree(rootPID, extra, "", req.SessionKey, e.name, rc.dataDir) {
			owned[pr.PID] = ProcessIdentity{PID: pr.PID, StartTime: pr.StartTime}
		}
	}

	if req.PID > 1 {
		id, ok := owned[req.PID]
		if !ok {
			return res, ErrProcessNotOwned
		}
		expectedStart := strings.TrimSpace(req.StartTime)
		liveStart, liveOK := ledgerProcStartTime(req.PID)
		if expectedStart == "" || !liveOK || liveStart != expectedStart || (id.StartTime != "" && id.StartTime != expectedStart) {
			return res, ErrProcessIdentityMismatch
		}
		if err := sendVerifiedSignal(req.PID, expectedStart, sig); err != nil {
			return res, err
		}
		res.Signaled = true
		res.PIDs = []int{req.PID}
		return res, nil
	}

	if len(owned) == 0 {
		return res, ErrSessionNotLive
	}
	var ids []ProcessIdentity
	for _, id := range owned {
		if ledgerIdentityMatches(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return res, ErrSessionNotLive
	}
	if sig == "SIGKILL" && rc != nil {
		if err := rc.killSessionScope(req.SessionKey); err != nil {
			return res, err
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].PID > ids[j].PID })
	for _, id := range ids {
		if ledgerIdentityMatches(id) {
			if err := sendVerifiedSignal(id.PID, id.StartTime, sig); err != nil {
				return res, err
			}
		}
		res.PIDs = append(res.PIDs, id.PID)
	}
	if sig == "SIGKILL" && rc != nil && rc.ledger != nil {
		rc.ledger.ReleaseSession(req.SessionKey)
	}
	res.Signaled = true
	return res, nil
}

func (s *APIServer) resolveDiagEngine(w http.ResponseWriter, project string) *Engine {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if project != "" {
		e := s.engines[project]
		if e == nil {
			apiJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		}
		return e
	}
	if len(s.engines) == 1 {
		for _, e := range s.engines {
			return e
		}
	}
	apiJSON(w, http.StatusBadRequest, map[string]string{"error": "project is required"})
	return nil
}

func (s *APIServer) handleProcessDiagnostics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		apiJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	engine := s.resolveDiagEngine(w, r.URL.Query().Get("project"))
	if engine == nil {
		return
	}
	apiJSON(w, http.StatusOK, engine.ProcessDiagnostics())
}

func (s *APIServer) handleProcessSignal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		apiJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req SignalProcessRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	req.SessionKey = strings.TrimSpace(req.SessionKey)
	req.Signal = strings.ToUpper(strings.TrimSpace(req.Signal))
	if req.SessionKey == "" {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "session_key is required"})
		return
	}
	if req.Signal != "SIGTERM" && req.Signal != "SIGKILL" {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "signal must be SIGTERM or SIGKILL"})
		return
	}
	if req.PID < 0 || req.PID == 1 || (req.PID > 1 && strings.TrimSpace(req.StartTime) == "") {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "pid > 1 requires start_time"})
		return
	}
	engine := s.resolveDiagEngine(w, req.Project)
	if engine == nil {
		return
	}
	res, err := engine.SignalSessionProcess(req)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrSessionNotLive), errors.Is(err, ErrProcessNotOwned):
			status = http.StatusNotFound
		case errors.Is(err, ErrProcessIdentityMismatch):
			status = http.StatusConflict
		}
		apiJSON(w, status, map[string]any{"signaled": false, "error": err.Error()})
		return
	}
	apiJSON(w, http.StatusOK, res)
}

func (s *APIServer) handleCleanupOrphans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		apiJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req CleanupOrphansRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	engine := s.resolveDiagEngine(w, req.Project)
	if engine == nil {
		return
	}
	apiJSON(w, http.StatusOK, engine.CleanupOrphans(r.Context()))
}
