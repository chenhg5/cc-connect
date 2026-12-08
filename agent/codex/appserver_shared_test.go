package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestSharedThreadActivity_TurnAndProbeErrorAreActive(t *testing.T) {
	srv := &sharedAppServer{scan: &sharedProcSnapshot{at: time.Now().Add(time.Hour), err: fmt.Errorf("boom")}}
	s := &appServerSession{shared: srv, currentTurn: "turn-9", threadMarker: "m"}
	act := s.threadActivity()
	if !act.Active || strings.Join(act.Reasons, ",") != "turn:turn-9,probe_error:boom" {
		t.Fatalf("activity = %+v", act)
	}
}

func TestSharedSnapshot_Attribution(t *testing.T) {
	snap := &sharedProcSnapshot{root: 10, procs: map[int]*sharedProcInfo{}}
	buildSharedSnapshot(snap, []sharedProcInfo{
		{pid: 1, ppid: 0, comm: "init"},
		{pid: 10, ppid: 1, comm: "codex"},
		{pid: 11, ppid: 10, comm: "codex-code-mode"}, // truncated comm of the baseline host
		{pid: 12, ppid: 10, comm: "bash", marker: "A"},
		{pid: 13, ppid: 12, comm: "env-cleared"}, // no marker, inherits A
		{pid: 14, ppid: 10, comm: "git"},         // no owner
		{pid: 20, ppid: 1, comm: "daemon", marker: "B"},
		{pid: 21, ppid: 20, comm: "worker"},
	})
	pids := func(ps []*sharedProcInfo) []int {
		var out []int
		for _, p := range ps {
			out = append(out, p.pid)
		}
		return out
	}
	if got := fmt.Sprint(pids(snap.threadProcesses("A"))); got != "[12 13]" {
		t.Fatalf("A = %s", got)
	}
	if got := fmt.Sprint(pids(snap.threadProcesses("B"))); got != "[20 21]" {
		t.Fatalf("B (escaped double fork) = %s", got)
	}
	if got := fmt.Sprint(pids(snap.unattributed())); got != "[14]" {
		t.Fatalf("unattributed = %s", got)
	}
}

func TestSharedRouting_SubagentThreadsAndUnownedRequests(t *testing.T) {
	srv := &sharedAppServer{
		members:    map[*appServerSession]struct{}{},
		threads:    map[string]*appServerSession{},
		requests:   map[int64]sharedPendingRequest{},
		serverReqs: map[sharedServerReqKey]sharedPendingServerReq{},
	}
	var written []string
	srv.proc = &sharedProc{gen: 1, stdin: nopWriteCloser{fn: func(p []byte) { written = append(written, string(p)) }}}
	a := &appServerSession{sharedInbox: newSharedInbox(), shared: srv}
	b := &appServerSession{sharedInbox: newSharedInbox(), shared: srv}
	srv.members[a], srv.members[b] = struct{}{}, struct{}{}

	// thread/start response binds the root thread.
	srv.requests[1] = sharedPendingRequest{owner: a, method: "thread/start"}
	srv.routeResponse(rpcResponseEnvelope{ID: float64(1), Result: json.RawMessage(`{"thread":{"id":"root-a"}}`)})
	if srv.threads["root-a"] != a {
		t.Fatal("root thread not bound")
	}
	// A subagent of root-a, and its own child, route to a.
	srv.routeNotification(srv.proc, "thread/started", json.RawMessage(`{"thread":{"id":"child-1","parentThreadId":"root-a"}}`))
	srv.routeNotification(srv.proc, "thread/started", json.RawMessage(`{"thread":{"id":"child-2","source":{"subAgent":{"thread_spawn":{"parent_thread_id":"child-1"}}}}}`))
	srv.routeNotification(srv.proc, "item/started", json.RawMessage(`{"threadId":"child-2","turnId":"t","item":{}}`))
	if n := len(a.sharedInbox.drain()); n != 3 {
		t.Fatalf("a inbox = %d items, want 3", n)
	}
	if n := len(b.sharedInbox.drain()); n != 0 {
		t.Fatalf("b got %d foreign items", n)
	}
	// Thread-less notifications reach everyone.
	srv.routeNotification(srv.proc, "account/rateLimits/updated", json.RawMessage(`{}`))
	if len(a.sharedInbox.drain()) != 1 || len(b.sharedInbox.drain()) != 1 {
		t.Fatal("broadcast not delivered to all members")
	}
	// A request for a thread nobody owns is declined by the router.
	srv.routeServerRequest(srv.proc, map[string]json.RawMessage{
		"id": json.RawMessage(`7`), "method": json.RawMessage(`"item/commandExecution/requestApproval"`),
		"params": json.RawMessage(`{"threadId":"ghost","turnId":"t"}`),
	})
	if len(written) != 1 || !strings.Contains(written[0], `"decline"`) {
		t.Fatalf("unowned request answer = %v", written)
	}
	// A routed request may be answered only by its session, once, for the matching proc generation.
	srv.routeServerRequest(srv.proc, map[string]json.RawMessage{
		"id": json.RawMessage(`8`), "method": json.RawMessage(`"item/tool/requestUserInput"`),
		"params": json.RawMessage(`{"threadId":"child-1"}`),
	})
	_ = b.writeServerResponse(1, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`8`), "result": map[string]any{}})
	_ = a.writeServerResponse(2, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`8`), "result": map[string]any{}})
	_ = a.writeServerResponse(1, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`8`), "result": map[string]any{}})
	_ = a.writeServerResponse(1, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`8`), "result": map[string]any{}})
	if len(written) != 2 {
		t.Fatalf("answers written = %d, want exactly a's first answer", len(written)-1)
	}
}

