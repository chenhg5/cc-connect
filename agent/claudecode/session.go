package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// claudeSession manages a long-running Claude Code process using
// --input-format stream-json and --permission-prompt-tool stdio.
//
// In "auto" mode, permission requests are auto-approved internally
// (avoiding --dangerously-skip-permissions which fails under root).
type claudeSession struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdinMu sync.Mutex

	// Incremental streaming state: when --include-partial-messages is active the
	// CLI emits text deltas first and then the completed assistant message.
	// Tracking the message id lets us emit each piece of text exactly once.
	streamMu     sync.Mutex
	streamMsgID  string
	streamedText int
	// toolNames pairs a tool_use block id with its tool name so a later
	// tool_result frame (which carries only tool_use_id) can be labelled.
	toolMu          sync.Mutex
	toolNames       map[string]string
	events          chan core.Event
	sessionID       atomic.Value // stores string
	model           atomic.Value // stores string — actual model the process was spawned with (routing-aware)
	autoTurnOrigin  atomic.Value // stores string — turnOrigin/wakeupSource of a synthetic (loop/scheduled) turn
	taskMu          sync.Mutex
	taskMeta        map[string]core.TaskInfo // task_id -> type/description learned from task_started/level
	permissionMode  atomic.Value             // stores string
	autoApprove     atomic.Bool
	acceptEditsOnly atomic.Bool
	dontAsk         atomic.Bool
	workDir         string
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	alive           atomic.Bool
	// stopping is set before a deliberate shutdown (Close / /new / model
	// switch). It suppresses the otherwise-visible "process exited" error: a
	// kill we asked for is not a turn failure.
	stopping atomic.Bool

	// sentImages deduplicates image payloads by content hash for the lifetime
	// of this process. Quoting a picture re-attaches it on every reply; without
	// dedup the same base64 block is appended to the transcript repeatedly and
	// bloats (or poisons) the conversation history.
	sentImagesMu sync.Mutex
	sentImages   map[string]string // sha256 -> saved path

	// gracefulStopTimeout is how long Close() waits for a clean exit
	// (stdin close → Stop hooks → process exit) before escalating to
	// SIGTERM and then SIGKILL. Default: 120s to match claude-mem's
	// Stop hook timeout. The wait ends as soon as the process exits,
	// so typical shutdowns take seconds, not the full timeout.
	gracefulStopTimeout time.Duration
}

