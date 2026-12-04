package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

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
		"type":              "result",
		"result":            "done",
		"session_id":        "test-session",
		"queued_turn_count": float64(2),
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
	if evt.PendingTurns != 2 {
		t.Errorf("PendingTurns = %d, want 2", evt.PendingTurns)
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

	mode := os.Args[len(os.Args)-1]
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
	default:
		os.Exit(2)
	}
}

func TestHandleResultMarksError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.sessionID.Store("test-session")
	cs.alive.Store(true)

	cs.handleResult(map[string]any{
		"type":     "result",
		"result":   "API Error: 400 messages.3.content.3: The image is too large",
		"is_error": true,
	})

	evt := <-cs.events
	if !evt.IsError {
		t.Fatal("IsError = false, want true for an error result")
	}
	if !strings.Contains(evt.Content, "400") {
		t.Fatalf("content = %q, want the API error text", evt.Content)
	}
}

func TestSanitizeAgentStderrDropsModelRegistryNoise(t *testing.T) {
	raw := "[claude-code:unrecognized_model] {\"model\":\"deepseek-flash[1m]\",\"query_source\":\"sdk\"}\n" +
		"API Error: 400 messages.3.content.3: The image is too large to process"

	got := sanitizeAgentStderr(raw)
	if strings.Contains(got, "unrecognized_model") {
		t.Fatalf("sanitized stderr still contains the model-registry noise: %q", got)
	}
	if !strings.Contains(got, "400") || !strings.Contains(got, "too large") {
		t.Fatalf("sanitized stderr = %q, want the real API error", got)
	}

	if got := sanitizeAgentStderr("[claude-code:unrecognized_model] {\"model\":\"x\"}"); got != "" {
		t.Fatalf("noise-only stderr = %q, want empty", got)
	}
}

type bufferWriteCloser struct{ buf *bytes.Buffer }

func (w bufferWriteCloser) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w bufferWriteCloser) Close() error                { return nil }

