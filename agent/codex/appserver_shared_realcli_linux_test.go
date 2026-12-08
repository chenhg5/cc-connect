//go:build linux

package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// sharedFixtureModel is a local Responses endpoint: the first request of a
// turn runs one shell command, the second answers with its output and the
// number of user turns the model saw (history survives a resume).
func sharedFixtureModel(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Input []map[string]any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		turns, lastUser, output := 0, -1, ""
		for i, item := range body.Input {
			if item["type"] == "message" && item["role"] == "user" && strings.Contains(fmt.Sprint(item["content"]), "turn:") {
				turns++
				lastUser = i
			}
		}
		for _, item := range body.Input[lastUser+1:] {
			if item["type"] == "function_call_output" {
				output = fmt.Sprint(item["output"])
			}
		}
		id := fmt.Sprintf("%p-%d", r, time.Now().UnixNano())
		var item map[string]any
		if output == "" {
			args, _ := json.Marshal(map[string]any{"cmd": "printf 'CWD=%s KEY=%s' \"$PWD\" \"$CC_SESSION_KEY\""})
			item = map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": "call_" + id, "name": "exec_command", "arguments": string(args)}
		} else {
			marker := strings.LastIndex(output, "CWD=")
			if marker >= 0 {
				output = output[marker:]
			}
			text := fmt.Sprintf("%s turns=%d", strings.TrimSpace(output), turns)
			item = map[string]any{"id": "msg_" + id, "type": "message", "role": "assistant", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp-" + id}},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": map[string]any{"id": "resp-" + id, "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 10, "output_tokens": 1, "total_tokens": 11}}},
		} {
			b, _ := json.Marshal(event)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], b)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func sharedFixtureAgent(t *testing.T, cli string, shared bool, model *httptest.Server) (*Agent, string) {
	t.Helper()
	home := t.TempDir()
	config := fmt.Sprintf("model = \"gpt-5.4\"\nmodel_provider = \"fixture\"\n[model_providers.fixture]\nname = \"fixture\"\nbase_url = %q\nwire_api = \"responses\"\n", model.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(home, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(map[string]any{
		"cmd": cli, "backend": "app_server", "mode": "yolo", "work_dir": workDir,
		"codex_home": home, "codex_shared_app_server": shared,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.(*Agent), workDir
}

// runFixtureTurn sends one turn and returns the final text.
func runFixtureTurn(ctx context.Context, s core.AgentSession, prompt string) (string, error) {
	if err := s.Send(prompt, "", nil, nil); err != nil {
		return "", err
	}
	var text []string
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return "", fmt.Errorf("events closed")
			}
			switch ev.Type {
			case core.EventText:
				text = append(text, ev.Content)
			case core.EventResult:
				return strings.Join(text, ""), nil
			case core.EventError:
				return "", fmt.Errorf("turn failed: %v", ev.Error)
			case core.EventPermissionRequest:
				_ = s.RespondPermission(ev.RequestID, core.PermissionResult{Behavior: "allow"})
			}
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// startFixtureSession opens a session the way the engine does: session env
// is set on the agent right before StartSession.
var fixtureStartMu sync.Mutex

func startFixtureSession(ctx context.Context, a *Agent, key, resumeID string) (core.AgentSession, error) {
	fixtureStartMu.Lock()
	a.SetSessionEnv([]string{"CC_SESSION_KEY=" + key, "CC_PROJECT=fixture"})
	defer fixtureStartMu.Unlock()
	return a.StartSession(ctx, resumeID)
}

func TestSharedAppServerRealCLI(t *testing.T) {
	cli := os.Getenv("CODEX_SHARED_TEST_CLI")
	if cli == "" {
		t.Skip("set CODEX_SHARED_TEST_CLI to test the installed Codex app-server")
	}
	model := sharedFixtureModel(t)
	a, workDir := sharedFixtureAgent(t, cli, true, model)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	sessions := map[string]core.AgentSession{}
	threads := map[string]string{}
	pid := 0
	for _, key := range []string{"key-a", "key-b", "key-c"} {
		s, err := startFixtureSession(ctx, a, key, "")
		if err != nil {
			t.Fatal(err)
		}
		shared, ok := s.(core.SharedHarnessSession)
		if !ok {
			t.Fatalf("shared session does not implement SharedHarnessSession: %T", s)
		}
		if pid == 0 {
			pid = shared.SharedHarnessPID()
		} else if shared.SharedHarnessPID() != pid {
			t.Fatalf("%s runs on pid %d, want shared %d", key, shared.SharedHarnessPID(), pid)
		}
		sessions[key], threads[key] = s, s.CurrentSessionID()
	}
	var wg sync.WaitGroup
	for key, s := range sessions {
		wg.Add(1)
		go func(key string, s core.AgentSession) {
			defer wg.Done()
			text, err := runFixtureTurn(ctx, s, "turn:1 "+key)
			want := fmt.Sprintf("CWD=%s KEY=%s turns=1", workDir, key)
			if err != nil || text != want {
				t.Errorf("%s: %q, %v; want %q", key, text, err, want)
			}
		}(key, s)
	}
	wg.Wait()
	for _, s := range sessions {
		_ = s.Close()
	}
	waitFor(t, "shared process exit", func() bool { return !processAlive(pid) })

	// Resume: same threads, history intact, env still per session.
	for key, thread := range threads {
		s, err := startFixtureSession(ctx, a, key, thread)
		if err != nil {
			t.Fatal(err)
		}
		text, err := runFixtureTurn(ctx, s, "turn:2 "+key)
		want := fmt.Sprintf("CWD=%s KEY=%s turns=2", workDir, key)
		if err != nil || text != want || s.CurrentSessionID() != thread {
			t.Fatalf("resumed %s: %q, %v (thread %s); want %q on %s", key, text, err, s.CurrentSessionID(), want, thread)
		}
		_ = s.Close()
	}
}

type stressSample struct {
	Phase        string `json:"phase"`
	Pids         int    `json:"pids"`
	CodexProcs   int    `json:"codex_procs"`
	CgroupPids   int    `json:"cgroup_pids"`
	AnonBytes    uint64 `json:"anon_bytes"`
	KernelBytes  uint64 `json:"kernel_bytes"`
	RssAnonBytes uint64 `json:"rss_anon_bytes"`
}

type stressReport struct {
	Mode       string         `json:"mode"`
	Sessions   int            `json:"sessions"`
	Turn1OK    int            `json:"turn1_ok"`
	ResumeOK   int            `json:"resume_ok"`
	Failures   []string       `json:"failures"`
	Samples    []stressSample `json:"samples"`
	Leftover   int            `json:"leftover_procs"`
	Cgroup     string         `json:"cgroup"`
	ElapsedSec float64        `json:"elapsed_sec"`
}

// TestSharedAppServerStressRealCLI opens N sessions (shared or dedicated),
// runs a tool turn in each, measures, resumes all of them and measures again.
// Run it in its own cgroup (systemd-run --user --scope) to get anon/kernel.
func TestSharedAppServerStressRealCLI(t *testing.T) {
	cli := os.Getenv("CODEX_SHARED_TEST_CLI")
	n, _ := strconv.Atoi(os.Getenv("CODEX_SHARED_STRESS_N"))
	if cli == "" || n <= 0 {
		t.Skip("set CODEX_SHARED_TEST_CLI and CODEX_SHARED_STRESS_N")
	}
	mode := os.Getenv("CODEX_SHARED_STRESS_MODE")
	report := stressReport{Mode: mode, Sessions: n, Cgroup: selfCgroup()}
	started := time.Now()
	model := sharedFixtureModel(t)
	a, workDir := sharedFixtureAgent(t, cli, mode == "shared", model)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	var mu sync.Mutex
	fail := func(format string, args ...any) {
		mu.Lock()
		report.Failures = append(report.Failures, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	sessions := make([]core.AgentSession, n)
	threads := make([]string, n)
	runAll := func(turn int, resume bool) int {
		var ok int
		var wg sync.WaitGroup
		sem := make(chan struct{}, 16)
		for i := 0; i < n; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				key := fmt.Sprintf("stress-%03d", i)
				resumeID := ""
				if resume {
					resumeID = threads[i]
				}
				s, err := startFixtureSession(ctx, a, key, resumeID)
				if err != nil {
					fail("%s start: %v", key, err)
					return
				}
				sessions[i] = s
				if resume && s.CurrentSessionID() != threads[i] {
					fail("%s resumed thread %s, want %s", key, s.CurrentSessionID(), threads[i])
					return
				}
				threads[i] = s.CurrentSessionID()
				text, err := runFixtureTurn(ctx, s, fmt.Sprintf("turn:%d %s", turn, key))
				want := fmt.Sprintf("CWD=%s KEY=%s turns=%d", workDir, key, turn)
				if err != nil || text != want {
					fail("%s turn %d: %q, %v", key, turn, text, err)
					return
				}
				mu.Lock()
				ok++
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		return ok
	}
	closeAll := func() {
		var wg sync.WaitGroup
		for _, s := range sessions {
			if s == nil {
				continue
			}
			wg.Add(1)
			go func(s core.AgentSession) { defer wg.Done(); _ = s.Close() }(s)
		}
		wg.Wait()
	}

	report.Samples = append(report.Samples, stressMeasure("baseline"))
	report.Turn1OK = runAll(1, false)
	time.Sleep(5 * time.Second) // let turn helpers settle into the idle steady state
	report.Samples = append(report.Samples, stressMeasure("idle_after_turn1"))
	closeAll()
	report.Samples = append(report.Samples, stressMeasure("after_close"))
	report.ResumeOK = runAll(2, true)
	time.Sleep(5 * time.Second)
	report.Samples = append(report.Samples, stressMeasure("idle_after_resume"))
	closeAll()
	time.Sleep(2 * time.Second)
	final := stressMeasure("final")
	report.Samples = append(report.Samples, final)
	report.Leftover = final.CodexProcs
	report.ElapsedSec = time.Since(started).Seconds()

	raw, _ := json.MarshalIndent(report, "", "  ")
	if out := os.Getenv("CODEX_SHARED_STRESS_REPORT"); out != "" {
		_ = os.WriteFile(out, raw, 0o644)
	}
	t.Logf("%s", raw)
	if report.Turn1OK != n || report.ResumeOK != n || report.Leftover != 0 {
		t.Fatalf("stress %s: turn1 %d/%d resume %d/%d leftover %d", mode, report.Turn1OK, n, report.ResumeOK, n, report.Leftover)
	}
}

func selfCgroup() string {
	raw, _ := os.ReadFile("/proc/self/cgroup")
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "0::") {
			return filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(line, "0::"))
		}
	}
	return ""
}

func stressMeasure(phase string) stressSample {
	sample := stressSample{Phase: phase}
	procs, _ := listProcesses()
	children := map[int][]int{}
	for _, p := range procs {
		children[p.ppid] = append(children[p.ppid], p.pid)
	}
	queue := append([]int(nil), children[os.Getpid()]...)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		sample.Pids++
		if exe := processExe(pid); strings.HasPrefix(exe, "codex") {
			sample.CodexProcs++
		}
		sample.RssAnonBytes += statusKB(pid, "RssAnon:") * 1024
		queue = append(queue, children[pid]...)
	}
	if cg := selfCgroup(); cg != "" {
		if raw, err := os.ReadFile(filepath.Join(cg, "pids.current")); err == nil {
			sample.CgroupPids, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if f, err := os.Open(filepath.Join(cg, "memory.stat")); err == nil {
			scanner := bufio.NewScanner(f)
			for scanner.Scan() {
				fields := strings.Fields(scanner.Text())
				if len(fields) != 2 {
					continue
				}
				v, _ := strconv.ParseUint(fields[1], 10, 64)
				switch fields[0] {
				case "anon":
					sample.AnonBytes = v
				case "kernel":
					sample.KernelBytes = v
				}
			}
			_ = f.Close()
		}
	}
	return sample
}

func statusKB(pid int, key string) uint64 {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, key) {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				v, _ := strconv.ParseUint(fields[1], 10, 64)
				return v
			}
		}
	}
	return 0
}