func newClaudeSession(ctx context.Context, workDir, cliBin string, cliExtraArgs []string, cliArgsFlag string, model, sessionModel, effort, sessionID, mode, systemPrompt string, allowedTools, disallowedTools []string, extraEnv []string, platformPrompt string, disableVerbose bool, spawnOpts core.SpawnOptions, maxContextTokens int) (*claudeSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)

	// innerArgs are Claude Code CLI flags — when a wrapper is used with
	// cliArgsFlag these get bundled into a single passthrough string.
	// outerArgs are flags the wrapper itself understands (e.g. --model).
	innerArgs := []string{
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--permission-prompt-tool", "stdio",
		"--replay-user-messages",
	}
	// Token-level deltas: text is streamed to the user as it is written
	// instead of arriving as one large block when the turn ends.
	innerArgs = append(innerArgs, "--include-partial-messages")
	if !disableVerbose {
		innerArgs = append(innerArgs, "--verbose")
	}

	if mode != "" && mode != "default" {
		innerArgs = append(innerArgs, "--permission-mode", mode)
	}
	switch sessionID {
	case "", core.ContinueSession:
		// Truly fresh session — no resume, no continue.
	default:
		// Resuming a known session ID — this is cc-connect's own session
		// from a previous connection, safe to resume directly.
		innerArgs = append(innerArgs, "--resume", sessionID)
	}
	if len(allowedTools) > 0 {
		innerArgs = append(innerArgs, "--allowedTools", strings.Join(allowedTools, ","))
	}
	if len(disallowedTools) > 0 {
		innerArgs = append(innerArgs, "--disallowedTools", strings.Join(disallowedTools, ","))
	}

	// Handle custom system prompt
	if systemPrompt != "" {
		innerArgs = append(innerArgs, "--system-prompt", systemPrompt)
	}

	// Always append cc-connect system prompt for functionality awareness
	if sysPrompt := core.AgentSystemPrompt(); sysPrompt != "" {
		if platformPrompt != "" {
			sysPrompt += "\n## Formatting\n" + platformPrompt + "\n"
		}
		innerArgs = append(innerArgs, "--append-system-prompt", sysPrompt)
	}

	if effort != "" {
		innerArgs = append(innerArgs, "--effort", effort)
	}
	if maxContextTokens > 0 {
		innerArgs = append(innerArgs, "--max-context-tokens", strconv.Itoa(maxContextTokens))
	}

	// outerArgs are understood by both the wrapper and Claude CLI directly.
	var outerArgs []string
	if model != "" {
		outerArgs = append(outerArgs, "--model", model)
	}

	slog.Debug("claudeSession: starting", "innerArgs", core.RedactArgs(innerArgs), "outerArgs", core.RedactArgs(outerArgs), "dir", workDir, "mode", mode, "run_as_user", spawnOpts.RunAsUser)

	// Per-spawn defense in depth: if run_as_user is set, re-run the cheap
	// preflight (sudo still works + target still can't escalate) right
	// before we build the command. This catches sudoers being edited
	// between startup preflight and now.
	if spawnOpts.IsolationMode() {
		verifyCtx, verifyCancel := context.WithTimeout(sessionCtx, 10*time.Second)
		err := core.VerifyRunAsUserCheap(verifyCtx, core.ExecSudoRunner{}, spawnOpts.RunAsUser)
		verifyCancel()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("claudeSession: run_as_user spawn refused: %w", err)
		}
	}

	// Build final argument list.
	// When cliArgsFlag is set (e.g. "-a"), inner args are bundled into a
	// single passthrough string via that flag, while outer args (--model etc.)
	// are appended directly so the wrapper can also interpret them.
	// Args containing spaces/newlines are quoted so the wrapper's command-line
	// parser (e.g. splitCommandLine) keeps them as single tokens.
	// Result: my-cli code -t foo -a "--verbose --append-system-prompt 'long text'" --model x
	var allArgs []string
	if cliArgsFlag != "" {
		allArgs = append(allArgs, cliExtraArgs...)
		allArgs = append(allArgs, cliArgsFlag, shellJoinArgs(innerArgs))
		allArgs = append(allArgs, outerArgs...)
	} else {
		allArgs = append(allArgs, cliExtraArgs...)
		allArgs = append(allArgs, innerArgs...)
		allArgs = append(allArgs, outerArgs...)
	}
	cmd := core.BuildSpawnCommand(sessionCtx, spawnOpts, cliBin, allArgs...)
	cmd.Dir = workDir
	// Put the child into its own process group so Close() can terminate the
	// entire descendant tree (claude CLI → MCP server bridges → ...) with a
	// single signal. Without this, killing only the direct child can leave
	// MCP grandchildren (e.g. the Telegram bridge bun process) spinning at
	// 100% CPU after their parent's stdio pipe closes.
	prepareCmdForKill(cmd)
	// Filter out CLAUDECODE env var to prevent "nested session" detection,
	// since cc-connect is a bridge, not a nested Claude Code session.
	env := filterEnv(os.Environ(), "CLAUDECODE")
	if len(extraEnv) > 0 {
		env = core.MergeEnv(env, extraEnv)
	}
	// When run_as_user is set, strip the supervisor's environment down to
	// the allowlist before passing it to sudo. sudo --preserve-env also
	// enforces this, but filtering here makes the cc-connect spawn argv
	// the single source of truth.
	env = core.FilterEnvForSpawn(env, spawnOpts)
	cmd.Env = env

	var providerEnvSnapshot []string
	for _, e := range env {
		for _, prefix := range []string{"ANTHROPIC_", "CLAUDE_", "AWS_", "NO_PROXY", "DISABLE_"} {
			if strings.HasPrefix(e, prefix) {
				providerEnvSnapshot = append(providerEnvSnapshot, e)
				break
			}
		}
	}
	slog.Debug("claudeSession: spawn details",
		"bin", cliBin,
		"allArgs", core.RedactArgs(allArgs),
		"model", model,
		"providerEnv", core.RedactEnv(providerEnvSnapshot))

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("claudeSession: stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("claudeSession: stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("claudeSession: start: %w", err)
	}

	cs := &claudeSession{
		cmd:                 cmd,
		stdin:               stdin,
		events:              make(chan core.Event, 64),
		workDir:             workDir,
		ctx:                 sessionCtx,
		cancel:              cancel,
		done:                make(chan struct{}),
		sentImages:          make(map[string]string),
		gracefulStopTimeout: 120 * time.Second,
	}
	cs.setPermissionMode(mode)
	cs.sessionID.Store(sessionID)
	cs.model.Store(sessionModel)
	cs.alive.Store(true)

	go cs.readLoop(stdout, &stderrBuf)

	return cs, nil
}

func (cs *claudeSession) readLoop(stdout io.ReadCloser, stderrBuf *bytes.Buffer) {
	waitErrCh, waitDone := cs.startReadLoopWait(stdout)
	defer cs.finishReadLoop(waitErrCh, stderrBuf)

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		cs.handleReadLoopLine(scanner.Text())
	}

	cs.handleReadLoopScanErr(scanner.Err(), waitDone)
}

func (cs *claudeSession) startReadLoopWait(stdout io.ReadCloser) (<-chan error, <-chan struct{}) {
	waitErrCh := make(chan error, 1)
	waitDone := make(chan struct{})

	go func() {
		waitErrCh <- cs.cmd.Wait()
		close(waitDone)
	}()

	go func() {
		select {
		case <-cs.ctx.Done():
			_ = stdout.Close()
			return
		case <-waitDone:
		}

		// Grace period: give scanner a brief window to drain any data the
		// agent wrote to the pipe buffer before exiting. If scanner finishes
		// on its own (pipe fully closed, no descendants holding it),
		// cs.done fires first and we skip the force-close entirely
		select {
		case <-cs.done:
			return
		case <-time.After(50 * time.Millisecond):
		}
		_ = stdout.Close()
	}()

	return waitErrCh, waitDone
}

