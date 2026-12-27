//go:build linux

package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type recordedRunnerCall struct {
	command string
	args    []string
}

type fakeScopeRunner struct {
	mu      sync.Mutex
	calls   []recordedRunnerCall
	handler func(command string, args []string) (scopeCmdResult, error)
}

func (f *fakeScopeRunner) run(_ context.Context, command string, args []string) (scopeCmdResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedRunnerCall{command: command, args: append([]string(nil), args...)})
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(command, args)
	}
	return scopeCmdResult{}, nil
}

func (f *fakeScopeRunner) recorded() []recordedRunnerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRunnerCall(nil), f.calls...)
}

func TestClassifyCgroupStates(t *testing.T) {
	fakeRoot := t.TempDir()
	origRoot := cgroupFSRoot
	cgroupFSRoot = fakeRoot
	t.Cleanup(func() { cgroupFSRoot = origRoot })

	if got := ClassifyCgroup(fakeRoot, ""); got != ScopeStatusUnscoped {
		t.Fatalf("empty rel: got %q, want unscoped", got)
	}
	if got := ClassifyCgroup(fakeRoot, "/missing/sessions/s1"); got != ScopeStatusGone {
		t.Fatalf("missing rel: got %q, want gone", got)
	}

	rel := "/user.slice/app.scope/sessions/s-g1"
	dir := filepath.Join(fakeRoot, rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "memory.events"), []byte("oom 0\noom_kill 0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\n"), 0o644)
	if got := ClassifyCgroup(fakeRoot, rel); got != ScopeStatusRunning {
		t.Fatalf("populated running: got %q, want running", got)
	}

	_ = os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 0\n"), 0o644)
	if got := ClassifyCgroup(fakeRoot, rel); got != ScopeStatusStopping {
		t.Fatalf("unpopulated without oom: got %q, want stopping", got)
	}

	_ = os.WriteFile(filepath.Join(dir, "memory.events"), []byte("oom 1\noom_kill 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\n"), 0o644)
	if got := ClassifyCgroup(fakeRoot, rel); got != ScopeStatusStopping {
		t.Fatalf("oom_kill with populated=1: got %q, want stopping", got)
	}

	_ = os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 0\n"), 0o644)
	if got := ClassifyCgroup(fakeRoot, rel); got != ScopeStatusOOMKilled {
		t.Fatalf("oom_kill with populated=0: got %q, want oom-killed", got)
	}
}

