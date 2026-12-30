//go:build linux

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	agentsParentSliceName = "app-cc-connect.slice"
	scopeTimeoutStopProp  = "--property=TimeoutStopSec=10s"
	scopeDelegateProp     = "--property=Delegate=yes"
)

var (
	agentsParentProperties = []string{"CPUWeight=10", "IOWeight=10", "TasksMax=25%"}
	scopeStoppingPollWait  = 100 * time.Millisecond
	scopeStoppingPollTries = 20
)

type scopeCmdResult struct {
	stdout string
	stderr string
	code   int
}

type scopeRunner interface {
	run(ctx context.Context, command string, args []string) (scopeCmdResult, error)
}

type osScopeRunner struct{}

type systemdProbeCacheKey struct {
	runtimeDir string
	systemdRun string
	systemctl  string
}

type systemdProbeCacheVal struct {
	available         bool
	supportsOOMPolicy bool
}

var (
	osSystemdProbeMu    sync.Mutex
	osSystemdProbeCache = map[systemdProbeCacheKey]systemdProbeCacheVal{}
)

func (osScopeRunner) run(ctx context.Context, command string, args []string) (scopeCmdResult, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	return scopeCmdResult{
		stdout: outBuf.String(),
		stderr: errBuf.String(),
		code:   code,
	}, err
}

// systemdScopeManager implements T3-style per-session systemd transient scopes
// on Linux when a user systemd manager is reachable and delegated session cgroups
// are not already managing the agent.
type systemdScopeManager struct {
	project           string
	dataDir           string
	ownedSlice        string
	cgroupRoot        string
	systemdRun        string
	systemctl         string
	runtimeDir        string
	available         bool
	supportsOOMPolicy bool
	delegatedCgroups  bool
	runner            scopeRunner

	mu          sync.Mutex
	oomByUnit   map[string]ScopeOOMEvent
	oomByCgroup map[string]ScopeOOMEvent
	trackedUnit map[string]string // sessionKey -> unit
}

func newPlatformScopeManager(project, dataDir string, delegatedCg bool) ScopeManager {
	if delegatedCg {
		// cc-connect already lives inside an orbital-agent delegated scope using
		// clone3(CLONE_INTO_CGROUP) per-session cgroups; keep delegated mode and
		// use cgroup OOM classification rather than wrapping with systemd-run.
		systemctlBin, _ := lookPathInEnv("systemctl", os.Getenv("PATH"))
		return &systemdScopeManager{
			project:          project,
			dataDir:          dataDir,
			cgroupRoot:       cgroupFSRoot,
			systemctl:        systemctlBin,
			delegatedCgroups: true,
			runner:           osScopeRunner{},
			oomByUnit:        make(map[string]ScopeOOMEvent),
			oomByCgroup:      make(map[string]ScopeOOMEvent),
			trackedUnit:      make(map[string]string),
		}
	}
	return newSystemdScopeManager(project, dataDir, osScopeRunner{}, cgroupFSRoot, nil, false)
}

