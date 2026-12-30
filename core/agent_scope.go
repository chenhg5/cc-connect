package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
)

// ScopeStatus represents the lifecycle / OOM state of an isolated harness scope.
type ScopeStatus string

const (
	ScopeStatusRunning   ScopeStatus = "running"
	ScopeStatusStopping  ScopeStatus = "stopping"
	ScopeStatusGone      ScopeStatus = "gone"
	ScopeStatusOOMKilled ScopeStatus = "oom-killed"
	ScopeStatusUnscoped  ScopeStatus = "unscoped"
)

// IsolationMode describes how a session's harness and descendants are isolated.
type IsolationMode string

const (
	IsolationDelegatedCgroup IsolationMode = "delegated_cgroup"
	IsolationTransientScope  IsolationMode = "transient_scope"
	IsolationWindowsJob      IsolationMode = "windows_job"
	IsolationProcessGroup    IsolationMode = "process_group"
	IsolationDisabled        IsolationMode = "disabled"
)

// ScopeState captures the systemd unit + cgroup v2 signals used by ClassifyScope.
type ScopeState struct {
	LoadState   string
	ActiveState string
	Result      string
	OOMPolicy   string
	OOMKills    *uint64
	Populated   *bool
}

// ClassifyScope classifies a systemd transient scope unit state into one of
// "oom-killed", "gone", "stopping", or "running" (aligned with T3 agentScope.ts).
//
// Pipes can close before systemd finishes recording oom-kill; stopping, empty,
// or OOM-counted scopes remain in "stopping" so callers poll until settled.
func ClassifyScope(state ScopeState) ScopeStatus {
	if state.Result == "oom-kill" {
		return ScopeStatusOOMKilled
	}
	if state.LoadState != "loaded" ||
		state.ActiveState == "inactive" ||
		state.ActiveState == "failed" {
		return ScopeStatusGone
	}
	if state.ActiveState == "deactivating" ||
		(state.OOMKills != nil && *state.OOMKills > 0) ||
		(state.Populated != nil && !*state.Populated) {
		return ScopeStatusStopping
	}
	return ScopeStatusRunning
}

// ScopeOOMEvent records an OOM kill detected on a session's transient scope
// or session cgroup.
type ScopeOOMEvent struct {
	SessionKey   string `json:"session_key"`
	ScopeUnit    string `json:"scope_unit,omitempty"`
	Cgroup       string `json:"cgroup,omitempty"`
	At           string `json:"at"`
	OwnLimit     bool   `json:"own_limit"`
	MemPeakBytes uint64 `json:"mem_peak_bytes,omitempty"`
}

// ScopeManager abstracts transient scope / Windows Job isolation across OSes.
type ScopeManager interface {
	Mode() IsolationMode
	Available() bool
	WrapCmd(sessionKey string, cmd *exec.Cmd) (unit string, wrapped bool)
	Hold(sessionKey, unit string, pid int)
	StopScope(unit string) error
	KillScope(unit string) error
	ScopeStatusFor(sessionKey, unit, cgroupRel string) ScopeStatus
	CheckOOMKilled(sessionKey, unit, cgroupRel string) (bool, *ScopeOOMEvent)
	StopLeftover(hasOtherLiveOwner bool)
	UnitPids(unit string) []int
	Close()
}

func ownedAgentSlice(dataDir string) string {
	canon := canonicalDataDir(dataDir)
	sum := sha256.Sum256([]byte(canon))
	return "app-cc-connect-agents-" + hex.EncodeToString(sum[:])[:12] + ".slice"
}

func sanitizeScopeUnitPart(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			b.WriteByte('-')
		}
		if b.Len() >= 24 {
			break
		}
	}
	res := strings.Trim(b.String(), "-_")
	if res == "" {
		return "agent"
	}
	return res
}

func newScopeUnitName(project, suffix string) string {
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return "cc-connect-" + sanitizeScopeUnitPart(project) + "-" + hex.EncodeToString(buf) + "." + suffix
}

// fallbackScopeManager is used when neither delegated cgroups, user systemd,
// nor Windows Job Objects are available (e.g., containers / CI).
type fallbackScopeManager struct{}

func newFallbackScopeManager() *fallbackScopeManager {
	return &fallbackScopeManager{}
}

