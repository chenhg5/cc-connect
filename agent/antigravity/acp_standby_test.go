//go:build unix

package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAgyACPStandbyHelperProcess(t *testing.T) {
	if os.Getenv("CC_AGY_STANDBY_FIXTURE") != "1" {
		return
	}
	for _, arg := range os.Args {
		if arg == "--version" {
			fmt.Println("1.5.30")
			os.Exit(0)
		}
	}
	logPath := os.Getenv("CC_AGY_STANDBY_LOG")
	record := func(v map[string]any) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		b, _ := json.Marshal(v)
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}

	encoder := json.NewEncoder(os.Stdout)
	var writeMu sync.Mutex
	write := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = encoder.Encode(v)
	}
	respond := func(id json.RawMessage, result any) {
		write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}

	supportsClose := os.Getenv("CC_AGY_SUPPORTS_CLOSE") == "1"
	burstNotifs := os.Getenv("CC_AGY_BURST_NOTIFS") == "1"
	stopBurst := make(chan struct{})
	defer close(stopBurst)
	var burstOnce sync.Once
	startBurst := func() {
		if !burstNotifs {
			return
		}
		burstOnce.Do(func() {
			go func() {
				for {
					select {
					case <-stopBurst:
						return
					default:
					}
					write(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params":  map[string]any{"update": map[string]any{"sessionUpdate": "heartbeat"}},
					})
					time.Sleep(100 * time.Microsecond)
				}
			}()
		})
	}
	nextSess := 0
	var activeSess string
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		cwd, _ := os.Getwd()
		record(map[string]any{
			"pid":     os.Getpid(),
			"method":  req.Method,
			"cwd":     cwd,
			"env_key": os.Getenv("CC_SESSION_KEY"),
			"gemini":  os.Getenv("AGY_GEMINI_DIR"),
		})
		switch req.Method {
		case "initialize":
			startBurst()
			caps := map[string]any{}
			if supportsClose {
				caps["sessionCapabilities"] = map[string]any{"close": map[string]any{}, "resume": map[string]any{}}
			}
			if os.Getenv("CC_AGY_ADVERTISE_TIER") == "1" {
				caps["_meta"] = map[string]any{"antigravity": map[string]any{"tier": true}}
			}
			respond(req.ID, map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": caps,
				"agentInfo":         map[string]any{"name": "Antigravity ACP Fixture", "version": "1.6.6"},
			})
		case "session/new":
			nextSess++
			activeSess = fmt.Sprintf("sess-%d-%d", os.Getpid(), nextSess)
			if supportsClose {
				if geminiDir := strings.TrimSpace(os.Getenv("AGY_GEMINI_DIR")); geminiDir != "" {
					_ = os.MkdirAll(filepath.Join(geminiDir, "antigravity-cli", "brain", activeSess, ".user_uploaded"), 0o755)
					_ = os.MkdirAll(filepath.Join(geminiDir, "antigravity-cli", "brain", activeSess, "scratch"), 0o755)
				}
			}
			result := map[string]any{"sessionId": activeSess}
			if os.Getenv("CC_AGY_WARM_POPULATED_MODELS") == "1" {
				result["models"] = map[string]any{
					"availableModels": []map[string]any{
						{"modelId": "gemini-pro-orchestrator-neon", "name": "Orchestrator (Neon)"},
					},
				}
			}
			respond(req.ID, result)
		case "session/resume":
			sid, _ := req.Params["sessionId"].(string)
			if sid == "" {
				sid = "resumed-session"
			}
			activeSess = sid
			respond(req.ID, map[string]any{"sessionId": activeSess})
		case "session/close":
			respond(req.ID, map[string]any{"closed": true})
			if burstNotifs {
				for i := 0; i < 32; i++ {
					write(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params":  map[string]any{"update": map[string]any{"sessionUpdate": "burst", "seq": i}},
					})
				}
			}
		case "session/set_model", "session/set_config_option", "session/set_mode":
			respond(req.ID, map[string]any{})
		case "session/prompt":
			sid, _ := req.Params["sessionId"].(string)
			if sid == "" {
				sid = activeSess
			}
			text := ""
			if prompts, ok := req.Params["prompt"].([]any); ok && len(prompts) > 0 {
				if blk, ok := prompts[0].(map[string]any); ok {
					text, _ = blk["text"].(string)
				}
			}
			replyText := fmt.Sprintf("pid=%d cwd=%s env=%s gemini=%s prompt=%s", os.Getpid(), cwd, os.Getenv("CC_SESSION_KEY"), os.Getenv("AGY_GEMINI_DIR"), text)
			write(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": sid,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": replyText},
					},
				},
			})
			respond(req.ID, map[string]any{
				"stopReason": "end_turn",
				"usage":      map[string]any{"inputTokens": 10, "outputTokens": 5},
			})
			if text == "__idle_eof_after_reply__" {
				write(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "idle-claimed-tool",
							"name":          "run_command",
						},
					},
				})
				write(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "idle before eof"},
						},
					},
				})
				os.Exit(0)
			}
		default:
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "not implemented"}})
		}
	}
	os.Exit(0)
}

func waitStandbyCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func pidAliveStandbyTest(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func runStandbyTurnText(t *testing.T, s core.AgentSession, prompt string) string {
	t.Helper()
	if err := s.Send(prompt, "", nil, nil); err != nil {
		t.Fatalf("Send(%q): %v", prompt, err)
	}
	var out strings.Builder
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventText:
				out.WriteString(ev.Content)
			case core.EventError:
				t.Fatalf("turn error: %v", ev.Error)
			case core.EventResult:
				return out.String()
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn result for %q", prompt)
		}
	}
}

func readStandbyLog(t *testing.T, logPath string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func newStandbyFixtureAgent(t *testing.T, workDir, logPath string, extraEnv map[string]string, optsExtra map[string]any) *Agent {
	t.Helper()
	envMap := map[string]string{
		"CC_AGY_STANDBY_FIXTURE": "1",
		"CC_AGY_STANDBY_LOG":     logPath,
		"GORACE":                 "atexit_sleep_ms=0",
	}
	for k, v := range extraEnv {
		envMap[k] = v
	}
	opts := map[string]any{
		"cmd":              append([]string{os.Args[0]}, "-test.run=^TestAgyACPStandbyHelperProcess$", "--"),
		"work_dir":         workDir,
		"mode":             "yolo",
		"agy_warm_standby": true,
		"env":              envMap,
	}
	for k, v := range optsExtra {
		opts[k] = v
	}
	aAny, err := New(opts)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	ag := aAny.(*Agent)
	t.Cleanup(func() { _ = ag.Stop() })
	return ag
}

func TestAgyACPStandby_MatchingSpecHitSkipsInitialize(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	ag := newStandbyFixtureAgent(t, dir, logPath, nil, nil)
	ag.SetSessionEnv([]string{"CC_SESSION_KEY=topic-same"})

	s1, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	out1 := runStandbyTurnText(t, s1, "hello-1")
	if !strings.Contains(out1, "env=topic-same") {
		t.Fatalf("s1 reply = %q", out1)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	waitStandbyCond(t, "standby process ready", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	stReady := ag.WarmStandbyStats()
	standbyPID := stReady.StandbyPID
	if !stReady.Enabled || standbyPID <= 0 || !strings.HasPrefix(stReady.PoolKey, "agy-standby:") {
		t.Fatalf("unexpected standby stats: %+v", stReady)
	}

	s2, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()

	out2 := runStandbyTurnText(t, s2, "hello-2")
	if !strings.Contains(out2, fmt.Sprintf("pid=%d", standbyPID)) {
		t.Fatalf("expected claimed standby pid=%d, got reply %q", standbyPID, out2)
	}
	stAfter := ag.WarmStandbyStats()
	if stAfter.Hits != 1 || stAfter.StandbyProcesses != 0 {
		t.Fatalf("stats after claim = %+v, want Hits=1 StandbyProcesses=0", stAfter)
	}

	initCount := 0
	promptCount := 0
	for _, entry := range readStandbyLog(t, logPath) {
		pid, _ := entry["pid"].(float64)
		if int(pid) != standbyPID {
			continue
		}
		switch entry["method"] {
		case "initialize":
			initCount++
		case "session/prompt":
			promptCount++
		}
	}
	if initCount != 1 || promptCount != 1 {
		t.Fatalf("standby pid %d initCount=%d promptCount=%d, want 1 and 1", standbyPID, initCount, promptCount)
	}
}

func TestAgyACPStandby_ZeroCrossTalkOnDiffWorkDirOrEnv(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	gemA := filepath.Join(t.TempDir(), "gem-a")
	gemB := filepath.Join(t.TempDir(), "gem-b")
	logPath := filepath.Join(t.TempDir(), "acp.jsonl")

	ag := newStandbyFixtureAgent(t, dirA, logPath, nil, nil)
	ag.SetSessionEnv([]string{"CC_SESSION_KEY=topic-a", "AGY_GEMINI_DIR=" + gemA})

	sA, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = runStandbyTurnText(t, sA, "msg-a")
	_ = sA.Close()

	waitStandbyCond(t, "standby for topic-a", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	pidStandbyA := ag.WarmStandbyStats().StandbyPID

	ag.SetSessionEnv([]string{"CC_SESSION_KEY=topic-b", "AGY_GEMINI_DIR=" + gemA})
	sDiffKey, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	outDiffKey := runStandbyTurnText(t, sDiffKey, "msg-diff-key")
	if !strings.Contains(outDiffKey, "env=topic-b") || strings.Contains(outDiffKey, fmt.Sprintf("pid=%d", pidStandbyA)) {
		t.Fatalf("CC_SESSION_KEY cross-talk or unexpected reuse of pid %d: %q", pidStandbyA, outDiffKey)
	}
	_ = sDiffKey.Close()
	if ag.WarmStandbyStats().Misses < 2 {
		t.Fatalf("expected miss on different CC_SESSION_KEY, stats=%+v", ag.WarmStandbyStats())
	}

	waitStandbyCond(t, "standby for topic-b", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	pidStandbyB := ag.WarmStandbyStats().StandbyPID

	ag.SetSessionEnv([]string{"CC_SESSION_KEY=topic-b", "AGY_GEMINI_DIR=" + gemB})
	sDiffGem, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	outDiffGem := runStandbyTurnText(t, sDiffGem, "msg-diff-gem")
	if !strings.Contains(outDiffGem, "gemini="+gemB) || strings.Contains(outDiffGem, fmt.Sprintf("pid=%d", pidStandbyB)) {
		t.Fatalf("AGY_GEMINI_DIR cross-talk or unexpected reuse of pid %d: %q", pidStandbyB, outDiffGem)
	}
	_ = sDiffGem.Close()

	ag.SetWorkDir(dirB)
	waitStandbyCond(t, "standby ready before dirB check", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	pidStandbyBeforeDir := ag.WarmStandbyStats().StandbyPID
	sDiffDir, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	outDiffDir := runStandbyTurnText(t, sDiffDir, "msg-diff-dir")
	if !strings.Contains(outDiffDir, "cwd="+dirB) || strings.Contains(outDiffDir, fmt.Sprintf("pid=%d", pidStandbyBeforeDir)) {
		t.Fatalf("cwd cross-talk or unexpected reuse of pid %d: %q", pidStandbyBeforeDir, outDiffDir)
	}
	_ = sDiffDir.Close()
}

func TestAgyACPStandby_MaxOneAndTTLExpiryToZero(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	ag := newStandbyFixtureAgent(t, dir, logPath, nil, nil)
	ag.standby.ttl = 180 * time.Millisecond

	for i := 0; i < 10; i++ {
		ag.SetSessionEnv([]string{fmt.Sprintf("CC_SESSION_KEY=topic-%d", i)})
		s, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatalf("topic %d StartSession: %v", i, err)
		}
		_ = runStandbyTurnText(t, s, "hi")
		_ = s.Close()
		if st := ag.WarmStandbyStats(); st.StandbyProcesses > 1 {
			t.Fatalf("topic %d exceeded max-1 standby: %+v", i, st)
		}
	}

	waitStandbyCond(t, "final standby ready", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	finalPID := ag.WarmStandbyStats().StandbyPID

	waitStandbyCond(t, "standby TTL expiry to 0", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 0
	})
	waitStandbyCond(t, "expired standby pid exit", func() bool {
		return !pidAliveStandbyTest(finalPID)
	})
}

func TestAgyACPStandby_DrainAndStopCleansUpProcesses(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	ag := newStandbyFixtureAgent(t, dir, logPath, nil, nil)
	ag.SetSessionEnv([]string{"CC_SESSION_KEY=drain-1"})

	s, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = runStandbyTurnText(t, s, "hi")
	_ = s.Close()

	waitStandbyCond(t, "standby ready for drain", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	pid1 := ag.WarmStandbyStats().StandbyPID
	ag.DrainWarmStandby()
	if st := ag.WarmStandbyStats(); st.StandbyProcesses != 0 {
		t.Fatalf("after DrainWarmStandby: %+v", st)
	}
	waitStandbyCond(t, "drained standby exit", func() bool {
		return !pidAliveStandbyTest(pid1)
	})

	ag.SetSessionEnv([]string{"CC_SESSION_KEY=stop-1"})
	s2, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = runStandbyTurnText(t, s2, "hi")
	_ = s2.Close()

	waitStandbyCond(t, "standby ready before Stop", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	pid2 := ag.WarmStandbyStats().StandbyPID
	if err := ag.Stop(); err != nil {
		t.Fatal(err)
	}
	if st := ag.WarmStandbyStats(); st.StandbyProcesses != 0 {
		t.Fatalf("after Agent.Stop: %+v", st)
	}
	waitStandbyCond(t, "stopped standby exit", func() bool {
		return !pidAliveStandbyTest(pid2)
	})
}

func TestAgyACPStandby_ConditionalClosePrewarmAndSafeBrainCleanup(t *testing.T) {
	dir := t.TempDir()
	gemDir := filepath.Join(t.TempDir(), "gemini")
	logPath := filepath.Join(dir, "acp.jsonl")
	ag := newStandbyFixtureAgent(t, dir, logPath, map[string]string{
		"CC_AGY_SUPPORTS_CLOSE": "1",
		"AGY_GEMINI_DIR":        gemDir,
	}, nil)
	ag.SetSessionEnv([]string{"CC_SESSION_KEY=close-capable"})

	s1, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = runStandbyTurnText(t, s1, "hi")
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	waitStandbyCond(t, "supportsClose standby ready", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})
	standbyPID := ag.WarmStandbyStats().StandbyPID

	var methods []string
	for _, entry := range readStandbyLog(t, logPath) {
		pid, _ := entry["pid"].(float64)
		if int(pid) == standbyPID {
			m, _ := entry["method"].(string)
			methods = append(methods, m)
		}
	}
	gotMethods := strings.Join(methods, ",")
	if gotMethods != "initialize,session/new,session/close" {
		t.Fatalf("supportsClose warmup methods = %q, want initialize,session/new,session/close", gotMethods)
	}

	brainRoot := filepath.Join(gemDir, "antigravity-cli", "brain")
	if entries, err := os.ReadDir(brainRoot); err == nil {
		expectedWarmDir := fmt.Sprintf("sess-%d-1", standbyPID)
		for _, ent := range entries {
			if ent.Name() == expectedWarmDir {
				t.Fatalf("empty warmup brain dir %q was not cleaned up", expectedWarmDir)
			}
		}
	}

	nonEmptyID := "keep-real-session"
	nonEmptyFile := filepath.Join(brainRoot, nonEmptyID, "artifacts", "note.md")
	if err := os.MkdirAll(filepath.Dir(nonEmptyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nonEmptyFile, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupEmptyWarmupBrainDir(gemDir, nonEmptyID)
	cleanupEmptyWarmupBrainDir(gemDir, "../escape")
	if _, err := os.Stat(nonEmptyFile); err != nil {
		t.Fatalf("non-empty brain file should never be deleted: %v", err)
	}
}

func TestAgyACPStandbyWarmupRejectsEmptyModelCatalog(t *testing.T) {
	workDir := t.TempDir()
	logPath := filepath.Join(workDir, "acp.jsonl")
	extraEnv := []string{
		"CC_AGY_STANDBY_FIXTURE=1",
		"CC_AGY_STANDBY_LOG=" + logPath,
		"CC_AGY_SUPPORTS_CLOSE=1",
		"CC_AGY_ADVERTISE_TIER=1",
	}
	spec := buildAgyACPStandbySpec(
		os.Args[0],
		[]string{"-test.run=^TestAgyACPStandbyHelperProcess$", "--"},
		workDir,
		extraEnv,
	)
	pool := newAgyACPStandbyPool(time.Minute)
	t.Cleanup(pool.close)

	pool.scheduleWarm(spec)
	waitStandbyCond(t, "warmup completed", func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return len(pool.activeWarms) == 0 && pool.warmingCancel == nil
	})
	if slot := pool.claim(spec); slot != nil {
		slot.stop()
		t.Fatalf("poisoned standby with empty model catalog must not enter ready pool (pid=%d)", slot.pid())
	}
	var methods []string
	for _, entry := range readStandbyLog(t, logPath) {
		if m, _ := entry["method"].(string); m != "" {
			methods = append(methods, m)
		}
	}
	if got := strings.Join(methods, ","); got != "initialize,session/new,session/close" {
		t.Fatalf("warmup methods = %q, want initialize,session/new,session/close", got)
	}
}

func TestAgyACPStandbyWarmupAcceptsPopulatedModelCatalog(t *testing.T) {
	workDir := t.TempDir()
	logPath := filepath.Join(workDir, "acp.jsonl")
	extraEnv := []string{
		"CC_AGY_STANDBY_FIXTURE=1",
		"CC_AGY_STANDBY_LOG=" + logPath,
		"CC_AGY_SUPPORTS_CLOSE=1",
		"CC_AGY_ADVERTISE_TIER=1",
		"CC_AGY_WARM_POPULATED_MODELS=1",
	}
	spec := buildAgyACPStandbySpec(
		os.Args[0],
		[]string{"-test.run=^TestAgyACPStandbyHelperProcess$", "--"},
		workDir,
		extraEnv,
	)
	pool := newAgyACPStandbyPool(time.Minute)
	t.Cleanup(pool.close)

	pool.scheduleWarm(spec)
	waitStandbyCond(t, "populated warmup ready", func() bool {
		return pool.stats().StandbyProcesses == 1
	})
	slot := pool.claim(spec)
	if slot == nil {
		t.Fatal("expected populated warmup slot to be claimable")
	}
	defer slot.stop()
	if !slot.supportsAntigravityTier {
		t.Fatal("expected supportsAntigravityTier=true on warmed slot")
	}
}

func TestAgyACPStandby_OptionValidationAndTTLClamp(t *testing.T) {
	if _, err := parseWarmStandbyOption(map[string]any{"agy_warm_standby": "not-a-bool"}); err == nil {
		t.Fatal("expected error for invalid agy_warm_standby")
	}
	if got := parseWarmStandbyTTL(2); got != minAgyWarmStandbyTTL {
		t.Fatalf("min clamp ttl = %v, want %v", got, minAgyWarmStandbyTTL)
	}
	if got := parseWarmStandbyTTL(9999); got != maxAgyWarmStandbyTTL {
		t.Fatalf("max clamp ttl = %v, want %v", got, maxAgyWarmStandbyTTL)
	}
}

func TestAgyACPStandbySlot_WarmConcurrentStdoutBurstNoClosePanic(t *testing.T) {
	workDir := t.TempDir()
	spec := buildAgyACPStandbySpec(
		os.Args[0],
		[]string{"-test.run=^TestAgyACPStandbyHelperProcess$", "--"},
		workDir,
		[]string{
			"CC_AGY_STANDBY_FIXTURE=1",
			"CC_AGY_SUPPORTS_CLOSE=1",
			"CC_AGY_BURST_NOTIFS=1",
			"GORACE=atexit_sleep_ms=0",
		},
	)
	for iter := 0; iter < 5; iter++ {
		slot, err := newAgyACPStandbySlot(spec, nil)
		if err != nil {
			t.Fatalf("iter %d start: %v", iter, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = slot.warm(ctx)
		cancel()
		if err != nil {
			slot.stop()
			t.Fatalf("iter %d warm: %v", iter, err)
		}
		if _, ok := slot.attach(); !ok {
			slot.stop()
			t.Fatalf("iter %d attach failed after warm", iter)
		}
		slot.stop()
	}
}

func TestAgyACPStandbyPool_ConcurrentDrainAndScheduleWarm(t *testing.T) {
	pool := newAgyACPStandbyPool(time.Minute)
	spec := buildAgyACPStandbySpec(
		os.Args[0],
		[]string{"-test.run=^TestAgyACPStandbyHelperProcess$", "--"},
		t.TempDir(),
		[]string{
			"CC_AGY_STANDBY_FIXTURE=1",
			"CC_AGY_SUPPORTS_CLOSE=1",
			"GORACE=atexit_sleep_ms=0",
		},
	)

	// Pre-canceled context must exit runWarm cleanly without attempting exec.
	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	warmDone := make(chan struct{})
	pool.mu.Lock()
	pool.gen++
	gen := pool.gen
	pool.nextWarmID++
	warmID := pool.nextWarmID
	pool.activeWarms[warmID] = warmDone
	pool.warmingCancel = cancelFn
	pool.warmingSpecKey = spec.Key
	pool.mu.Unlock()
	badSpec := spec
	badSpec.Bin = "/nonexistent-acp-standby-binary-for-cancel-check"
	pool.runWarm(gen, warmID, warmDone, canceledCtx, cancelFn, badSpec)
	select {
	case <-warmDone:
	default:
		t.Fatal("expected pre-canceled runWarm to close warmDone immediately")
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 12; i++ {
				if (id+i)%2 == 0 {
					pool.scheduleWarm(spec)
				} else {
					pool.drain()
				}
				time.Sleep(2 * time.Millisecond)
			}
		}(g)
	}
	wg.Wait()
	pool.close()
}

func TestAgyACPStandby_DisabledByDefaultCreatesNoPool(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{name: "unset", extra: nil},
		{name: "false", extra: map[string]any{"agy_warm_standby": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "acp.jsonl")
			opts := map[string]any{
				"cmd":      append([]string{os.Args[0]}, "-test.run=^TestAgyACPStandbyHelperProcess$", "--"),
				"work_dir": dir,
				"mode":     "yolo",
				"env": map[string]string{
					"CC_AGY_STANDBY_FIXTURE": "1",
					"CC_AGY_STANDBY_LOG":     logPath,
					"GORACE":                 "atexit_sleep_ms=0",
				},
			}
			for k, v := range tc.extra {
				opts[k] = v
			}
			aAny, err := New(opts)
			if err != nil {
				t.Fatalf("New(): %v", err)
			}
			ag := aAny.(*Agent)
			defer func() { _ = ag.Stop() }()
			if ag.standby != nil {
				t.Fatal("expected standby pool to be nil when agy_warm_standby is disabled")
			}
			if st := ag.WarmStandbyStats(); st.Enabled || st.StandbyProcesses != 0 {
				t.Fatalf("unexpected standby stats when disabled: %+v", st)
			}

			s, err := ag.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			_ = runStandbyTurnText(t, s, "hello")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			if st := ag.WarmStandbyStats(); st.Enabled || st.StandbyProcesses != 0 {
				t.Fatalf("closing session spawned standby when disabled: %+v", st)
			}

			pids := map[int]struct{}{}
			for _, entry := range readStandbyLog(t, logPath) {
				if pid, ok := entry["pid"].(float64); ok {
					pids[int(pid)] = struct{}{}
				}
			}
			if len(pids) != 1 {
				t.Fatalf("expected exactly 1 ACP process (no standby), saw %d: %v", len(pids), pids)
			}
		})
	}
}

func TestAgyACPStandby_ClaimedSessionIdleWakeupAndTimeout(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	ag := newStandbyFixtureAgent(t, dir, logPath, nil, map[string]any{
		"timeout_mins": 7,
	})
	ag.SetSessionEnv([]string{"CC_SESSION_KEY=claimed-idle"})

	s1, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = runStandbyTurnText(t, s1, "warmup-1")
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	waitStandbyCond(t, "standby ready for claimed idle EOF test", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})

	s2, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if st := ag.WarmStandbyStats(); st.Hits != 1 {
		_ = s2.Close()
		t.Fatalf("expected standby hit 1, got %+v", st)
	}
	cs2 := s2.(*agyACPSession)
	if cs2.timeout != 7*time.Minute {
		_ = s2.Close()
		t.Fatalf("claimed session timeout = %v, want 7m", cs2.timeout)
	}
	if cs2.idleTools == nil || cs2.idleContextStop == nil {
		_ = s2.Close()
		t.Fatalf("claimed session missing idle wakeup init: idleTools=%v idleContextStop=%t", cs2.idleTools, cs2.idleContextStop != nil)
	}

	cs2.stateMu.Lock()
	cs2.idleFlushDelay = time.Hour
	cs2.stateMu.Unlock()
	_ = runStandbyTurnText(t, s2, "__idle_eof_after_reply__")

	event := nextAgyACPEventIncludingError(t, s2, core.EventError)
	if event.Error == nil || !strings.Contains(event.Error.Error(), "stream closed during idle wakeup") {
		_ = s2.Close()
		t.Fatalf("unexpected claimed idle EOF error: %+v", event)
	}
	res := nextAgyACPEvent(t, s2, core.EventResult)
	if !res.Done || res.Metadata["agy_usage_incomplete"] != true {
		_ = s2.Close()
		t.Fatalf("claimed idle EOF did not settle cleanly: %+v", res)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	cs2.stateMu.Lock()
	if cs2.idleActive || cs2.idleTimer != nil || len(cs2.idleTools) != 0 {
		cs2.stateMu.Unlock()
		t.Fatalf("claimed idle state survived Close: active=%t timer=%v tools=%v", cs2.idleActive, cs2.idleTimer, cs2.idleTools)
	}
	cs2.stateMu.Unlock()

	s3, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = runStandbyTurnText(t, s3, "warmup-2")
	if err := s3.Close(); err != nil {
		t.Fatal(err)
	}
	waitStandbyCond(t, "standby ready for claimed context cancel test", func() bool {
		return ag.WarmStandbyStats().StandbyProcesses == 1
	})

	s4, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if st := ag.WarmStandbyStats(); st.Hits != 2 {
		_ = s4.Close()
		t.Fatalf("expected standby hit 2, got %+v", st)
	}
	cs4 := s4.(*agyACPSession)
	cs4.stateMu.Lock()
	cs4.idleFlushDelay = time.Hour
	cs4.stateMu.Unlock()
	rawUpdate, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": cs4.CurrentSessionID(),
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "claimed-cancel-tool",
				"name":          "run_command",
			},
		},
	})
	cs4.dispatchACP(rawUpdate)
	cs4.cancel()

	waitStandbyCond(t, "claimed context cancel clears idle wakeup", func() bool {
		cs4.stateMu.Lock()
		defer cs4.stateMu.Unlock()
		return !cs4.idleActive && cs4.idleTimer == nil && len(cs4.idleTools) == 0
	})
	if err := s4.Close(); err != nil {
		t.Fatal(err)
	}
}