func newSystemdScopeManager(
	project, dataDir string,
	runner scopeRunner,
	cgRoot string,
	envLookup func(string) string,
	skipProbe bool,
) *systemdScopeManager {
	if envLookup == nil {
		envLookup = os.Getenv
	}
	if cgRoot == "" {
		cgRoot = cgroupFSRoot
	}
	systemctl, err2 := lookPathInEnv("systemctl", envLookup("PATH"))
	m := &systemdScopeManager{
		project:     project,
		dataDir:     dataDir,
		ownedSlice:  ownedAgentSlice(dataDir),
		cgroupRoot:  cgRoot,
		systemctl:   systemctl,
		runner:      runner,
		oomByUnit:   make(map[string]ScopeOOMEvent),
		oomByCgroup: make(map[string]ScopeOOMEvent),
		trackedUnit: make(map[string]string),
	}
	if strings.TrimSpace(envLookup("CC_CONNECT_SYSTEMD_SCOPE")) == "0" ||
		strings.TrimSpace(envLookup("ORBITAL_SYSTEMD_SCOPE")) == "0" {
		return m
	}
	runtimeDir := strings.TrimSpace(envLookup("XDG_RUNTIME_DIR"))
	if runtimeDir == "" {
		candidate := "/run/user/" + strconv.Itoa(os.Getuid())
		if _, err := os.Stat(candidate); err == nil {
			runtimeDir = candidate
		}
	}
	if runtimeDir == "" {
		return m
	}
	systemdRun, err1 := lookPathInEnv("systemd-run", envLookup("PATH"))
	if err1 != nil || err2 != nil {
		if !skipProbe {
			return m
		}
		if err1 != nil {
			systemdRun = "systemd-run"
		}
		if err2 != nil {
			systemctl = "systemctl"
		}
	}
	m.systemdRun = systemdRun
	m.systemctl = systemctl
	m.runtimeDir = runtimeDir

	if !skipProbe {
		_, isOSRunner := m.runner.(osScopeRunner)
		cacheKey := systemdProbeCacheKey{
			runtimeDir: runtimeDir,
			systemdRun: systemdRun,
			systemctl:  systemctl,
		}
		if isOSRunner {
			osSystemdProbeMu.Lock()
			cached, ok := osSystemdProbeCache[cacheKey]
			osSystemdProbeMu.Unlock()
			if ok {
				if !cached.available {
					return m
				}
				m.supportsOOMPolicy = cached.supportsOOMPolicy
				m.available = true
				m.applyParentSliceProperties()
				return m
			}
		}

		probe := func(opts []string) bool {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			args := []string{
				"--user", "--scope", "--quiet", "--collect",
				"--slice=" + m.ownedSlice,
			}
			args = append(args, opts...)
			args = append(args, "--", "true")
			res, err := m.runner.run(ctx, m.systemdRun, args)
			return err == nil && res.code == 0
		}
		baseOpts := []string{scopeTimeoutStopProp, scopeDelegateProp}
		supportsOOM := probe(append(append([]string(nil), baseOpts...), "--property=OOMPolicy=stop"))
		avail := supportsOOM || probe(baseOpts)
		if isOSRunner {
			osSystemdProbeMu.Lock()
			osSystemdProbeCache[cacheKey] = systemdProbeCacheVal{
				available:         avail,
				supportsOOMPolicy: supportsOOM,
			}
			osSystemdProbeMu.Unlock()
		}
		if !avail {
			slog.Info("agent scope: systemd user manager unavailable; using process-group fallback",
				"project", project)
			return m
		}
		m.supportsOOMPolicy = supportsOOM
	} else {
		m.supportsOOMPolicy = true
	}
	m.available = true
	m.applyParentSliceProperties()
	return m
}

func (m *systemdScopeManager) applyParentSliceProperties() {
	if !m.available || m.systemctl == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := append([]string{"--user", "set-property", "--runtime", agentsParentSliceName}, agentsParentProperties...)
	if res, err := m.runner.run(ctx, m.systemctl, args); err != nil || res.code != 0 {
		slog.Debug("agent scope: could not apply parent slice properties",
			"slice", agentsParentSliceName, "stderr", strings.TrimSpace(res.stderr), "error", err)
	}
}

func (m *systemdScopeManager) Mode() IsolationMode {
	if m.delegatedCgroups {
		return IsolationDelegatedCgroup
	}
	if m.available {
		return IsolationTransientScope
	}
	return IsolationProcessGroup
}

func (m *systemdScopeManager) Available() bool { return m.available }

func (m *systemdScopeManager) StopLeftover(hasOtherLiveOwner bool) {
	if !m.available || hasOtherLiveOwner || m.ownedSlice == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	res, err := m.runner.run(ctx, m.systemctl, []string{
		"--user", "show", m.ownedSlice, "--property=ActiveState,ControlGroup",
	})
	cancel()
	if err != nil || res.code != 0 {
		return
	}
	kv := parseSystemdKeyValues(res.stdout)
	if kv["ActiveState"] != "active" {
		return
	}
	if cg := kv["ControlGroup"]; cg != "" {
		if raw, err := os.ReadFile(filepath.Join(m.cgroupRoot, cg, "cgroup.events")); err == nil {
			if pop, ok := parseCgroupEventCounter(string(raw), "populated"); ok && pop == 0 {
				return
			}
		}
	}
	slog.Warn("agent scope: stopping leftover agent slice from previous instance", "slice", m.ownedSlice)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	if stopRes, err := m.runner.run(stopCtx, m.systemctl, []string{"--user", "stop", m.ownedSlice}); err != nil || stopRes.code != 0 {
		slog.Warn("agent scope: failed to stop leftover slice",
			"slice", m.ownedSlice, "stderr", strings.TrimSpace(stopRes.stderr), "error", err)
	}
}

