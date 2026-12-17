//go:build unix

package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestSharedAppServerHelper(t *testing.T) {
	if os.Getenv("CC_SHARED_HELPER") != "1" {
		return
	}
	logPath := os.Getenv("CC_SHARED_HELPER_LOG")
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = out.Write(append(b, '\n'))
		_ = out.Flush()
	}
	type thread struct{ cfg map[string]any }
	threads := map[string]*thread{}
	unsubFail := map[string]bool{}
	type pendingApproval struct{ threadID, turnID string }
	approvals := map[string]pendingApproval{}
	nextThread, nextTurn, nextServerReq := 0, 0, 0
	finishTurn := func(threadID, turnID, text string) {
		send(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": turnID, "item": map[string]any{"type": "agentMessage", "text": text}}})
		send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed"}}})
	}
	threadEnv := func(threadID string) []string {
		env := os.Environ()
		if th := threads[threadID]; th != nil {
			for k, v := range th.cfg {
				if name, ok := strings.CutPrefix(k, "shell_environment_policy.set."); ok {
					env = append(env, name+"="+fmt.Sprint(v))
				}
			}
		}
		return env
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<22)
	for scanner.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Result map[string]any  `json:"result"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			continue
		}
		if logFile != nil {
			b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "id": msg.ID, "method": msg.Method, "params": msg.Params, "result": msg.Result})
			_, _ = logFile.Write(append(b, '\n'))
		}
		reply := func(result any) { send(map[string]any{"id": msg.ID, "result": result}) }
		if msg.Method == "" { // response to one of our server requests
			key := strings.TrimSpace(string(msg.ID))
			if a, ok := approvals[key]; ok {
				delete(approvals, key)
				finishTurn(a.threadID, a.turnID, fmt.Sprintf("decision=%v", msg.Result["decision"]))
			}
			continue
		}
		threadID, _ := msg.Params["threadId"].(string)
		switch msg.Method {
		case "initialize":
			reply(map[string]any{"protocolVersion": "2"})
		case "initialized":
		case "thread/start":
			nextThread++
			threadID = fmt.Sprintf("thr-%d-%d", os.Getpid(), nextThread)
			cfg, _ := msg.Params["config"].(map[string]any)
			threads[threadID] = &thread{cfg: cfg}
			reply(map[string]any{"thread": map[string]any{"id": threadID}, "cwd": msg.Params["cwd"]})
		case "thread/resume":
			if strings.HasPrefix(threadID, "bad") {
				send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -1, "message": "no such thread"}})
				continue
			}
			cfg, _ := msg.Params["config"].(map[string]any)
			threads[threadID] = &thread{cfg: cfg}
			cwd := msg.Params["cwd"]
			if override := os.Getenv("CC_SHARED_HELPER_RESUME_CWD"); override != "" {
				cwd = override
			}
			reply(map[string]any{"thread": map[string]any{"id": threadID}, "cwd": cwd})
		case "thread/unsubscribe":
			if unsubFail[threadID] {
				send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32000, "message": "unsubscribe rejected"}})
				continue
			}
			delete(threads, threadID)
			reply(map[string]any{"status": "unsubscribed"})
		case "turn/interrupt":
			reply(map[string]any{})
		case "turn/start":
			nextTurn++
			turnID := fmt.Sprintf("turn-%d", nextTurn)
			input, _ := msg.Params["input"].([]any)
			text := ""
			if len(input) > 0 {
				text, _ = input[0].(map[string]any)["text"].(string)
			}
			reply(map[string]any{"turn": map[string]any{"id": turnID}})
			send(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
			switch {
			case strings.Contains(text, "crash"):
				os.Exit(3)
			case strings.Contains(text, "approve"):
				nextServerReq++
				key := strconv.Itoa(nextServerReq)
				approvals[key] = pendingApproval{threadID, turnID}
				send(map[string]any{"id": nextServerReq, "method": "item/commandExecution/requestApproval", "params": map[string]any{"threadId": threadID, "turnId": turnID, "command": "touch " + threadID}})
			case strings.Contains(text, "spawn-marked"), strings.Contains(text, "spawn-unmarked"):
				cmd := exec.Command("sleep", "60")
				if strings.Contains(text, "spawn-marked") {
					cmd.Env = threadEnv(threadID)
				}
				_ = cmd.Start()
				go func() { _ = cmd.Wait() }()
				finishTurn(threadID, turnID, fmt.Sprintf("spawned %d", cmd.Process.Pid))
			case strings.Contains(text, "fail-unsub"):
				unsubFail[threadID] = true
				finishTurn(threadID, turnID, "fail-unsub-armed")
			case strings.Contains(text, "env"):
				cmd := exec.Command("sh", "-c", "printf '%s' \"$CC_SESSION_KEY\"")
				cmd.Env = threadEnv(threadID)
				got, _ := cmd.Output()
				finishTurn(threadID, turnID, "env="+string(got))
			case strings.Contains(text, "preview"):
				itemID := "msg-" + turnID
				send(map[string]any{"method": "item/started", "params": map[string]any{"threadId": threadID, "turnId": turnID, "item": map[string]any{"type": "agentMessage", "phase": "final_answer", "id": itemID}}})
				send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": itemID, "delta": "draft " + threadID}})
				finishTurn(threadID, turnID, "final:"+threadID)
			default:
				finishTurn(threadID, turnID, "echo:"+threadID+":"+text)
			}
		default:
			send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		}
	}
	os.Exit(0)
}

type sharedHelper struct {
	t       *testing.T
	pool    *sharedAppServerPool
	logPath string
	workDir string
}

func newSharedHelper(t *testing.T) *sharedHelper {
	t.Helper()
	dir := t.TempDir()
	h := &sharedHelper{t: t, pool: &sharedAppServerPool{servers: map[string]*sharedAppServer{}}, logPath: filepath.Join(dir, "requests.jsonl"), workDir: dir}
	old := sharedAppServers
	sharedAppServers = h.pool
	t.Cleanup(func() { sharedAppServers = old })
	return h
}

func (h *sharedHelper) open(sessionKey, resumeID string) *sharedThreadSession {
	h.t.Helper()
	ctx := context.Background()
	s, err := newSharedAppServerSession(ctx, appServerSessionConfig{
		cliBin:       os.Args[0],
		cliExtraArgs: []string{"-test.run=^TestSharedAppServerHelper$", "--"},
		url:          "stdio://",
		workDir:      h.workDir,
		mode:         "yolo",
		resumeID:     resumeID,
		extraEnv:     []string{"CC_SHARED_HELPER=1", "CC_SHARED_HELPER_LOG=" + h.logPath, "GORACE=atexit_sleep_ms=0"},
		codexHome:    h.workDir,
	}, []string{"CC_SESSION_KEY=" + sessionKey, "CC_PROJECT=proj"})
	if err != nil {
		h.t.Fatalf("open %s: %v", sessionKey, err)
	}
	h.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (h *sharedHelper) requests(method string) []map[string]any {
	h.t.Helper()
	raw, _ := os.ReadFile(h.logPath)
	var out []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["method"] == method {
			out = append(out, m)
		}
	}
	return out
}

// turnText sends prompt and returns the final text of the turn.

func turnText(t *testing.T, s *sharedThreadSession, prompt string) string {
	t.Helper()
	if err := s.Send(prompt, "", nil, nil); err != nil {
		t.Fatalf("send %q: %v", prompt, err)
	}
	return awaitTurnText(t, s)
}

func awaitTurnText(t *testing.T, s *sharedThreadSession) string {
	t.Helper()
	var text []string
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventText:
				text = append(text, ev.Content)
			case core.EventResult:
				return strings.Join(text, "")
			case core.EventError:
				t.Fatalf("turn failed: %v", ev.Error)
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn result")
		}
	}
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSharedAppServer_SessionsShareOneProcessWithOwnThreads(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")

	if a.SharedHarnessPID() == 0 || a.SharedHarnessPID() != b.SharedHarnessPID() {
		t.Fatalf("pids = %d, %d; want one shared process", a.SharedHarnessPID(), b.SharedHarnessPID())
	}
	if a.CurrentSessionID() == b.CurrentSessionID() {
		t.Fatalf("both sessions got thread %q", a.CurrentSessionID())
	}
	if n := len(h.requests("initialize")); n != 1 {
		t.Fatalf("initialize sent %d times, want 1", n)
	}
	starts := h.requests("thread/start")
	if len(starts) != 2 {
		t.Fatalf("thread/start = %d, want 2", len(starts))
	}
	for i, key := range []string{"key-a", "key-b"} {
		params := starts[i]["params"].(map[string]any)
		if params["cwd"] != h.workDir {
			t.Fatalf("thread %d cwd = %v, want %s", i, params["cwd"], h.workDir)
		}
		cfg := params["config"].(map[string]any)
		if cfg["shell_environment_policy.set.CC_SESSION_KEY"] != key || cfg["shell_environment_policy.set.CC_PROJECT"] != "proj" {
			t.Fatalf("thread %d env config = %v, want session key %s", i, cfg, key)
		}
		if cfg["shell_environment_policy.set."+sharedThreadMarkerEnv] == "" {
			t.Fatalf("thread %d has no marker: %v", i, cfg)
		}
	}

	// Concurrent turns each come back to their own session.
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i, s := range []*sharedThreadSession{a, b} {
		wg.Add(1)
		go func(i int, s *sharedThreadSession) {
			defer wg.Done()
			got[i] = turnText(t, s, fmt.Sprintf("hello-%d", i))
		}(i, s)
	}
	wg.Wait()
	for i, s := range []*sharedThreadSession{a, b} {
		want := fmt.Sprintf("echo:%s:hello-%d", s.CurrentSessionID(), i)
		if got[i] != want {
			t.Fatalf("session %d text = %q, want %q", i, got[i], want)
		}
	}
	if env := turnText(t, a, "env"); env != "env=key-a" {
		t.Fatalf("thread a tool env = %q", env)
	}
	if env := turnText(t, b, "env"); env != "env=key-b" {
		t.Fatalf("thread b tool env = %q", env)
	}
}

func TestSharedAppServer_ApprovalsRouteToTheirThread(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")

	awaitRequest := func(s *sharedThreadSession) core.Event {
		t.Helper()
		select {
		case ev := <-s.Events():
			if ev.Type != core.EventPermissionRequest {
				t.Fatalf("event = %#v, want permission request", ev)
			}
			return ev
		case <-time.After(10 * time.Second):
			t.Fatal("no permission request")
		}
		return core.Event{}
	}
	if err := a.Send("approve", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Send("approve", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	reqA, reqB := awaitRequest(a), awaitRequest(b)
	if !strings.Contains(reqA.ToolInput, a.CurrentSessionID()) || !strings.Contains(reqB.ToolInput, b.CurrentSessionID()) {
		t.Fatalf("approvals crossed: a=%q b=%q", reqA.ToolInput, reqB.ToolInput)
	}
	// One session cannot answer the other's request.
	if err := a.RespondPermission(reqB.RequestID, core.PermissionResult{Behavior: "allow"}); err == nil {
		t.Fatal("session a answered session b's approval")
	}
	if err := b.RespondPermission(reqB.RequestID, core.PermissionResult{Behavior: "deny"}); err != nil {
		t.Fatal(err)
	}
	if err := a.RespondPermission(reqA.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	if got := awaitTurnText(t, a); got != "decision=accept" {
		t.Fatalf("a = %q", got)
	}
	if got := awaitTurnText(t, b); got != "decision=decline" {
		t.Fatalf("b = %q", got)
	}
}

func TestSharedAppServer_CloseUnsubscribesAndLastThreadStopsProcess(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")
	pid := a.SharedHarnessPID()
	threadA := a.CurrentSessionID()

	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	unsubs := h.requests("thread/unsubscribe")
	if len(unsubs) != 1 || unsubs[0]["params"].(map[string]any)["threadId"] != threadA {
		t.Fatalf("unsubscribe = %v, want thread %s", unsubs, threadA)
	}
	if !processAlive(pid) || b.SharedHarnessPID() != pid {
		t.Fatal("closing one thread stopped the shared process")
	}
	if got := turnText(t, b, "still-here"); !strings.HasSuffix(got, ":still-here") {
		t.Fatalf("b after a closed = %q", got)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "shared process exit", func() bool { return !processAlive(pid) })
	if len(h.pool.servers) != 0 {
		t.Fatalf("pool still holds %d servers", len(h.pool.servers))
	}

	// The next session starts a fresh process.
	c := h.open("key-c", threadA)
	if c.SharedHarnessPID() == pid || c.CurrentSessionID() != threadA {
		t.Fatalf("reopen: pid %d thread %q", c.SharedHarnessPID(), c.CurrentSessionID())
	}
}

func TestSharedAppServer_CrashResumesAllThreads(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")
	pid := a.SharedHarnessPID()
	threadA, threadB := a.CurrentSessionID(), b.CurrentSessionID()

	if err := a.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	// The interrupted turn fails like a dedicated process death would.
	select {
	case ev := <-a.Events():
		if ev.Type != core.EventError {
			t.Fatalf("crash event = %#v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("crashed turn did not fail")
	}
	waitFor(t, "restart", func() bool {
		return a.SharedHarnessPID() != 0 && a.SharedHarnessPID() != pid && !a.sharedRecovering() && !b.sharedRecovering()
	})
	if !a.Alive() || !b.Alive() {
		t.Fatal("sessions died across a recoverable crash")
	}
	resumed := map[string]map[string]any{}
	for _, r := range h.requests("thread/resume") {
		p := r["params"].(map[string]any)
		resumed[p["threadId"].(string)] = p
	}
	for tid, key := range map[string]string{threadA: "key-a", threadB: "key-b"} {
		p := resumed[tid]
		if p == nil {
			t.Fatalf("thread %s not resumed: %v", tid, resumed)
		}
		if p["cwd"] != h.workDir || p["config"].(map[string]any)["shell_environment_policy.set.CC_SESSION_KEY"] != key {
			t.Fatalf("thread %s resumed with %v", tid, p)
		}
	}
	if got := turnText(t, a, "after"); got != "echo:"+threadA+":after" {
		t.Fatalf("a after crash = %q", got)
	}
	if got := turnText(t, b, "env"); got != "env=key-b" {
		t.Fatalf("b after crash = %q", got)
	}
}

func TestSharedAppServer_FailedResumeEndsOnlyThatSession(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")
	b.threadID.Store("bad-thread") // the restarted process refuses it
	if err := a.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if ev := <-a.Events(); ev.Type != core.EventError {
		t.Fatalf("crash event = %#v", ev)
	}
	waitFor(t, "b to end", func() bool { return !b.Alive() })
	waitFor(t, "a to recover", func() bool { return !a.sharedRecovering() })
	if !a.Alive() {
		t.Fatal("a died with b's failed resume")
	}
	if got := turnText(t, a, "ok"); !strings.HasSuffix(got, ":ok") {
		t.Fatalf("a = %q", got)
	}
}

func TestSharedAppServer_CrashLoopStopsRestarting(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	srv := a.shared
	srv.mu.Lock()
	for i := 1; i < sharedCrashLimit; i++ {
		srv.crashes = append(srv.crashes, time.Now())
	}
	srv.mu.Unlock()
	if err := a.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "session to end", func() bool { return !a.Alive() })
	if pid := srv.pid(); pid != 0 {
		t.Fatalf("crash loop restarted the process: pid %d", pid)
	}
}

func TestSharedAppServer_FallsBackToDedicatedOnPerSessionEnvHeader(t *testing.T) {
	oldSysCheck := sharedSystemConfigCheck
	sharedSystemConfigCheck = func([]string) (string, bool) { return "", false }
	t.Cleanup(func() { sharedSystemConfigCheck = oldSysCheck })

	pool := &sharedAppServerPool{servers: map[string]*sharedAppServer{}}
	oldPool := sharedAppServers
	sharedAppServers = pool
	t.Cleanup(func() { sharedAppServers = oldPool })

	dir := t.TempDir()
	codexHome := filepath.Join(dir, "codex-home-hosted")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `model_provider = "orbital"

[model_providers.orbital]
name = "orbital"
wire_api = "responses"

[model_providers.orbital.env_http_headers]
"x-orbital-session-key" = "CC_SESSION_KEY"
`
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	agAny, err := New(map[string]any{
		"cmd":                     []string{os.Args[0], "-test.run=^TestSharedAppServerHelper$", "--"},
		"work_dir":                dir,
		"backend":                 "app_server",
		"mode":                    "yolo",
		"codex_home":              codexHome,
		"codex_shared_app_server": true,
		"env":                     map[string]string{"CC_SHARED_HELPER": "1", "GORACE": "atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ag := agAny.(*Agent)
	ag.SetSessionEnv([]string{"CC_SESSION_KEY=hosted-sess-1"})
	s1, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s1.Close() })
	if _, shared := s1.(*sharedThreadSession); shared {
		t.Fatal("hosted env_http_headers session used shared app-server instead of dedicated")
	}
	if err := s1.Send("env", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(10 * time.Second)
	var out string
	for done := false; !done; {
		select {
		case ev := <-s1.Events():
			switch ev.Type {
			case core.EventText:
				out += ev.Content
			case core.EventResult:
				done = true
			case core.EventError:
				t.Fatalf("dedicated session turn error: %v", ev.Error)
			}
		case <-deadline:
			t.Fatal("timeout waiting for dedicated session result")
		}
	}
	if out != "env=hosted-sess-1" {
		t.Fatalf("dedicated fallback CC_SESSION_KEY = %q, want env=hosted-sess-1", out)
	}

	// Negative control: static process-env header does not disable shared mode.
	codexHomeStatic := filepath.Join(dir, "codex-home-static")
	if err := os.MkdirAll(codexHomeStatic, 0o755); err != nil {
		t.Fatal(err)
	}
	staticCfg := `model_provider = "static"

[model_providers.static]
name = "static"
wire_api = "responses"

[model_providers.static.env_http_headers]
"authorization" = "OPENAI_API_KEY"
`
	if err := os.WriteFile(filepath.Join(codexHomeStatic, "config.toml"), []byte(staticCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	agStaticAny, err := New(map[string]any{
		"cmd":                     []string{os.Args[0], "-test.run=^TestSharedAppServerHelper$", "--"},
		"work_dir":                dir,
		"backend":                 "app_server",
		"mode":                    "yolo",
		"codex_home":              codexHomeStatic,
		"codex_shared_app_server": true,
		"env":                     map[string]string{"CC_SHARED_HELPER": "1", "GORACE": "atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	agStaticAny.(*Agent).SetSessionEnv([]string{"CC_SESSION_KEY=shared-ok"})
	s2, err := agStaticAny.(*Agent).StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	if _, shared := s2.(*sharedThreadSession); !shared {
		t.Fatal("static env_http_headers session unexpectedly left shared app-server")
	}

	// Positive CLI override control: static base config overridden via cmd -c
	// model_provider="hosted" must fall back to dedicated mode.
	cliOverrideCfg := `model_provider = "static"

[model_providers.static]
name = "static"
wire_api = "responses"

[model_providers.hosted]
name = "hosted"
wire_api = "responses"

[model_providers.hosted.env_http_headers]
"x-orbital-session-key" = "CC_SESSION_KEY"
`
	cliHome := filepath.Join(dir, "codex-home-cli-override")
	if err := os.MkdirAll(cliHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliHome, "config.toml"), []byte(cliOverrideCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	agCLIAny, err := New(map[string]any{
		"cmd":                     []string{os.Args[0], "-test.run=^TestSharedAppServerHelper$", "--", "-c", `model_provider="hosted"`},
		"work_dir":                dir,
		"backend":                 "app_server",
		"mode":                    "yolo",
		"codex_home":              cliHome,
		"codex_shared_app_server": true,
		"env":                     map[string]string{"CC_SHARED_HELPER": "1", "GORACE": "atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	agCLIAny.(*Agent).SetSessionEnv([]string{"CC_SESSION_KEY=cli-override-sess"})
	s3, err := agCLIAny.(*Agent).StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s3.Close() })
	if _, shared := s3.(*sharedThreadSession); shared {
		t.Fatal("CLI model_provider override session used shared app-server instead of dedicated")
	}
	if err := s3.Send("env", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline3 := time.After(10 * time.Second)
	var out3 string
	for done := false; !done; {
		select {
		case ev := <-s3.Events():
			switch ev.Type {
			case core.EventText:
				out3 += ev.Content
			case core.EventResult:
				done = true
			case core.EventError:
				t.Fatalf("cli-override dedicated turn error: %v", ev.Error)
			}
		case <-deadline3:
			t.Fatal("timeout waiting for cli-override dedicated session result")
		}
	}
	if out3 != "env=cli-override-sess" {
		t.Fatalf("cli-override CC_SESSION_KEY = %q, want env=cli-override-sess", out3)
	}

	// Compact short flags, repeated CLI overrides, cross-layer header merges, and
	// external managed_config.toml must all stay dedicated.
	hostedMergeHome := filepath.Join(dir, "codex-home-cli-merge")
	if err := os.MkdirAll(hostedMergeHome, 0o755); err != nil {
		t.Fatal(err)
	}
	hostedMergeCfg := strings.Replace(cliOverrideCfg, `model_provider = "static"`, `model_provider = "hosted"`, 1)
	if err := os.WriteFile(filepath.Join(hostedMergeHome, "config.toml"), []byte(hostedMergeCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	managedHome := filepath.Join(dir, "codex-home-managed")
	if err := os.MkdirAll(managedHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedHome, "config.toml"), []byte(staticCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedHome, "managed_config.toml"), []byte(hostedMergeCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	sysReqPath := filepath.Join(dir, "requirements.toml")
	if err := os.WriteFile(sysReqPath, []byte("model_provider = \"hosted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyOpenAIHome := filepath.Join(dir, "codex-home-openai-empty")
	if err := os.MkdirAll(emptyOpenAIHome, 0o755); err != nil {
		t.Fatal(err)
	}
	catalogOpenAIHome := filepath.Join(dir, "codex-home-openai-catalog")
	if err := os.MkdirAll(catalogOpenAIHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(catalogOpenAIHome, "config.toml"), []byte("[model_providers.openai]\nmodel_catalog_url = \"https://chatgpt.com/backend-api/codex/models\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	projEnvHome := filepath.Join(dir, "proj-env-home")
	if err := os.MkdirAll(filepath.Join(projEnvHome, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projEnvHome, ".codex", "config.toml"), []byte(hostedMergeCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		codexHome    string
		extraArgs    []string
		sessKey      string
		extraEnv     map[string]string
		extraSessEnv []string
		sysCheck     func([]string) (string, bool)
	}{
		{
			name:      "compact-short-flag",
			codexHome: cliHome,
			extraArgs: []string{`-cmodel_provider="hosted"`},
			sessKey:   "cli-compact-sess",
		},
		{
			name:      "cross-layer-header-merge",
			codexHome: hostedMergeHome,
			extraArgs: []string{"-c", `model_providers.hosted.env_http_headers={"x-static"="OPENAI_API_KEY"}`},
			sessKey:   "cli-merge-sess",
		},
		{
			name:      "repeated-cli-header-reset",
			codexHome: hostedMergeHome,
			extraArgs: []string{
				"-c", `model_providers.hosted.env_http_headers={"x-orbital-session-key"="OPENAI_API_KEY"}`,
				"-c", `model_providers.hosted.env_http_headers={}`,
			},
			sessKey: "cli-reset-sess",
		},
		{
			name:      "managed-config-present",
			codexHome: managedHome,
			sessKey:   "managed-cfg-sess",
		},
		{
			name:      "system-requirements-present",
			codexHome: codexHomeStatic,
			sessKey:   "sys-req-sess",
			sysCheck: func([]string) (string, bool) {
				if _, err := os.Stat(sysReqPath); err == nil || !os.IsNotExist(err) {
					return "requirements_config", true
				}
				return "", false
			},
		},
		{
			name:         "builtin-openai-org-header",
			codexHome:    emptyOpenAIHome,
			sessKey:      "openai-org-sess",
			extraSessEnv: []string{"OPENAI_ORGANIZATION=org-1"},
		},
		{
			name:         "builtin-openai-project-header",
			codexHome:    catalogOpenAIHome,
			sessKey:      "openai-proj-sess",
			extraSessEnv: []string{"OPENAI_PROJECT=proj-1"},
		},
		{
			name:     "project-env-home-override",
			sessKey:  "proj-home-sess",
			extraEnv: map[string]string{"HOME": projEnvHome, "CODEX_HOME": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sysCheck != nil {
				prevSys := sharedSystemConfigCheck
				sharedSystemConfigCheck = tc.sysCheck
				defer func() { sharedSystemConfigCheck = prevSys }()
			}
			envMap := map[string]string{"CC_SHARED_HELPER": "1", "GORACE": "atexit_sleep_ms=0"}
			for k, v := range tc.extraEnv {
				envMap[k] = v
			}
			opts := map[string]any{
				"cmd":                     append([]string{os.Args[0], "-test.run=^TestSharedAppServerHelper$", "--"}, tc.extraArgs...),
				"work_dir":                dir,
				"backend":                 "app_server",
				"mode":                    "yolo",
				"codex_shared_app_server": true,
				"env":                     envMap,
			}
			if tc.codexHome != "" {
				opts["codex_home"] = tc.codexHome
			}
			agSub, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			agSub.(*Agent).SetSessionEnv(append([]string{"CC_SESSION_KEY=" + tc.sessKey}, tc.extraSessEnv...))
			sess, err := agSub.(*Agent).StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			if _, shared := sess.(*sharedThreadSession); shared {
				t.Fatalf("%s unexpectedly used shared app-server instead of dedicated", tc.name)
			}
			if err := sess.Send("env", "", nil, nil); err != nil {
				t.Fatal(err)
			}
			dl := time.After(10 * time.Second)
			var out string
			for done := false; !done; {
				select {
				case ev := <-sess.Events():
					switch ev.Type {
					case core.EventText:
						out += ev.Content
					case core.EventResult:
						done = true
					case core.EventError:
						t.Fatalf("%s dedicated turn error: %v", tc.name, ev.Error)
					}
				case <-dl:
					t.Fatalf("timeout waiting for %s dedicated result", tc.name)
				}
			}
			if out != "env="+tc.sessKey {
				t.Fatalf("%s CC_SESSION_KEY = %q, want env=%s", tc.name, out, tc.sessKey)
			}
		})
	}
}

func TestSharedAppServer_ConcurrentAttachmentsDuringResumeCwdUpdate(t *testing.T) {
	h := newSharedHelper(t)
	newDir := t.TempDir()
	ctx := context.Background()
	openWithResumeCwd := func(key string) *sharedThreadSession {
		s, err := newSharedAppServerSession(ctx, appServerSessionConfig{
			cliBin:       os.Args[0],
			cliExtraArgs: []string{"-test.run=^TestSharedAppServerHelper$", "--"},
			url:          "stdio://",
			workDir:      h.workDir,
			mode:         "yolo",
			extraEnv:     []string{"CC_SHARED_HELPER=1", "CC_SHARED_HELPER_LOG=" + h.logPath, "CC_SHARED_HELPER_RESUME_CWD=" + newDir, "GORACE=atexit_sleep_ms=0"},
			codexHome:    h.workDir,
		}, []string{"CC_SESSION_KEY=" + key})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	a := openWithResumeCwd("key-a")
	b := openWithResumeCwd("key-b")
	pid1 := a.SharedHarnessPID()

	// Drain events continuously while sending attachments concurrently with crash recovery.
	stopDrain := make(chan struct{})
	go func() {
		for {
			select {
			case <-a.Events():
			case <-b.Events():
			case <-stopDrain:
				return
			}
		}
	}()
	t.Cleanup(func() { close(stopDrain) })

	if err := b.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = a.Send("attach", fmt.Sprintf("m-%d", i),
				[]core.ImageAttachment{{MimeType: "image/png", Data: []byte("png")}},
				[]core.FileAttachment{{FileName: fmt.Sprintf("f-%d.txt", i), Data: []byte("hi")}},
			)
		}(i)
	}
	waitFor(t, "resume with updated cwd", func() bool {
		return a.SharedHarnessPID() != 0 && a.SharedHarnessPID() != pid1 && !a.sharedRecovering()
	})
	wg.Wait()
	if got := a.GetWorkDir(); got != newDir {
		t.Fatalf("workDir after resume = %q, want %q", got, newDir)
	}
}

func TestSharedAppServer_FailedResumeDetachesSoLastSessionClosesHost(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")
	pid := a.SharedHarnessPID()
	a.threadID.Store("bad-thread")

	if err := b.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "failed session a detached", func() bool { return !a.Alive() })
	waitFor(t, "healthy session b recovered", func() bool { return !b.sharedRecovering() && b.SharedHarnessPID() != 0 && b.SharedHarnessPID() != pid })
	newPID := b.SharedHarnessPID()

	// Closing b WITHOUT closing dead a must shut down the shared process.
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "shared process exit after b closed", func() bool { return !processAlive(newPID) })
	if len(h.pool.servers) != 0 {
		t.Fatalf("pool still holds %d servers", len(h.pool.servers))
	}
	if err := a.Close(); err != nil {
		t.Fatalf("dead session Close error = %v", err)
	}
}

func TestSharedAppServer_ServerRequestGenerationIsolation(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")
	pid1 := a.SharedHarnessPID()

	awaitPerm := func(s *sharedThreadSession) core.Event {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case ev := <-s.Events():
				if ev.Type == core.EventPermissionRequest {
					return ev
				}
			case <-deadline:
				t.Fatal("timed out waiting for permission request")
			}
		}
	}

	if err := a.Send("approve", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	reqGen1 := awaitPerm(a)

	// Crash while gen 1 approval is unanswered; helper restarts and resets server-request IDs to 1.
	if err := b.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "gen 2 restart", func() bool {
		return a.SharedHarnessPID() != 0 && a.SharedHarnessPID() != pid1 && !a.sharedRecovering() && !b.sharedRecovering()
	})
DrainGen1Loop:
	for {
		select {
		case <-a.Events():
		default:
			break DrainGen1Loop
		}
	}

	if err := a.Send("approve", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	reqGen2 := awaitPerm(a)
	if reqGen1.RequestID == reqGen2.RequestID {
		t.Fatalf("RequestID collided across generations: %q", reqGen2.RequestID)
	}
	// Stale generation answer or direct gen=1 wire reply must fail/drop without touching gen 2.
	if err := a.RespondPermission(reqGen1.RequestID, core.PermissionResult{Behavior: "allow"}); err == nil {
		t.Fatal("gen 1 RequestID unexpectedly answered in gen 2")
	}
	_ = a.shared.writeServerResponse(a.appServerSession, 1, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(`1`), "result": map[string]any{"decision": "decline"}})

	if err := a.RespondPermission(reqGen2.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	if got := awaitTurnText(t, a); got != "decision=accept" {
		t.Fatalf("gen 2 approval result = %q, want decision=accept", got)
	}
}

func TestSharedAppServer_ClosePropagatesUnsubscribeFailureWhenHostAlive(t *testing.T) {
	h := newSharedHelper(t)
	a := h.open("key-a", "")
	b := h.open("key-b", "")

	if got := turnText(t, a, "fail-unsub"); got != "fail-unsub-armed" {
		t.Fatalf("arm fail-unsub = %q", got)
	}
	if err := a.Close(); err == nil {
		t.Fatal("Close() returned nil even though thread/unsubscribe failed while shared host stays alive")
	}
	if got := turnText(t, b, "still-ok"); !strings.HasSuffix(got, ":still-ok") {
		t.Fatalf("b after a Close error = %q", got)
	}
}

func TestSharedAppServer_BlockedInboxesDoNotStarveRecoverySlots(t *testing.T) {
	oldTimeout := sharedLostWaitTimeout
	sharedLostWaitTimeout = 1500 * time.Millisecond
	t.Cleanup(func() { sharedLostWaitTimeout = oldTimeout })

	h := newSharedHelper(t)
	stalled := make([]*sharedThreadSession, sharedResumeParallel)
	for i := range stalled {
		stalled[i] = h.open(fmt.Sprintf("stalled-%d", i), "")
	}
	healthy := h.open("healthy", "")
	pid1 := healthy.SharedHarnessPID()

	// Fill stalled sessions' event channels and start turns so their endTransport
	// emits block until sharedLostWaitTimeout retires them.
	for _, s := range stalled {
		for len(s.events) < cap(s.events) {
			s.events <- core.Event{Type: core.EventText, Content: "fill"}
		}
		if err := s.Send("approve", "", nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	if err := healthy.Send("crash", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if ev := <-healthy.Events(); ev.Type != core.EventError {
		t.Fatalf("healthy crash event = %#v", ev)
	}
	// Healthy session must recover without waiting for all 8 stalled sessions.
	waitFor(t, "healthy session recovered", func() bool {
		return healthy.SharedHarnessPID() != 0 && healthy.SharedHarnessPID() != pid1 && !healthy.sharedRecovering()
	})
	if got := turnText(t, healthy, "fast"); !strings.HasSuffix(got, ":fast") {
		t.Fatalf("healthy after crash = %q", got)
	}

	// Stalled sessions retire once sharedLostWaitTimeout elapses, closing Events()
	// cleanly after consumer unblock without hanging, and allowing host shutdown.
	waitFor(t, "stalled sessions retired", func() bool { return !stalled[0].Alive() })
	newPID := healthy.SharedHarnessPID()
	if err := healthy.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "host exited after stalled timeout", func() bool { return !processAlive(newPID) })
	for i, s := range stalled {
		drainDeadline := time.After(5 * time.Second)
	DrainStalled:
		for {
			select {
			case _, ok := <-s.Events():
				if !ok {
					break DrainStalled
				}
			case <-drainDeadline:
				t.Fatalf("stalled[%d].Events() remained open after recovery retirement", i)
			}
		}
		_ = s.Close()
	}
}

func TestSharedAppServer_CardPreviewsRouteOnlyToOptedInSession(t *testing.T) {
	h := newSharedHelper(t)
	plain := h.open("key-plain", "")
	card := h.open("key-card", "")
	card.cardPreviews = true

	inits := h.requests("initialize")
	if len(inits) != 1 {
		t.Fatalf("initialize count = %d, want 1", len(inits))
	}
	caps, _ := inits[0]["params"].(map[string]any)["capabilities"].(map[string]any)
	rawOptOut, _ := caps["optOutNotificationMethods"].([]any)
	var optOut []string
	for _, m := range rawOptOut {
		if s, ok := m.(string); ok {
			optOut = append(optOut, s)
		}
	}
	if slices.Contains(optOut, "item/agentMessage/delta") {
		t.Fatalf("shared initialize opted out of item/agentMessage/delta: %v", optOut)
	}

	collectTurn := func(s *sharedThreadSession) []core.Event {
		t.Helper()
		if err := s.Send("preview", "", nil, nil); err != nil {
			t.Fatalf("send preview: %v", err)
		}
		var got []core.Event
		deadline := time.After(10 * time.Second)
		for {
			select {
			case ev := <-s.Events():
				got = append(got, ev)
				if ev.Type == core.EventResult {
					return got
				}
				if ev.Type == core.EventError {
					t.Fatalf("turn failed: %v", ev.Error)
				}
			case <-deadline:
				t.Fatal("timed out waiting for preview turn result")
			}
		}
	}

	plainEvents := collectTurn(plain)
	for _, ev := range plainEvents {
		if ev.Type == core.EventCardPreview {
			t.Fatalf("non-preview session emitted %+v", ev)
		}
	}
	if len(plainEvents) != 2 || plainEvents[0].Type != core.EventText || plainEvents[0].Content != "final:"+plain.CurrentSessionID() {
		t.Fatalf("plainEvents = %+v", plainEvents)
	}

	cardEvents := collectTurn(card)
	if len(cardEvents) != 3 ||
		cardEvents[0].Type != core.EventCardPreview || cardEvents[0].Content != "draft "+card.CurrentSessionID() ||
		cardEvents[1].Type != core.EventText || cardEvents[1].Content != "final:"+card.CurrentSessionID() ||
		cardEvents[2].Type != core.EventResult {
		t.Fatalf("cardEvents = %+v", cardEvents)
	}
}
