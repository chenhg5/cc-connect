package dsh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

func TestManagedConfig_Validation(t *testing.T) {
	dir := t.TempDir()

	for _, conflict := range []map[string]any{
		{"managed": true, "work_dir": dir, "base_url": "http://127.0.0.1:3080"},
		{"managed": true, "work_dir": dir, "token": "tok"},
		{"managed": true, "work_dir": dir, "base_url": "http://127.0.0.1:3080/?token=tok"},
		{"managed": 123, "work_dir": dir},
		{"managed": "not-bool", "work_dir": dir},
		{"managed": true, "work_dir": dir, "env": map[string]any{"BAD": 123}},
		{"managed": true, "work_dir": dir, "env": "not-a-map"},
		{"managed": true, "work_dir": dir, "startup_timeout_secs": "fast"},
		{"managed": true, "work_dir": dir, "shell_env_passthrough": "ORBITAL_AGENT_TOKEN"},
		{"managed": true, "work_dir": dir, "shell_env_passthrough": []any{123}},
		{"managed": true, "work_dir": dir, "shell_env_passthrough": []string{"BAD-NAME"}},
	} {
		if _, err := New(conflict); err == nil {
			t.Fatalf("expected error for invalid managed options %v", conflict)
		}
	}

	withPatch := buildManagedArgs(managedConfig{enabled: true, patch: "/tmp/p.json"})
	wantWithPatch := []string{"--profile", "web", "--patch", "/tmp/p.json", "--host", "127.0.0.1", "--port", "0", "--no-open"}
	if !reflect.DeepEqual(withPatch, wantWithPatch) {
		t.Fatalf("args with patch = %v, want %v", withPatch, wantWithPatch)
	}

	noPatch := buildManagedArgs(managedConfig{enabled: true})
	wantNoPatch := []string{"--profile", "web", "--host", "127.0.0.1", "--port", "0", "--no-open"}
	if !reflect.DeepEqual(noPatch, wantNoPatch) {
		t.Fatalf("args without patch = %v, want %v", noPatch, wantNoPatch)
	}

	t.Setenv("DSH_HOME", "/outer/dsh-home")
	t.Setenv("CC_PROJECT", "outer-proj")
	env := buildManagedEnv(managedConfig{
		enabled: true,
		dshHome: "/cfg/dsh-home",
		env: map[string]string{
			"DSH_HOME":         "/env/dsh-home",
			"DEEPSEEK_API_KEY": "sk-test",
			"CC_PROJECT":       "env-proj",
		},
	}, []string{"CC_PROJECT=session-proj", "CC_SESSION_KEY=sk-1"})
	envMap := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if _, dup := envMap[k]; dup {
				t.Fatalf("duplicate env key %q in buildManagedEnv output", k)
			}
			envMap[k] = v
		}
	}
	if envMap["DSH_HOME"] != "/cfg/dsh-home" {
		t.Fatalf("DSH_HOME = %q, want /cfg/dsh-home", envMap["DSH_HOME"])
	}
	if envMap["DEEPSEEK_API_KEY"] != "sk-test" {
		t.Fatalf("DEEPSEEK_API_KEY = %q, want sk-test", envMap["DEEPSEEK_API_KEY"])
	}
	if envMap["CC_PROJECT"] != "session-proj" || envMap["CC_SESSION_KEY"] != "sk-1" {
		t.Fatalf("session env precedence broken: CC_PROJECT=%q CC_SESSION_KEY=%q", envMap["CC_PROJECT"], envMap["CC_SESSION_KEY"])
	}

	if got := redactLaunchLine("url http://127.0.0.1:9001/?token=secret123&foo=1"); got != "url http://127.0.0.1:9001/?token=[redacted]&foo=1" {
		t.Fatalf("redactLaunchLine = %q", got)
	}
	base, tok, ok := parseLaunchURL("Listening on http://127.0.0.1:41234/?token=tok-xyz")
	if !ok || base != "http://127.0.0.1:41234" || tok != "tok-xyz" {
		t.Fatalf("parseLaunchURL = (%q, %q, %v)", base, tok, ok)
	}
	if _, _, ok := parseLaunchURL("http://127.0.0.1:41234/"); ok {
		t.Fatalf("expected parseLaunchURL without token to return false")
	}
}

func waitUntilProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d still alive after %v", pid, timeout)
}