func (cs *claudeSession) finishReadLoop(waitErrCh <-chan error, stderrBuf *bytes.Buffer) {
	err := <-waitErrCh

	cs.alive.Store(false)
	stderrRaw := ""
	if stderrBuf != nil {
		stderrRaw = strings.TrimSpace(stderrBuf.String())
	}
	if err != nil && !cs.stopping.Load() {
		// Report every unexpected exit, even when stderr is empty. Silently
		// closing the event channel used to look like "the turn finished with
		// no output" to the engine, which then replied with nothing at all.
		stderrMsg := sanitizeAgentStderr(stderrRaw)
		if stderrMsg == "" {
			stderrMsg = fmt.Sprintf("agent process exited: %v", err)
		}
		slog.Error("claudeSession: process failed",
			"error", err, "stderr", stderrRaw, "reported", stderrMsg)
		evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", stderrMsg)}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			// INVARIANT: readLoop must close cs.events and cs.done exactly once
			// on every termination path. Callers (engine event loop) rely on
			// these closures to observe session end.
		}
	}
	close(cs.events)
	close(cs.done)
}

// sanitizeAgentStderr drops diagnostics that are non-fatal noise. Claude Code
// prints "[claude-code:unrecognized_model] {...}" once per process when the
// configured model is not in its local registry; it does not mean the request
// failed. In an incident it was the *only* stderr line, so surfacing it
// verbatim hid the real API error from the user and from RCA.
func sanitizeAgentStderr(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, "[claude-code:unrecognized_model]") {
			continue
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func (cs *claudeSession) handleReadLoopScanErr(err error, waitDone <-chan struct{}) {
	if err == nil {
		return
	}

	select {
	case <-cs.ctx.Done():
		return
	case <-waitDone:
		return
	default:
	}

	slog.Error("claudeSession: scanner error", "error", err)
	evt := core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", err)}
	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
		return
	}
}

func (cs *claudeSession) handleReadLoopLine(line string) {
	if line == "" {
		return
	}

	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		slog.Debug("claudeSession: non-JSON line", "line", line)
		return
	}

	eventType, _ := raw["type"].(string)
	slog.Debug("claudeSession: event", "type", eventType)

	// Frames from a subagent sidechain carry parent_tool_use_id. Their text
	// and tool traffic must not enter the parent turn's stream: the unified
	// card joins text parts without separators, so a subagent sentence could
	// splice into the parent's sentence mid-way. Subagent results still arrive
	// through the task_notification / background_tasks_changed system frames.
	if pid, _ := raw["parent_tool_use_id"].(string); pid != "" {
		switch eventType {
		case "assistant", "user", "stream_event":
			slog.Debug("claudeSession: skip subagent frame",
				"type", eventType, "parent_tool_use_id", pid)
			return
		}
	}

	switch eventType {
	case "system":
		cs.handleSystem(raw)
	case "assistant":
		cs.handleAssistant(raw)
	case "user":
		cs.handleUser(raw)
	case "result":
		cs.handleResult(raw)
	case "stream_event":
		cs.handleStreamEvent(raw)
	case "control_request":
		cs.handleControlRequest(raw)
	case "control_cancel_request":
		requestID, _ := raw["request_id"].(string)
		slog.Debug("claudeSession: permission cancelled", "request_id", requestID)
	case "control_response":
		// Reply to a client-initiated control_request (e.g. interrupt).
		requestID, _ := raw["request_id"].(string)
		slog.Debug("claudeSession: control response", "request_id", requestID, "response", raw["response"])
	}
}

func (cs *claudeSession) handleSystem(raw map[string]any) {
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		cs.sessionID.Store(sid)
		evt := core.Event{Type: core.EventText, SessionID: sid}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
	// Claude Code 在 system init 消息里报告实际使用的模型，覆盖 spawn 时的配置值，
	// 使 footer 显示「Claude 实际用的模型」而非配置的表面值。
	if m, ok := raw["model"].(string); ok && m != "" {
		cs.model.Store(m)
	}
	cs.handleTaskSystem(raw)
}