func (f *fallbackScopeManager) Mode() IsolationMode                          { return IsolationProcessGroup }
func (f *fallbackScopeManager) Available() bool                              { return false }
func (f *fallbackScopeManager) WrapCmd(_ string, _ *exec.Cmd) (string, bool) { return "", false }
func (f *fallbackScopeManager) Hold(_, _ string, _ int)                      {}
func (f *fallbackScopeManager) StopScope(unit string) error {
	if strings.TrimSpace(unit) == "" {
		return nil
	}
	return fmt.Errorf("scope manager unavailable: cannot stop scope %q", unit)
}
func (f *fallbackScopeManager) KillScope(unit string) error {
	if strings.TrimSpace(unit) == "" {
		return nil
	}
	return fmt.Errorf("scope manager unavailable: cannot kill scope %q", unit)
}
func (f *fallbackScopeManager) StopLeftover(_ bool)                       {}
func (f *fallbackScopeManager) UnitPids(_ string) []int                   { return nil }
func (f *fallbackScopeManager) Close()                                    {}
func (f *fallbackScopeManager) ScopeStatusFor(_, _, _ string) ScopeStatus { return ScopeStatusUnscoped }
func (f *fallbackScopeManager) CheckOOMKilled(_, _, _ string) (bool, *ScopeOOMEvent) {
	return false, nil
}

// runtimeCoord coordinates ProcessLedger and ScopeManager for one Engine.
type runtimeCoord struct {
	project string
	dataDir string
	ledger  *ProcessLedger
	scope   ScopeManager

	mu           sync.Mutex
	sessionUnits map[string]string // sessionKey -> scope unit
	sessionOOM   map[string]ScopeOOMEvent
	oomNotified  map[string]string // sessionKey -> last notified At
	oomEvents    []ScopeOOMEvent
	delegatedCg  bool
}

const maxRecordedOOMEvents = 50

type pendingSpawnEntry struct {
	coord      *runtimeCoord
	sessionKey string
	recordID   string
	scopeUnit  string
}

var (
	runtimeCoordsMu sync.RWMutex
	runtimeCoords   = map[string]*runtimeCoord{} // project -> coord

	pendingSpawnsMu sync.Mutex
	pendingSpawns   = map[*exec.Cmd]*pendingSpawnEntry{}
)

func registerRuntimeCoord(project string, c *runtimeCoord) func() {
	runtimeCoordsMu.Lock()
	runtimeCoords[project] = c
	runtimeCoordsMu.Unlock()
	return func() {
		runtimeCoordsMu.Lock()
		if runtimeCoords[project] == c {
			delete(runtimeCoords, project)
		}
		runtimeCoordsMu.Unlock()
	}
}

func lookupRuntimeCoord(project string) *runtimeCoord {
	runtimeCoordsMu.RLock()
	c := runtimeCoords[project]
	runtimeCoordsMu.RUnlock()
	return c
}

func newRuntimeCoord(project, dataDir string, enableOSIsolation, delegatedCg bool) *runtimeCoord {
	var ledger *ProcessLedger
	if strings.TrimSpace(dataDir) != "" {
		var err error
		ledger, err = NewProcessLedger(dataDir, project)
		if err != nil {
			slog.Warn("process ledger: disabled", "project", project, "error", err)
		}
	}
	var scope ScopeManager
	if enableOSIsolation {
		scope = newPlatformScopeManager(project, dataDir, delegatedCg)
	} else {
		scope = newFallbackScopeManager()
	}
	c := &runtimeCoord{
		project:      project,
		dataDir:      canonicalDataDir(dataDir),
		ledger:       ledger,
		scope:        scope,
		sessionUnits: make(map[string]string),
		sessionOOM:   make(map[string]ScopeOOMEvent),
		oomNotified:  make(map[string]string),
		delegatedCg:  delegatedCg,
	}
	if ledger != nil {
		ledger.stopScopeFn = scope.StopScope
		ledger.killScopeFn = scope.KillScope
		wirePlatformLedgerCallbacks(ledger)
	}
	return c
}

func (c *runtimeCoord) currentScope() ScopeManager {
	if c == nil {
		return newFallbackScopeManager()
	}
	c.mu.Lock()
	s := c.scope
	c.mu.Unlock()
	if s == nil {
		return newFallbackScopeManager()
	}
	return s
}

// upgradeIsolation upgrades an already-initialized ledger-only coordinator to
// OS-level transient scope / delegated cgroup / Windows Job isolation without
// recreating the underlying ProcessLedger or owner marker.
func (c *runtimeCoord) upgradeIsolation(delegatedCg bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	_, isFallback := c.scope.(*fallbackScopeManager)
	alreadyIsolated := c.scope != nil && !isFallback && c.delegatedCg == delegatedCg
	c.mu.Unlock()
	if alreadyIsolated {
		return
	}
	newScope := newPlatformScopeManager(c.project, c.dataDir, delegatedCg)
	c.mu.Lock()
	oldScope := c.scope
	c.scope = newScope
	c.delegatedCg = delegatedCg
	c.mu.Unlock()
	if c.ledger != nil {
		c.ledger.mu.Lock()
		c.ledger.stopScopeFn = newScope.StopScope
		c.ledger.killScopeFn = newScope.KillScope
		c.ledger.mu.Unlock()
	}
	if oldScope != nil && oldScope != newScope {
		oldScope.Close()
	}
}

