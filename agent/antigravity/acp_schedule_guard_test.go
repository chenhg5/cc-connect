package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func setupUnitACPPromptPipeWithGuard(t *testing.T) (*agyACPSession, <-chan json.RawMessage, <-chan string) {
	t.Helper()
	pr, pw := io.Pipe()
	promptIDs := make(chan json.RawMessage, 16)
	promptTexts := make(chan string, 16)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil || req.Method != "session/prompt" {
				continue
			}
			promptIDs <- append(json.RawMessage(nil), req.ID...)
			text := ""
			if len(req.Params.Prompt) > 0 {
				text = req.Params.Prompt[0].Text
			}
			promptTexts <- text
		}
	}()

	s := newUnitAgyACPSession()
	s.stdin = pw
	s.guardPrompts = make(chan agyGuardPromptReq, agyACPGuardPromptQueueCap)
	s.wg.Add(1)
	go s.writeACPGuardPrompts()

	t.Cleanup(func() {
		s.cancel()
		_ = pw.Close()
		_ = pr.Close()
		s.wg.Wait()
		<-scanDone
	})
	return s, promptIDs, promptTexts
}

func emitSessionUpdate(t *testing.T, s *agyACPSession, update map[string]any) {
	t.Helper()
	s.dispatchACP(mustMarshalACP(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": s.CurrentSessionID(),
			"update":    update,
		},
	}))
}

func emitPromptEndTurn(t *testing.T, s *agyACPSession, id json.RawMessage, input, cache, output int) {
	t.Helper()
	s.dispatchACP(mustMarshalACP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"stopReason": "end_turn",
			"usage": map[string]any{
				"inputTokens":      input,
				"cachedReadTokens": cache,
				"outputTokens":     output,
			},
		},
	}))
}

func waitString(t *testing.T, ch <-chan string, label string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return ""
	}
}

func TestAgyACPCancelBackgroundSchedule(t *testing.T) {
	s := newUnitAgyACPSession()
	t.Cleanup(s.cancel)
	s.prompts["1"] = &agyACPPrompt{}

	for _, item := range []struct{ callID, taskID string }{
		{"cron-call", "session/task-cron"},
		{"other-call", "session/task-other"},
	} {
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": item.callID, "name": "schedule",
			"status": "in_progress", "rawInput": map[string]any{"CronExpression": "*/5 * * * *"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": item.callID,
			"status": "completed", "content": "Tool is running as a background task with task id: " + item.taskID,
		})
	}
	for _, status := range []string{"failed", "completed"} {
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": status, "title": "Run manage_task",
			"status": "in_progress", "rawInput": map[string]any{"Action": "kill", "TaskId": "session/task-cron"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": status,
			"status": status, "content": `Task "session/task-cron" cancelled.`,
		})
		_, cronActive := s.activeSchedules["cron-call"]
		if cronActive != (status == "failed") {
			t.Errorf("after %s cancellation: cron active = %v", status, cronActive)
		}
		if _, active := s.activeSchedules["other-call"]; !active {
			t.Errorf("after %s cancellation: unrelated schedule was removed", status)
		}
	}
}

func TestAgyACPScheduleGuardHelperProcess(t *testing.T) {
	if os.Getenv("CC_AGY_GUARD_FIXTURE") != "1" {
		return
	}
	for _, arg := range os.Args {
		if arg == "--version" {
			fmt.Println("1.6.1")
			os.Exit(0)
		}
	}
	capturePath := os.Getenv("CC_AGY_GUARD_CAPTURE")
	supportsAppend := os.Getenv("CC_AGY_GUARD_SUPPORTS_APPEND") == "1"
	supportsClose := os.Getenv("CC_AGY_GUARD_SUPPORTS_CLOSE") == "1"

	var writeMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	write := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(v)
	}
	record := func(method string, params json.RawMessage) {
		if capturePath == "" {
			return
		}
		f, err := os.OpenFile(capturePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		line, _ := json.Marshal(map[string]any{
			"method": method,
			"params": json.RawMessage(params),
		})
		_, _ = f.Write(append(line, '\n'))
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		record(req.Method, req.Params)
		switch req.Method {
		case "initialize":
			caps := map[string]any{}
			if supportsClose {
				caps["sessionCapabilities"] = map[string]any{"close": map[string]any{}}
			}
			if supportsAppend {
				caps["_meta"] = map[string]any{
					"antigravity": map[string]any{
						"systemPrompt": map[string]any{"append": true},
					},
				}
			}
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion":   1,
					"agentCapabilities": caps,
					"agentInfo":         map[string]any{"name": "Antigravity ACP Server", "version": "1.6.1"},
				},
			})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"sessionId": "guard-fixture-session"}})
		case "session/resume":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"sessionId": "guard-resume-session"}})
		case "session/close", "session/set_model", "session/set_config_option", "session/set_mode":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case "session/prompt":
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		}
	}
}