func TestSendDeduplicatesIdenticalImages(t *testing.T) {
	workDir := t.TempDir()
	var buf bytes.Buffer
	cs := &claudeSession{
		stdin:      bufferWriteCloser{buf: &buf},
		workDir:    workDir,
		events:     make(chan core.Event, 1),
		ctx:        context.Background(),
		sentImages: make(map[string]string),
	}
	cs.alive.Store(true)

	img := core.ImageAttachment{MimeType: "image/png", Data: []byte("same-image-bytes")}
	if err := cs.Send("look twice", []core.ImageAttachment{img, img}, nil); err != nil {
		t.Fatalf("Send() error: %v", err)
	}

	var payload struct {
		Message struct {
			Content []map[string]any `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &payload); err != nil {
		t.Fatalf("parse stdin JSON: %v (raw=%q)", err, buf.String())
	}
	imageParts, textParts := 0, ""
	for _, part := range payload.Message.Content {
		switch part["type"] {
		case "image":
			imageParts++
		case "text":
			if s, ok := part["text"].(string); ok {
				textParts += s
			}
		}
	}
	if imageParts != 1 {
		t.Fatalf("image parts = %d, want 1 (duplicate must be omitted)", imageParts)
	}
	if !strings.Contains(textParts, "omitted") {
		t.Fatalf("text part = %q, want a note that the duplicate was omitted", textParts)
	}

	entries, err := os.ReadDir(filepath.Join(workDir, ".cc-connect", "attachments"))
	if err != nil {
		t.Fatalf("read attachments dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("attachment files = %d, want 1", len(entries))
	}
}

func nextTaskEvent(t *testing.T, ch <-chan core.Event, want core.EventType) core.Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-ch:
			if evt.Type == want {
				return evt
			}
		case <-deadline:
			t.Fatalf("no %s event received", want)
		}
	}
}

func TestHandleSystemTaskLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 16), ctx: ctx}

	cs.handleSystem(map[string]any{
		"type": "system", "subtype": "task_started", "session_id": "s1",
		"task_id": "t1", "run_id": "r1", "tool_use_id": "call_1",
		"description":   "CR order-remix TOB-15063",
		"subagent_type": "general-purpose", "task_type": "local_agent",
		"is_backgrounded": true,
	})
	started := nextTaskEvent(t, cs.events, core.EventTaskStarted)
	if started.Task == nil || started.Task.TaskID != "t1" ||
		started.Task.Description != "CR order-remix TOB-15063" ||
		started.Task.SubagentType != "general-purpose" ||
		started.Task.IsBackgrounded == nil || !*started.Task.IsBackgrounded {
		t.Fatalf("task_started = %+v, want the parsed subagent fields", started.Task)
	}

	cs.handleSystem(map[string]any{
		"type": "system", "subtype": "background_tasks_changed",
		"tasks": []any{map[string]any{
			"task_id": "t1", "description": "CR order-remix TOB-15063",
			"subagent_type": "general-purpose", "task_type": "local_agent",
		}},
	})
	level := nextTaskEvent(t, cs.events, core.EventTasksChanged)
	if len(level.Tasks) != 1 || level.Tasks[0].TaskID != "t1" ||
		level.Tasks[0].SubagentType != "general-purpose" {
		t.Fatalf("background_tasks_changed = %+v, want one subagent entry", level.Tasks)
	}

	cs.handleSystem(map[string]any{
		"type": "system", "subtype": "task_notification", "task_id": "t1",
		"status": "completed", "summary": `Agent "CR order-remix TOB-15063" finished`,
		"output_file": "/tmp/t1.output", "description": "CR order-remix TOB-15063",
	})
	done := nextTaskEvent(t, cs.events, core.EventTaskNotification)
	if done.Task == nil || done.Task.Status != "completed" ||
		done.Task.OutputFile != "/tmp/t1.output" {
		t.Fatalf("task_notification = %+v, want completed with output file", done.Task)
	}
	// The notification frame itself has no task_type/subagent_type; they must
	// be backfilled from the task_started cache.
	if done.Task.TaskType != "local_agent" || done.Task.SubagentType != "general-purpose" {
		t.Fatalf("notification metadata = %+v, want backfilled local_agent/general-purpose", done.Task)
	}

	// The same task may notify again: an interim stop while its own background
	// work is still running, then the final completion. The cache must survive
	// the first notification, otherwise the later one is misclassified as a
	// background shell and loses its subagent result card.
	cs.handleSystem(map[string]any{
		"type": "system", "subtype": "task_notification", "task_id": "t1",
		"status": "completed", "summary": `Agent "CR order-remix TOB-15063" finished`,
		"output_file": "/tmp/t1.output",
	})
	again := nextTaskEvent(t, cs.events, core.EventTaskNotification)
	if again.Task == nil || again.Task.TaskType != "local_agent" ||
		again.Task.SubagentType != "general-purpose" ||
		again.Task.Description != "CR order-remix TOB-15063" {
		t.Fatalf("second notification metadata = %+v, want backfilled from the retained cache", again.Task)
	}
}

func TestSyntheticTurnOriginCarriedToResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.sessionID.Store("s")

	cs.handleUser(map[string]any{
		"type":       "user",
		"message":    map[string]any{"role": "user", "content": "loop tick"},
		"turnOrigin": "scheduled-task",
	})
	cs.handleResult(map[string]any{"type": "result", "result": "tick done", "session_id": "s"})
	evt := <-cs.events
	if evt.Metadata == nil || evt.Metadata["turn_origin"] != "scheduled-task" {
		t.Fatalf("metadata = %+v, want turn_origin=scheduled-task", evt.Metadata)
	}

	// A real user turn must not be tagged as synthetic.
	cs.handleUser(map[string]any{
		"type":       "user",
		"message":    map[string]any{"role": "user", "content": "hello"},
		"turnOrigin": "user",
	})
	cs.handleResult(map[string]any{"type": "result", "result": "hi", "session_id": "s"})
	evt = <-cs.events
	if evt.Metadata != nil {
		t.Fatalf("metadata = %+v, want none for a real user turn", evt.Metadata)
	}

	// A task notification has its own subagent/plain-text path; it must not
	// be mislabelled as a Loop turn.
	cs.handleUser(map[string]any{
		"type":       "user",
		"message":    map[string]any{"role": "user", "content": "<task-notification>done</task-notification>"},
		"turnOrigin": "task_notification",
	})
	cs.handleResult(map[string]any{"type": "result", "result": "bg done", "session_id": "s"})
	evt = <-cs.events
	if evt.Metadata != nil {
		t.Fatalf("metadata = %+v, want none for a task notification", evt.Metadata)
	}
}

func TestSyntheticTurnOriginLabels(t *testing.T) {
	cases := []struct {
		raw  map[string]any
		want string
	}{
		{map[string]any{"turnOrigin": "scheduled-task"}, "scheduled-task"},
		{map[string]any{"turnOrigin": "sleep-auto-resume"}, ""},
		{map[string]any{"turnOrigin": "sleep-auto-resume", "wakeupSource": "loop_wakeup"}, "loop_wakeup"},
		{map[string]any{"scheduledTaskId": "job1"}, "scheduled"},
		{map[string]any{"promptSource": "scheduled"}, "scheduled"},
		{map[string]any{"turnOrigin": "task_notification"}, ""},
		{map[string]any{"turnOrigin": "user"}, ""},
		{map[string]any{"promptSource": "sdk"}, ""},
	}
	for _, c := range cases {
		if got := syntheticTurnOrigin(c.raw); got != c.want {
			t.Errorf("syntheticTurnOrigin(%v) = %q, want %q", c.raw, got, c.want)
		}
	}
}