func (c *runtimeCoord) isolationMode() IsolationMode {
	if c == nil {
		return IsolationDisabled
	}
	c.mu.Lock()
	delegated := c.delegatedCg
	s := c.scope
	c.mu.Unlock()
	if delegated {
		return IsolationDelegatedCgroup
	}
	if s == nil {
		return IsolationProcessGroup
	}
	return s.Mode()
}

func oomEventDedupKey(ev ScopeOOMEvent) string {
	if ev.ScopeUnit != "" || ev.Cgroup != "" {
		return ev.SessionKey + "|" + ev.ScopeUnit + "|" + ev.Cgroup
	}
	return ev.SessionKey + "|" + ev.At
}

func (c *runtimeCoord) recordOOMEvent(ev ScopeOOMEvent) {
	if c == nil || ev.SessionKey == "" {
		return
	}
	dedupKey := oomEventDedupKey(ev)
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.sessionOOM[ev.SessionKey]; ok && oomEventDedupKey(prev) == dedupKey {
		return
	}
	c.sessionOOM[ev.SessionKey] = ev
	c.oomEvents = append(c.oomEvents, ev)
	if len(c.oomEvents) > maxRecordedOOMEvents {
		c.oomEvents = append([]ScopeOOMEvent(nil), c.oomEvents[len(c.oomEvents)-maxRecordedOOMEvents:]...)
	}
}

func (c *runtimeCoord) sessionOOMInfo(sessionKey string) (ScopeOOMEvent, bool) {
	if c == nil || sessionKey == "" {
		return ScopeOOMEvent{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ev, ok := c.sessionOOM[sessionKey]
	return ev, ok
}

func (c *runtimeCoord) clearSessionOOM(sessionKey string) {
	if c == nil || sessionKey == "" {
		return
	}
	c.mu.Lock()
	delete(c.sessionOOM, sessionKey)
	c.mu.Unlock()
}

func (c *runtimeCoord) allOOMEvents() []ScopeOOMEvent {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.oomEvents) == 0 {
		return nil
	}
	out := make([]ScopeOOMEvent, len(c.oomEvents))
	copy(out, c.oomEvents)
	return out
}

func (c *runtimeCoord) sessionScopeUnit(sessionKey string) string {
	if c == nil || sessionKey == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionUnits[sessionKey]
}

func (c *runtimeCoord) setSessionScopeUnit(sessionKey, unit string) {
	if c == nil || sessionKey == "" || unit == "" {
		return
	}
	c.mu.Lock()
	c.sessionUnits[sessionKey] = unit
	c.mu.Unlock()
}

func (c *runtimeCoord) clearSessionScopeUnit(sessionKey string) string {
	if c == nil || sessionKey == "" {
		return ""
	}
	c.mu.Lock()
	unit := c.sessionUnits[sessionKey]
	delete(c.sessionUnits, sessionKey)
	c.mu.Unlock()
	return unit
}

func (c *runtimeCoord) isDelegatedCgroup() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	d := c.delegatedCg
	c.mu.Unlock()
	return d
}

func (c *runtimeCoord) shouldNotifyOOM(ev ScopeOOMEvent) bool {
	if c == nil || ev.SessionKey == "" {
		return false
	}
	dedupKey := oomEventDedupKey(ev)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.oomNotified == nil {
		c.oomNotified = make(map[string]string)
	}
	if prev := c.oomNotified[ev.SessionKey]; prev != "" && prev == dedupKey {
		return false
	}
	c.oomNotified[ev.SessionKey] = dedupKey
	return true
}

func (c *runtimeCoord) startupReap(ctx context.Context) OrphanCleanupReport {
	if c == nil {
		return OrphanCleanupReport{}
	}
	var report OrphanCleanupReport
	if c.ledger != nil {
		report = c.ledger.ReapOrphans(ctx)
	}
	c.currentScope().StopLeftover(report.HasOtherLiveOwner)
	return report
}

func (c *runtimeCoord) killSessionScope(sessionKey string) error {
	if c == nil {
		return nil
	}
	unit := c.clearSessionScopeUnit(sessionKey)
	if c.isDelegatedCgroup() {
		return nil
	}
	return c.currentScope().KillScope(unit)
}

func (c *runtimeCoord) scopeStatus(sessionKey, cgroupRel string) ScopeStatus {
	if c == nil {
		return ScopeStatusUnscoped
	}
	if _, ok := c.sessionOOMInfo(sessionKey); ok {
		return ScopeStatusOOMKilled
	}
	unit := c.sessionScopeUnit(sessionKey)
	return c.currentScope().ScopeStatusFor(sessionKey, unit, cgroupRel)
}