type capturedACPRequest struct {
	Method string `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		Meta      struct {
			Antigravity struct {
				SystemPrompt struct {
					Append string `json:"append"`
				} `json:"systemPrompt"`
			} `json:"antigravity"`
		} `json:"_meta"`
	} `json:"params"`
}

func readCapturedACPRequests(t *testing.T, path string) []capturedACPRequest {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	var out []capturedACPRequest
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var req capturedACPRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("decode capture line %q: %v", line, err)
		}
		out = append(out, req)
	}
	return out
}

func TestAgyACPSystemPromptAppendCapability(t *testing.T) {
	t.Run("parse_init_variants", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want bool
		}{
			{"empty", "", false},
			{"no_meta", `{"agentCapabilities":{"sessionCapabilities":{"close":{}}}}`, false},
			{"camel_true", `{"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}`, true},
			{"snake_true", `{"agent_capabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}`, true},
			{"append_false", `{"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":false}}}}}`, false},
			{"wrong_type", `{"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":"yes"}}}}`, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := parseInitSupportsSystemPromptAppend(json.RawMessage(tc.raw)); got != tc.want {
					t.Fatalf("parseInitSupportsSystemPromptAppend(%s) = %t, want %t", tc.raw, got, tc.want)
				}
			})
		}
	})

	t.Run("session_new_and_resume_attach_meta_when_supported", func(t *testing.T) {
		for _, resumeID := range []string{"", "guard-resume-session"} {
			label := "new"
			wantMethod := "session/new"
			if resumeID != "" {
				label = "resume"
				wantMethod = "session/resume"
			}
			t.Run(label, func(t *testing.T) {
				capture := filepath.Join(t.TempDir(), "cap.jsonl")
				a := &Agent{
					cmd:          os.Args[0],
					cliExtraArgs: []string{"-test.run=^TestAgyACPScheduleGuardHelperProcess$", "--"},
					workDir:      t.TempDir(),
					mode:         "yolo",
					activeIdx:    -1,
					configEnv: []string{
						"CC_AGY_GUARD_FIXTURE=1",
						"CC_AGY_GUARD_SUPPORTS_APPEND=1",
						"CC_AGY_GUARD_CAPTURE=" + capture,
					},
				}
				s, err := a.StartSession(context.Background(), resumeID)
				if err != nil {
					t.Fatalf("StartSession: %v", err)
				}
				_ = s.Close()

				reqs := readCapturedACPRequests(t, capture)
				var matched *capturedACPRequest
				for i := range reqs {
					if reqs[i].Method == wantMethod {
						matched = &reqs[i]
						break
					}
				}
				if matched == nil {
					t.Fatalf("missing %s request in %+v", wantMethod, reqs)
				}
				if got := matched.Params.Meta.Antigravity.SystemPrompt.Append; got != agyScheduleSystemPromptAppend {
					t.Fatalf("%s _meta.antigravity.systemPrompt.append = %q, want %q", wantMethod, got, agyScheduleSystemPromptAppend)
				}
			})
		}
	})

	t.Run("omits_meta_when_server_does_not_advertise_support", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "cap.jsonl")
		a := &Agent{
			cmd:          os.Args[0],
			cliExtraArgs: []string{"-test.run=^TestAgyACPScheduleGuardHelperProcess$", "--"},
			workDir:      t.TempDir(),
			mode:         "yolo",
			activeIdx:    -1,
			configEnv: []string{
				"CC_AGY_GUARD_FIXTURE=1",
				"CC_AGY_GUARD_SUPPORTS_APPEND=0",
				"CC_AGY_GUARD_CAPTURE=" + capture,
			},
		}
		s, err := a.StartSession(context.Background(), "")
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		_ = s.Close()

		for _, req := range readCapturedACPRequests(t, capture) {
			if req.Method == "session/new" && req.Params.Meta.Antigravity.SystemPrompt.Append != "" {
				t.Fatalf("unexpected _meta append when capability absent: %q", req.Params.Meta.Antigravity.SystemPrompt.Append)
			}
		}
	})

	t.Run("warm_standby_transfers_system_prompt_append_capability", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "cap.jsonl")
		workDir := t.TempDir()
		env := []string{
			"CC_AGY_GUARD_FIXTURE=1",
			"CC_AGY_GUARD_SUPPORTS_APPEND=1",
			"CC_AGY_GUARD_SUPPORTS_CLOSE=1",
			"CC_AGY_GUARD_CAPTURE=" + capture,
		}
		pool := newAgyACPStandbyPool(30 * time.Second)
		t.Cleanup(pool.close)
		args := buildAgyACPArgs([]string{"-test.run=^TestAgyACPScheduleGuardHelperProcess$", "--"}, "yolo")
		spec := buildAgyACPStandbySpec(os.Args[0], args, workDir, env)
		pool.scheduleWarm(spec)

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if pool.stats().StandbyProcesses == 1 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if pool.stats().StandbyProcesses != 1 {
			t.Fatalf("warm standby never became ready: %+v", pool.stats())
		}

		s, err := newAgyACPSessionWithStandby(
			context.Background(),
			os.Args[0],
			[]string{"-test.run=^TestAgyACPScheduleGuardHelperProcess$", "--"},
			workDir,
			"",
			"",
			"yolo",
			"guard-resume-session",
			env,
			0,
			0,
			pool,
		)
		if err != nil {
			t.Fatalf("newAgyACPSessionWithStandby: %v", err)
		}
		defer func() { _ = s.Close() }()
		if !s.supportsSystemPromptAppend {
			t.Fatal("expected supportsSystemPromptAppend=true transferred from standby slot")
		}

		foundResume := false
		for _, req := range readCapturedACPRequests(t, capture) {
			if req.Method == "session/resume" {
				foundResume = true
				if got := req.Params.Meta.Antigravity.SystemPrompt.Append; got != agyScheduleSystemPromptAppend {
					t.Fatalf("warm-standby session/resume append = %q, want %q", got, agyScheduleSystemPromptAppend)
				}
			}
		}
		if !foundResume {
			t.Fatal("expected session/resume request in capture")
		}
	})
}