func TestSystemdScopeManagerWrapAndStopOOMGuard(t *testing.T) {
	fakeCgRoot := t.TempDir()
	fakeBinDir := t.TempDir()
	for _, bin := range []string{"systemd-run", "systemctl"} {
		p := filepath.Join(fakeBinDir, bin)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	unitCgroup := "/user.slice/user-1000.slice/session-test.scope"
	unitDir := filepath.Join(fakeCgRoot, unitCgroup)
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(unitDir, "memory.events"), []byte("oom 1\noom_kill 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "memory.peak"), []byte("1048576\n"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "cgroup.events"), []byte("populated 1\n"), 0o644)

	resultState := "success"
	activeState := "active"
	var stateMu sync.Mutex
	runner := &fakeScopeRunner{
		handler: func(command string, args []string) (scopeCmdResult, error) {
			if len(args) >= 2 && args[0] == "--user" && args[1] == "show" {
				stateMu.Lock()
				st := activeState
				res := resultState
				stateMu.Unlock()
				return scopeCmdResult{
					stdout: strings.Join([]string{
						"LoadState=loaded",
						"ActiveState=" + st,
						"Result=" + res,
						"OOMPolicy=stop",
						"ControlGroup=" + unitCgroup,
					}, "\n"),
				}, nil
			}
			return scopeCmdResult{}, nil
		},
	}

	env := map[string]string{
		"XDG_RUNTIME_DIR": t.TempDir(),
		"PATH":            fakeBinDir,
	}
	mgr := newSystemdScopeManager("proj", t.TempDir(), runner, fakeCgRoot, func(k string) string {
		return env[k]
	}, false)

	if !mgr.Available() || mgr.Mode() != IsolationTransientScope {
		t.Fatalf("expected transient_scope available, got mode=%q avail=%v", mgr.Mode(), mgr.Available())
	}

	calls := runner.recorded()
	var sawParentSlice, sawProbe bool
	for _, c := range calls {
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "set-property") && strings.Contains(joined, agentsParentSliceName) {
			if !strings.Contains(joined, "CPUWeight=10") ||
				!strings.Contains(joined, "IOWeight=10") ||
				!strings.Contains(joined, "TasksMax=25%") {
				t.Fatalf("parent slice missing expected resource weights: %v", c.args)
			}
			sawParentSlice = true
		}
		if strings.HasSuffix(c.command, "systemd-run") &&
			slices.Contains(c.args, scopeTimeoutStopProp) &&
			slices.Contains(c.args, scopeDelegateProp) &&
			slices.Contains(c.args, "--property=OOMPolicy=stop") {
			sawProbe = true
		}
	}
	if !sawProbe || !sawParentSlice {
		t.Fatalf("expected systemd-run probe and parent slice properties, got calls=%+v", calls)
	}

	cmd := exec.Command("/bin/sleep", "1")
	unit, wrapped := mgr.WrapCmd("feishu:oc:root:om_1", cmd)
	if !wrapped || unit == "" {
		t.Fatalf("WrapCmd failed: unit=%q wrapped=%v", unit, wrapped)
	}
	cmdLine := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		scopeTimeoutStopProp,
		scopeDelegateProp,
		"--property=OOMPolicy=stop",
		"--unit=" + unit,
		"-- /bin/sleep 1",
	} {
		if !strings.Contains(cmdLine, want) {
			t.Fatalf("wrapped command %q missing %q", cmdLine, want)
		}
	}

	// StopScope must NOT issue systemctl stop while oom_kill > 0 and OOMPolicy=stop is active.
	beforeCalls := len(runner.recorded())
	if err := mgr.StopScope(unit); err != nil {
		t.Fatalf("StopScope error: %v", err)
	}
	afterCalls := runner.recorded()[beforeCalls:]
	for _, c := range afterCalls {
		if slices.Contains(c.args, "stop") {
			t.Fatalf("StopScope issued stop despite active OOMPolicy=stop & oom_kill > 0: %v", c.args)
		}
	}

	stateMu.Lock()
	activeState = "failed"
	resultState = "oom-kill"
	stateMu.Unlock()

	killed, ev := mgr.CheckOOMKilled("feishu:oc:root:om_1", unit, "")
	if !killed || ev == nil || !ev.OwnLimit || ev.MemPeakBytes != 1048576 {
		t.Fatalf("CheckOOMKilled = %v, %+v", killed, ev)
	}

	// Container / disabled fallback mode.
	env["CC_CONNECT_SYSTEMD_SCOPE"] = "0"
	fallback := newSystemdScopeManager("proj", t.TempDir(), runner, fakeCgRoot, func(k string) string {
		return env[k]
	}, false)
	if fallback.Available() || fallback.Mode() != IsolationProcessGroup {
		t.Fatalf("expected process_group fallback when disabled, got avail=%v mode=%q", fallback.Available(), fallback.Mode())
	}
}

func TestKillSessionCgroupRelValidation(t *testing.T) {
	for _, bad := range []string{
		"",
		"relative/sessions/s1",
		"/user.slice/../sessions/s1",
		"/user.slice/agent.scope",
		"/user.slice/agent.scope/sessions",
	} {
		if err := killSessionCgroupRel(bad); err == nil {
			t.Fatalf("expected error for invalid cgroup rel path %q", bad)
		}
	}

	origRoot := cgroupFSRoot
	cgroupFSRoot = t.TempDir()
	t.Cleanup(func() { cgroupFSRoot = origRoot })
	if err := killSessionCgroupRel("/user.slice/agent.scope/sessions/missing-g1"); err != nil {
		t.Fatalf("missing session cgroup should return nil, got %v", err)
	}
}