// handleTaskSystem forwards the claudecode agent's background-task lifecycle
// frames, exactly as defined by the Claude Code SDK stream schema (verified
// against CLI 2.1.331): task_started / task_notification / task_updated edge
// events plus the background_tasks_changed level signal. The engine uses them
// to keep the main card's status honest while background subagents outlive the
// turn, and to label the subagent result cards. Other agents never emit these
// subtypes, so their behaviour is untouched.
func (cs *claudeSession) handleTaskSystem(raw map[string]any) {
	subtype, _ := raw["subtype"].(string)
	// Debug-only breadcrumb for task lifecycle ordering. The card now trusts
	// the level snapshot over edge frames, so keeping every frame visible at
	// debug level makes future ordering regressions diagnosable.
	if subtype != "" {
		slog.Debug("claude task frame",
			"subtype", subtype,
			"task_id", strVal(raw, "task_id"),
			"status", strVal(raw, "status"),
			"task_type", strVal(raw, "task_type"),
			"subagent_type", strVal(raw, "subagent_type"),
			"is_backgrounded", raw["is_backgrounded"])
	}
	switch subtype {
	case "task_started":
		t := parseTaskInfo(raw)
		t.Status = "running"
		cs.storeTaskMeta(&t)
		cs.emitTaskEvent(core.Event{Type: core.EventTaskStarted, Task: &t})
	case "task_notification":
		t := parseTaskInfo(raw)
		// The CLI's notification frame carries no task_type/subagent_type;
		// backfill them from the start/level cache so the engine can tell an
		// Agent subagent from a background shell.
		// Keep the metadata after the notification: the same task_id may notify
		// again (an interim stop while its own background work is still running,
		// then the final completion). Dropping it here would make the later
		// notification look like a background shell and lose its result card.
		t = cs.enrichTask(t)
		cs.emitTaskEvent(core.Event{Type: core.EventTaskNotification, Task: &t})
	case "task_updated":
		t := parseTaskInfo(raw)
		if patch, ok := raw["patch"].(map[string]any); ok {
			if s, ok := patch["status"].(string); ok {
				t.Status = s
			}
			if b, ok := patch["is_backgrounded"].(bool); ok {
				t.IsBackgrounded = &b
			}
		}
		cs.storeTaskMeta(&t)
		cs.emitTaskEvent(core.Event{Type: core.EventTaskUpdated, Task: &t})
	case "background_tasks_changed":
		tasks := parseTaskList(raw["tasks"])
		for i := range tasks {
			cs.storeTaskMeta(&tasks[i])
		}
		cs.emitTaskEvent(core.Event{Type: core.EventTasksChanged, Tasks: tasks})
	}
}

func (cs *claudeSession) emitTaskEvent(evt core.Event) {
	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
	}
}

// storeTaskMeta remembers the task type/description that only start/level
// frames carry, so a later notification (which omits them) can be classified.
func (cs *claudeSession) storeTaskMeta(t *core.TaskInfo) {
	if t == nil || t.TaskID == "" || (t.TaskType == "" && t.SubagentType == "" && t.Description == "") {
		return
	}
	cs.taskMu.Lock()
	if cs.taskMeta == nil {
		cs.taskMeta = map[string]core.TaskInfo{}
	}
	if len(cs.taskMeta) > 1024 {
		cs.taskMeta = map[string]core.TaskInfo{} // bound a long-lived session
	}
	cur := cs.taskMeta[t.TaskID]
	if t.TaskType != "" {
		cur.TaskType = t.TaskType
	}
	if t.SubagentType != "" {
		cur.SubagentType = t.SubagentType
	}
	if t.Description != "" {
		cur.Description = t.Description
	}
	cs.taskMeta[t.TaskID] = cur
	cs.taskMu.Unlock()
}

func (cs *claudeSession) enrichTask(t core.TaskInfo) core.TaskInfo {
	cs.taskMu.Lock()
	defer cs.taskMu.Unlock()
	m, ok := cs.taskMeta[t.TaskID]
	if !ok {
		return t
	}
	if t.TaskType == "" {
		t.TaskType = m.TaskType
	}
	if t.SubagentType == "" {
		t.SubagentType = m.SubagentType
	}
	if t.Description == "" {
		t.Description = m.Description
	}
	return t
}

// syntheticTurnOrigin returns the host label for a synthetic scheduling turn
// (loop wakeup / CLI scheduled task). Session auto-resume origins such as
// sleep-auto-resume are deliberately ignored: they are not loops and must keep
// the plain-message path.
func syntheticTurnOrigin(raw map[string]any) string {
	if v, _ := raw["wakeupSource"].(string); v != "" {
		return v
	}
	if v, _ := raw["scheduledTaskId"].(string); v != "" {
		return "scheduled"
	}
	for _, key := range []string{"turnOrigin", "promptSource"} {
		v, _ := raw[key].(string)
		if v == "" {
			continue
		}
		lv := strings.ToLower(v)
		if strings.Contains(lv, "scheduled") || strings.Contains(lv, "loop") ||
			strings.Contains(lv, "wakeup") || strings.Contains(lv, "auto_continuation") {
			return v
		}
	}
	return ""
}

func parseTaskInfo(raw map[string]any) core.TaskInfo {
	result := taskResultText(raw["result"])
	if result == "" && boolVal(raw, "summary_is_report") {
		// When the CLI flags the summary as the report, it is the only
		// textual report on the frame (no result object).
		result = strings.TrimSpace(strVal(raw, "summary"))
	}
	t := core.TaskInfo{
		TaskID:       strVal(raw, "task_id"),
		RunID:        strVal(raw, "run_id"),
		ToolUseID:    strVal(raw, "tool_use_id"),
		Description:  strVal(raw, "description"),
		SubagentType: strVal(raw, "subagent_type"),
		TaskType:     strVal(raw, "task_type"),
		Status:       strVal(raw, "status"),
		OutputFile:   strVal(raw, "output_file"),
		Summary:      strVal(raw, "summary"),
		Result:       result,
		ParentTaskID: strVal(raw, "parent_task_id"),
	}
	if b, ok := raw["is_backgrounded"].(bool); ok {
		t.IsBackgrounded = &b
	}
	if b, ok := raw["ambient"].(bool); ok {
		t.Ambient = b
	}
	return t
}

