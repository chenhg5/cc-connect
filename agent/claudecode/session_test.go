package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

func TestHandleControlRequestBypassModesStillEmitAskUserQuestion(t *testing.T) {
	tests := []struct {
		name string
		mode string
	}{
		{name: "bypassPermissions", mode: "bypassPermissions"},
		{name: "dontAsk", mode: "dontAsk"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cs := &claudeSession{
				events:  make(chan core.Event, 1),
				ctx:     ctx,
				ccHooks: newCCPermissionHookRunner(t.TempDir()),
			}
			cs.setPermissionMode(tt.mode)
			cs.handleControlRequest(map[string]any{
				"request_id": "ask-1",
				"request": map[string]any{
					"subtype":   "can_use_tool",
					"tool_name": "AskUserQuestion",
					"input": map[string]any{
						"questions": []any{map[string]any{
							"question":    "Which database?",
							"header":      "Database",
							"multiSelect": false,
							"options": []any{
								map[string]any{"label": "PostgreSQL", "description": "Production"},
								map[string]any{"label": "SQLite", "description": "Local"},
							},
						}},
					},
				},
			})

			select {
			case event := <-cs.events:
				if event.Type != core.EventPermissionRequest || event.ToolName != "AskUserQuestion" {
					t.Fatalf("event = %#v, want AskUserQuestion permission request", event)
				}
				if len(event.Questions) != 1 || event.Questions[0].Question != "Which database?" {
					t.Fatalf("questions = %#v, want parsed user question", event.Questions)
				}
			default:
				t.Fatalf("AskUserQuestion was auto-handled in %s mode instead of emitted for user input", tt.mode)
			}
		})
	}
}

func TestHandleResultParsesUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)

	raw := map[string]any{
		"type":       "result",
		"result":     "done",
		"session_id": "test-session",
		"usage": map[string]any{
			"input_tokens":  float64(150000),
			"output_tokens": float64(2000),
		},
	}

	cs.handleResult(raw)

	evt := <-cs.events
	if evt.InputTokens != 150000 {
		t.Errorf("InputTokens = %d, want 150000", evt.InputTokens)
	}
	if evt.OutputTokens != 2000 {
		t.Errorf("OutputTokens = %d, want 2000", evt.OutputTokens)
	}
	if !evt.Done {
		t.Errorf("regular result event Done = false, want true")
	}
}

// TestHandleResultCompactionSubtypeIsNotTerminal is a regression test for
// issue #481: Claude Code's mid-turn context compaction emits a
// `type:"result"` event with `subtype:"compact"` (newer CLI) or
// `subtype:"compaction"` (older CLI). The engine must keep the turn
// running, so the emitted EventResult must have Done=false.
func TestHandleResultCompactionSubtypeIsNotTerminal(t *testing.T) {
	cases := []string{"compact", "compaction"}
	for _, subtype := range cases {
		t.Run(subtype, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cs := &claudeSession{
				events: make(chan core.Event, 4),
				ctx:    ctx,
			}
			cs.sessionID.Store("test-session")
			cs.alive.Store(true)

			cs.handleResult(map[string]any{
				"type":       "result",
				"subtype":    subtype,
				"isCompact":  true,
				"session_id": "test-session",
			})

			select {
			case evt := <-cs.events:
				if evt.Type != core.EventResult {
					t.Fatalf("event type = %q, want %q", evt.Type, core.EventResult)
				}
				if evt.Done {
					t.Errorf("compaction result Done = true, want false (turn must continue)")
				}
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for EventResult")
			}
		})
	}
}