func TestDelegatedCgroupOOMCachesAndDedupesNotifications(t *testing.T) {
	fakeRoot := t.TempDir()
	rel := "/user.slice/agent.scope/sessions/s-oom-cache"
	dir := filepath.Join(fakeRoot, rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "memory.events"), []byte("oom 1\noom_kill 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "memory.peak"), []byte("2097152\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 0\n"), 0o644)

	mgr := &systemdScopeManager{
		project:          "proj",
		dataDir:          t.TempDir(),
		cgroupRoot:       fakeRoot,
		delegatedCgroups: true,
		oomByUnit:        make(map[string]ScopeOOMEvent),
		oomByCgroup:      make(map[string]ScopeOOMEvent),
		trackedUnit:      make(map[string]string),
	}
	coord := &runtimeCoord{
		sessionOOM:   make(map[string]ScopeOOMEvent),
		sessionUnits: make(map[string]string),
		oomNotified:  make(map[string]string),
		scope:        mgr,
		delegatedCg:  true,
	}

	sessionKey := "feishu:oc_oom:root:om_1"
	killed1, ev1 := mgr.CheckOOMKilled(sessionKey, "", rel)
	if !killed1 || ev1 == nil || !ev1.OwnLimit || ev1.MemPeakBytes != 2097152 {
		t.Fatalf("first CheckOOMKilled = (%v, %+v)", killed1, ev1)
	}
	coord.recordOOMEvent(*ev1)
	if !coord.shouldNotifyOOM(*ev1) {
		t.Fatalf("expected first shouldNotifyOOM to return true")
	}

	// Simulate repeated polling across seconds where a fresh RFC3339 timestamp would otherwise churn.
	killed2, ev2 := mgr.CheckOOMKilled(sessionKey, "", rel)
	if !killed2 || ev2 == nil || ev2.At != ev1.At {
		t.Fatalf("expected cached event with identical At=%q, got %+v", ev1.At, ev2)
	}
	evDifferentAt := *ev2
	evDifferentAt.At = "2099-01-01T00:00:00Z"
	coord.recordOOMEvent(evDifferentAt)
	if len(coord.allOOMEvents()) != 1 {
		t.Fatalf("expected 1 deduplicated OOM event, got %+v", coord.allOOMEvents())
	}
	if coord.shouldNotifyOOM(evDifferentAt) {
		t.Fatalf("expected duplicate notification for same (sessionKey, cgroup) to be suppressed")
	}

	// Once cgroup dir is removed, cached OOM status persists across status/check queries.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if st := mgr.ScopeStatusFor(sessionKey, "", rel); st != ScopeStatusOOMKilled {
		t.Fatalf("expected ScopeStatusOOMKilled after cgroup removal, got %q", st)
	}
	if k3, ev3 := mgr.CheckOOMKilled(sessionKey, "", rel); !k3 || ev3 == nil || ev3.MemPeakBytes != 2097152 {
		t.Fatalf("expected cached CheckOOMKilled after cgroup removal, got (%v, %+v)", k3, ev3)
	}
}

func TestSystemdScopeManagerKillAndStopPropagateQueryErrors(t *testing.T) {
	mode := "dbus_error"
	runner := &fakeScopeRunner{
		handler: func(command string, args []string) (scopeCmdResult, error) {
			if len(args) >= 2 && args[0] == "--user" && args[1] == "show" {
				switch mode {
				case "dbus_error":
					return scopeCmdResult{code: 1, stderr: "Failed to connect to bus: Connection refused"}, exec.ErrNotFound
				case "empty_state":
					return scopeCmdResult{stdout: ""}, nil
				case "not_found_stderr":
					return scopeCmdResult{code: 1, stderr: "Unit cc-connect-gone.scope not found."}, exec.ErrNotFound
				case "not_loaded":
					return scopeCmdResult{stdout: "LoadState=not-found\nActiveState=inactive\n"}, nil
				}
			}
			return scopeCmdResult{}, nil
		},
	}
	mgr := &systemdScopeManager{
		project:   "proj",
		systemctl: "systemctl",
		available: true,
		runner:    runner,
	}

	if err := mgr.KillScope("cc-connect-test.scope"); err == nil {
		t.Fatalf("KillScope must propagate systemd/D-Bus query failure")
	}
	if err := mgr.StopScope("cc-connect-test.scope"); err == nil {
		t.Fatalf("StopScope must propagate systemd/D-Bus query failure")
	}

	mode = "empty_state"
	if err := mgr.KillScope("cc-connect-test.scope"); err == nil {
		t.Fatalf("KillScope must treat empty systemctl show output as query failure")
	}
	if err := mgr.StopScope("cc-connect-test.scope"); err == nil {
		t.Fatalf("StopScope must treat empty systemctl show output as query failure")
	}

	mode = "not_found_stderr"
	if err := mgr.KillScope("cc-connect-gone.scope"); err != nil {
		t.Fatalf("KillScope should treat missing unit stderr as already gone, got %v", err)
	}
	if err := mgr.StopScope("cc-connect-gone.scope"); err != nil {
		t.Fatalf("StopScope should treat missing unit stderr as already gone, got %v", err)
	}

	mode = "not_loaded"
	if err := mgr.KillScope("cc-connect-gone.scope"); err != nil {
		t.Fatalf("KillScope should treat LoadState=not-found as already gone, got %v", err)
	}
	if err := mgr.StopScope("cc-connect-gone.scope"); err != nil {
		t.Fatalf("StopScope should treat LoadState=not-found as already gone, got %v", err)
	}
}