func (m *systemdScopeManager) WrapCmd(sessionKey string, cmd *exec.Cmd) (string, bool) {
	if !m.available || m.delegatedCgroups || cmd == nil {
		return "", false
	}
	if cmd.SysProcAttr != nil && (cmd.SysProcAttr.UseCgroupFD || cmd.SysProcAttr.Credential != nil) {
		return "", false
	}
	target := cmd.Path
	if target == "" && len(cmd.Args) > 0 {
		target = cmd.Args[0]
	}
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		if resolved, err := exec.LookPath(target); err == nil {
			target = resolved
		} else if abs, err := filepath.Abs(target); err == nil {
			target = abs
		}
	}
	var origArgs []string
	if len(cmd.Args) > 1 {
		origArgs = append(origArgs, cmd.Args[1:]...)
	}
	unit := newScopeUnitName(m.project, "scope")
	scopedArgs := []string{
		m.systemdRun,
		"--user",
		"--scope",
		"--quiet",
		"--no-ask-password",
		"--slice=" + m.ownedSlice,
		"--unit=" + unit,
		scopeTimeoutStopProp,
		scopeDelegateProp,
	}
	if m.supportsOOMPolicy {
		scopedArgs = append(scopedArgs, "--property=OOMPolicy=stop")
	}
	if sessionKey == "" {
		scopedArgs = append(scopedArgs, "--collect")
	}
	scopedArgs = append(scopedArgs, "--", target)
	scopedArgs = append(scopedArgs, origArgs...)

	cmd.Path = m.systemdRun
	cmd.Args = scopedArgs
	if cmd.Env != nil && m.runtimeDir != "" {
		hasRuntime := false
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") {
				hasRuntime = true
				break
			}
		}
		if !hasRuntime {
			cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+m.runtimeDir)
		}
	}

	if sessionKey != "" {
		m.mu.Lock()
		m.trackedUnit[sessionKey] = unit
		m.mu.Unlock()
	}
	return unit, true
}

func (m *systemdScopeManager) Hold(_, _ string, _ int) {}

func (m *systemdScopeManager) UnitPids(unit string) []int {
	if !m.available || unit == "" {
		return nil
	}
	_, cg, err := m.readScopeWithCgroup(unit)
	if err != nil || cg == "" {
		return nil
	}
	pids, err := readCgroupProcs(filepath.Join(m.cgroupRoot, cg))
	if err != nil {
		return nil
	}
	return pids
}

func validateSystemdScopeUnit(unit string) error {
	if !strings.HasSuffix(unit, ".scope") || strings.Contains(unit, "/") || strings.Contains(unit, "..") {
		return fmt.Errorf("invalid systemd scope unit %q", unit)
	}
	return nil
}

func (m *systemdScopeManager) ensureSystemctl(unit string) (scopeRunner, string, error) {
	if m == nil || m.runner == nil {
		return nil, "", fmt.Errorf("systemd runner unavailable for scope %s", unit)
	}
	systemctl := strings.TrimSpace(m.systemctl)
	if systemctl == "" {
		return nil, "", fmt.Errorf("systemctl binary unavailable for scope %s", unit)
	}
	return m.runner, systemctl, nil
}