// TestHandleResultDropsEmptyTaskNotificationResult reproduces the event
// order Claude Code emits when a session is resumed after the previous
// process exited with a background shell task still running: a synthetic
// empty result for the orphaned task notification (origin.kind ==
// "task-notification", num_turns == 0) arrives before the result of the
// prompt cc-connect sent. Only the real result may reach the engine;
// otherwise the user's turn ends with "(empty response)".
func TestHandleResultDropsEmptyTaskNotificationResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)

	// Shapes captured from Claude Code 2.1.280 stream-json output.
	cs.handleReadLoopLine(`{"type":"system","subtype":"task_notification","task_id":"b6l8ybd50","status":"stopped","summary":"Background shell command didn't finish before the previous session ended","session_id":"test-session"}`)
	cs.handleReadLoopLine(`{"type":"result","subtype":"success","is_error":false,"duration_api_ms":0,"num_turns":0,"result":"","stop_reason":null,"session_id":"test-session","usage":{"input_tokens":0,"output_tokens":0},"origin":{"kind":"task-notification"}}`)
	cs.handleReadLoopLine(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"PONG-42"}]},"session_id":"test-session"}`)
	cs.handleReadLoopLine(`{"type":"result","subtype":"success","is_error":false,"duration_api_ms":6611,"num_turns":1,"result":"PONG-42","session_id":"test-session","usage":{"input_tokens":10,"output_tokens":46}}`)

	var results []core.Event
	for {
		select {
		case evt := <-cs.events:
			if evt.Type == core.EventResult {
				results = append(results, evt)
			}
			continue
		default:
		}
		break
	}
	if len(results) != 1 {
		t.Fatalf("got %d EventResult, want 1 (stray task-notification result must be dropped): %#v", len(results), results)
	}
	if results[0].Content != "PONG-42" || !results[0].Done {
		t.Fatalf("result = %#v, want Done result with content PONG-42", results[0])
	}
}

func TestIsEmptyTaskNotificationResult(t *testing.T) {
	notif := map[string]any{"kind": "task-notification"}
	cases := []struct {
		name    string
		raw     map[string]any
		content string
		want    bool
	}{
		{"orphan notification", map[string]any{"origin": notif, "num_turns": float64(0)}, "", true},
		{"notification answered by model", map[string]any{"origin": notif, "num_turns": float64(1)}, "", false},
		{"notification with text", map[string]any{"origin": notif, "num_turns": float64(0)}, "done", false},
		{"no origin (local slash command)", map[string]any{"num_turns": float64(0)}, "", false},
		{"other origin", map[string]any{"origin": map[string]any{"kind": "user"}, "num_turns": float64(0)}, "", false},
		{"missing num_turns", map[string]any{"origin": notif}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEmptyTaskNotificationResult(tc.raw, tc.content); got != tc.want {
				t.Errorf("isEmptyTaskNotificationResult = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestIsCompactionResult covers both accepted subtype spellings and the
// negative case (regular result with no subtype).
func TestIsCompactionResult(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
		want bool
	}{
		{"nil_subtype", map[string]any{"type": "result"}, false},
		{"empty_subtype", map[string]any{"type": "result", "subtype": ""}, false},
		{"success_subtype", map[string]any{"type": "result", "subtype": "success"}, false},
		{"compact_subtype", map[string]any{"type": "result", "subtype": "compact"}, true},
		{"compaction_subtype", map[string]any{"type": "result", "subtype": "compaction"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCompactionResult(tc.raw); got != tc.want {
				t.Errorf("isCompactionResult(%v) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestHandleAssistantCapturesPerSubCallUsage verifies the split-source policy
// for the runtime ContextUsage snapshot used by the reply footer:
//
//   - input/cache values come from the LAST assistant event (per-sub-call),
//     so ctx % reflects the prompt size of the final inference call rather
//     than a sum that exceeds the context window.
//   - output_tokens comes from the result event (turn aggregate), since
//     stream-json assistant events carry a placeholder output_tokens=1
//     (the real per-call output count never appears in the live stream).
func TestHandleAssistantCapturesPerSubCallUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)
	cs.activeModel.Store("claude-opus-4-7[1m]") // 1M context window

	// Sub-call #1: small prompt, ~100k tokens of cached prefix.
	// Stream-json carries placeholder output_tokens=1 on assistant events.
	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{},
			"usage": map[string]any{
				"input_tokens":                float64(50),
				"output_tokens":               float64(1), // placeholder, ignored
				"cache_creation_input_tokens": float64(0),
				"cache_read_input_tokens":     float64(100_000),
			},
		},
	})
	// Drain any events emitted (none here since content is empty).
	for len(cs.events) > 0 {
		<-cs.events
	}

	// Sub-call #2 (final): same cached prefix grown to ~500k.
	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{},
			"usage": map[string]any{
				"input_tokens":                float64(80),
				"output_tokens":               float64(1), // placeholder, ignored
				"cache_creation_input_tokens": float64(2_000),
				"cache_read_input_tokens":     float64(500_000),
			},
		},
	})

	// Result event: input/cache fields are aggregated (cache_read summed
	// across many sub-calls — would clamp ctx % to 100% if used). The
	// output_tokens here IS authoritative — the real total tokens
	// generated by the model this turn.
	cs.handleResult(map[string]any{
		"type":       "result",
		"result":     "done",
		"session_id": "test-session",
		"usage": map[string]any{
			"input_tokens":                float64(130),
			"output_tokens":               float64(648), // real turn total
			"cache_creation_input_tokens": float64(2_000),
			"cache_read_input_tokens":     float64(8_000_000), // summed, would inflate ctx
		},
	})

	usage := cs.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage returned nil; expected per-sub-call snapshot")
	}
	// Input/cache: must match LAST assistant event (sub-call #2), not the
	// aggregated result.
	if usage.InputTokens != 80 {
		t.Errorf("InputTokens = %d, want 80 (last assistant)", usage.InputTokens)
	}
	if usage.CachedInputTokens != 500_000 {
		t.Errorf("CachedInputTokens = %d, want 500_000 (last assistant); 8M would indicate aggregated leak",
			usage.CachedInputTokens)
	}
	if usage.CacheCreationInputTokens != 2_000 {
		t.Errorf("CacheCreationInputTokens = %d, want 2_000", usage.CacheCreationInputTokens)
	}
	if usage.UsedTokens != 80+2_000+500_000 {
		t.Errorf("UsedTokens = %d, want %d", usage.UsedTokens, 80+2_000+500_000)
	}
	if usage.ContextWindow != 1_000_000 {
		t.Errorf("ContextWindow = %d, want 1_000_000 (opus-4-7[1m])", usage.ContextWindow)
	}
	// Output: must come from the result event, not from an assistant
	// placeholder. 648 is the real turn-total; 1 would indicate the
	// placeholder leaked through.
	if usage.OutputTokens != 648 {
		t.Errorf("OutputTokens = %d, want 648 (result aggregate)", usage.OutputTokens)
	}
	if usage.TotalTokens != usage.UsedTokens+648 {
		t.Errorf("TotalTokens = %d, want UsedTokens+648 = %d", usage.TotalTokens, usage.UsedTokens+648)
	}
	// Sanity: ctx % should be reasonable (~50%), NOT clamped at 100%.
	pct := float64(usage.UsedTokens) * 100 / float64(usage.ContextWindow)
	if pct > 90 {
		t.Errorf("ctx %% = %.1f, expected ~50%% — aggregated cache_read leaked through", pct)
	}
}

func TestParseClaudeUsageAcceptsNonFloat64Types(t *testing.T) {
	// Claude Code CLI stream-json normally encodes numbers as float64, but
	// builds that prefer precision safety (or future Anthropic format changes)
	// may emit ints, json.Number, or strings. parseClaudeUsage must coerce all
	// of these — otherwise auto-compress falls back to the text-history
	// heuristic (411k chars / 4 ≈ 102k tokens, easily crossing 400k over a
	// long debug session) and triggers spurious compress cycles.
	cases := []struct {
		name    string
		usage   map[string]any
		wantIn  int
		wantCC  int
		wantCR  int
		wantOut int
	}{
		{"float64 (canonical)", map[string]any{
			"input_tokens": float64(508), "cache_creation_input_tokens": float64(0),
			"cache_read_input_tokens": float64(165376), "output_tokens": float64(68),
		}, 508, 0, 165376, 68},
		{"int (json decoder with int path)", map[string]any{
			"input_tokens": int(508), "cache_creation_input_tokens": int(0),
			"cache_read_input_tokens": int(165376), "output_tokens": int(68),
		}, 508, 0, 165376, 68},
		{"int64", map[string]any{
			"input_tokens": int64(508), "cache_creation_input_tokens": int64(0),
			"cache_read_input_tokens": int64(165376), "output_tokens": int64(68),
		}, 508, 0, 165376, 68},
		{"json.Number (UseNumber path)", map[string]any{
			"input_tokens": json.Number("508"), "cache_creation_input_tokens": json.Number("0"),
			"cache_read_input_tokens": json.Number("165376"), "output_tokens": json.Number("68"),
		}, 508, 0, 165376, 68},
		{"string-encoded ints", map[string]any{
			"input_tokens": "508", "cache_creation_input_tokens": "0",
			"cache_read_input_tokens": "165376", "output_tokens": "68",
		}, 508, 0, 165376, 68},
		{"string-encoded floats", map[string]any{
			"input_tokens": "508.0", "cache_creation_input_tokens": "0.0",
			"cache_read_input_tokens": "165376.0", "output_tokens": "68.0",
		}, 508, 0, 165376, 68},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, out, cc, cr := parseClaudeUsage(tc.usage)
			if in != tc.wantIn || out != tc.wantOut || cc != tc.wantCC || cr != tc.wantCR {
				t.Errorf("parseClaudeUsage = (in=%d out=%d cc=%d cr=%d), want (in=%d out=%d cc=%d cr=%d)",
					in, out, cc, cr, tc.wantIn, tc.wantOut, tc.wantCC, tc.wantCR)
			}
		})
	}
}

func TestHandleResultNoUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 8),
		ctx:    ctx,
	}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)

	raw := map[string]any{
		"type":   "result",
		"result": "done",
	}

	cs.handleResult(raw)

	evt := <-cs.events
	if evt.InputTokens != 0 {
		t.Errorf("InputTokens = %d, want 0", evt.InputTokens)
	}
	if evt.OutputTokens != 0 {
		t.Errorf("OutputTokens = %d, want 0", evt.OutputTokens)
	}
}

func TestReadLoop_ChildHoldsStdoutPipe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
	})

	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, `{"type":"system","session_id":"test-pipe"}`+"\n")
		writeDone <- err
	}()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cs := &claudeSession{
		cmd:    cmd,
		events: make(chan core.Event, 64),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	cs.alive.Store(true)
	go cs.readLoop(pr, &stderrBuf)

	timeout := time.After(5 * time.Second)
	gotEvent := false
	for {
		select {
		case err := <-writeDone:
			if err != nil {
				t.Fatal(err)
			}
			writeDone = nil
		case evt, ok := <-cs.events:
			if !ok {
				if !gotEvent {
					t.Fatal("events closed but system event lost")
				}
				return
			}
			if evt.SessionID == "test-pipe" {
				gotEvent = true
			}
		case <-timeout:
			t.Fatal("HANG: events not closed within 5s - readLoop stuck in scanner.Scan()")
		}
	}
}

func TestReadLoop_CtxCancelClosesChannels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
	})

	// "err-then-sleep" emits stderr before sleeping so that ctx cancel
	// produces a non-empty stderrBuf in readLoop's defer — exercising the
	// `case <-cs.ctx.Done()` select branch in finishReadLoop.
	cmd := helperCommand(ctx, "err-then-sleep")
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cs := &claudeSession{
		cmd:    cmd,
		events: make(chan core.Event, 64),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	cs.alive.Store(true)
	go cs.readLoop(pr, &stderrBuf)

	time.Sleep(200 * time.Millisecond)
	cancel()

	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-cs.events:
			if !ok {
				goto closed
			}
		case <-timeout:
			t.Fatal("HANG: events not closed within 5s after ctx cancel")
		}
	}
closed:
	select {
	case <-cs.done:
	case <-timeout:
		t.Fatal("HANG: done not closed within 5s after ctx cancel")
	}
}

func TestClaudeSessionClose_IdempotentNoPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := helperCommand(ctx, "stdin-eof-exit")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	cs := &claudeSession{
		cmd:                 cmd,
		stdin:               stdin,
		ctx:                 ctx,
		cancel:              cancel,
		done:                done,
		gracefulStopTimeout: 200 * time.Millisecond,
	}
	cs.alive.Store(true)

	defer func() {
		if r := recover(); r != nil {
			t.Errorf("Close panicked: %v", r)
		}
	}()

	if err := cs.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestShellJoinArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"empty", nil, ""},
		{"single_plain", []string{"--verbose"}, "--verbose"},
		{"multiple_plain", []string{"--verbose", "--model", "opus"}, "--verbose --model opus"},
		{"arg_with_space", []string{"--prompt", "hello world"}, "--prompt 'hello world'"},
		{"arg_with_tab", []string{"a\tb"}, "'a\tb'"},
		{"arg_with_newline", []string{"line1\nline2"}, "'line1\nline2'"},
		{"arg_with_single_quote", []string{"it's"}, "'it'\\''s'"},
		{"arg_with_double_quote", []string{`say "hi"`}, `'say "hi"'`},
		{"arg_with_backslash", []string{`path\to`}, `'path\to'`},
		{"mixed", []string{"--flag", "has space", "plain", "it's here"}, "--flag 'has space' plain 'it'\\''s here'"},
		{"empty_string_arg", []string{""}, ""},
		{"long_prompt", []string{"--append-system-prompt", "You are a helpful assistant.\nBe concise."}, "--append-system-prompt 'You are a helpful assistant.\nBe concise.'"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shellJoinArgs(tt.args)
			if got != tt.want {
				t.Errorf("shellJoinArgs(%v)\n  got  = %q\n  want = %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestBuildAppendSystemPrompt(t *testing.T) {
	tests := []struct {
		name           string
		agentPrompt    string
		platformPrompt string
		userAppend     string
		want           string
	}{
		{"all_empty", "", "", "", ""},
		{"agent_only", "AGENT", "", "", "AGENT"},
		{"agent_and_platform", "AGENT", "PLAT", "", "AGENT\n## Formatting\nPLAT\n"},
		{"user_only", "", "", "USER", "USER"},
		{"user_only_platform_ignored", "", "PLAT", "USER", "USER"},
		{"agent_and_user", "AGENT", "", "USER", "AGENT\nUSER"},
		{"all_three", "AGENT", "PLAT", "USER", "AGENT\n## Formatting\nPLAT\n\nUSER"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildAppendSystemPrompt(tt.agentPrompt, tt.platformPrompt, tt.userAppend)
			if got != tt.want {
				t.Errorf("buildAppendSystemPrompt(%q, %q, %q)\n  got  = %q\n  want = %q",
					tt.agentPrompt, tt.platformPrompt, tt.userAppend, got, tt.want)
			}
		})
	}
}

// TestEnsureSharedSystemPromptFile_WritesOnceAndReuses covers the 99%
// case for the #1376 workaround. The cc-connect default
// AgentSystemPrompt is written once to <ccDataDir>/agent-prompts/
// cc-connect-system.md and reused across spawns — no per-spawn write,
// no cleanup. claude only reads the file, so reuse is safe under
// concurrent spawns.
func TestEnsureSharedSystemPromptFile_WritesOnceAndReuses(t *testing.T) {
	dir := t.TempDir()
	content := "## cc-connect prompt\n" + makeFiller(10*1024)

	// First call must create the file.
	path1, err := ensureSharedSystemPromptFile(dir, content)
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(path1), "agent-prompts/cc-connect-system.md") {
		t.Errorf("path %q does not end in agent-prompts/cc-connect-system.md", path1)
	}
	got, err := os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != content {
		t.Fatalf("content mismatch after first write")
	}
	stat1, err := os.Stat(path1)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	// Second call with identical content must NOT rewrite the file
	// (mtime stays the same). This is what gives the common case
	// zero per-spawn overhead.
	time.Sleep(20 * time.Millisecond)
	path2, err := ensureSharedSystemPromptFile(dir, content)
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if path2 != path1 {
		t.Errorf("path drifted between calls: %q vs %q", path1, path2)
	}
	stat2, err := os.Stat(path2)
	if err != nil {
		t.Fatalf("stat 2: %v", err)
	}
	if !stat1.ModTime().Equal(stat2.ModTime()) {
		t.Errorf("file was rewritten despite identical content: mtime %v -> %v",
			stat1.ModTime(), stat2.ModTime())
	}
}

// TestEnsureSharedSystemPromptFile_RewritesOnContentChange covers
// cc-connect upgrades: when AgentSystemPrompt content changes between
// releases, the shared file must be refreshed automatically.
func TestEnsureSharedSystemPromptFile_RewritesOnContentChange(t *testing.T) {
	dir := t.TempDir()
	if _, err := ensureSharedSystemPromptFile(dir, "v1"); err != nil {
		t.Fatalf("ensure v1: %v", err)
	}
	path, err := ensureSharedSystemPromptFile(dir, "v2 — upgraded prompt")
	if err != nil {
		t.Fatalf("ensure v2: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "v2 — upgraded prompt" {
		t.Fatalf("file did not refresh after content change: got %q", string(got))
	}
}

// TestEnsureSharedSystemPromptFile_EmptyDirUsesTempDir guards the
// degraded path where ccDataDir was not injected (e.g. older host
// code or test harnesses) — the shared file still lands somewhere
// writable instead of failing the spawn.
func TestEnsureSharedSystemPromptFile_EmptyDirUsesTempDir(t *testing.T) {
	path, err := ensureSharedSystemPromptFile("", "hello")
	if err != nil {
		t.Fatalf("ensure with empty dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if !strings.Contains(filepath.ToSlash(path), "/agent-prompts/cc-connect-system.md") {
		t.Errorf("unexpected fallback path: %q", path)
	}
}

// TestWriteTempAppendPromptFile_UniquePerCall covers the 1% edge case:
// when the prompt includes per-session pieces (platform formatting or
// user append) two concurrent spawns must each get their own file so
// they cannot overwrite each other's content before claude reads it.
func TestWriteTempAppendPromptFile_UniquePerCall(t *testing.T) {
	// dir is auto-cleaned by t.TempDir(), so per-file Remove is unnecessary.
	dir := t.TempDir()
	a, err := writeTempAppendPromptFile(dir, "session A")
	if err != nil {
		t.Fatalf("write A: %v", err)
	}
	b, err := writeTempAppendPromptFile(dir, "session B")
	if err != nil {
		t.Fatalf("write B: %v", err)
	}
	if a == b {
		t.Fatalf("two writeTempAppendPromptFile calls returned the same path %q "+
			"— concurrent customised sessions would overwrite each other", a)
	}

	// Files must contain their own content (no cross-talk).
	gotA, _ := os.ReadFile(a)
	gotB, _ := os.ReadFile(b)
	if string(gotA) != "session A" || string(gotB) != "session B" {
		t.Errorf("cross-talk: A=%q B=%q", string(gotA), string(gotB))
	}
}

// TestWriteTempAppendPromptFile_ReadableByOtherUser guards the
// run_as_user regression from issue #1429. os.CreateTemp defaults to
// 0600 owned by the cc-connect process user; when the agent is
// spawned as a different OS user (via run_as_user), a 0600 root-owned
// file is unreadable and the agent exits with EACCES before reading
// any prompt at all. The fix is to chmod 0o644 immediately after
// write, matching ensureSharedSystemPromptFile (which writes 0o644
// via writeFileAtomic).
//
// We assert the contract two ways: (1) the on-disk mode is 0o644 —
// any reader path bit is set, no execute bits, no setuid/sticky; and
// (2) a non-owner stat-open succeeds in O_RDONLY, which is the same
// access path the spawned agent uses when it calls os.Open on the
// file path passed via --append-system-prompt-file.
func TestWriteTempAppendPromptFile_ReadableByOtherUser(t *testing.T) {
	dir := t.TempDir()
	path, err := writeTempAppendPromptFile(dir, "session X")
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	want := os.FileMode(0o644)
	if info.Mode().Perm() != want {
		t.Fatalf("per-spawn prompt file mode = %o, want %o — run_as_user target user would get EACCES (#1429)",
			info.Mode().Perm(), want)
	}

	// Non-owner open simulates the spawned agent's read path. On root
	// the kernel bypasses the mode bits, so this only fails for a
	// truly 0o000 file. We still assert it to make the regression
	// observable on systems where the test runs as a non-root user
	// (CI matrix, dev laptops).
	if _, err := os.OpenFile(path, os.O_RDONLY, 0); err != nil {
		t.Fatalf("open O_RDONLY as a non-owner: %v — file is unreadable even for an unprivileged reader", err)
	}
}

func makeFiller(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a' + byte(i%26)
	}
	return string(b)
}

// TestHandleUserEmitsToolResult is a regression test for the bug where
// claudeSession.handleUser silently dropped tool_result content blocks
// (only logging when is_error=true) instead of emitting EventToolResult.
// Without this event, engine never sees tool output and the Feishu/Slack/
// Discord progress card never renders tool results — only the final
// assistant text reaches the user.
//
// Cases covered:
//   - string content (plain text result)
//   - array content (Anthropic SDK multi-block: [{type:"text", text:"..."}])
//   - is_error=true (exit code 1, success=false)
func TestHandleUserEmitsToolResult(t *testing.T) {
	cases := []struct {
		name        string
		raw         map[string]any
		wantResult  string
		wantCode    int
		wantSuccess bool
	}{
		{
			name: "string content",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_abc",
							"is_error":    false,
							"content":     "command output here",
						},
					},
				},
			},
			wantResult:  "command output here",
			wantCode:    0,
			wantSuccess: true,
		},
		{
			name: "array content",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_def",
							"is_error":    false,
							"content": []any{
								map[string]any{"type": "text", "text": "line one"},
								map[string]any{"type": "text", "text": "line two"},
							},
						},
					},
				},
			},
			wantResult:  "line one\nline two",
			wantCode:    0,
			wantSuccess: true,
		},
		{
			name: "error result",
			raw: map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": "toolu_err",
							"is_error":    true,
							"content":     "boom",
						},
					},
				},
			},
			wantResult:  "boom",
			wantCode:    1,
			wantSuccess: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cs := &claudeSession{
				events: make(chan core.Event, 4),
				ctx:    ctx,
			}
			cs.alive.Store(true)

			cs.handleUser(tc.raw)

			select {
			case evt := <-cs.events:
				if evt.Type != core.EventToolResult {
					t.Fatalf("event type = %q, want %q", evt.Type, core.EventToolResult)
				}
				if evt.ToolResult != tc.wantResult {
					t.Errorf("ToolResult = %q, want %q", evt.ToolResult, tc.wantResult)
				}
				if evt.ToolExitCode == nil || *evt.ToolExitCode != tc.wantCode {
					got := -1
					if evt.ToolExitCode != nil {
						got = *evt.ToolExitCode
					}
					t.Errorf("ToolExitCode = %d, want %d", got, tc.wantCode)
				}
				if evt.ToolSuccess == nil || *evt.ToolSuccess != tc.wantSuccess {
					got := false
					if evt.ToolSuccess != nil {
						got = *evt.ToolSuccess
					}
					t.Errorf("ToolSuccess = %v, want %v", got, tc.wantSuccess)
				}
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for EventToolResult — handleUser dropped the tool_result")
			}
		})
	}
}

func TestHandleUserToolResultPreservesUTF8AtTruncation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{events: make(chan core.Event, 1), ctx: ctx, toolResultMaxLen: 500}
	cs.alive.Store(true)
	// A 500-byte cut lands inside the three-byte character.
	result := strings.Repeat("a", 499) + "中" + "tail"
	cs.handleUser(map[string]any{
		"message": map[string]any{
			"content": []any{map[string]any{
				"type": "tool_result", "content": result,
			}},
		},
	})

	select {
	case event := <-cs.events:
		if event.Type != core.EventToolResult {
			t.Fatalf("event type = %q, want %q", event.Type, core.EventToolResult)
		}
		if !utf8.ValidString(event.ToolResult) {
			t.Fatalf("tool result is not valid UTF-8: %q", event.ToolResult)
		}
		if len(event.ToolResult) > 500 || !strings.HasPrefix(event.ToolResult, strings.Repeat("a", 400)) || !strings.Contains(event.ToolResult, "truncated") {
			t.Fatalf("tool result = %q, want UTF-8 prefix and notice within 500 bytes", event.ToolResult)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for tool result")
	}
}

func TestHandleUserToolResultUsesReadableDefaultBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 1), ctx: ctx}
	cs.alive.Store(true)
	result := strings.Repeat("中文😀", 1200)
	cs.handleUser(map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": result}}}})
	select {
	case event := <-cs.events:
		if !utf8.ValidString(event.ToolResult) || len(event.ToolResult) > 4000 || len(event.ToolResult) < 3000 {
			t.Fatalf("tool result length=%d valid=%v, want readable UTF-8 within 4000 bytes", len(event.ToolResult), utf8.ValidString(event.ToolResult))
		}
		if !strings.Contains(event.ToolResult, "truncated") || !strings.HasPrefix(event.ToolResult, "中文😀") {
			t.Fatalf("tool result lost content or truncation notice: %q", event.ToolResult)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for tool result")
	}
}

func TestHandleUserToolResultHonorsConfiguredBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 1), ctx: ctx, toolResultMaxLen: 800}
	cs.alive.Store(true)
	result := strings.Repeat("中文😀", 1200)
	cs.handleUser(map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": result}}}})
	event := <-cs.events
	if !utf8.ValidString(event.ToolResult) || len(event.ToolResult) > 800 || len(event.ToolResult) < 700 || !strings.Contains(event.ToolResult, "truncated") {
		t.Fatalf("configured result length=%d valid=%v text=%q", len(event.ToolResult), utf8.ValidString(event.ToolResult), event.ToolResult)
	}
}

func helperCommand(ctx context.Context, mode string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess", "--", mode)
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
	return cmd
}

// TestHelperProcess lets this test binary act as a tiny external command for
// cases that need a process with controlled lifetime semantics.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	mode := "unknown"
	for i := len(os.Args) - 1; i >= 0; i-- {
		if os.Args[i] == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "unknown" && len(os.Args) > 1 {
		// Backward-compatible fallback for tests that don't pass "--":
		// TestHelperProcess_StdinEofExit and friends invoke the helper
		// directly with the mode as the last arg.
		mode = os.Args[len(os.Args)-1]
	}
	switch mode {
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "err-then-sleep":
		_, _ = os.Stderr.WriteString("helper: starting up\n")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "stdin-eof-exit":
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	case "claude-stdin-echo":
		// Issue #1736 regression harness: act as a Claude Code stub that
		//   1. asserts --replay-user-messages is NOT in argv (its presence
		//      would make the CLI exit after the first message and break
		//      `/compact`, `/clear`, `/resume`).
		//   2. emits a system + result event on startup so cc-connect
		//      recognises the session as live.
		//   3. reads stdin line-by-line, treating each line as a new user
		//      turn, and replies with a `type:"result"` event containing
		//      the line's text — proving the process stayed alive across
		//      turns instead of exiting after the first one.
		//   4. exits cleanly only when stdin closes (which is exactly how
		//      cc-connect's Close() and the #1338 idle reaper will end
		//      the session).
		for _, a := range os.Args {
			if a == "--replay-user-messages" {
				_, _ = os.Stderr.WriteString("HELPER: --replay-user-messages unexpectedly present in argv\n")
				os.Exit(3)
			}
		}
		// Args layout reminder: the helper is invoked via
		//   test_bin -test.run=TestHelperProcess -- claude-stdin-echo <innerArgs...> <outerArgs...>
		// so the mode token (the value after "--") is the second-to-last
		// element, not the last one. Walk from the end backwards until we
		// hit it. Falling back to os.Args[1] is harmless if "--" is
		// missing (the earlier helperCommand usage relies on it).
		mode := "unknown"
		for i := len(os.Args) - 1; i >= 0; i-- {
			if os.Args[i] == "--" && i+1 < len(os.Args) {
				mode = os.Args[i+1]
				break
			}
		}
		_, _ = os.Stderr.WriteString("HELPER start mode=" + mode + " argvLen=" + itoa(len(os.Args)) + "\n")
		if mode != "claude-stdin-echo" {
			_, _ = os.Stderr.WriteString("HELPER: unexpected mode token; exiting\n")
			os.Exit(2)
		}
		_, _ = os.Stdout.WriteString(`{"type":"system","subtype":"init","session_id":"helper-keepalive"}` + "\n")
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 1*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				continue
			}
			// cc-connect's Send() wraps every user message in the
			// envelope `{"type":"user","message":{"role":"user","content":"<text>"}}`.
			// Unwrap it so the echoed `result` field carries the human-
			// readable text and the regression test can assert ordering
			// against its expected slice without false negatives caused by
			// JSON quoting.
			turnText := line
			var envelope struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
				Message   struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"message"`
			}
			_ = json.Unmarshal([]byte(line), &envelope)
			if envelope.Type == "control_request" {
				mode := os.Getenv("CC_CONNECT_TEST_SETTINGS_MODE")
				if mode == "ignore" {
					continue
				}
				subtype := "success"
				if mode == "error" {
					subtype = "error"
				}
				resp, _ := json.Marshal(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    subtype,
						"request_id": envelope.RequestID,
						"error":      "test-credential-must-not-leak",
						"response": map[string]any{
							"applied": map[string]any{"effort": "xhigh"},
						},
					},
				})
				if mode == "malformed" {
					resp = []byte("incomplete settings response")
				}
				if mode == "renamed" {
					resp = bytes.Replace(resp, []byte("control_response"), []byte("settings_response"), 1)
				}
				_, _ = os.Stdout.Write(append(resp, '\n'))
				continue
			}
			if envelope.Type == "user" {
				switch c := envelope.Message.Content.(type) {
				case string:
					turnText = c
				case []any:
					var parts []string
					for _, item := range c {
						m, ok := item.(map[string]any)
						if !ok {
							continue
						}
						if t, ok := m["text"].(string); ok {
							parts = append(parts, t)
						}
					}
					turnText = strings.Join(parts, "\n")
				}
			}
			// Echo every turn back as a result event so the test
			// can assert the live process saw each one. Use json.Marshal
			// to keep escaping correct for any character class.
			payload, _ := json.Marshal(map[string]any{
				"type":    "result",
				"result":  "echo: " + turnText,
				"isError": false,
			})
			_, _ = os.Stdout.Write(payload)
			_, _ = os.Stdout.Write([]byte("\n"))
		}
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func TestRouterSessionKeepsVerboseForStreamJSON(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs, err := newClaudeSession(ctx, t.TempDir(), os.Args[0],
		[]string{"-test.run=TestHelperProcess", "--", "sleep"}, "", "", "", "", "default", "", "", nil, nil, nil,
		[]string{"GO_WANT_HELPER_PROCESS=1", "ANTHROPIC_BASE_URL=http://127.0.0.1:3456"}, "",
		core.SpawnOptions{}, 0, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	if !slices.Contains(cs.cmd.Args, "--verbose") {
		t.Fatalf("router session omitted --verbose: %v", cs.cmd.Args)
	}
}

func TestReadLoopSkipsVerboseTextBeforeJSON(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 2), ctx: ctx}
	cs.alive.Store(true)
	cs.handleReadLoopLine("verbose: connecting to router")
	cs.handleReadLoopLine(`{"type":"result","subtype":"success","num_turns":1,"result":"router reply","session_id":"router-session"}`)
	select {
	case event := <-cs.events:
		if event.Type != core.EventResult || event.Content != "router reply" {
			t.Fatalf("event after verbose text = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("JSON result was lost after verbose text")
	}
}

// TestNewClaudeSession_NoReplayFlagKeepsProcessAlive is the regression
// test for issue #1736. Before the fix, newClaudeSession passed
// --replay-user-messages to Claude Code, which drained stdin and exited
// after each turn. That made /compact (and any other in-session slash
// command) unreachable. The fix removes the flag; Claude Code then
// keeps reading stdin until either Close() or agent_session_idle_timeout_mins
// (#1338) reaps it.
//
// We verify both halves:
//
//	(a) the helper process (standing in for Claude Code) reports a
//	    missing --replay-user-messages in argv via a non-zero exit,
//	(b) the session can drive 100+ messages through the live process
//	    with /compact / /clear / /resume interleaved and the process
//	    echoes every one of them back, proving keep-alive works.
func TestNewClaudeSession_NoReplayFlagKeepsProcessAlive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Build the helper command directly so the test does not depend on
	// any particular agent/session.go code path that would mask the flag.
	helperPath, err := exec.LookPath(os.Args[0])
	if err != nil {
		t.Fatalf("cannot locate test binary: %v", err)
	}
	bin := helperPath
	helperArgs := []string{
		"-test.run=TestHelperProcess",
		"--", "claude-stdin-echo",
	}
	helpEnv := append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")

	// Sanity: the helper itself asserts --replay-user-messages is not
	// present in argv. Run it once and verify the helper exits 0.
	probe := exec.CommandContext(ctx, bin, helperArgs...)
	probe.Env = helpEnv
	var probeStderr bytes.Buffer
	probe.Stderr = &probeStderr
	probe.Stdin = strings.NewReader("")
	if err := probe.Run(); err != nil {
		t.Fatalf("helper probe failed: %v\nstderr=%s", err, probeStderr.String())
	}

	workDir := t.TempDir()

	// Spawn newClaudeSession directly so we exercise the exact code path
	// that decides innerArgs/outerArgs. We bypass newClaudeSession's
	// permission-mode / system-prompt / plugin-dir machinery — they are
	// orthogonal to the flag under test.
	spawnOpts := core.SpawnOptions{}
	// The helper is the same Go test binary running TestHelperProcess in
	// helper mode; without GO_WANT_HELPER_PROCESS=1 the child would just
	// execute the parent test suite and exit immediately, never reaching
	// the helper branch.
	cs, err := newClaudeSession(
		ctx,
		workDir,
		bin,
		helperArgs,                           // cliExtraArgs (forwarded into allArgs)
		"",                                   // cmdArgsFlag (no wrapper bundling)
		"",                                   // model
		"",                                   // effort
		"",                                   // sessionID (truly fresh)
		"default",                            // mode
		"",                                   // systemPrompt
		"",                                   // appendSystemPrompt
		nil,                                  // allowedTools
		nil,                                  // disallowedTools
		nil,                                  // pluginDirs
		[]string{"GO_WANT_HELPER_PROCESS=1"}, // extraEnv: route child into helper branch
		"",                                   // platformPrompt
		spawnOpts,
		0,  // maxContextTokens
		0,  // ctxWindowTokens
		"", // ccDataDir (lets ensureSharedSystemPromptFile fall back to TempDir)
		"", // lang
	)
	if err != nil {
		t.Fatalf("newClaudeSession: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	// Wait for the system event so we know the helper is alive.
	// claudeSession.handleSystem emits EventText carrying the session id
	// when a `type:"system"` event with a session_id field arrives.
	startDeadline := time.After(5 * time.Second)
	for cs.CurrentSessionID() != "helper-keepalive" {
		select {
		case <-cs.Events():
			// drain
		case <-startDeadline:
			t.Fatalf("session id never set; helper did not emit a system event (alive=%v)", cs.Alive())
			return
		}
	}

	// Drive 100 normal messages + the three slash commands interleaved.
	// Issue #1736 expected behaviour: every one of these reaches the live
	// process and the process echoes it back. With --replay-user-messages
	// the process would have exited after the first message and the
	// remaining sends would fail with "session process is not running".
	plan := []string{}
	for i := 0; i < 100; i++ {
		plan = append(plan, "regular message "+itoa(i))
	}
	// Interleave the slash commands in the middle so the regression is
	// sensitive to keep-alive surviving a normal-message burst as well.
	plan = append(plan, "/compact", "/clear", "/resume")

	gotResults := 0
	for i, msg := range plan {
		if err := cs.Send(msg, "msg-"+itoa(i), nil, nil); err != nil {
			t.Fatalf("Send #%d (%q) failed: %v", i, msg, err)
		}
		if !cs.Alive() {
			t.Fatalf("session died after message #%d (%q) — the helper exited when it should have stayed alive", i, msg)
		}
	}

	// Drain echoed results until we have at least len(plan) of them or
	// time out. The helper echoes one `result` event per line written to
	// stdin.
	deadline := time.After(15 * time.Second)
	for gotResults < len(plan) {
		select {
		case ev, ok := <-cs.Events():
			if !ok {
				t.Fatalf("event channel closed after %d results; helper exited early (alive=%v)", gotResults, cs.Alive())
			}
			if ev.Type == core.EventResult {
				if !strings.HasPrefix(ev.Content, "echo: ") {
					t.Fatalf("result #%d = %q, want echo prefix", gotResults, ev.Content)
				}
				want := plan[gotResults]
				if ev.Content != "echo: "+want {
					t.Fatalf("result #%d = %q, want %q (order must be preserved across turns)", gotResults, ev.Content, "echo: "+want)
				}
				gotResults++
			}
		case <-deadline:
			t.Fatalf("only received %d/%d echoes within 15s", gotResults, len(plan))
		}
	}

	// Final assertion: the helper is still alive after 100+ messages.
	// Close() will send stdin EOF and the helper will exit cleanly.
	if !cs.Alive() {
		t.Fatal("helper died before Close() — keep-alive contract violated")
	}
	// The helper answered the startup get_settings request before echoing
	// any turn, so the applied effort is known by now.
	if got := cs.GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("GetReasoningEffort() = %q, want applied effort %q", got, "xhigh")
	}
}

// itoa avoids strconv import noise in the test body.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// TestScanTranscriptForUsage covers the cold-resume recovery path. Every
// `--resume` spawns a fresh claudeSession with no usage, so without this the
// first auto-compress decision of every resumed process fell back to the
// text-length heuristic.
// writeFixture writes a transcript fixture and returns its path.
func writeFixture(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

// TestClaudeUsageFromTranscriptLine covers the per-line parse, including the
// two shapes that must NOT yield a value: a non-assistant line, and an
// assistant line whose usage is the all-zero block MiniMax-M3 sends.
func TestClaudeUsageFromTranscriptLine(t *testing.T) {
	t.Run("assistant with real usage", func(t *testing.T) {
		line := []byte(`{"type":"assistant","message":{"model":"MiniMax-M3",` +
			`"usage":{"input_tokens":146,"cache_creation_input_tokens":0,` +
			`"cache_read_input_tokens":38802,"output_tokens":9}}}`)
		u := claudeUsageFromTranscriptLine(line, 0)
		if u == nil {
			t.Fatal("expected usage, got nil")
		}
		if u.UsedTokens != 146+38802 {
			t.Errorf("UsedTokens = %d, want %d", u.UsedTokens, 146+38802)
		}
		if u.ContextWindow != 200000 {
			t.Errorf("ContextWindow = %d, want 200000 for MiniMax-M3", u.ContextWindow)
		}
	})

	t.Run("assistant with the all-zero usage MiniMax streams", func(t *testing.T) {
		line := []byte(`{"type":"assistant","message":{"model":"MiniMax-M3",` +
			`"usage":{"input_tokens":0,"output_tokens":0,"service_tier":"standard"}}}`)
		if u := claudeUsageFromTranscriptLine(line, 0); u != nil {
			t.Fatalf("all-zero usage must not produce a snapshot, got %+v", u)
		}
	})

	t.Run("non-assistant line", func(t *testing.T) {
		line := []byte(`{"type":"user","message":{"role":"user","content":"hi"},"usage":{"input_tokens":5}}`)
		if u := claudeUsageFromTranscriptLine(line, 0); u != nil {
			t.Fatalf("user line must not produce a snapshot, got %+v", u)
		}
	})

	t.Run("malformed json", func(t *testing.T) {
		if u := claudeUsageFromTranscriptLine([]byte(`not json`), 0); u != nil {
			t.Fatalf("garbage must not produce a snapshot, got %+v", u)
		}
	})
}

// TestTailUsageFromTranscript asserts the tail reader returns the LAST usable
// record — the whole point of the mechanism is that the newest per-call number
// wins, not the largest or the first.
func TestTailUsageFromTranscript(t *testing.T) {
	path := writeFixture(t, []string{
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":100,"cache_read_input_tokens":900}}}`,
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":0,"output_tokens":0}}}`,
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":146,"cache_read_input_tokens":38802}}}`,
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":120,"cache_read_input_tokens":38948}}}`,
	})

	u, found := tailUsageFromTranscript(path, 1<<20, 0)
	if !found {
		t.Fatal("found = false, want true (file is readable)")
	}
	if u == nil {
		t.Fatal("expected usage, got nil")
	}
	if want := 120 + 38948; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d (the LAST record, not the largest)", u.UsedTokens, want)
	}
}

// TestTailUsageFromTranscript_LineSpanningChunks is the case that breaks a
// naive tail reader: a single transcript line larger than the read chunk. Tool
// results embed whole file contents, so this is the common case in real
// sessions, not an edge case.
func TestTailUsageFromTranscript_LineSpanningChunks(t *testing.T) {
	huge := strings.Repeat("x", 12<<20) // one line far larger than any read window
	path := writeFixture(t, []string{
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":111,"cache_read_input_tokens":222}}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + huge + `"}]}}`,
	})

	u, found := tailUsageFromTranscript(path, 1<<30, 0)
	if !found {
		t.Fatal("found = false, want true")
	}
	if u == nil {
		t.Fatal("expected the pre-huge-line record to be found by walking back past the oversized line")
	}
	if want := 111 + 222; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d", u.UsedTokens, want)
	}
}

// TestTailUsageFromTranscript_BoundedWindow asserts the window argument is a
// real ceiling: a record outside it reports "readable but nothing found" rather
// than being reached by a silent wider search.
func TestTailUsageFromTranscript_BoundedWindow(t *testing.T) {
	path := writeFixture(t, []string{
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":111,"cache_read_input_tokens":222}}}`,
		`{"type":"user","message":{"role":"user","content":"` + strings.Repeat("y", 5000) + `"}}`,
	})

	u, found := tailUsageFromTranscript(path, 256, 0) // window far too small
	if !found {
		t.Error("found = false, want true — the file WAS readable, there was just nothing usable in the window")
	}
	if u != nil {
		t.Errorf("expected nil within a 256-byte window, got %+v", u)
	}
}