func TestAgyACPScheduleToolAndClaimClassifier(t *testing.T) {
	t.Run("schedule_tool_recognition", func(t *testing.T) {
		if !isAgyScheduleTool("schedule", nil) {
			t.Fatal("expected schedule matched by name")
		}
		if !isAgyScheduleTool("Run schedule", nil) || !isAgyScheduleTool("Running schedule", nil) {
			t.Fatal("expected Run/Running schedule matched")
		}
		if !isAgyScheduleTool("other_tool", map[string]any{"DurationSeconds": 300}) {
			t.Fatal("expected DurationSeconds input matched")
		}
		if !isAgyScheduleTool("other_tool", map[string]any{"cron_expression": "*/5 * * * *"}) {
			t.Fatal("expected cron_expression input matched")
		}
		if isAgyScheduleTool("run_command", map[string]any{"CommandLine": "ls -la"}) {
			t.Fatal("ordinary run_command must not match schedule tool")
		}
		if !isAgyDaemonSchedule(map[string]any{"IsDaemon": true}) || !isAgyDaemonSchedule(map[string]any{"is_daemon": true}) {
			t.Fatal("expected daemon flag detected")
		}
		if isAgyDaemonSchedule(map[string]any{"IsDaemon": false}) {
			t.Fatal("IsDaemon=false must not be treated as daemon")
		}
		if got := agyScheduleLabel("schedule", map[string]any{"DurationSeconds": float64(300)}); got != "schedule:300s" {
			t.Fatalf("label = %q, want schedule:300s", got)
		}
		if got := agyScheduleLabel("schedule", map[string]any{"CronExpression": "*/5 * * * *"}); got != "schedule:cron" {
			t.Fatalf("label = %q, want schedule:cron", got)
		}
	})

	t.Run("external_timer_command_recognition", func(t *testing.T) {
		positives := []map[string]any{
			{"CommandLine": "cc-connect timer add --delay 5m --prompt 'check'"},
			{"command": "/usr/local/bin/cc-connect timer add -d 300s --prompt hi"},
		}
		for _, in := range positives {
			if !isAgyExternalTimerCommand("run_command", in) {
				t.Fatalf("expected external timer command match for %v", in)
			}
		}
		negatives := []map[string]any{
			{"CommandLine": "echo hello"},
			{"CommandLine": "cc-connect timer list"},
			{"CommandLine": "python3 monitor.py"},
		}
		for _, in := range negatives {
			if isAgyExternalTimerCommand("run_command", in) {
				t.Fatalf("unexpected external timer command match for %v", in)
			}
		}
	})

	t.Run("claims_scheduled_followup_positives", func(t *testing.T) {
		positives := []string{
			"已设 5 分钟定时器继续跟进审批结果与合入状态。",
			"新流水线正在运行中。已设置 5 分钟后自动巡检。",
			"流水线仍在运行；已设置 5 分钟定时器复查。",
			"任务正在活跃执行中，已设 8 分钟定时器（task-1023）继续跟进。",
			"已设 5 分钟定时巡检。",
			"继续由监控脚本跟踪，已设 10 分钟复查定时器。",
			"已设置 60 秒定时复查，确认状态。",
			"其余任务均为 success；10 分钟后继续自检复查。",
			"已设 3 分钟定时复查。",
			"已启动监控（或 10 分钟检查点触发）后继续跟进。",
			"轮询第 1 次：部分检查已通过，5 分钟后继续复查。",
			"I have set a 5 minute timer to check back on the pipeline.",
			"Timer is set for 10m to recheck CI status.",
			"I will automatically check back in 5 minutes.",
			"Scheduled a 300s follow-up reminder.",
		}
		for _, text := range positives {
			if !claimsScheduledFollowUp(text) {
				t.Errorf("expected positive match for: %q", text)
			}
		}
	})

	t.Run("claims_scheduled_followup_negatives", func(t *testing.T) {
		negatives := []string{
			"确实没挂上定时器，上一轮光说了\"已设置 5 分钟后自动巡检\"，实际忘了调用 schedule 工具。",
			"管理页仅在 migrating 时开启 3s 自动轮询，对 draining 不轮询。",
			"排查结论：模型宣称“已设 5 分钟定时器”却漏调 schedule 工具。",
			"任务已完成，定时巡检任务已取消，清理完毕。",
			"无需设置定时器，等待用户回复即可。",
			"No timer was set; waiting for user input.",
			"The previous timer was cancelled after completion.",
			"```text\n已设 5 分钟定时器继续跟进。\n```",
			"> 已设 5 分钟定时器继续跟进。",
			"示例文案：`已设 5 分钟定时器继续跟进` 不应误报。",
			"All checks passed. Cleaned up worktree.",
		}
		for _, text := range negatives {
			if claimsScheduledFollowUp(text) {
				t.Errorf("unexpected positive match for: %q", text)
			}
		}
	})
}