func writeFakeDshLaunchScript(t *testing.T, captureDir, targetURL, token string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-dsh")
	body := fmt.Sprintf(`#!/bin/sh
set -eu
seq_file="%s/.seq"
seq=0
if [ -f "$seq_file" ]; then
  seq=$(cat "$seq_file")
fi
seq=$((seq + 1))
echo "$seq" > "$seq_file"
printf '%%s\n' "$@" > "%s/run-$seq.args"
{
  echo "DSH_HOME=${DSH_HOME:-}"
  echo "DEEPSEEK_API_KEY=${DEEPSEEK_API_KEY:-}"
  echo "CC_PROJECT=${CC_PROJECT:-}"
  echo "CC_SESSION_KEY=${CC_SESSION_KEY:-}"
} > "%s/run-$seq.env"
sleep 60 &
echo $! > "%s/run-$seq.grandchild.pid"
printf 'Listening on %s/?token=%s\n'
while true; do
  sleep 1
done
`, captureDir, captureDir, captureDir, captureDir, targetURL, token)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestManaged_LifecycleAndGrandchildKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell wrapper test")
	}
	f := newRemoteFixture(t)
	workDir := t.TempDir()
	captureDir := t.TempDir()
	dshHome := filepath.Join(t.TempDir(), "dsh-home")
	patchPath := filepath.Join(t.TempDir(), "patch.json")
	if err := os.WriteFile(patchPath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	script := writeFakeDshLaunchScript(t, captureDir, f.server.URL, "fixture-token")
	rawAgent, err := New(map[string]any{
		"managed":              true,
		"cmd":                  script,
		"patch":                patchPath,
		"dsh_home":             dshHome,
		"work_dir":             workDir,
		"startup_timeout_secs": 10,
		"env": map[string]any{
			"DEEPSEEK_API_KEY": "sk-managed-test",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a := rawAgent.(*Agent)
	defer func() { _ = a.Stop() }()

	a.SetSessionEnv([]string{"CC_PROJECT=proj-1", "CC_SESSION_KEY=topic-1"})

	ctx := context.Background()
	s1, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatalf("StartSession s1: %v", err)
	}
	s2, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatalf("StartSession s2: %v", err)
	}

	pid1 := s1.(*dshSession).server.pid()
	pid2 := s2.(*dshSession).server.pid()
	if pid1 <= 0 || pid2 <= 0 || pid1 == pid2 {
		t.Fatalf("expected distinct positive PIDs, got %d and %d", pid1, pid2)
	}

	argsBytes, err := os.ReadFile(filepath.Join(captureDir, "run-1.args"))
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := strings.Join([]string{"--profile", "web", "--patch", patchPath, "--host", "127.0.0.1", "--port", "0", "--no-open"}, "\n") + "\n"
	if string(argsBytes) != wantArgs {
		t.Fatalf("run-1 args =\n%s\nwant:\n%s", string(argsBytes), wantArgs)
	}

	envBytes, err := os.ReadFile(filepath.Join(captureDir, "run-1.env"))
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	for _, want := range []string{
		"DSH_HOME=" + dshHome,
		"DEEPSEEK_API_KEY=sk-managed-test",
		"CC_PROJECT=proj-1",
		"CC_SESSION_KEY=topic-1",
	} {
		if !strings.Contains(envText, want) {
			t.Fatalf("child env missing %q:\n%s", want, envText)
		}
	}

	if err := s1.Send("first", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	assertRemoteReply(t, s1, "reply-1")
	if err := s2.Send("second", "m2", nil, nil); err != nil {
		t.Fatal(err)
	}
	assertRemoteReply(t, s2, "reply-1")

	var gc1, gc2 int
	rawGC1, err := os.ReadFile(filepath.Join(captureDir, "run-1.grandchild.pid"))
	if err != nil {
		t.Fatal(err)
	}
	rawGC2, err := os.ReadFile(filepath.Join(captureDir, "run-2.grandchild.pid"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Sscanf(strings.TrimSpace(string(rawGC1)), "%d", &gc1)
	_, _ = fmt.Sscanf(strings.TrimSpace(string(rawGC2)), "%d", &gc2)
	if gc1 <= 0 || gc2 <= 0 {
		t.Fatalf("invalid grandchild pids %d, %d", gc1, gc2)
	}

	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}
	waitUntilProcessGone(t, pid1, 3*time.Second)
	waitUntilProcessGone(t, gc1, 3*time.Second)
	if !processAlive(pid2) {
		t.Fatalf("expected s2 pid %d to stay alive after s1.Close()", pid2)
	}

	if err := a.Stop(); err != nil {
		t.Fatalf("a.Stop: %v", err)
	}
	waitUntilProcessGone(t, pid2, 3*time.Second)
	waitUntilProcessGone(t, gc2, 3*time.Second)

	if _, err := a.StartSession(ctx, ""); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("expected stopped error after Stop(), got %v", err)
	}
}

func TestManaged_StartupFailureAndTimeoutRedactToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell wrapper test")
	}

	failScript := filepath.Join(t.TempDir(), "fail-dsh")
	if err := os.WriteFile(failScript, []byte(`#!/bin/sh
echo "failed booting at http://127.0.0.1:41234/?token=secret-tok-123"
exit 2
`), 0o755); err != nil {
		t.Fatal(err)
	}

	aFail, err := New(map[string]any{
		"managed":              true,
		"cmd":                  failScript,
		"work_dir":             t.TempDir(),
		"startup_timeout_secs": 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = aFail.Stop() }()
	_, err = aFail.StartSession(context.Background(), "")
	if err == nil {
		t.Fatal("expected error when managed script exits before ready")
	}
	if strings.Contains(err.Error(), "secret-tok-123") {
		t.Fatalf("startup failure leaked launch token: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected [redacted] in startup failure error, got: %v", err)
	}

	timeoutPIDFile := filepath.Join(t.TempDir(), "timeout.pid")
	slowScript := filepath.Join(t.TempDir(), "slow-dsh")
	if err := os.WriteFile(slowScript, []byte(fmt.Sprintf(`#!/bin/sh
echo $$ > "%s"
echo "booting ?token=secret-tok-456"
while true; do
  sleep 1
done
`, timeoutPIDFile)), 0o755); err != nil {
		t.Fatal(err)
	}

	aSlow, err := New(map[string]any{
		"managed":              true,
		"cmd":                  slowScript,
		"work_dir":             t.TempDir(),
		"startup_timeout_secs": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = aSlow.Stop() }()
	_, err = aSlow.StartSession(context.Background(), "")
	if err == nil {
		t.Fatal("expected timeout error when managed script never prints launch URL")
	}
	if strings.Contains(err.Error(), "secret-tok-456") {
		t.Fatalf("startup timeout leaked token: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected [redacted] in timeout error, got: %v", err)
	}
	rawPID, readErr := os.ReadFile(timeoutPIDFile)
	if readErr == nil {
		var slowPID int
		_, _ = fmt.Sscanf(strings.TrimSpace(string(rawPID)), "%d", &slowPID)
		if slowPID > 0 {
			waitUntilProcessGone(t, slowPID, 3*time.Second)
		}
	}
}

type managedCatalogFixture struct {
	server      *httptest.Server
	mu          sync.Mutex
	cwd         string
	sessions    map[string]bool
	archived    map[string]bool
	history     map[string][]any
	followCalls int
}

func newManagedCatalogFixture(t *testing.T, workDir string) *managedCatalogFixture {
	t.Helper()
	f := &managedCatalogFixture{
		cwd:      workDir,
		sessions: map[string]bool{"sess-1": true},
		archived: map[string]bool{},
		history: map[string][]any{
			"sess-1": {
				map[string]any{"event": map[string]any{
					"type": "user/message",
					"seq":  1,
					"time": 1000,
					"data": map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "hello dsh"}}}},
				}},
				map[string]any{"event": map[string]any{
					"type": "assistant/message",
					"seq":  2,
					"time": 2000,
					"data": map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "hi back"}}}},
				}},
			},
		},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *managedCatalogFixture) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/connect" {
		if r.URL.Query().Get("token") != "catalog-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "dsh_peer", Value: "peer-1", Path: "/"})
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if r.URL.Path == "/api/remote.mux" {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var req struct {
				Type     string `json:"type"`
				StreamID string `json:"streamId"`
				Endpoint string `json:"endpoint"`
				Payload  struct {
					Args struct {
						Request struct {
							Address struct {
								SessionID string `json:"sessionId"`
							} `json:"address"`
						} `json:"request"`
					} `json:"args"`
				} `json:"payload"`
			}
			if conn.ReadJSON(&req) != nil {
				return
			}
			if req.Type != "open" {
				continue
			}
			switch req.Endpoint {
			case "$events":
				_ = conn.WriteJSON(map[string]any{"type": "item", "streamId": req.StreamID, "value": map[string]any{"type": "ready", "clientId": "peer-1"}})
			case "workspace/follow":
				f.mu.Lock()
				archivedIDs := make([]string, 0, len(f.archived))
				for sid := range f.archived {
					archivedIDs = append(archivedIDs, sid)
				}
				f.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "item", "streamId": req.StreamID, "value": map[string]any{
					"type":  "baseline",
					"value": map[string]any{"archivedSessionIds": archivedIDs},
				}})
			case "session/follow":
				sid := req.Payload.Args.Request.Address.SessionID
				f.mu.Lock()
				f.followCalls++
				records := f.history[sid]
				f.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "item", "streamId": req.StreamID, "value": map[string]any{
					"type":    "snapshot",
					"cursor":  0,
					"records": records,
					"hasMore": false,
				}})
			}
		}
	}
	var req struct {
		RPCID   string `json:"rpcId"`
		Method  string `json:"method"`
		Payload struct {
			Args map[string]json.RawMessage `json:"args"`
		} `json:"payload"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var request struct {
		SessionID string `json:"sessionId"`
		Address   struct {
			SessionID string `json:"sessionId"`
		} `json:"address"`
	}
	_ = json.Unmarshal(req.Payload.Args["request"], &request)
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	switch method {
	case "session/list":
		f.mu.Lock()
		items := []any{}
		for sid, active := range f.sessions {
			if active {
				items = append(items, map[string]any{"sessionId": sid, "cwd": f.cwd, "updatedAt": 1})
			}
		}
		f.mu.Unlock()
		writeServerValue(w, req.RPCID, map[string]any{"items": items})
	case "session/modelCatalog":
		writeServerValue(w, req.RPCID, map[string]any{
			"default": map[string]any{"provider": "deepseek", "model": "deepseek-chat"},
			"groups": []any{map[string]any{
				"id":   "deepseek",
				"name": "DeepSeek",
				"models": []any{
					map[string]any{"id": "deepseek-chat", "name": "DeepSeek Chat"},
				},
			}},
		})
	case "session/projections":
		writeServerValue(w, req.RPCID, map[string]any{
			"kind":    "sequenced",
			"asOfSeq": 2,
			"values":  map[string]any{},
		})
	case "session/page":
		sid := request.Address.SessionID
		f.mu.Lock()
		records := f.history[sid]
		f.mu.Unlock()
		writeServerValue(w, req.RPCID, map[string]any{
			"records": records,
			"hasMore": false,
		})
	case "workspace/archiveSession":
		f.mu.Lock()
		f.archived[request.SessionID] = true
		f.mu.Unlock()
		writeServerValue(w, req.RPCID, map[string]any{"ok": true})
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func TestManaged_CatalogCapabilitiesWorkspaceAndDoctor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell wrapper test")
	}
	workDir := t.TempDir()
	captureDir := t.TempDir()
	dshHome := filepath.Join(t.TempDir(), "custom-dsh-home")
	patchPath := filepath.Join(t.TempDir(), "patch.json")
	if err := os.WriteFile(patchPath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	f := newManagedCatalogFixture(t, workDir)
	script := writeFakeDshLaunchScript(t, captureDir, f.server.URL, "catalog-token")

	rawAgent, err := New(map[string]any{
		"managed":              true,
		"cmd":                  script,
		"patch":                patchPath,
		"dsh_home":             dshHome,
		"work_dir":             workDir,
		"agent_preset":         "standard",
		"model":                "deepseek/deepseek-chat",
		"reasoning_effort":     "high",
		"mode":                 "yolo",
		"timeout_mins":         5,
		"startup_timeout_secs": 10,
		"env":                  map[string]any{"DEEPSEEK_API_KEY": "sk-cat"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a := rawAgent.(*Agent)
	defer func() { _ = a.Stop() }()

	if a.CLIBinaryName() != script {
		t.Fatalf("CLIBinaryName = %q, want %q", a.CLIBinaryName(), script)
	}
	if a.CompressCommand() != "/compact" {
		t.Fatalf("CompressCommand = %q, want /compact", a.CompressCommand())
	}

	wantSkillDir := filepath.Join(dshHome, "skills")
	var foundSkillDir bool
	for _, d := range a.SkillDirs() {
		if d == wantSkillDir {
			foundSkillDir = true
			break
		}
	}
	if !foundSkillDir {
		t.Fatalf("SkillDirs %v did not include %q", a.SkillDirs(), wantSkillDir)
	}

	docPass := a.DoctorChecks(context.Background())
	if len(docPass) != 2 || docPass[0].Status != core.DoctorPass || docPass[1].Status != core.DoctorPass {
		t.Fatalf("expected all DoctorChecks to pass, got %+v", docPass)
	}

	badMissingCmd, err := New(map[string]any{"managed": true, "cmd": "definitely-missing-dsh-bin-xyz", "work_dir": workDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = badMissingCmd.Stop() }()
	docFailCmd := badMissingCmd.(*Agent).DoctorChecks(context.Background())
	if len(docFailCmd) == 0 || docFailCmd[0].Status != core.DoctorFail {
		t.Fatalf("expected missing cmd DoctorFail, got %+v", docFailCmd)
	}

	badMissingPatch, err := New(map[string]any{"managed": true, "cmd": script, "patch": filepath.Join(workDir, "missing.json"), "work_dir": workDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = badMissingPatch.Stop() }()
	docFailPatch := badMissingPatch.(*Agent).DoctorChecks(context.Background())
	if len(docFailPatch) < 2 || docFailPatch[1].Status != core.DoctorFail {
		t.Fatalf("expected missing patch DoctorFail, got %+v", docFailPatch)
	}

	snap := a.WorkspaceAgentOptions()
	if snap["managed"] != true {
		t.Fatalf("WorkspaceAgentOptions missing managed=true: %v", snap)
	}
	if _, hasURL := snap["base_url"]; hasURL {
		t.Fatalf("WorkspaceAgentOptions must omit base_url in managed mode: %v", snap)
	}
	if _, hasTok := snap["token"]; hasTok {
		t.Fatalf("WorkspaceAgentOptions must omit token in managed mode: %v", snap)
	}
	snap["work_dir"] = t.TempDir()
	cloned, err := New(snap)
	if err != nil {
		t.Fatalf("New(WorkspaceAgentOptions) failed: %v", err)
	}
	_ = cloned.Stop()

	ctx := context.Background()
	models := a.AvailableModels(ctx)
	if len(models) != 1 || models[0].Name != "deepseek/deepseek-chat" {
		t.Fatalf("AvailableModels = %+v", models)
	}
	sessions, err := a.ListSessions(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].ID != "sess-1" {
		t.Fatalf("ListSessions = %+v, %v", sessions, err)
	}
	if !a.ValidateSessionID(ctx, "sess-1", "") {
		t.Fatal("ValidateSessionID(sess-1) = false, want true")
	}
	hist, err := a.GetSessionHistory(ctx, "sess-1", 10)
	if err != nil || len(hist) != 2 || hist[0].Content != "hello dsh" || hist[1].Content != "hi back" {
		t.Fatalf("GetSessionHistory = %+v, %v", hist, err)
	}
	f.mu.Lock()
	followCalls := f.followCalls
	f.mu.Unlock()
	if followCalls != 0 {
		t.Fatalf("GetSessionHistory unexpectedly called session/follow %d times", followCalls)
	}
	if err := a.DeleteSession(ctx, "sess-1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if a.ValidateSessionID(ctx, "sess-1", "") {
		t.Fatal("deleted session still valid")
	}
}

func TestToolResultV4_MetadataAndStatus(t *testing.T) {
	m := newMockDshServer()
	agent := newTestAgent(t, m, t.TempDir())

	s, err := agent.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	ds := s.(*dshSession)
	id := ds.sessionID

	if err := ds.Send("tools", "msg-1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	m.broadcast("rpc-1", frameEvent(id, evTurnStart(1)))
	m.broadcast("rpc-2", frameEvent(id, ev("assistant/chunk", map[string]any{
		"turn": 1, "step": 1,
		"chunk": map[string]any{
			"type": "tool-call-delta", "index": 0, "id": "call-1",
			"name": "bash", "argumentsDelta": `{"cmd":"ls"}`,
		},
	})))
	m.broadcast("rpc-3", frameEvent(id, evToolCall(1, 1, "call-1", "bash", `{"cmd":"ls"}`)))
	m.broadcast("rpc-4", frameEvent(id, evToolResult(1, 1, "call-1", false, "ok")))
	m.broadcast("rpc-5", frameEvent(id, evToolCall(1, 2, "call-2", "read", `{}`)))
	m.broadcast("rpc-6", frameEvent(id, evToolResult(1, 2, "call-2", false, "data")))
	m.broadcast("rpc-7", frameEvent(id, evToolCall(1, 3, "call-v4", "read", `{}`)))
	m.broadcast("rpc-8", frameEvent(id, ev("tool/result", map[string]any{
		"turn": 1,
		"step": 3,
		"message": map[string]any{
			"role":       "tool",
			"toolCallId": "call-v4",
			"source":     map[string]any{"kind": "tool", "callId": "call-v4"},
			"isError":    true,
			"content":    []map[string]any{{"type": "text", "text": "v4 err"}},
		},
	})))
	m.broadcast("rpc-9", frameEvent(id, evTurnEnd(1, "completed")))

	events := drainEvents(t, ds, 5*time.Second)

	var uses []core.Event
	var results []core.Event
	for _, e := range events {
		switch e.Type {
		case core.EventToolUse:
			uses = append(uses, e)
		case core.EventToolResult:
			results = append(results, e)
		}
	}
	if len(uses) != 3 || len(results) != 3 {
		t.Fatalf("expected 3 tool uses and 3 tool results, got uses=%d results=%d", len(uses), len(results))
	}
	if uses[0].Metadata["tool_use_id"] != "call-1" || uses[1].Metadata["tool_use_id"] != "call-2" || uses[2].Metadata["tool_use_id"] != "call-v4" {
		t.Fatalf("unexpected tool_use_id metadata on uses: %v, %v, %v", uses[0].Metadata, uses[1].Metadata, uses[2].Metadata)
	}
	if results[0].Metadata["tool_use_id"] != "call-1" || results[0].ToolResult != "ok" || results[0].Content != "ok" {
		t.Fatalf("unexpected first result event: %+v", results[0])
	}
	if results[1].Metadata["tool_use_id"] != "call-2" || results[1].ToolResult != "data" || results[1].Content != "data" {
		t.Fatalf("unexpected second result event: %+v", results[1])
	}
	if results[2].Metadata["tool_use_id"] != "call-v4" || results[2].ToolName != "read" || results[2].ToolStatus != "failed" || results[2].ToolResult != "v4 err" || results[2].Content != "v4 err" {
		t.Fatalf("unexpected V4 result event: %+v", results[2])
	}
}

func TestSession_MultiStepUsageAccumulatesWithoutDoubleCount(t *testing.T) {
	m := newMockDshServer()
	agent := newTestAgent(t, m, t.TempDir())

	s, err := agent.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	ds := s.(*dshSession)
	id := ds.sessionID

	if err := ds.Send("multi-step", "msg-1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	m.broadcast("rpc-1", frameEvent(id, evTurnStart(1)))
	m.broadcast("rpc-2", frameEvent(id, ev("step/start", map[string]any{"turn": 1, "step": 1})))
	m.broadcast("rpc-3", frameEvent(id, ev("assistant/chunk", map[string]any{
		"turn": 1, "step": 1,
		"chunk": map[string]any{
			"type": "usage",
			"usage": map[string]any{
				"inputTokens": 100, "outputTokens": 20, "cacheReadTokens": 500, "cacheWriteTokens": 10,
			},
		},
	})))
	m.broadcast("rpc-4", frameEvent(id, ev("assistant/message", map[string]any{
		"turn": 1, "step": 1,
		"usage": map[string]any{
			"inputTokens": 100, "outputTokens": 20, "cacheReadTokens": 500, "cacheWriteTokens": 10,
		},
	})))
	m.broadcast("rpc-5", frameEvent(id, ev("step/start", map[string]any{"turn": 1, "step": 2})))
	m.broadcast("rpc-6", frameEvent(id, ev("assistant/chunk", map[string]any{
		"turn": 1, "step": 2,
		"chunk": map[string]any{
			"type": "usage",
			"usage": map[string]any{
				"inputTokens": 50, "outputTokens": 15, "cacheReadTokens": 200, "cacheWriteTokens": 5,
			},
		},
	})))
	m.broadcast("rpc-7", frameEvent(id, ev("assistant/message", map[string]any{
		"turn": 1, "step": 2,
		"usage": map[string]any{
			"inputTokens": 50, "outputTokens": 15, "cacheReadTokens": 200, "cacheWriteTokens": 5,
		},
	})))
	m.broadcast("rpc-8", frameEvent(id, ev("step/start", map[string]any{"turn": 1, "step": 3})))
	m.broadcast("rpc-9", frameEvent(id, ev("assistant/chunk", map[string]any{
		"turn": 1, "step": 3,
		"chunk": map[string]any{
			"type": "usage",
			"usage": map[string]any{
				"inputTokens": 25, "outputTokens": 7, "cacheReadTokens": 100, "cacheWriteTokens": 2,
			},
		},
	})))
	m.broadcast("rpc-10", frameEvent(id, evTurnEnd(1, "completed")))

	events := drainEvents(t, ds, 5*time.Second)
	var result *core.Event
	for i := range events {
		if events[i].Type == core.EventResult {
			result = &events[i]
		}
	}
	if result == nil {
		t.Fatal("missing EventResult")
	}
	if result.InputTokens != 175 || result.OutputTokens != 42 ||
		result.CacheReadInputTokens != 800 || result.CacheCreationInputTokens != 17 {
		t.Fatalf("unexpected multi-step usage: %+v", *result)
	}
}

func TestManaged_ShellEnvBridgeRestoresAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell env bridge test")
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash not found: %v", err)
	}

	f := newRemoteFixture(t)
	dir := t.TempDir()
	captureDir := filepath.Join(dir, "capture")
	if err := os.MkdirAll(captureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(dir, "fake-dsh")
	body := fmt.Sprintf(`#!/bin/sh
set -eu
seq_file="%s/.seq"
seq=0
if [ -f "$seq_file" ]; then
  seq=$(cat "$seq_file")
fi
seq=$((seq + 1))
echo "$seq" > "$seq_file"
env -0 > "%s/run-$seq.env0"
printf 'Listening on %s/?token=%s\n'
while true; do
  sleep 1
done
`, captureDir, captureDir, f.server.URL, "fixture-token")
	if err := os.WriteFile(fakeBin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	prevHook := filepath.Join(dir, "prev-bash-env.sh")
	if err := os.WriteFile(prevHook, []byte("export PREV_BASH_HOOK=from-prev\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ORBITAL_AGENT_TOKEN", "agt_secret_value")
	t.Setenv("ORBITAL_DSH_API_KEY", "sk_dsh_never_leak")
	t.Setenv("BASH_ENV", prevHook)

	rawAgent, err := New(map[string]any{
		"managed":               true,
		"cmd":                   fakeBin,
		"work_dir":              dir,
		"shell_env_passthrough": []string{"ORBITAL_AGENT_TOKEN"},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := rawAgent.(*Agent)
	defer func() { _ = a.Stop() }()

	if opts := a.WorkspaceAgentOptions(); !reflect.DeepEqual(opts["shell_env_passthrough"], []string{"ORBITAL_AGENT_TOKEN"}) {
		t.Fatalf("WorkspaceAgentOptions shell_env_passthrough = %v", opts["shell_env_passthrough"])
	}

	a.SetSessionEnv([]string{"CC_SESSION_KEY=oc_123:topic:456"})
	s, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	ds := s.(*dshSession)
	bridgePath := ds.server.envBridgePath
	if bridgePath == "" {
		t.Fatal("expected envBridgePath to be created")
	}
	info, err := os.Stat(bridgePath)
	if err != nil {
		t.Fatalf("stat bridgePath: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("bridge file mode = %o, want 0600", mode)
	}

	envBytes, err := os.ReadFile(filepath.Join(captureDir, "run-1.env0"))
	if err != nil {
		t.Fatal(err)
	}
	var scrubbedEnv []string
	var sawBashEnv string
	for _, line := range strings.Split(string(envBytes), "\x00") {
		k, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if k == "BASH_ENV" {
			sawBashEnv = line
		}
		if scrubbedEnvPattern.MatchString(k) {
			continue
		}
		scrubbedEnv = append(scrubbedEnv, line)
	}
	if sawBashEnv != "BASH_ENV="+bridgePath {
		t.Fatalf("child BASH_ENV = %q, want %q", sawBashEnv, "BASH_ENV="+bridgePath)
	}

	cmd := exec.Command(bashPath, "-c", `printf '%s|%s|%s|%s|%s' "$CC_SESSION_KEY" "$ORBITAL_AGENT_TOKEN" "${ORBITAL_DSH_API_KEY:-missing}" "${BASH_ENV:-unset}" "$PREV_BASH_HOOK"`)
	cmd.Env = scrubbedEnv
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash -c restore check failed: %v", err)
	}
	wantOut := fmt.Sprintf("oc_123:topic:456|agt_secret_value|missing|%s|from-prev", prevHook)
	if string(out) != wantOut {
		t.Fatalf("restored env = %q, want %q", string(out), wantOut)
	}

	overrideCmd := exec.Command(bashPath, "-c", `printf '%s' "$ORBITAL_AGENT_TOKEN"`)
	overrideCmd.Env = append(append([]string(nil), scrubbedEnv...), "ORBITAL_AGENT_TOKEN=explicit-override")
	overrideOut, err := overrideCmd.Output()
	if err != nil {
		t.Fatalf("bash -c override check failed: %v", err)
	}
	if string(overrideOut) != "explicit-override" {
		t.Fatalf("override env = %q, want explicit-override", string(overrideOut))
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close session: %v", err)
	}
	if _, err := os.Stat(bridgePath); !os.IsNotExist(err) {
		t.Fatalf("expected bridge file %s removed on Close, got err=%v", bridgePath, err)
	}

	t.Setenv("BASH_ENV", "")
	s2, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession without prior BASH_ENV: %v", err)
	}
	bridge2 := s2.(*dshSession).server.envBridgePath
	t.Cleanup(func() { _ = s2.Close() })
	unsetCmd := exec.Command(bashPath, "-c", `printf '%s|%s' "$ORBITAL_AGENT_TOKEN" "${BASH_ENV-unset}"`)
	unsetCmd.Env = append([]string(nil), func() []string {
		var clean []string
		for _, entry := range scrubbedEnv {
			if !strings.HasPrefix(entry, "BASH_ENV=") {
				clean = append(clean, entry)
			}
		}
		return append(clean, "BASH_ENV="+bridge2)
	}()...)
	unsetOut, err := unsetCmd.Output()
	if err != nil {
		t.Fatalf("bash -c unset BASH_ENV check failed: %v", err)
	}
	if string(unsetOut) != "agt_secret_value|unset" {
		t.Fatalf("unset BASH_ENV output = %q, want agt_secret_value|unset", string(unsetOut))
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("Close s2: %v", err)
	}
	if _, err := os.Stat(bridge2); !os.IsNotExist(err) {
		t.Fatalf("expected bridge2 %s removed on Close, got err=%v", bridge2, err)
	}
}

func TestStartManagedServer_LeaderExitsWithOrphanedPipeChildDoesNotHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process group pipe test")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "orphan.pid")
	fakeBin := filepath.Join(dir, "fake-dsh")
	body := fmt.Sprintf(`#!/bin/sh
set -eu
sleep 30 &
echo $! > %q
echo "leader fatal boot error"
exit 1
`, pidFile)
	if err := os.WriteFile(fakeBin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	srv, err := startManagedServer(context.Background(), managedConfig{
		enabled:        true,
		cmd:            fakeBin,
		startupTimeout: 15 * time.Second,
	}, dir, []string{"CC_SESSION_KEY=oc_1:topic:2"})
	elapsed := time.Since(start)
	if err == nil {
		_ = srv.stop()
		t.Fatal("expected startManagedServer to fail when leader exits before launch URL")
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("startManagedServer took %v with open pipe child (expected quick bounded exit)", elapsed)
	}
	if !strings.Contains(err.Error(), "leader fatal boot error") {
		t.Fatalf("expected stderr/stdout tail in error, got: %v", err)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read orphan pid file: %v", err)
	}
	var childPID int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &childPID); err != nil {
		t.Fatalf("parse child pid %q: %v", string(pidBytes), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && processAlive(childPID) {
		time.Sleep(25 * time.Millisecond)
	}
	if processAlive(childPID) {
		t.Fatalf("child pid %d still alive after startManagedServer early exit", childPID)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "dsh-env-") {
			t.Fatalf("leftover env bridge file %s after early exit", entry.Name())
		}
	}
}

func TestManagedServer_StopKillsProcessGroupAfterLeaderExited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process group cleanup test")
	}
	f := newRemoteFixture(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "bg.pid")
	exitTrigger := filepath.Join(dir, "exit-leader")
	fakeBin := filepath.Join(dir, "fake-dsh")
	body := fmt.Sprintf(`#!/bin/sh
set -eu
sleep 30 >/dev/null 2>&1 &
echo $! > %q
printf 'Listening on %s/?token=%s\n'
while [ ! -f %q ]; do sleep 0.02; done
exit 0
`, pidFile, f.server.URL, "fixture-token", exitTrigger)
	if err := os.WriteFile(fakeBin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, err := startManagedServer(context.Background(), managedConfig{
		enabled:        true,
		cmd:            fakeBin,
		startupTimeout: 10 * time.Second,
	}, dir, nil)
	if err != nil {
		t.Fatalf("startManagedServer: %v", err)
	}
	if err := os.WriteFile(exitTrigger, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-srv.waitDone
	if !srv.exited() {
		t.Fatal("expected leader exited")
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read bg pid file: %v", err)
	}
	var childPID int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &childPID); err != nil {
		t.Fatalf("parse bg pid %q: %v", string(pidBytes), err)
	}
	if !processAlive(childPID) {
		t.Fatalf("expected child pid %d alive after leader exit before stop", childPID)
	}

	if err := srv.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && processAlive(childPID) {
		time.Sleep(25 * time.Millisecond)
	}
	if processAlive(childPID) {
		t.Fatalf("child pid %d survived srv.stop() after leader exit", childPID)
	}
}