// TestTailUsageFromTranscript_MissingFile asserts unreadable is distinguishable
// from readable-but-empty: callers log differently, and the auto-compress
// decision treats them differently.
func TestTailUsageFromTranscript_MissingFile(t *testing.T) {
	u, found := tailUsageFromTranscript(filepath.Join(t.TempDir(), "nope.jsonl"), 1<<20, 0)
	if found {
		t.Error("found = true for a missing file, want false")
	}
	if u != nil {
		t.Errorf("expected nil for a missing file, got %+v", u)
	}
}

// TestTailUsageFromTranscript_NoAssistantUsage asserts a transcript with no
// usable assistant record yields nil rather than a zero snapshot — a zero
// snapshot would look like "exactly 0 tokens used" to auto-compress.
func TestTailUsageFromTranscript_NoAssistantUsage(t *testing.T) {
	path := writeFixture(t, []string{
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		`{"type":"assistant","message":{"model":"m","usage":{"input_tokens":0,"output_tokens":1}}}`,
	})
	u, found := tailUsageFromTranscript(path, 1<<20, 0)
	if !found {
		t.Error("found = false, want true")
	}
	if u != nil {
		t.Fatalf("expected nil when no assistant record carries usage, got %+v", u)
	}
}

// TestHandleResultUsesTranscriptTailWhenAssistantEmpty is the end-to-end
// reproduction of the reported bug: MiniMax-M3 streams an EMPTY usage block on
// every assistant event, so handleAssistant writes nothing. The result event's
// own usage is an aggregate that overstates the prompt (it sums cache_read
// across sub-calls), so the fix reads the exact per-call figure from the
// transcript instead.
func TestHandleResultUsesTranscriptTailWhenAssistantEmpty(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A transcript with a per-call record, plus an aggregate that is larger —
	// the aggregate must NOT be what gets stored.
	path := writeFixture(t, []string{
		`{"type":"assistant","message":{"model":"MiniMax-M3","usage":{"input_tokens":220,"cache_read_input_tokens":38157}}}`,
	})

	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx, workDir: t.TempDir()}
	cs.sessionID.Store("mini-sess")
	cs.alive.Store(true)
	cs.activeModel.Store("MiniMax-M3")
	cs.transcriptOverride = path

	// 1) The empty assistant usage MiniMax sends — must write nothing.
	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"model": "MiniMax-M3",
			"usage": map[string]any{"input_tokens": float64(0), "output_tokens": float64(0)},
		},
	})
	if u := cs.GetContextUsage(); u != nil {
		t.Fatalf("empty assistant usage must not write lastUsage, got %+v", u)
	}

	// 2) The result event carries an AGGREGATE (larger) plus output tokens.
	cs.handleResult(map[string]any{
		"type":       "result",
		"result":     "done",
		"session_id": "mini-sess",
		"usage": map[string]any{
			"input_tokens":                float64(38029),
			"cache_creation_input_tokens": float64(0),
			"cache_read_input_tokens":     float64(76019),
			"output_tokens":               float64(212),
		},
	})

	u := cs.GetContextUsage()
	if u == nil {
		t.Fatal("expected a snapshot from the transcript tail, got nil")
	}
	if want := 220 + 38157; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d (the transcript per-call figure, NOT the %d aggregate)",
			u.UsedTokens, want, 38029+76019)
	}
	if u.InputTokens != 220 {
		t.Errorf("InputTokens = %d, want 220", u.InputTokens)
	}
	if u.CachedInputTokens != 38157 {
		t.Errorf("CachedInputTokens = %d, want 38157", u.CachedInputTokens)
	}
	if src := cs.GetUsageSource(); src != "transcript" {
		t.Errorf("usage source = %q, want %q", src, "transcript")
	}
	// output_tokens is additive and still comes from the result event.
	if u.OutputTokens != 212 {
		t.Errorf("OutputTokens = %d, want 212", u.OutputTokens)
	}
}