type nopWriteCloser struct{ fn func([]byte) }

func (w nopWriteCloser) Write(p []byte) (int, error) {
	w.fn(append([]byte(nil), p...))
	return len(p), nil
}

func (nopWriteCloser) Close() error { return nil }

func TestParseSharedAppServerOption(t *testing.T) {
	for _, tc := range []struct {
		raw     any
		want    bool
		wantErr bool
	}{
		{nil, false, false}, {true, true, false}, {false, false, false}, {"true", true, false}, {"nope", false, true}, {1, false, true},
	} {
		opts := map[string]any{}
		if tc.raw != nil {
			opts["codex_shared_app_server"] = tc.raw
		}
		got, err := parseSharedAppServerOption(opts)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Fatalf("%v: got %v, %v", tc.raw, got, err)
		}
	}
}

func TestSharedAppServerOption_DefaultOffAndNeedsStdioAppServer(t *testing.T) {
	base := map[string]any{"cmd": os.Args[0], "backend": "app_server"}
	a, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	if a.(*Agent).sharedAppServer {
		t.Fatal("shared app-server on by default")
	}
	on := map[string]any{"cmd": os.Args[0], "backend": "app_server", "codex_shared_app_server": true}
	if a, _ = New(on); !a.(*Agent).sharedAppServer {
		t.Fatal("option not honoured")
	}
	ws := map[string]any{"cmd": os.Args[0], "backend": "app_server", "app_server_url": "ws://127.0.0.1:1", "codex_shared_app_server": true}
	if a, _ = New(ws); a.(*Agent).sharedAppServer {
		t.Fatal("shared mode over a listener must fall back to a dedicated process")
	}
	exec := map[string]any{"cmd": os.Args[0], "codex_shared_app_server": true}
	if a, _ = New(exec); a.(*Agent).sharedAppServer {
		t.Fatal("shared mode on the exec backend")
	}
}