func TestAgyACPScheduleGuardEndTurnRecovery(t *testing.T) {
	t.Run("recovers_phantom_schedule_without_premature_result", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("check ci", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")
		_ = waitString(t, promptTexts, "p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-1",
			"content":       map[string]any{"type": "text", "text": "CI 全绿，已设 5 分钟定时器继续跟进。"},
		})
		emitPromptEndTurn(t, s, p0ID, 100, 200, 15)

		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventResult {
				t.Fatalf("premature EventResult emitted before recovery: %+v", ev)
			}
		}

		p1ID := waitACPPromptID(t, promptIDs, "recovery p1")
		p1Text := waitString(t, promptTexts, "recovery p1 text")
		if !strings.Contains(p1Text, "[System Guard]") || !strings.Contains(p1Text, "schedule") {
			t.Fatalf("unexpected recovery prompt: %q", p1Text)
		}

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "tc-sched-1",
			"name":          "schedule",
			"status":        "in_progress",
			"rawInput":      map[string]any{"DurationSeconds": 300, "Prompt": "check ci"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "tc-sched-1",
			"name":          "schedule",
			"status":        "completed",
			"content":       []map[string]any{{"type": "text", "text": "Tool is running as a background task with task id: conv/task-99"}},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-2",
			"content":       map[string]any{"type": "text", "text": "已设好 5 分钟定时器（task-99）。"},
		})
		emitPromptEndTurn(t, s, p1ID, 40, 220, 8)

		var gotText strings.Builder
		var result *core.Event
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventText {
				gotText.WriteString(ev.Content)
			}
			if ev.Type == core.EventResult {
				evCopy := ev
				result = &evCopy
			}
		}
		if result == nil {
			t.Fatal("expected EventResult after recovery turn ended")
		}
		if gotText.String() != "已设好 5 分钟定时器（task-99）。" {
			t.Fatalf("final text = %q, want confirmed schedule text", gotText.String())
		}
		if result.InputTokens != 140 || result.CacheReadInputTokens != 420 || result.OutputTokens != 23 {
			t.Fatalf("expected combined token usage, got %+v", result)
		}
	})

	t.Run("max_one_retry_prevents_loop", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("check ci", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")
		_ = waitString(t, promptTexts, "p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-1",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器继续跟进。"},
		})
		emitPromptEndTurn(t, s, p0ID, 10, 0, 5)

		p1ID := waitACPPromptID(t, promptIDs, "recovery p1")
		_ = waitString(t, promptTexts, "recovery p1 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-2",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器继续跟进（第二次）。"},
		})
		emitPromptEndTurn(t, s, p1ID, 10, 0, 5)

		var sawResult bool
		var gotText string
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventText {
				gotText += ev.Content
			}
			if ev.Type == core.EventResult {
				sawResult = true
			}
		}
		if !sawResult {
			t.Fatal("expected EventResult after retry cap reached")
		}
		if gotText != "已设 5 分钟定时器继续跟进（第二次）。" {
			t.Fatalf("gotText = %q", gotText)
		}
		select {
		case id := <-promptIDs:
			t.Fatalf("unexpected second retry prompt %s", id)
		case <-time.After(60 * time.Millisecond):
		}
	})

	t.Run("daemon_cron_does_not_blind_layer2_on_subsequent_turns", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("create daemon cron", "", nil, nil); err != nil {
			t.Fatalf("Send turn 1: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "turn 1 p0")
		_ = waitString(t, promptTexts, "turn 1 p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "s-daemon-1",
			"name":          "schedule",
			"status":        "in_progress",
			"rawInput":      map[string]any{"CronExpression": "*/5 * * * *", "IsDaemon": true},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-d1",
			"content":       map[string]any{"type": "text", "text": "已设好 5 分钟定时巡检。"},
		})
		emitPromptEndTurn(t, s, p0ID, 10, 0, 5)

		sawTurn1Result := false
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventResult {
				sawTurn1Result = true
			}
		}
		if !sawTurn1Result {
			t.Fatal("expected turn 1 EventResult without recovery")
		}

		if err := s.Send("check ci", "", nil, nil); err != nil {
			t.Fatalf("Send turn 2: %v", err)
		}
		p1ID := waitACPPromptID(t, promptIDs, "turn 2 p1")
		_ = waitString(t, promptTexts, "turn 2 p1 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-d2",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器继续跟进。"},
		})
		emitPromptEndTurn(t, s, p1ID, 10, 0, 5)

		p2ID := waitACPPromptID(t, promptIDs, "turn 2 recovery p2")
		p2Text := waitString(t, promptTexts, "turn 2 recovery p2 text")
		if !strings.Contains(p2Text, "[System Guard]") {
			t.Fatalf("expected guard recovery prompt on turn 2, got %q", p2Text)
		}
		emitPromptEndTurn(t, s, p2ID, 10, 0, 5)
	})

	t.Run("cancel_turn_with_queued_guard_prompt_settles_and_reuses_session", func(t *testing.T) {
		pr, pw := io.Pipe()
		promptIDs := make(chan json.RawMessage, 16)
		promptTexts := make(chan string, 16)
		scanDone := make(chan struct{})
		go func() {
			defer close(scanDone)
			scanner := bufio.NewScanner(pr)
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for scanner.Scan() {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Prompt []struct {
							Text string `json:"text"`
						} `json:"prompt"`
					} `json:"params"`
				}
				if json.Unmarshal(scanner.Bytes(), &req) != nil || req.Method != "session/prompt" {
					continue
				}
				promptIDs <- append(json.RawMessage(nil), req.ID...)
				text := ""
				if len(req.Params.Prompt) > 0 {
					text = req.Params.Prompt[0].Text
				}
				promptTexts <- text
			}
		}()

		s := newUnitAgyACPSession()
		s.stdin = pw
		s.guardPrompts = make(chan agyGuardPromptReq, agyACPGuardPromptQueueCap)
		t.Cleanup(func() {
			s.cancel()
			_ = pw.Close()
			_ = pr.Close()
			s.wg.Wait()
			<-scanDone
		})

		if err := s.Send("check ci", "", nil, nil); err != nil {
			t.Fatalf("Send turn 1: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "turn 1 p0")
		_ = waitString(t, promptTexts, "turn 1 p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-c1",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器继续跟进。"},
		})
		emitPromptEndTurn(t, s, p0ID, 10, 0, 5)
		if err := s.CancelTurn(); err != nil {
			t.Fatalf("CancelTurn: %v", err)
		}

		s.wg.Add(1)
		go s.writeACPGuardPrompts()

		deadline := time.NewTimer(2 * time.Second)
		defer deadline.Stop()
		sawResult := false
		for !sawResult {
			select {
			case ev := <-s.Events():
				if ev.Type == core.EventText && strings.Contains(ev.Content, "已设 5 分钟定时器") {
					t.Fatalf("cancelled turn should not emit phantom text, got %q", ev.Content)
				}
				if ev.Type == core.EventResult {
					sawResult = true
				}
			case <-deadline.C:
				t.Fatal("timed out waiting for EventResult after CancelTurn with queued guard prompt")
			}
		}

		select {
		case id := <-promptIDs:
			t.Fatalf("cancelled guard prompt must not be written to stdin, got %s", id)
		case <-time.After(50 * time.Millisecond):
		}

		if !s.Alive() {
			t.Fatal("expected session to remain alive and reusable after CancelTurn")
		}
		if err := s.Send("turn 2", "", nil, nil); err != nil {
			t.Fatalf("Send turn 2 after CancelTurn failed: %v", err)
		}
		p2ID := waitACPPromptID(t, promptIDs, "turn 2 p2")
		if got := waitString(t, promptTexts, "turn 2 text"); got != "turn 2" {
			t.Fatalf("turn 2 text = %q, want %q", got, "turn 2")
		}
		emitPromptEndTurn(t, s, p2ID, 5, 0, 2)
	})
}