// TestHandleResultKeepsLiveAssistantUsage guards the other half: on a provider
// that DOES report per-call usage (Claude / DeepSeek), the live in-process
// snapshot wins and neither the transcript nor the aggregate replaces it.
func TestHandleResultKeepsLiveAssistantUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The transcript here records a DIFFERENT (older) value; if the live path
	// is working, it must not be what ends up stored.
	path := writeFixture(t, []string{
		`{"type":"assistant","message":{"model":"deepseek-flash","usage":{"input_tokens":100,"cache_read_input_tokens":200}}}`,
	})

	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx, workDir: t.TempDir()}
	cs.sessionID.Store("live-sess")
	cs.alive.Store(true)
	cs.activeModel.Store("deepseek-flash")
	cs.transcriptOverride = path

	cs.handleAssistant(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"model": "deepseek-flash",
			"usage": map[string]any{
				"input_tokens":            float64(271),
				"cache_read_input_tokens": float64(224768),
				"output_tokens":           float64(1),
			},
		},
	})
	before := cs.GetContextUsage()
	if before == nil || before.UsedTokens != 271+224768 {
		t.Fatalf("precondition: expected live snapshot %d, got %+v", 271+224768, before)
	}

	cs.handleResult(map[string]any{
		"type":       "result",
		"result":     "done",
		"session_id": "live-sess",
		"usage": map[string]any{
			"input_tokens":            float64(1744),
			"cache_read_input_tokens": float64(204544),
			"output_tokens":           float64(406),
		},
	})

	u := cs.GetContextUsage()
	if u == nil {
		t.Fatal("lastUsage disappeared")
	}
	if u.UsedTokens != 271+224768 {
		t.Errorf("live per-call snapshot was replaced: UsedTokens = %d, want %d",
			u.UsedTokens, 271+224768)
	}
	if src := cs.GetUsageSource(); src != "event" {
		t.Errorf("usage source = %q, want %q", src, "event")
	}
	if u.OutputTokens != 406 {
		t.Errorf("OutputTokens = %d, want 406 (result is authoritative for output)", u.OutputTokens)
	}
}