func TestSystemdScopeManagerUnavailableAndDelegatedFailClosedOnScopeUnit(t *testing.T) {
	// Even with available=false (e.g. startup D-Bus failure or delegated_cgroup mode),
	// non-empty scope units must NOT return nil silently unless verified gone.
	noRunnerMgr := &systemdScopeManager{project: "proj", available: false, delegatedCgroups: true}
	if err := noRunnerMgr.KillScope(""); err != nil {
		t.Fatalf("empty scope unit must still return nil, got %v", err)
	}
	if err := noRunnerMgr.KillScope("bad-unit-name"); err == nil {
		t.Fatalf("invalid non-empty unit name must fail closed")
	}
	if err := noRunnerMgr.KillScope("cc-connect-legacy.scope"); err == nil {
		t.Fatalf("KillScope with unavailable runner/systemctl must error so ledger retains record")
	}
	if err := noRunnerMgr.StopScope("cc-connect-legacy.scope"); err == nil {
		t.Fatalf("StopScope with unavailable runner/systemctl must error")
	}

	// Simulate startup probe failure where systemctl exists on PATH and D-Bus fails vs works.
	fakeBinDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBinDir, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	showState := "dbus_error"
	runner := &fakeScopeRunner{
		handler: func(command string, args []string) (scopeCmdResult, error) {
			if len(args) >= 2 && args[0] == "--user" && args[1] == "show" {
				switch showState {
				case "dbus_error":
					return scopeCmdResult{code: 1, stderr: "Failed to connect to bus: Connection refused"}, exec.ErrNotFound
				case "active":
					return scopeCmdResult{stdout: "LoadState=loaded\nActiveState=active\n"}, nil
				case "not_loaded":
					return scopeCmdResult{stdout: "LoadState=not-found\nActiveState=inactive\n"}, nil
				}
			}
			return scopeCmdResult{}, nil
		},
	}
	env := map[string]string{
		"CC_CONNECT_SYSTEMD_SCOPE": "0",
		"PATH":                     fakeBinDir,
	}
	mgr := newSystemdScopeManager("proj", t.TempDir(), runner, t.TempDir(), func(k string) string {
		return env[k]
	}, false)
	if mgr.Available() {
		t.Fatalf("expected Available=false when disabled")
	}

	if err := mgr.KillScope("cc-connect-orphan.scope"); err == nil {
		t.Fatalf("unavailable manager must propagate D-Bus error for non-empty scope")
	}

	showState = "active"
	before := len(runner.recorded())
	if err := mgr.KillScope("cc-connect-orphan.scope"); err != nil {
		t.Fatalf("unavailable manager with reachable systemctl should kill active scope, got %v", err)
	}
	sawKill := false
	for _, c := range runner.recorded()[before:] {
		if slices.Contains(c.args, "kill") && slices.Contains(c.args, "cc-connect-orphan.scope") {
			sawKill = true
		}
	}
	if !sawKill {
		t.Fatalf("expected systemctl kill to be invoked when !m.available for active leftover scope")
	}

	showState = "not_loaded"
	delegated := &systemdScopeManager{
		project:          "proj",
		systemctl:        "systemctl",
		available:        false,
		delegatedCgroups: true,
		runner:           runner,
	}
	if err := delegated.KillScope("cc-connect-gone.scope"); err != nil {
		t.Fatalf("delegated manager should accept verified not-found scope as nil, got %v", err)
	}
}