// taskResultText extracts the textual report from a task_notification
// "result" field. The CLI emits it as an object
// ({content:[{type,text},...],isError:...}), not a bare string; legacy frames
// may still carry a plain string.
func taskResultText(v any) string {
	switch r := v.(type) {
	case string:
		return strings.TrimSpace(r)
	case map[string]any:
		blocks, _ := r["content"].([]any)
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			m, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := m["text"].(string); ok && strings.TrimSpace(text) != "" {
				parts = append(parts, strings.TrimSpace(text))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func parseTaskList(v any) []core.TaskInfo {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]core.TaskInfo, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, parseTaskInfo(m))
	}
	return out
}

func (cs *claudeSession) handleAssistant(raw map[string]any) {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}
	contentArr, ok := msg["content"].([]any)
	if !ok {
		return
	}
	// With partial streaming the same text already reached the engine as
	// deltas; re-emitting the completed message would duplicate it.
	msgID, _ := msg["id"].(string)
	cs.streamMu.Lock()
	alreadyStreamed := msgID != "" && msgID == cs.streamMsgID && cs.streamedText > 0
	cs.streamMu.Unlock()
	for _, contentItem := range contentArr {
		item, ok := contentItem.(map[string]any)
		if !ok {
			continue
		}
		contentType, _ := item["type"].(string)
		switch contentType {
		case "tool_use":
			toolName, _ := item["name"].(string)
			if toolName == "AskUserQuestion" {
				continue
			}
			toolUseID, _ := item["id"].(string)
			cs.rememberToolName(toolUseID, toolName)
			inputSummary := core.SanitizeToolOutput(summarizeInput(toolName, item["input"]))
			evt := core.Event{Type: core.EventToolUse, ToolName: toolName, ToolUseID: toolUseID, ToolInput: inputSummary}
			select {
			case cs.events <- evt:
			case <-cs.ctx.Done():
				return
			}
		case "thinking":
			if thinking, ok := item["thinking"].(string); ok && thinking != "" {
				evt := core.Event{Type: core.EventThinking, Content: thinking}
				select {
				case cs.events <- evt:
				case <-cs.ctx.Done():
					return
				}
			}
		case "text":
			if alreadyStreamed {
				continue
			}
			if text, ok := item["text"].(string); ok && text != "" {
				evt := core.Event{Type: core.EventText, Content: text}
				select {
				case cs.events <- evt:
				case <-cs.ctx.Done():
					return
				}
			}
		}
	}
}

// handleStreamEvent forwards token-level text deltas from the CLI. Only text
// is forwarded: thinking/tool deltas are redundant with the completed events.
func (cs *claudeSession) handleStreamEvent(raw map[string]any) {
	evt, ok := raw["event"].(map[string]any)
	if !ok {
		return
	}
	switch evt["type"] {
	case "message_start":
		msg, _ := evt["message"].(map[string]any)
		id, _ := msg["id"].(string)
		cs.streamMu.Lock()
		cs.streamMsgID = id
		cs.streamedText = 0
		cs.streamMu.Unlock()
	case "content_block_delta":
		delta, _ := evt["delta"].(map[string]any)
		if delta == nil || delta["type"] != "text_delta" {
			return
		}
		text, _ := delta["text"].(string)
		if text == "" {
			return
		}
		cs.streamMu.Lock()
		cs.streamedText += len(text)
		cs.streamMu.Unlock()
		out := core.Event{Type: core.EventText, Content: text}
		select {
		case cs.events <- out:
		case <-cs.ctx.Done():
		}
	}
}

func (cs *claudeSession) handleUser(raw map[string]any) {
	// Synthetic turns (loop wakeups, scheduled tasks) arrive as user frames
	// with a non-user turnOrigin/wakeupSource/scheduledTaskId. Remember the
	// label so the result can be delivered as an autonomous-turn card.
	if origin := syntheticTurnOrigin(raw); origin != "" {
		cs.autoTurnOrigin.Store(origin)
	}
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}
	contentArr, ok := msg["content"].([]any)
	if !ok {
		return
	}
	for _, contentItem := range contentArr {
		item, ok := contentItem.(map[string]any)
		if !ok {
			continue
		}
		contentType, _ := item["type"].(string)
		if contentType != "tool_result" {
			continue
		}
		toolUseID, _ := item["tool_use_id"].(string)
		isError, _ := item["is_error"].(bool)
		result := core.SanitizeToolOutput(toolResultText(item["content"]))
		result = truncateClaudeRunes(result, maxToolResultRunes)
		if isError {
			slog.Debug("claudeSession: tool error", "tool_use_id", toolUseID, "content", truncateClaudeRunes(result, 500))
		}
		success := !isError
		status := "completed"
		if isError {
			status = "failed"
		}
		evt := core.Event{
			Type:        core.EventToolResult,
			ToolName:    cs.takeToolName(toolUseID),
			ToolUseID:   toolUseID,
			ToolResult:  result,
			ToolStatus:  status,
			ToolSuccess: &success,
		}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
}