func TestHandleControlRequest_HookAskSurvivesBypass(t *testing.T) {
	for _, mode := range []string{"bypassPermissions", "acceptEdits", "dontAsk"} {
		t.Run(mode, func(t *testing.T) {
			var written bytes.Buffer
			cs := &claudeSession{
				ctx: context.Background(), events: make(chan core.Event, 1),
				stdin: testPermissionWriter{&written}, ccHooks: newCCPermissionHookRunner(t.TempDir()),
			}
			cs.alive.Store(true)
			cs.setPermissionMode(mode)
			cs.handleControlRequest(map[string]any{
				"request_id": "hook-ask",
				"request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Write",
					"input":                      map[string]any{"file_path": "example.txt", "content": "example"},
					"decision_reason_type":       "hook",
					"decision_reason":            "Confirm the example edit",
					"decision_reason_hook_event": "PreToolUse",
				},
			})
			if mode == "dontAsk" {
				if len(cs.events) != 0 || !strings.Contains(written.String(), `"behavior":"deny"`) {
					t.Fatalf("dontAsk must still deny; response = %s", &written)
				}
				return
			}
			select {
			case evt := <-cs.events:
				if evt.Type != core.EventPermissionRequest || evt.RequestID != "hook-ask" || !evt.PermissionRequiresReview || written.Len() != 0 {
					t.Fatalf("expected a pending hook request; event = %#v, response = %s", evt, &written)
				}
			default:
				t.Fatalf("hook request was not surfaced; response = %s", &written)
			}
		})
	}
}