func TestAgyACPScheduleGuardOpenPromptAndEdgeCases(t *testing.T) {
	origDelay := agyACPScheduleGuardQuietDelay
	agyACPScheduleGuardQuietDelay = 60 * time.Millisecond
	t.Cleanup(func() { agyACPScheduleGuardQuietDelay = origDelay })

	t.Run("steers_midturn_recovery_when_background_cmd_holds_prompt_open", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("monitor", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")
		_ = waitString(t, promptTexts, "p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "bg-1",
			"name":          "run_command",
			"status":        "in_progress",
			"rawInput":      map[string]any{"CommandLine": "python3 monitor.py"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-1",
			"content":       map[string]any{"type": "text", "text": "监控中。已设 8 分钟定时器（task-1023）继续跟进。"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "usage_update",
			"used":          420000,
			"size":          1000000,
		})

		p1ID := waitACPPromptID(t, promptIDs, "open-prompt steer p1")
		p1Text := waitString(t, promptTexts, "open-prompt steer p1 text")
		if !strings.Contains(p1Text, "[System Guard]") {
			t.Fatalf("expected guard steer text, got %q", p1Text)
		}

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "s-2",
			"name":          "schedule",
			"status":        "in_progress",
			"rawInput":      map[string]any{"DurationSeconds": 480},
		})
		emitPromptEndTurn(t, s, p0ID, 100, 0, 5)
		emitPromptEndTurn(t, s, p1ID, 20, 0, 5)

		sawResult := false
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventResult {
				sawResult = true
			}
		}
		if !sawResult {
			t.Fatal("expected EventResult after both prompts settled")
		}
	})

	t.Run("live_wire_schedule_wakeup_sequence_no_false_positive", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("wait timer", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")
		_ = waitString(t, promptTexts, "p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "call_live_1",
			"name":          "schedule",
			"title":         "Run schedule",
			"status":        "in_progress",
			"rawInput":      map[string]any{"DurationSeconds": 15, "Prompt": "WAKE_NOW"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-3",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器。"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "usage_update",
			"used":          14385,
			"size":          1048576,
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "call_live_1",
			"name":          "schedule",
			"title":         "Run schedule",
			"status":        "completed",
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-5",
			"content":       map[string]any{"type": "text", "text": "\n\n任务已完成，不再等待。"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "usage_update",
			"used":          14536,
			"size":          1048576,
		})
		emitPromptEndTurn(t, s, p0ID, 100, 200, 20)

		var gotText strings.Builder
		sawResult := false
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventText {
				gotText.WriteString(ev.Content)
			}
			if ev.Type == core.EventResult {
				sawResult = true
			}
		}
		if !sawResult {
			t.Fatal("expected EventResult without recovery")
		}
		if want := "已设 5 分钟定时器。\n\n任务已完成，不再等待。"; gotText.String() != want {
			t.Fatalf("final text = %q, want %q", gotText.String(), want)
		}
		select {
		case id := <-promptIDs:
			t.Fatalf("unexpected recovery prompt %s", id)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("sibling_tool_after_external_timer_preserves_flag", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("arm external", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")
		_ = waitString(t, promptTexts, "p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "ext-1",
			"name":          "run_command",
			"status":        "in_progress",
			"rawInput":      map[string]any{"CommandLine": "cc-connect timer add --delay 5m --prompt recheck"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "ext-1",
			"name":          "run_command",
			"status":        "completed",
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "sib-2",
			"name":          "run_command",
			"status":        "in_progress",
			"rawInput":      map[string]any{"CommandLine": "echo milestone"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "sib-2",
			"name":          "run_command",
			"status":        "completed",
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-4",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器继续跟进。"},
		})
		emitPromptEndTurn(t, s, p0ID, 10, 0, 5)

		select {
		case id := <-promptIDs:
			t.Fatalf("unexpected recovery prompt %s", id)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("multi_wakeup_drop_strips_only_trailing_step_text", func(t *testing.T) {
		s, promptIDs, promptTexts := setupUnitACPPromptPipeWithGuard(t)
		if err := s.Send("check", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")
		_ = waitString(t, promptTexts, "p0 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-1",
			"content":       map[string]any{"type": "text", "text": "第一轮检查完成。"},
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "usage_update",
			"used":          1000,
			"size":          100000,
		})
		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-2",
			"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器。"},
		})
		emitPromptEndTurn(t, s, p0ID, 10, 0, 5)

		p1ID := waitACPPromptID(t, promptIDs, "recovery p1")
		_ = waitString(t, promptTexts, "recovery p1 text")

		emitSessionUpdate(t, s, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"messageId":     "step-3",
			"content":       map[string]any{"type": "text", "text": "已设好 5 分钟定时器（task-77）。"},
		})
		emitPromptEndTurn(t, s, p1ID, 10, 0, 5)

		var gotText strings.Builder
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventText {
				gotText.WriteString(ev.Content)
			}
		}
		if want := "第一轮检查完成。已设好 5 分钟定时器（task-77）。"; gotText.String() != want {
			t.Fatalf("final text = %q, want %q", gotText.String(), want)
		}
	})

	t.Run("race_usage_update_cancel_close", func(t *testing.T) {
		var fired atomic.Int32
		for i := 0; i < 20; i++ {
			s := newUnitAgyACPSession()
			pr, pw := io.Pipe()
			go func() { _, _ = io.Copy(io.Discard, pr) }()
			s.stdin = pw
			s.guardPrompts = make(chan agyGuardPromptReq, agyACPGuardPromptQueueCap)
			s.wg.Add(1)
			go s.writeACPGuardPrompts()

			if err := s.Send("race", "", nil, nil); err != nil {
				t.Fatalf("Send: %v", err)
			}
			emitSessionUpdate(t, s, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"messageId":     "step-r",
				"content":       map[string]any{"type": "text", "text": "已设 5 分钟定时器继续跟进。"},
			})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				emitSessionUpdate(t, s, map[string]any{
					"sessionUpdate": "usage_update",
					"used":          100,
					"size":          1000,
				})
				fired.Add(1)
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(i%3) * 15 * time.Millisecond)
				_ = s.CancelTurn()
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration((i+1)%3) * 20 * time.Millisecond)
				_ = s.Close()
			}()
			wg.Wait()
			_ = pw.Close()
			_ = pr.Close()
			s.wg.Wait()
		}
		if fired.Load() != 20 {
			t.Fatalf("expected 20 iterations, got %d", fired.Load())
		}
	})
}