func (m *systemdScopeManager) readScopeWithCgroup(unit string) (ScopeState, string, error) {
	runner, systemctl, ensureErr := m.ensureSystemctl(unit)
	if ensureErr != nil {
		return ScopeState{}, "", ensureErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := runner.run(ctx, systemctl, []string{
		"--user", "show", unit,
		"--property=LoadState,ActiveState,Result,OOMPolicy,ControlGroup",
	})
	if err != nil || res.code != 0 {
		if isSystemdUnitNotFound(res.stderr) {
			return ScopeState{}, "", errScopeNotFound
		}
		msg := strings.TrimSpace(res.stderr)
		if err != nil {
			if msg != "" {
				return ScopeState{}, "", fmt.Errorf("systemctl show %s (code %d): %s: %w", unit, res.code, msg, err)
			}
			return ScopeState{}, "", fmt.Errorf("systemctl show %s (code %d): %w", unit, res.code, err)
		}
		return ScopeState{}, "", fmt.Errorf("systemctl show %s failed (code %d): %s", unit, res.code, msg)
	}
	kv := parseSystemdKeyValues(res.stdout)
	if kv["LoadState"] == "" && kv["ActiveState"] == "" {
		return ScopeState{}, "", fmt.Errorf("systemctl show %s returned empty state", unit)
	}
	cg := kv["ControlGroup"]
	var oomKills *uint64
	var populated *bool
	if cg != "" {
		if raw, err := os.ReadFile(filepath.Join(m.cgroupRoot, cg, "memory.events")); err == nil {
			if v, ok := parseCgroupEventCounter(string(raw), "oom_kill"); ok {
				oomKills = &v
			}
		}
		if raw, err := os.ReadFile(filepath.Join(m.cgroupRoot, cg, "cgroup.events")); err == nil {
			if v, ok := parseCgroupEventCounter(string(raw), "populated"); ok {
				b := v == 1
				populated = &b
			}
		}
	}
	return ScopeState{
		LoadState:   kv["LoadState"],
		ActiveState: kv["ActiveState"],
		Result:      kv["Result"],
		OOMPolicy:   kv["OOMPolicy"],
		OOMKills:    oomKills,
		Populated:   populated,
	}, cg, nil
}

var errScopeNotFound = errors.New("systemd scope unit not found")

func isSystemdUnitNotFound(stderr string) bool {
	lower := strings.ToLower(strings.TrimSpace(stderr))
	return strings.Contains(lower, "not loaded") ||
		strings.Contains(lower, "not found") ||
		strings.Contains(lower, "no such unit") ||
		strings.Contains(lower, "does not exist")
}

func (m *systemdScopeManager) StopScope(unit string) error {
	if unit == "" {
		return nil
	}
	if err := validateSystemdScopeUnit(unit); err != nil {
		return err
	}
	state, _, err := m.readScopeWithCgroup(unit)
	if err != nil {
		if errors.Is(err, errScopeNotFound) {
			return nil
		}
		return err
	}
	if state.LoadState != "loaded" ||
		state.ActiveState != "active" ||
		state.Result == "oom-kill" ||
		(state.Populated != nil && !*state.Populated) {
		return nil
	}
	// Preserve kernel/systemd OOM attribution: if OOMPolicy=stop is active and
	// oom_kill > 0 (or unreadable), let systemd record Result=oom-kill rather
	// than overwriting it with a manual stop.
	if m.supportsOOMPolicy &&
		state.OOMPolicy != "continue" &&
		(state.OOMKills == nil || *state.OOMKills > 0) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, runErr := m.runner.run(ctx, m.systemctl, []string{"--user", "stop", "--no-block", unit})
	if runErr != nil || res.code != 0 {
		if isSystemdUnitNotFound(res.stderr) {
			return nil
		}
		return fmt.Errorf("systemctl stop %s: %s", unit, strings.TrimSpace(res.stderr))
	}
	return nil
}

func (m *systemdScopeManager) KillScope(unit string) error {
	if unit == "" {
		return nil
	}
	if err := validateSystemdScopeUnit(unit); err != nil {
		return err
	}
	state, cg, err := m.readScopeWithCgroup(unit)
	if err != nil {
		if errors.Is(err, errScopeNotFound) {
			return nil
		}
		return err
	}
	if state.LoadState != "loaded" || (state.ActiveState != "active" && state.ActiveState != "deactivating") {
		return nil
	}
	if cg != "" {
		if err := writeCgroupFile(filepath.Join(m.cgroupRoot, cg, "cgroup.kill"), "1"); err == nil {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, runErr := m.runner.run(ctx, m.systemctl, []string{"--user", "kill", "--signal=SIGKILL", unit})
	if runErr != nil || res.code != 0 {
		if isSystemdUnitNotFound(res.stderr) {
			return nil
		}
		return fmt.Errorf("systemctl kill %s: %s", unit, strings.TrimSpace(res.stderr))
	}
	return nil
}

func (m *systemdScopeManager) ScopeStatusFor(sessionKey, unit, cgroupRel string) ScopeStatus {
	if cgroupRel != "" {
		status := ClassifyCgroup(m.cgroupRoot, cgroupRel)
		if status == ScopeStatusGone {
			m.mu.Lock()
			_, wasOOM := m.oomByCgroup[cgroupRel]
			m.mu.Unlock()
			if wasOOM {
				return ScopeStatusOOMKilled
			}
		}
		return status
	}
	if m.available && unit != "" {
		if state, _, err := m.readScopeWithCgroup(unit); err == nil {
			return ClassifyScope(state)
		}
		m.mu.Lock()
		_, wasOOM := m.oomByUnit[unit]
		m.mu.Unlock()
		if wasOOM {
			return ScopeStatusOOMKilled
		}
		return ScopeStatusGone
	}
	if m.delegatedCgroups {
		return ScopeStatusRunning
	}
	return ScopeStatusUnscoped
}

func (m *systemdScopeManager) CheckOOMKilled(sessionKey, unit, cgroupRel string) (bool, *ScopeOOMEvent) {
	if cgroupRel != "" {
		m.mu.Lock()
		if prev, ok := m.oomByCgroup[cgroupRel]; ok {
			m.mu.Unlock()
			cp := prev
			return true, &cp
		}
		m.mu.Unlock()

		kills, own := readCgroupOOMCounts(m.cgroupRoot, cgroupRel)
		if kills > 0 {
			peak, _ := readCgroupUint(filepath.Join(m.cgroupRoot, cgroupRel, "memory.peak"))
			ev := ScopeOOMEvent{
				SessionKey:   sessionKey,
				ScopeUnit:    unit,
				Cgroup:       cgroupRel,
				At:           time.Now().UTC().Format(time.RFC3339),
				OwnLimit:     own > 0,
				MemPeakBytes: peak,
			}
			m.mu.Lock()
			if len(m.oomByCgroup) >= 256 {
				m.oomByCgroup = make(map[string]ScopeOOMEvent)
			}
			m.oomByCgroup[cgroupRel] = ev
			m.mu.Unlock()
			slog.Warn("agent session cgroup was killed: out of memory",
				"project", m.project, "session_key", sessionKey, "cgroup", cgroupRel, "mem_peak_bytes", peak)
			return true, &ev
		}
		return false, nil
	}
	if !m.available || unit == "" {
		return false, nil
	}
	m.mu.Lock()
	if prev, ok := m.oomByUnit[unit]; ok {
		m.mu.Unlock()
		cp := prev
		return true, &cp
	}
	m.mu.Unlock()

	for attempt := 0; attempt < scopeStoppingPollTries; attempt++ {
		state, cg, err := m.readScopeWithCgroup(unit)
		if err != nil {
			return false, nil
		}
		status := ClassifyScope(state)
		if status == ScopeStatusRunning {
			return false, nil
		}
		if status == ScopeStatusStopping {
			time.Sleep(scopeStoppingPollWait)
			continue
		}
		if state.ActiveState == "failed" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = m.runner.run(ctx, m.systemctl, []string{"--user", "reset-failed", unit})
			cancel()
		}
		if status == ScopeStatusGone {
			return false, nil
		}
		var peak uint64
		var ownLimit bool
		if cg != "" {
			peak, _ = readCgroupUint(filepath.Join(m.cgroupRoot, cg, "memory.peak"))
			_, own := readCgroupOOMCounts(m.cgroupRoot, cg)
			ownLimit = own > 0
		}
		ev := ScopeOOMEvent{
			SessionKey:   sessionKey,
			ScopeUnit:    unit,
			Cgroup:       cg,
			At:           time.Now().UTC().Format(time.RFC3339),
			OwnLimit:     ownLimit,
			MemPeakBytes: peak,
		}
		m.mu.Lock()
		m.oomByUnit[unit] = ev
		m.mu.Unlock()
		slog.Warn("agent scope was killed: out of memory",
			"project", m.project, "session_key", sessionKey, "unit", unit, "mem_peak_bytes", peak)
		return true, &ev
	}
	return false, nil
}

func (m *systemdScopeManager) Close() {}

// ClassifyCgroup inspects a delegated session cgroup directory to determine
// whether it is running, stopping, gone, or oom-killed.
func ClassifyCgroup(cgRoot, cgroupRel string) ScopeStatus {
	if cgroupRel == "" {
		return ScopeStatusUnscoped
	}
	if cgRoot == "" {
		cgRoot = cgroupFSRoot
	}
	dir := filepath.Join(cgRoot, cgroupRel)
	if _, err := os.Stat(dir); err != nil {
		return ScopeStatusGone
	}
	kills, _ := readCgroupOOMCounts(cgRoot, cgroupRel)
	popRaw, popErr := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	populated := true
	if popErr == nil {
		if v, ok := parseCgroupEventCounter(string(popRaw), "populated"); ok {
			populated = v == 1
		}
	}
	if kills > 0 {
		if !populated {
			return ScopeStatusOOMKilled
		}
		return ScopeStatusStopping
	}
	if !populated {
		return ScopeStatusStopping
	}
	return ScopeStatusRunning
}

func readCgroupOOMCounts(cgRoot, cgroupRel string) (kills, own uint64) {
	raw, err := os.ReadFile(filepath.Join(cgRoot, cgroupRel, "memory.events"))
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			kills, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		} else if v, ok := strings.CutPrefix(line, "oom "); ok {
			own, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		}
	}
	return kills, own
}

func parseSystemdKeyValues(text string) map[string]string {
	values := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			k = strings.TrimSpace(k)
			if k != "" {
				values[k] = strings.TrimSpace(v)
			}
		}
	}
	return values
}

func parseCgroupEventCounter(text, key string) (uint64, bool) {
	prefix := key + " "
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

func wirePlatformLedgerCallbacks(l *ProcessLedger) {
	if l != nil {
		l.killCgroupFn = killSessionCgroupRel
	}
}

func lookPathInEnv(file, pathEnv string) (string, error) {
	if strings.TrimSpace(pathEnv) == "" {
		return exec.LookPath(file)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, file)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}