// maxToolResultRunes caps a single tool result before it enters the event
// stream. The full output is only needed for the attachment, and a runaway
// command (cat of a giant log) must not balloon every card render.
const maxToolResultRunes = 20000

// toolResultText extracts text from the stream-json tool_result content, which
// may be a plain string, a list of content blocks (text/image/...), or an
// object carrying a text field.
func toolResultText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, raw := range c {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text":
				if s, ok := m["text"].(string); ok {
					b.WriteString(s)
				}
			case "image":
				b.WriteString("\n[image]")
			default:
				if typ != "" {
					b.WriteString("\n[" + typ + "]")
				}
			}
		}
		return b.String()
	case map[string]any:
		if s, ok := c["text"].(string); ok {
			return s
		}
	}
	return ""
}

func (cs *claudeSession) rememberToolName(id, name string) {
	if id == "" {
		return
	}
	cs.toolMu.Lock()
	if cs.toolNames == nil {
		cs.toolNames = make(map[string]string)
	}
	cs.toolNames[id] = name
	cs.toolMu.Unlock()
}

func (cs *claudeSession) takeToolName(id string) string {
	if id == "" {
		return ""
	}
	cs.toolMu.Lock()
	name := cs.toolNames[id]
	delete(cs.toolNames, id)
	cs.toolMu.Unlock()
	return name
}

func truncateClaudeRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func (cs *claudeSession) handleResult(raw map[string]any) {
	// The message is finished; drop the partial-stream bookkeeping so the next
	// message starts clean.
	cs.streamMu.Lock()
	cs.streamMsgID = ""
	cs.streamedText = 0
	cs.streamMu.Unlock()

	var content string
	if result, ok := raw["result"].(string); ok {
		content = result
	}
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		cs.sessionID.Store(sid)
	}

	var inputTokens, outputTokens int
	if usage, ok := raw["usage"].(map[string]any); ok {
		if v, ok := usage["input_tokens"].(float64); ok {
			inputTokens = int(v)
		}
		if v, ok := usage["output_tokens"].(float64); ok {
			outputTokens = int(v)
		}
	}
	pendingTurns := 0
	if v, ok := raw["queued_turn_count"].(float64); ok {
		pendingTurns = int(v)
	}
	isError, _ := raw["is_error"].(bool)

	var metadata map[string]any
	if v, ok := cs.autoTurnOrigin.Load().(string); ok && v != "" {
		metadata = map[string]any{"turn_origin": v}
		cs.autoTurnOrigin.Store("")
	}
	evt := core.Event{
		Type:         core.EventResult,
		Content:      content,
		SessionID:    cs.CurrentSessionID(),
		Model:        cs.GetModel(),
		Metadata:     metadata,
		Done:         true,
		IsError:      isError,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		PendingTurns: pendingTurns,
	}
	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
		return
	}
}

func (cs *claudeSession) handleControlRequest(raw map[string]any) {
	requestID, _ := raw["request_id"].(string)
	request, _ := raw["request"].(map[string]any)
	if request == nil {
		return
	}
	subtype, _ := request["subtype"].(string)
	if subtype != "can_use_tool" {
		slog.Debug("claudeSession: unknown control request subtype", "subtype", subtype)
		return
	}

	toolName, _ := request["tool_name"].(string)
	input, _ := request["input"].(map[string]any)

	if cs.autoApprove.Load() {
		slog.Debug("claudeSession: auto-approving", "request_id", requestID, "tool", toolName)
		_ = cs.RespondPermission(requestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: input,
		})
		return
	}
	if cs.dontAsk.Load() {
		slog.Debug("claudeSession: auto-denying", "request_id", requestID, "tool", toolName)
		_ = cs.RespondPermission(requestID, core.PermissionResult{
			Behavior: "deny",
			Message:  "Permission mode is set to dontAsk.",
		})
		return
	}
	if cs.acceptEditsOnly.Load() && isClaudeEditTool(toolName) {
		slog.Debug("claudeSession: auto-approving edit tool", "request_id", requestID, "tool", toolName)
		_ = cs.RespondPermission(requestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: input,
		})
		return
	}

	slog.Info("claudeSession: permission request", "request_id", requestID, "tool", toolName)
	evt := core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     toolName,
		ToolInput:    summarizeInput(toolName, input),
		ToolInputRaw: input,
	}

	if toolName == "AskUserQuestion" {
		evt.Questions = parseUserQuestions(input)
	}

	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
		return
	}
}