type testPermissionWriter struct{ io.Writer }

func (testPermissionWriter) Close() error { return nil }

// TestHandleSubagentMessagesAreProgressNotAnswer feeds the stream Claude Code
// 2.1.280 emits with CLAUDE_CODE_FORWARD_SUBAGENT_TEXT=1 for a background
// subagent: task_started, its messages tagged with the Agent tool call's id
// (some arriving after the main turn's result), and task_notification. They
// must all become EventSubagent for that id, the reply must be the main
// agent's text alone, and the subagent's usage must not drive ctx.
func TestHandleSubagentMessagesAreProgressNotAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{
		events: make(chan core.Event, 32),
		ctx:    ctx,
	}
	cs.alive.Store(true)

	const id = "toolu_01Jyy9tzpuhsWXACspyZYxcc"
	const parent = `"parent_tool_use_id":"` + id + `","session_id":"s"`
	for _, line := range []string{
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Agent","input":{"description":"Background loop task","subagent_type":"general-purpose","prompt":"Run the loop","run_in_background":true}}]},"parent_tool_use_id":null,"session_id":"s"}`,
		`{"type":"system","subtype":"task_started","task_id":"a1536c58b60c0ef78","tool_use_id":"` + id + `","description":"Background loop task","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"Run the loop","session_id":"s"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":[{"type":"text","text":"Async agent launched successfully."}]}]},"parent_tool_use_id":null,"session_id":"s"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"LAUNCHED"}]},"parent_tool_use_id":null,"session_id":"s"}`,
		`{"type":"result","subtype":"success","is_error":false,"num_turns":2,"result":"LAUNCHED","session_id":"s","usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Run the loop"}]},` + parent + `}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Loop it.","signature":"x"}]},` + parent + `}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_sub","name":"Bash","input":{"command":"for i in 1 2 3 4; do echo BG-STEP-$i; sleep 8; done"}}]},` + parent + `}`,
		`{"type":"system","subtype":"task_started","task_id":"bsxyw0fk0","owned_by_subagent":true,"tool_use_id":"toolu_sub","description":"Run background task","is_backgrounded":true,"task_type":"local_bash","session_id":"s"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_sub","content":"Command running in background"}]},` + parent + `}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"BG-FINAL"}],"usage":{"input_tokens":10,"cache_creation_input_tokens":17722,"cache_read_input_tokens":0,"output_tokens":5}},` + parent + `}`,
		`{"type":"system","subtype":"task_notification","task_id":"bsxyw0fk0","tool_use_id":"toolu_sub","status":"completed","summary":"Background command completed","session_id":"s"}`,
		`{"type":"system","subtype":"task_notification","task_id":"a1536c58b60c0ef78","tool_use_id":"` + id + `","status":"completed","summary":"BG-FINAL","session_id":"s"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Result: BG-FINAL"}]},"parent_tool_use_id":null,"session_id":"s"}`,
	} {
		cs.handleReadLoopLine(line)
	}

	var got []string
	for len(cs.events) > 0 {
		evt := <-cs.events
		switch evt.Type {
		case core.EventSubagent:
			sub := evt.Subagent
			if sub.ID != id || evt.Metadata[core.MetaParentToolUseID] != id {
				t.Errorf("subagent event for %q (tag %v), want %q", sub.ID, evt.Metadata[core.MetaParentToolUseID], id)
			}
			switch sub.Phase {
			case core.SubagentStarted:
				got = append(got, fmt.Sprintf("started:%s/%s bg=%t prompt=%s", sub.Kind, sub.Title, sub.Background, sub.Prompt))
			case core.SubagentStep:
				got = append(got, "step:"+string(sub.Step.Kind)+":"+sub.Step.Tool+":"+sub.Step.Text)
			case core.SubagentFinished:
				got = append(got, "finished:"+sub.Status+":"+sub.Summary)
			}
		case core.EventToolUse:
			got = append(got, "tool_use:"+evt.ToolName)
		case core.EventToolResult:
			got = append(got, "tool_result:"+evt.ToolResult)
		case core.EventText:
			if evt.Content != "" {
				got = append(got, "text:"+evt.Content)
			}
		case core.EventResult:
			got = append(got, "result:"+evt.Content)
		default:
			got = append(got, string(evt.Type)+":"+evt.Content)
		}
	}
	want := []string{
		"tool_use:Agent",
		"started:general-purpose/Background loop task bg=true prompt=Run the loop",
		"tool_result:Async agent launched successfully.",
		"text:LAUNCHED",
		"result:LAUNCHED",
		"step:thinking::Loop it.",
		// Tool input stays structured, like the main agent's (renderers format it).
		`step:tool_use:Bash:{"command":"for i in 1 2 3 4; do echo BG-STEP-$i; sleep 8; done"}`,
		"step:info::BG-FINAL",
		"finished:completed:BG-FINAL",
		"text:Result: BG-FINAL",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if cs.lastUsage != nil {
		t.Fatalf("lastUsage = %#v, want nil: subagent usage must not drive ctx", cs.lastUsage)
	}
}