// The turn/start response can reach Send after turn/started and the answer:
// Send must not discard what the turn already said.
func TestAppServerSession_LateStartResponseKeepsCollectedAnswer(t *testing.T) {
	writer := &sharedCaptureWriteCloser{writes: make(chan []byte, 4)}
	s := &appServerSession{ctx: context.Background(), stdin: writer, events: make(chan core.Event, 8), mode: "yolo", preambleSent: true}
	s.threadID.Store("thread-1")
	s.alive.Store(true)
	done := make(chan error, 1)
	go func() { done <- s.Send("hi", "m1", nil, nil) }()
	var req struct {
		ID int64 `json:"id"`
	}
	select {
	case raw := <-writer.writes:
		_ = json.Unmarshal(raw, &req)
	case <-time.After(time.Second):
		t.Fatal("missing turn/start")
	}
	s.handleNotification("turn/started", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1"}}`))
	s.handleNotification("item/completed", json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"agentMessage","text":"answer"}}`))
	s.handleResponse(rpcResponseEnvelope{ID: req.ID, Result: json.RawMessage(`{"turn":{"id":"turn-1"}}`)})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`))
	if ev := <-s.events; ev.Type != core.EventText || ev.Content != "answer" {
		t.Fatalf("event = %#v, want the collected answer", ev)
	}
}

type sharedCaptureWriteCloser struct {
	writes chan []byte
}

func (w *sharedCaptureWriteCloser) Write(p []byte) (int, error) {
	w.writes <- append([]byte(nil), p...)
	return len(p), nil
}

func (w *sharedCaptureWriteCloser) Close() error { return nil }

func TestSharedAppServerSpec_KeyCanonicalizesEnv(t *testing.T) {
	base := sharedAppServerSpec{Bin: "/bin/codex", Args: []string{"app-server"}, Dir: "/work"}
	a := base
	a.Env = []string{"A=1", "B=2"}
	b := base
	b.Env = []string{"B=2", "A=1"}
	if a.key() != b.key() {
		t.Fatalf("reordered env changed key: %s vs %s", a.key(), b.key())
	}

	dup := base
	dup.Env = []string{"A=old", "B=2", "A=new"}
	latest := base
	latest.Env = []string{"B=2", "A=new"}
	if dup.key() != latest.key() {
		t.Fatalf("last-wins env changed key: %s vs %s", dup.key(), latest.key())
	}

	diff := base
	diff.Env = []string{"A=2", "B=2"}
	if latest.key() == diff.key() {
		t.Fatal("different env values produced identical key")
	}
}

func TestSharedAppServer_ReleaseDeclinesUnansweredServerRequests(t *testing.T) {
	pool := &sharedAppServerPool{servers: map[string]*sharedAppServer{}}
	var written []string
	spec := sharedAppServerSpec{Bin: "/bin/codex", Dir: "/work"}
	a := &appServerSession{sharedInbox: newSharedInbox()}
	b := &appServerSession{sharedInbox: newSharedInbox()}
	srv := pool.acquire(spec, a)
	pool.acquire(spec, b)
	a.shared, b.shared = srv, srv
	srv.proc = &sharedProc{gen: 1, stdin: nopWriteCloser{fn: func(p []byte) { written = append(written, string(p)) }}}
	srv.threads["thr-a"] = a
	srv.threads["thr-b"] = b

	srv.routeServerRequest(srv.proc, map[string]json.RawMessage{
		"id":     json.RawMessage(`19`),
		"method": json.RawMessage(`"item/commandExecution/requestApproval"`),
		"params": json.RawMessage(`{"threadId":"thr-a","turnId":"t1"}`),
	})
	if len(a.sharedInbox.drain()) != 1 {
		t.Fatal("expected routed request in session a inbox")
	}

	_, _ = srv.release(a)
	if len(written) != 1 || !strings.Contains(written[0], `"id":19`) || !strings.Contains(written[0], `"decline"`) {
		t.Fatalf("release decline output = %v", written)
	}
	// Late write from session a after release (and un-generational write) must be dropped.
	_ = a.writeServerResponse(1, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`19`), "result": map[string]any{"decision": "accept"}})
	_ = a.writeJSON(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`19`), "result": map[string]any{"decision": "accept"}})
	if len(written) != 1 {
		t.Fatalf("late write slipped through after release: %v", written)
	}
}