// Send writes a user message (with optional images and files) to the Claude process stdin.
// Images are sent as base64 in the multimodal content array.
// Files are saved to local temp files and referenced in the text prompt
// so Claude Code can read them with its built-in tools.
func (cs *claudeSession) Send(prompt string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !cs.alive.Load() {
		return fmt.Errorf("session process is not running")
	}

	if len(images) == 0 && len(files) == 0 {
		return cs.writeJSON(map[string]any{
			"type":    "user",
			"message": map[string]any{"role": "user", "content": prompt},
		})
	}

	attachDir := filepath.Join(cs.workDir, ".cc-connect", "attachments")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		slog.Warn("claudeSession: mkdir attachments failed", "error", err, "path", attachDir)
	}

	var parts []map[string]any
	var savedPaths []string
	var omittedNotes []string

	// Save and encode images. Two guards here:
	//   1. oversized images are never sent (they would poison every later
	//      request with a 400);
	//   2. identical images already sent earlier in this process are not
	//      re-attached (quoting a picture otherwise appends the same base64
	//      block to the transcript on every turn).
	for i, img := range images {
		if w, h, ok := core.ImageDimensions(img); ok &&
			(w > core.MaxModelImageDimension || h > core.MaxModelImageDimension) {
			slog.Warn("claudeSession: oversized image dropped",
				"index", i, "width", w, "height", h, "limit", core.MaxModelImageDimension)
			omittedNotes = append(omittedNotes, fmt.Sprintf(
				"(Image %d omitted: %d×%d exceeds the %d px limit. Ask the user to split it.)",
				i+1, w, h, core.MaxModelImageDimension))
			continue
		}

		sum := sha256.Sum256(img.Data)
		hash := fmt.Sprintf("%x", sum)
		cs.sentImagesMu.Lock()
		prevPath, seen := cs.sentImages[hash]
		if !seen {
			if len(cs.sentImages) >= 512 {
				cs.sentImages = make(map[string]string)
			}
			cs.sentImages[hash] = "" // reserve; filled in after a successful save
		}
		cs.sentImagesMu.Unlock()
		if seen {
			slog.Info("claudeSession: duplicate image omitted", "hash", hash[:12], "previous_path", prevPath)
			omittedNotes = append(omittedNotes, fmt.Sprintf(
				"(Image %d omitted: the same image was already sent earlier%s.)",
				i+1, pathSuffix(prevPath)))
			continue
		}

		ext := extFromMime(img.MimeType)
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			slog.Error("claudeSession: save image failed", "error", err)
			cs.sentImagesMu.Lock()
			delete(cs.sentImages, hash)
			cs.sentImagesMu.Unlock()
			continue
		}
		savedPaths = append(savedPaths, fpath)
		cs.sentImagesMu.Lock()
		cs.sentImages[hash] = fpath
		cs.sentImagesMu.Unlock()
		slog.Debug("claudeSession: image saved", "path", fpath, "size", len(img.Data))

		mimeType := img.MimeType
		if mimeType == "" {
			mimeType = "image/png"
		}
		parts = append(parts, map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mimeType,
				"data":       base64.StdEncoding.EncodeToString(img.Data),
			},
		})
	}

	// Save files to disk so Claude Code can read them
	filePaths := core.SaveFilesToDisk(cs.workDir, files)

	// Build text part: user prompt + file path references
	textPart := prompt
	if textPart == "" && len(filePaths) > 0 {
		textPart = "Please analyze the attached file(s)."
	} else if textPart == "" {
		textPart = "Please analyze the attached image(s)."
	}
	if len(savedPaths) > 0 {
		textPart += "\n\n(Images also saved locally: " + strings.Join(savedPaths, ", ") + ")"
	}
	if len(omittedNotes) > 0 {
		textPart += "\n\n" + strings.Join(omittedNotes, "\n")
	}
	if len(filePaths) > 0 {
		textPart += "\n\n(Files saved locally, please read them: " + strings.Join(filePaths, ", ") + ")"
	}
	parts = append(parts, map[string]any{"type": "text", "text": textPart})

	return cs.writeJSON(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": parts},
	})
}

func extFromMime(mime string) string {
	switch mime {
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

// pathSuffix renders a duplicate-image note without leaking the full local
// path into the model prompt.
func pathSuffix(path string) string {
	if path == "" {
		return ""
	}
	return " (" + filepath.Base(path) + ")"
}

// Interrupt asks Claude Code to abandon the in-flight turn through the
// control protocol (control_request/interrupt). The process stays alive, so
// the conversation context is preserved and the next message continues on the
// same session. The CLI answers with a control_response and terminates the
// running tool, then emits a result with subtype error_during_execution.
func (cs *claudeSession) Interrupt(reason string) error {
	if !cs.alive.Load() {
		return fmt.Errorf("session process is not running")
	}
	if reason == "" {
		reason = "user requested stop"
	}
	reqID := fmt.Sprintf("cc-interrupt-%d", time.Now().UnixNano())
	slog.Info("claudeSession: sending interrupt", "request_id", reqID, "reason", reason)
	return cs.writeJSON(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request": map[string]any{
			"subtype": "interrupt",
			"reason":  reason,
		},
	})
}