// TestForegroundSubagentClosesOnItsToolResult covers a subagent the main
// agent waits for: when the Agent tool call returns, its card closes even
// without a task_notification, and a woken subagent's task_started does not
// repeat the notification it was woken by as its task.
func TestForegroundSubagentClosesOnItsToolResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 16), ctx: ctx}
	cs.alive.Store(true)

	for _, line := range []string{
		`{"type":"system","subtype":"task_started","task_id":"t1","tool_use_id":"toolu_fg","description":"Simple math","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent","prompt":"2+3?","session_id":"s"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_fg","is_error":true,"content":"boom"}]},"parent_tool_use_id":null,"session_id":"s"}`,
		`{"type":"system","subtype":"task_started","task_id":"t1","tool_use_id":"toolu_fg","description":"Simple math","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent","prompt":"<task-notification>...</task-notification>","session_id":"s"}`,
	} {
		cs.handleReadLoopLine(line)
	}
	var got []string
	for len(cs.events) > 0 {
		evt := <-cs.events
		if evt.Type != core.EventSubagent {
			continue
		}
		got = append(got, string(evt.Subagent.Phase)+":"+evt.Subagent.Status+":"+evt.Subagent.Prompt)
	}
	want := []string{"started::2+3?", "finished:failed:", "started::"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("subagent events = %q, want %q", got, want)
	}
}