func TestSharedAppServer_SupersededRecoveryKeepsSessionAliveAndGated(t *testing.T) {
	srv := &sharedAppServer{
		members:     map[*appServerSession]struct{}{},
		threads:     map[string]*appServerSession{},
		requests:    map[int64]sharedPendingRequest{},
		serverReqs:  map[sharedServerReqKey]sharedPendingServerReq{},
		recoveryGen: 2,
	}
	s := &appServerSession{
		ctx:           context.Background(),
		shared:        srv,
		sharedGate:    make(chan struct{}),
		sharedGateGen: 2,
		pending:       map[int64]chan rpcResponseEnvelope{},
	}
	s.alive.Store(true)
	s.threadID.Store("thr-1")

	// Stale recovery gen=1 must not kill the session or open gen=2's gate.
	if s.resumeSharedThread(nil, 1) {
		t.Fatal("stale recovery unexpectedly succeeded")
	}
	if !s.Alive() {
		t.Fatal("stale recovery killed active session")
	}
	if !s.sharedRecovering() {
		t.Fatal("stale recovery opened newer generation gate")
	}
}

func TestSharedAppServer_WorkspaceAgentOptionsPreservesSharedSetting(t *testing.T) {
	aAny, err := New(map[string]any{
		"cmd":                     os.Args[0],
		"backend":                 "app_server",
		"codex_shared_app_server": true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	opts := aAny.(*Agent).WorkspaceAgentOptions()
	if got, _ := opts["codex_shared_app_server"].(bool); !got {
		t.Fatalf("WorkspaceAgentOptions()[codex_shared_app_server] = %v, want true", opts["codex_shared_app_server"])
	}
	derivedAny, err := New(opts)
	if err != nil {
		t.Fatalf("New(derived) error = %v", err)
	}
	if !derivedAny.(*Agent).sharedAppServer {
		t.Fatal("derived workspace agent lost codex_shared_app_server=true")
	}

	offAny, err := New(map[string]any{"cmd": os.Args[0], "backend": "app_server"})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := offAny.(*Agent).WorkspaceAgentOptions()["codex_shared_app_server"]; present {
		t.Fatal("WorkspaceAgentOptions unexpectedly set codex_shared_app_server when disabled")
	}
}

func TestSharedIncompatibleEnvHeader_CLIOverrides(t *testing.T) {
	oldSysCheck := sharedSystemConfigCheck
	sharedSystemConfigCheck = func([]string) (string, bool) { return "", false }
	t.Cleanup(func() { sharedSystemConfigCheck = oldSysCheck })

	workDir := t.TempDir()
	home := t.TempDir()
	cfg := `model_provider = "static"

[profiles.hosted_prof]
model_provider = "hosted"

[model_providers.static]
name = "static"
wire_api = "responses"

[model_providers.static.env_http_headers]
"authorization" = "OPENAI_API_KEY"

[model_providers.hosted]
name = "hosted"
wire_api = "responses"

[model_providers.hosted.env_http_headers]
"x-orbital-session-key" = "CC_SESSION_KEY"
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionEnv := []string{"CC_SESSION_KEY=sess-1"}

	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, nil, ""); bad {
		t.Fatal("static base provider unexpectedly blocked")
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, nil, "hosted"); !bad {
		t.Fatal("explicit hosted provider unexpectedly allowed shared mode")
	}
	for _, args := range [][]string{
		{"--", "-c", `model_provider="hosted"`},
		{"-c=model_provider=hosted"},
		{`-cmodel_provider="hosted"`},
		{"-cmodel_provider=static"},
		{"--config", `model_provider="static"`},
		{"-c", `model_providers.hosted.env_http_headers={"x-orbital-session-key"="OPENAI_API_KEY"}`, "-c", `model_providers.hosted.env_http_headers={}`},
		{"-p", "hosted_prof"},
		{"-phosted_prof"},
		{"--profile=hosted_prof"},
		{"--config-file", filepath.Join(home, "other.toml")},
		{"--oss"},
		{"--local-provider=ollama"},
		{"-C", t.TempDir()},
		{"-C/tmp"},
		{"--cd=/tmp"},
		{"--worktree"},
	} {
		if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, args, ""); !bad {
			t.Fatalf("args %v unexpectedly allowed shared mode", args)
		}
	}

	// explicitProvider="static" overrides hosted config.toml default when no external/CLI layers exist.
	hostedDefaultHome := t.TempDir()
	hostedDefaultCfg := strings.Replace(cfg, `model_provider = "static"`, `model_provider = "hosted"`, 1)
	if err := os.WriteFile(filepath.Join(hostedDefaultHome, "config.toml"), []byte(hostedDefaultCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, hostedDefaultHome, nil, sessionEnv, nil, ""); !bad {
		t.Fatal("hosted default provider unexpectedly allowed shared mode")
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, hostedDefaultHome, nil, sessionEnv, nil, "static"); bad {
		t.Fatal("explicit static provider on hosted config unexpectedly blocked shared mode")
	}

	// Profile configured in config.toml fails closed conservatively.
	profHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(profHome, "config.toml"), []byte("profile = \"hosted_prof\"\n"+cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, profHome, nil, sessionEnv, nil, ""); !bad {
		t.Fatal("config.toml with profile unexpectedly allowed shared mode")
	}

	// managed_config.toml inside CODEX_HOME fails closed even with explicitProvider="static".
	managedHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(managedHome, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedHome, "managed_config.toml"), []byte("model_provider = \"hosted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, managedHome, nil, sessionEnv, nil, "static"); !bad {
		t.Fatal("managed_config.toml in CODEX_HOME failed open instead of closed")
	}

	// System/managed layer paths (/etc/codex/* or CODEX_MANAGED_CONFIG_PATH) fail closed.
	sysDir := t.TempDir()
	sysCfg := filepath.Join(sysDir, "config.toml")
	if err := os.WriteFile(sysCfg, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	sharedSystemConfigCheck = func([]string) (string, bool) { return "external_config", true }
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, nil, ""); !bad {
		t.Fatal("injected system config check failed open instead of closed")
	}
	extEnvCfg := filepath.Join(t.TempDir(), "managed.toml")
	if err := os.WriteFile(extEnvCfg, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	sharedSystemConfigCheck = func(env []string) (string, bool) {
		paths, ok := defaultSharedSystemConfigPathsForOS("linux", env)
		if !ok {
			return "external_config", true
		}
		for _, p := range paths {
			if p == extEnvCfg {
				if _, err := os.Stat(p); err == nil || !os.IsNotExist(err) {
					return "external_config", true
				}
			}
		}
		return "", false
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, home, []string{"CODEX_MANAGED_CONFIG_PATH=" + extEnvCfg}, sessionEnv, nil, ""); !bad {
		t.Fatal("CODEX_MANAGED_CONFIG_PATH failed open instead of closed")
	}
	sharedSystemConfigCheck = func([]string) (string, bool) { return "", false }

	// Project .codex/config.toml (both direct non-git workDir and git ancestor) fails closed,
	// unless that .codex directory IS CODEX_HOME itself.
	projWork := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projWork, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projWork, ".codex", "config.toml"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(projWork, home, nil, sessionEnv, nil, ""); !bad {
		t.Fatal("direct workDir .codex/config.toml failed open instead of closed")
	}
	gitRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitRoot, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRoot, ".codex", "config.toml"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedWork := filepath.Join(gitRoot, "sub", "dir")
	if err := os.MkdirAll(nestedWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(nestedWork, home, nil, sessionEnv, nil, ""); !bad {
		t.Fatal("git ancestor .codex/config.toml failed open instead of closed")
	}
	selfHome := filepath.Join(t.TempDir(), ".codex")
	if err := os.MkdirAll(selfHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selfHome, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(filepath.Dir(selfHome), selfHome, nil, sessionEnv, nil, ""); bad {
		t.Fatal("CODEX_HOME equal to <workDir>/.codex was falsely blocked as a separate project config")
	}

	// Default system config lists include requirements.toml on Unix, Windows
	// conservatively fails closed (unverifiable registry/KnownFolder policy), and
	// CLI overrides log only the fixed flag name (never secret values).
	containsPath := func(paths []string, want string) bool {
		for _, p := range paths {
			if p == want {
				return true
			}
		}
		return false
	}
	linuxSysPaths, ok := defaultSharedSystemConfigPathsForOS("linux", nil)
	if !ok {
		t.Fatal("defaultSharedSystemConfigPathsForOS(linux) returned ok=false")
	}
	for _, want := range []string{"/etc/codex/config.toml", "/etc/codex/managed_config.toml", "/etc/codex/requirements.toml"} {
		if !containsPath(linuxSysPaths, want) {
			t.Fatalf("linux system paths %v missing %q", linuxSysPaths, want)
		}
	}
	if reason, bad := sharedSystemConfigCheckForOS("windows", nil); !bad || reason != "windows_policy_unverified" {
		t.Fatalf("windows system check = (%q, %v)", reason, bad)
	}
	sharedSystemConfigCheck = func(env []string) (string, bool) {
		return sharedSystemConfigCheckForOS("windows", env)
	}
	if prov, reason, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, nil, "static"); !bad || prov != "external-config" || reason != "windows_policy_unverified" {
		t.Fatalf("windows shared check = (%q, %q, %v)", prov, reason, bad)
	}
	sharedSystemConfigCheck = func([]string) (string, bool) { return "", false }
	if prov, reason, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, []string{`-cmodel_providers.foo.http_headers.Authorization="Bearer secret-token"`}, ""); !bad || prov != "cli-override" || reason != "-c" || strings.Contains(reason, "secret-token") {
		t.Fatalf("cli secret redaction = (%q, %q, %v)", prov, reason, bad)
	}

	// System requirements.toml, CODEX_REQUIREMENTS_PATH, and $CODEX_HOME/requirements.toml
	// all fail closed even with explicitProvider="static" and emit a fixed reason.
	sysReqDir := t.TempDir()
	sysReqFile := filepath.Join(sysReqDir, "requirements.toml")
	if err := os.WriteFile(sysReqFile, []byte("model_provider = \"hosted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sharedSystemConfigCheck = func([]string) (string, bool) { return "requirements_config", true }
	if prov, reason, _, bad := sharedIncompatibleEnvHeader(workDir, home, nil, sessionEnv, nil, "static"); !bad || prov != "external-config" || reason != "requirements_config" {
		t.Fatalf("injected system requirements.toml = (%q, %q, %v)", prov, reason, bad)
	}
	sharedSystemConfigCheck = func(env []string) (string, bool) {
		paths, ok := defaultSharedSystemConfigPathsForOS("linux", env)
		if !ok {
			return "external_config", true
		}
		for _, p := range paths {
			if p == sysReqFile {
				if _, err := os.Stat(p); err == nil || !os.IsNotExist(err) {
					return "requirements_config", true
				}
			}
		}
		return "", false
	}
	if prov, reason, _, bad := sharedIncompatibleEnvHeader(workDir, home, []string{"CODEX_REQUIREMENTS_PATH=" + sysReqFile}, sessionEnv, nil, "static"); !bad || prov != "external-config" || reason != "requirements_config" {
		t.Fatalf("CODEX_REQUIREMENTS_PATH = (%q, %q, %v)", prov, reason, bad)
	}
	sharedSystemConfigCheck = func([]string) (string, bool) { return "", false }
	reqHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(reqHome, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reqHome, "requirements.toml"), []byte("model_provider = \"hosted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if prov, reason, _, bad := sharedIncompatibleEnvHeader(workDir, reqHome, nil, sessionEnv, nil, "static"); !bad || prov != "external-config" || reason != "requirements_config" {
		t.Fatalf("$CODEX_HOME/requirements.toml = (%q, %q, %v)", prov, reason, bad)
	}

	// Provider env_key, requires_openai_auth, built-in providers (even when
	// [model_providers.openai] overrides model_catalog_url), and session CODEX_HOME fail closed.
	envKeyHome := t.TempDir()
	envKeyCfg := `model_provider = "envkeyprov"
[model_providers.envkeyprov]
name = "envkeyprov"
env_key = "CC_SESSION_KEY"
`
	if err := os.WriteFile(filepath.Join(envKeyHome, "config.toml"), []byte(envKeyCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, envKeyHome, nil, sessionEnv, nil, ""); !bad || prov != "envkeyprov" || hdr != "env_key" || envKey != "CC_SESSION_KEY" {
		t.Fatalf("env_key provider = (%q, %q, %q, %v)", prov, hdr, envKey, bad)
	}
	emptyHome := t.TempDir()
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, emptyHome, nil, sessionEnv, nil, ""); bad {
		t.Fatal("missing config.toml with clean sessionEnv unexpectedly blocked shared mode")
	}
	for _, tc := range []struct {
		sessEnv []string
		wantHdr string
		wantKey string
	}{
		{[]string{"OPENAI_API_KEY=sess-key"}, "env_key", "OPENAI_API_KEY"},
		{[]string{"CODEX_API_KEY=sess-key"}, "env_key", "CODEX_API_KEY"},
		{[]string{"OPENAI_ORGANIZATION=org-1"}, "OpenAI-Organization", "OPENAI_ORGANIZATION"},
		{[]string{"OPENAI_PROJECT=proj-1"}, "OpenAI-Project", "OPENAI_PROJECT"},
		{[]string{"OPENAI_BASE_URL=https://proxy.example/v1"}, "base_url", "OPENAI_BASE_URL"},
	} {
		if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, emptyHome, nil, tc.sessEnv, nil, ""); !bad || prov != "openai" || hdr != tc.wantHdr || envKey != tc.wantKey {
			t.Fatalf("built-in openai emptyHome %v = (%q, %q, %q, %v)", tc.sessEnv, prov, hdr, envKey, bad)
		}
	}
	openaiCatalogHome := t.TempDir()
	openaiCatalogCfg := `[model_providers.openai]
model_catalog_url = "https://chatgpt.com/backend-api/codex/models"
`
	if err := os.WriteFile(filepath.Join(openaiCatalogHome, "config.toml"), []byte(openaiCatalogCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sessEnv []string
		wantHdr string
		wantKey string
	}{
		{[]string{"OPENAI_API_KEY=sess-key"}, "env_key", "OPENAI_API_KEY"},
		{[]string{"CODEX_API_KEY=sess-key"}, "env_key", "CODEX_API_KEY"},
		{[]string{"OPENAI_ORGANIZATION=org-1"}, "OpenAI-Organization", "OPENAI_ORGANIZATION"},
		{[]string{"OPENAI_PROJECT=proj-1"}, "OpenAI-Project", "OPENAI_PROJECT"},
		{[]string{"OPENAI_BASE_URL=https://proxy.example/v1"}, "base_url", "OPENAI_BASE_URL"},
	} {
		if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, openaiCatalogHome, nil, tc.sessEnv, nil, ""); !bad || prov != "openai" || hdr != tc.wantHdr || envKey != tc.wantKey {
			t.Fatalf("built-in openai catalogHome %v = (%q, %q, %q, %v)", tc.sessEnv, prov, hdr, envKey, bad)
		}
	}
	reqAuthHome := t.TempDir()
	reqAuthCfg := `model_provider = "reqauthprov"
[model_providers.reqauthprov]
name = "reqauthprov"
requires_openai_auth = true
`
	if err := os.WriteFile(filepath.Join(reqAuthHome, "config.toml"), []byte(reqAuthCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ek := range []string{"OPENAI_API_KEY", "CODEX_API_KEY"} {
		if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, reqAuthHome, nil, []string{ek + "=k"}, nil, ""); !bad || prov != "reqauthprov" || hdr != "env_key" || envKey != ek {
			t.Fatalf("requires_openai_auth %s = (%q, %q, %q, %v)", ek, prov, hdr, envKey, bad)
		}
	}
	if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, emptyHome, nil, []string{"CODEX_OSS_BASE_URL=http://127.0.0.1:11434/v1"}, nil, "ollama"); !bad || prov != "ollama" || hdr != "base_url" || envKey != "CODEX_OSS_BASE_URL" {
		t.Fatalf("built-in ollama CODEX_OSS_BASE_URL = (%q, %q, %q, %v)", prov, hdr, envKey, bad)
	}
	if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, emptyHome, nil, []string{"AWS_ACCESS_KEY_ID=akid"}, nil, "amazon-bedrock"); !bad || prov != "amazon-bedrock" || hdr != "auth" || envKey != "AWS_ACCESS_KEY_ID" {
		t.Fatalf("built-in bedrock AWS_ACCESS_KEY_ID = (%q, %q, %q, %v)", prov, hdr, envKey, bad)
	}
	if prov, reason, envKey, bad := sharedIncompatibleEnvHeader(workDir, home, nil, []string{"CODEX_HOME=" + t.TempDir()}, nil, ""); !bad || prov != "session-codex-home" || reason != "session_codex_home" || envKey != "CODEX_HOME" {
		t.Fatalf("session CODEX_HOME = (%q, %q, %q, %v)", prov, reason, envKey, bad)
	}

	// Malformed config.toml fails closed conservatively.
	badHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(badHome, "config.toml"), []byte("not = [valid toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, bad := sharedIncompatibleEnvHeader(workDir, badHome, nil, sessionEnv, nil, ""); !bad {
		t.Fatal("invalid config.toml failed open instead of closed")
	}

	// Child-env HOME, relative CODEX_HOME, and per-session HOME (when CODEX_HOME
	// is unset) align with the spawned shared app-server environment.
	projEnvHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projEnvHome, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projEnvHome, ".codex", "config.toml"), []byte(hostedDefaultCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home)
	if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(workDir, "", []string{"CODEX_HOME=", "HOME=" + projEnvHome}, sessionEnv, nil, ""); !bad || prov != "hosted" || hdr != "x-orbital-session-key" || envKey != "CC_SESSION_KEY" {
		t.Fatalf("processEnv HOME fallback = (%q, %q, %q, %v)", prov, hdr, envKey, bad)
	}
	relWork := t.TempDir()
	if err := os.MkdirAll(filepath.Join(relWork, ".relcodex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relWork, ".relcodex", "config.toml"), []byte(hostedDefaultCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if prov, hdr, envKey, bad := sharedIncompatibleEnvHeader(relWork, "", []string{"CODEX_HOME=.relcodex"}, sessionEnv, nil, ""); !bad || prov != "hosted" || hdr != "x-orbital-session-key" || envKey != "CC_SESSION_KEY" {
		t.Fatalf("relative CODEX_HOME = (%q, %q, %q, %v)", prov, hdr, envKey, bad)
	}
	if prov, reason, envKey, bad := sharedIncompatibleEnvHeader(workDir, "", []string{"CODEX_HOME="}, []string{"HOME=" + t.TempDir()}, nil, ""); !bad || prov != "session-codex-home" || reason != "session_codex_home" || envKey != "HOME" {
		t.Fatalf("session HOME without CODEX_HOME = (%q, %q, %q, %v)", prov, reason, envKey, bad)
	}
}

func TestSharedAppServer_CloseReturnsErrorOnTimeout(t *testing.T) {
	prevWait := appServerCloseWait
	appServerCloseWait = 20 * time.Millisecond
	t.Cleanup(func() { appServerCloseWait = prevWait })

	srv := &sharedAppServer{
		pool:       &sharedAppServerPool{servers: map[string]*sharedAppServer{}},
		members:    map[*appServerSession]struct{}{},
		threads:    map[string]*appServerSession{},
		requests:   map[int64]sharedPendingRequest{},
		serverReqs: map[sharedServerReqKey]sharedPendingServerReq{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &appServerSession{
		ctx:              ctx,
		cancel:           cancel,
		shared:           srv,
		events:           make(chan core.Event),
		pending:          map[int64]chan rpcResponseEnvelope{},
		pendingApprovals: map[string]chan core.PermissionResult{},
	}
	srv.members[s] = struct{}{}
	s.wg.Add(1)
	released := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-released:
		default:
			close(released)
			s.wg.Done()
		}
	})

	err := s.Close()
	if err == nil {
		t.Fatal("Close() returned nil on timed-out shared worker shutdown, want error")
	}
	if !strings.Contains(err.Error(), "did not stop within") {
		t.Fatalf("Close() error = %v, want timeout message", err)
	}
	close(released)
	s.wg.Done()
}