// RespondPermission writes a control_response to the Claude process stdin.
func (cs *claudeSession) RespondPermission(requestID string, result core.PermissionResult) error {
	if !cs.alive.Load() {
		return fmt.Errorf("session process is not running")
	}

	var permResponse map[string]any
	if result.Behavior == "allow" {
		updatedInput := result.UpdatedInput
		if updatedInput == nil {
			updatedInput = make(map[string]any)
		}
		permResponse = map[string]any{
			"behavior":     "allow",
			"updatedInput": updatedInput,
		}
	} else {
		msg := result.Message
		if msg == "" {
			msg = "The user denied this tool use. Stop and wait for the user's instructions."
		}
		permResponse = map[string]any{
			"behavior": "deny",
			"message":  msg,
		}
	}

	controlResponse := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   permResponse,
		},
	}

	slog.Debug("claudeSession: permission response", "request_id", requestID, "behavior", result.Behavior)
	return cs.writeJSON(controlResponse)
}

func (cs *claudeSession) writeJSON(v any) error {
	cs.stdinMu.Lock()
	defer cs.stdinMu.Unlock()

	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if _, err := cs.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write stdin: %w", err)
	}
	return nil
}

func isClaudeEditTool(toolName string) bool {
	switch toolName {
	case "Edit", "Write", "NotebookEdit", "MultiEdit":
		return true
	default:
		return false
	}
}

func (cs *claudeSession) setPermissionMode(mode string) {
	cs.permissionMode.Store(mode)
	cs.autoApprove.Store(mode == "bypassPermissions" || mode == "auto")
	cs.acceptEditsOnly.Store(mode == "acceptEdits")
	cs.dontAsk.Store(mode == "dontAsk")
}

func (cs *claudeSession) SetLiveMode(mode string) bool {
	current, _ := cs.permissionMode.Load().(string)
	if mode == "auto" || mode == "plan" || current == "auto" || current == "plan" {
		return false
	}
	cs.setPermissionMode(mode)
	return true
}

func (cs *claudeSession) Events() <-chan core.Event {
	return cs.events
}

func (cs *claudeSession) CurrentSessionID() string {
	v, _ := cs.sessionID.Load().(string)
	return v
}

// GetModel returns the actual model this session's process was spawned with
// (includes any model-router override). Used by the reply footer.
func (cs *claudeSession) GetModel() string {
	v, _ := cs.model.Load().(string)
	return v
}

func (cs *claudeSession) Alive() bool {
	return cs.alive.Load()
}

func (cs *claudeSession) Close() error {
	// Deliberate shutdown: a non-zero exit from the signal/EOF we send is
	// expected and must not be reported as a failed turn.
	cs.stopping.Store(true)

	// Phase 1: Close stdin to signal EOF. Claude Code exits cleanly on
	// stdin close, running Stop hooks (e.g. claude-mem session summary).
	cs.stdinMu.Lock()
	_ = cs.stdin.Close()
	cs.stdinMu.Unlock()

	graceful := cs.gracefulStopTimeout
	if graceful <= 0 {
		graceful = 8 * time.Second // legacy fallback
	}

	select {
	case <-cs.done:
		slog.Info("claudeSession: exited cleanly after stdin close")
		return nil
	case <-time.After(graceful):
		slog.Warn("claudeSession: graceful stop timed out, sending SIGTERM",
			"timeout", graceful)
	}

	// Phase 2: SIGTERM the whole process group — gives the process and its
	// descendants (e.g. MCP server bridges) a second chance to run cleanup
	// handlers that respond to signals but not stdin EOF.
	_ = signalProcessGroup(cs.cmd, syscall.SIGTERM)

	select {
	case <-cs.done:
		slog.Info("claudeSession: exited after SIGTERM")
		return nil
	case <-time.After(5 * time.Second):
		slog.Warn("claudeSession: SIGTERM timed out, sending SIGKILL")
	}

	// Phase 3: SIGKILL the whole process group — last resort. Using a
	// group-wide kill ensures grandchildren (Claude Code's MCP servers
	// such as the Telegram bridge) are reaped along with the direct child;
	// otherwise they can survive as orphans and spin at 100% CPU.
	cs.cancel()
	_ = forceKillCmd(cs.cmd)
	<-cs.done
	return nil
}

// shellJoinArgs joins args into a single string, quoting any arg that
// contains whitespace so that a shell-style splitter (like my_cli's
// splitCommandLine) preserves each arg as one token.
//
// Uses single quotes because some splitters (e.g. my_cli) don't support
// backslash escapes inside double quotes. For values containing single
// quotes, we close the single-quoted segment, add an escaped single
// quote, and reopen: 'it'\”s' → it's
func shellJoinArgs(args []string) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		if !strings.ContainsAny(a, " \t\n\r'\"\\") {
			b.WriteString(a)
			continue
		}
		b.WriteByte('\'')
		for _, c := range a {
			if c == '\'' {
				b.WriteString("'\\''")
			} else {
				b.WriteRune(c)
			}
		}
		b.WriteByte('\'')
	}
	return b.String()
}

// filterEnv returns a copy of env with entries matching the given key removed.
func filterEnv(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}