// TestHandleSidechainWithoutParentIsSuppressed ensures an assistant or user
// frame marked isSidechain=true without parent_tool_use_id cannot leak into
// foreground reply/progress events or overwrite the main session's lastUsage.
func TestHandleSidechainWithoutParentIsSuppressed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{events: make(chan core.Event, 16), ctx: ctx}
	cs.alive.Store(true)

	cs.handleReadLoopLine(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"FG-ANSWER"}],"usage":{"input_tokens":120,"cache_creation_input_tokens":30,"cache_read_input_tokens":50,"output_tokens":1}},"parent_tool_use_id":null,"session_id":"s"}`)

	if len(cs.events) != 1 {
		t.Fatalf("foreground event count = %d, want 1", len(cs.events))
	}
	evt := <-cs.events
	if evt.Type != core.EventText || evt.Content != "FG-ANSWER" {
		t.Fatalf("foreground event = %#v, want EventText FG-ANSWER", evt)
	}
	wantUsage := cs.GetContextUsage()
	if wantUsage == nil || wantUsage.UsedTokens != 200 {
		t.Fatalf("precondition lastUsage = %+v, want UsedTokens=200", wantUsage)
	}

	// Sidechain assistant & user frames without parent_tool_use_id must be suppressed.
	cs.handleReadLoopLine(`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"sidechain thought"},{"type":"tool_use","id":"toolu_sc","name":"Bash","input":{"command":"pwd"}},{"type":"text","text":"SIDECHAIN-TEXT"}],"usage":{"input_tokens":9999,"cache_creation_input_tokens":1000,"cache_read_input_tokens":2000,"output_tokens":9}},"session_id":"s"}`)
	cs.handleReadLoopLine(`{"type":"user","isSidechain":true,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_sc","content":"sidechain output"}]},"parent_tool_use_id":null,"session_id":"s"}`)

	if len(cs.events) != 0 {
		var leaked []core.Event
		for len(cs.events) > 0 {
			leaked = append(leaked, <-cs.events)
		}
		t.Fatalf("sidechain without parent leaked events: %+v", leaked)
	}

	gotUsage := cs.GetContextUsage()
	if gotUsage == nil || *gotUsage != *wantUsage {
		t.Fatalf("lastUsage changed after sidechain frame: got %+v, want %+v", gotUsage, wantUsage)
	}

	// Parent-tagged sidechain messages still route as subagent progress without
	// affecting foreground text or lastUsage.
	cs.handleReadLoopLine(`{"type":"assistant","isSidechain":true,"parent_tool_use_id":"toolu_parent","message":{"role":"assistant","content":[{"type":"text","text":"SUBAGENT-PROGRESS"}],"usage":{"input_tokens":5000,"output_tokens":3}},"session_id":"s"}`)
	if len(cs.events) != 1 {
		t.Fatalf("parent-tagged sidechain event count = %d, want 1", len(cs.events))
	}
	subEvt := <-cs.events
	if subEvt.Type != core.EventSubagent || subEvt.Subagent == nil || subEvt.Subagent.ID != "toolu_parent" || subEvt.Subagent.Step.Text != "SUBAGENT-PROGRESS" {
		t.Fatalf("parent-tagged sidechain event = %#v, want EventSubagent for toolu_parent", subEvt)
	}
	gotUsage = cs.GetContextUsage()
	if gotUsage == nil || *gotUsage != *wantUsage {
		t.Fatalf("lastUsage changed after parent-tagged sidechain frame: got %+v, want %+v", gotUsage, wantUsage)
	}
}

func TestHandleSubagentExtendedTaskTypesAndCorrelation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 64), ctx: ctx}
	cs.alive.Store(true)

	for _, line := range []string{
		`{"type":"system","subtype":"task_started","task_id":"bash1","task_type":"local_bash","description":"sleep 5","is_backgrounded":true}`,
		`{"type":"system","subtype":"task_started","task_id":"mon1","task_type":"monitor","description":"watch","is_backgrounded":true}`,
		`{"type":"system","subtype":"task_started","task_id":"rbash1","task_type":"remote_bash","description":"remote build","is_backgrounded":true}`,
		`{"type":"system","subtype":"task_started","task_id":"cron1","task_type":"cron","description":"nightly","is_backgrounded":true}`,
		`{"type":"system","subtype":"task_started","task_id":"tm-1","task_type":"in_process_teammate","name":"reviewer","prompt":"Review the patch"}`,
		`{"type":"system","subtype":"task_progress","task_id":"tm-1","last_tool_name":"Read","description":"Reading session.go"}`,
		`{"type":"system","subtype":"task_progress","task_id":"tm-1","last_tool_name":"Read","description":"Reading session.go"}`,
		`{"type":"assistant","agent_id":"tm-1","message":{"role":"assistant","content":[{"type":"text","text":"Looks solid"}]},"session_id":"s"}`,
		`{"type":"system","subtype":"task_progress","task_id":"tm-1","last_tool_name":"Grep","description":"Grepping tests"}`,
		`{"type":"system","subtype":"task_progress","task_id":"tm-1","summary":"Verified 2 files"}`,
		`{"type":"system","subtype":"task_notification","task_id":"tm-1","status":"completed","summary":"LGTM"}`,
		`{"type":"system","subtype":"task_started","task_id":"ra-1","tool_use_id":"toolu_ra_1","task_type":"remote_agent","description":"Remote runner","prompt":"Run suite"}`,
		`{"type":"system","subtype":"task_notification","task_id":"ra-1","status":"completed","summary":"first pass"}`,
		`{"type":"system","subtype":"task_started","task_id":"ra-1","tool_use_id":"toolu_ra_2","task_type":"remote_agent","description":"Remote runner","prompt":"Re-run"}`,
		`{"type":"assistant","parent_tool_use_id":"toolu_ra_2","message":{"role":"assistant","content":[{"type":"text","text":"rerunning"}]},"session_id":"s"}`,
		`{"type":"system","subtype":"task_updated","task_id":"ra-1","status":"failed","error":"timeout"}`,
		`{"type":"system","subtype":"task_updated","task_id":"ra-1","status":"running","description":"Remote runner resumed"}`,
		`{"type":"system","subtype":"task_updated","task_id":"ra-1","status":"cancelled"}`,
		`{"type":"system","subtype":"task_started","task_id":"wf-t1","task_type":"local_workflow","description":"wf step"}`,
		`{"type":"system","subtype":"task_started","task_id":"wf-t2","task_type":"workflow","description":"wf outer"}`,
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"LEAK_TEXT"},{"type":"tool_use","id":"leak_tool","name":"Bash","input":{"command":"echo leak"}}],"usage":{"input_tokens":500,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":50}},"session_id":"s"}`,
	} {
		cs.handleReadLoopLine(line)
	}

	var got []string
	for len(cs.events) > 0 {
		evt := <-cs.events
		if evt.Type != core.EventSubagent {
			t.Fatalf("unexpected non-subagent event leaked: %+v", evt)
		}
		sub := evt.Subagent
		switch sub.Phase {
		case core.SubagentStarted:
			got = append(got, fmt.Sprintf("started:%s:%s/%s bg=%t prompt=%s", sub.ID, sub.Kind, sub.Title, sub.Background, sub.Prompt))
		case core.SubagentStep:
			got = append(got, fmt.Sprintf("step:%s:%s:%s:%s", sub.ID, sub.Step.Kind, sub.Step.Tool, sub.Step.Text))
		case core.SubagentFinished:
			got = append(got, fmt.Sprintf("finished:%s:%s:%s", sub.ID, sub.Status, sub.Summary))
		}
	}

	want := []string{
		"started:tm-1:teammate/reviewer bg=true prompt=Review the patch",
		"step:tm-1:tool_use:Read:Reading session.go",
		"step:tm-1:info::Looks solid",
		"step:tm-1:info::Verified 2 files",
		"finished:tm-1:completed:LGTM",
		"started:toolu_ra_1:remote_agent/Remote runner bg=true prompt=Run suite",
		"finished:toolu_ra_1:completed:first pass",
		"started:toolu_ra_1:remote_agent/Remote runner bg=true prompt=",
		"step:toolu_ra_1:info::rerunning",
		"finished:toolu_ra_1:failed:timeout",
		"started:toolu_ra_1:/Remote runner resumed bg=true prompt=",
		"finished:toolu_ra_1:cancelled:",
		"started:wf-t1:local_workflow/wf step bg=false prompt=",
		"started:wf-t2:workflow/wf outer bg=false prompt=",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("subagent events =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if cs.lastUsage != nil {
		t.Fatalf("unparented sidechain overwrote lastUsage: %#v", cs.lastUsage)
	}
}
