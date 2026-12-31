package codebuddy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

// defaultGracefulStopTimeout bounds the clean-exit wait in Close().
const defaultGracefulStopTimeout = 30 * time.Second

// transcriptRecoveryWindow is how many trailing bytes of the transcript the
// usage-recovery path scans.
const transcriptRecoveryWindow = 256 * 1024

// sessionOpts carries everything needed to spawn one CB session process.
type sessionOpts struct {
	workDir            string
	cliBin             string
	cliExtraArgs       []string
	cmdArgsFlag        string
	model              string
	effort             string
	sessionID          string
	mode               string
	systemPrompt       string
	appendSystemPrompt string
	platformPrompt     string
	allowedTools       []string
	disallowedTools    []string
	pluginDirs         []string
	extraEnv           []string
	spawnOpts          core.SpawnOptions
	maxContextTokens   int
	ctxWindowTokens    int
	lang               core.Language
}

type session struct {
	cmd             *exec.Cmd
	stdin           io.WriteCloser
	stdinMu         sync.Mutex
	events          chan core.Event
	sessionID       atomic.Value // stores string
	mainSessionID   atomic.Value // stores string: latched main session id for this process
	permissionMode  atomic.Value // stores string
	autoApprove     atomic.Bool
	acceptEditsOnly atomic.Bool
	dontAsk         atomic.Bool
	workDir         string
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	alive           atomic.Bool

	activeModel atomic.Value // stores string

	// Manual /compact on newer CodeBuddy CLI versions writes the summary as a
	// synthetic <cb_summary> user message with skipRun, instead of streaming
	// it as assistant text. Track the command so the result can still be
	// surfaced as a compaction summary.
	compactPending      atomic.Bool
	compactSummarySent  atomic.Bool
	compactBeforeTokens atomic.Int64

	usageMu   sync.Mutex
	lastUsage *core.ContextUsage
	// usageSource: "event" | "transcript" | "transcript-recovered" | ""
	usageSource string
	// usageCompacted marks that lastUsage.UsedTokens was written by a
	// post-compaction token count. Transcript recovery must not replace it:
	// the transcript tail in a compaction turn is the PRE-compaction usage.
	usageCompacted bool
	// recoverUsageOnce guards the one-shot transcript recovery on init.
	recoverUsageOnce sync.Once
	// transcriptOverride is a test-only seam replacing the derived path.
	transcriptOverride string

	ctxWindowOverride int
	reportedCtxWindow atomic.Int64

	gracefulStopTimeout time.Duration
	startupWarning      string
	resumeSession       bool

	// Startup transcript replay on --resume: CB re-emits historical
	// assistant/tool_use/tool_result events before processing the first
	// user message of the current turn. Absorb them so days-old process
	// cards and assistant text never reach the IM.
	resumeReplayAbsorbing atomic.Bool
	resumeTurnSent        atomic.Bool
	resumeReplayDropped   atomic.Int64

	// debugStderrFn lazily snapshots the child stderr buffer (test seam).
	debugStderrFn func() string
}

// StartupWarning implements core.StartupWarner.
func (s *session) StartupWarning() string { return s.startupWarning }

// newSession spawns the CodeBuddy CLI and wires the event reader.
func newSession(ctx context.Context, opts sessionOpts) (*session, error) {
	sessionCtx, cancel := context.WithCancel(ctx)

	var rootDowngradeWarning string
	if opts.mode == "bypassPermissions" && os.Geteuid() == 0 {
		slog.Warn("codebuddy: bypassPermissions not allowed under root, downgrading to default mode")
		opts.mode = "default"
		rootDowngradeWarning = "⚠️ Running as root: bypassPermissions mode is not supported and has been downgraded to default. The agent may still pause on high-risk operations."
	}

	innerArgs := []string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		// CC adapter passes --permission-prompt-tool stdio; CodeBuddy has no
		// such flag — the control_request protocol is always active.
	}

	if opts.mode != "" && opts.mode != "default" {
		innerArgs = append(innerArgs, "--permission-mode", opts.mode)
	}
	switch opts.sessionID {
	case "", core.ContinueSession:
		// Fresh session — no resume.
	default:
		innerArgs = append(innerArgs, "--resume", opts.sessionID)
	}
	if len(opts.allowedTools) > 0 {
		innerArgs = append(innerArgs, "--allowedTools", strings.Join(opts.allowedTools, ","))
	}
	if len(opts.disallowedTools) > 0 {
		innerArgs = append(innerArgs, "--disallowedTools", strings.Join(opts.disallowedTools, ","))
	}
	for _, dir := range opts.pluginDirs {
		innerArgs = append(innerArgs, "--plugin-dir", dir)
	}
	if opts.systemPrompt != "" {
		innerArgs = append(innerArgs, "--system-prompt", opts.systemPrompt)
	}
	// CB has no --append-system-prompt-file (2.172.1), so the merged prompt
	// travels inline. The command line, not stdin, is the size constraint;
	// on Windows the 8192-char limit may truncate it. Operators can set
	// disable_agent_prompt to skip the cc-connect prompt entirely.
	if appended := buildAppendSystemPrompt(core.AgentSystemPromptForLang(opts.lang), opts.platformPrompt, opts.appendSystemPrompt); appended != "" {
		if runtime.GOOS == "windows" && len(appended) > 6000 {
			slog.Warn("codebuddy: append system prompt exceeds safe Windows cmdline size; dropping cc-connect prompt",
				"size", len(appended))
		} else {
			innerArgs = append(innerArgs, "--append-system-prompt", appended)
		}
	}
	if opts.effort != "" {
		innerArgs = append(innerArgs, "--effort", opts.effort)
	}

	var outerArgs []string
	if opts.model != "" {
		outerArgs = append(outerArgs, "--model", opts.model)
	}

	slog.Info("codebuddy: starting", "innerArgs", core.RedactArgs(innerArgs), "outerArgs", core.RedactArgs(outerArgs), "dir", opts.workDir, "mode", opts.mode, "run_as_user", opts.spawnOpts.RunAsUser)

	if opts.spawnOpts.IsolationMode() {
		verifyCtx, verifyCancel := context.WithTimeout(sessionCtx, 10*time.Second)
		err := core.VerifyRunAsUserCheap(verifyCtx, core.ExecSudoRunner{}, opts.spawnOpts.RunAsUser)
		verifyCancel()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("codebuddy: run_as_user spawn refused: %w", err)
		}
	}

	var allArgs []string
	if opts.cmdArgsFlag != "" {
		allArgs = append(allArgs, opts.cliExtraArgs...)
		allArgs = append(allArgs, opts.cmdArgsFlag, shellJoinArgs(innerArgs))
		allArgs = append(allArgs, outerArgs...)
	} else {
		allArgs = append(allArgs, opts.cliExtraArgs...)
		allArgs = append(allArgs, innerArgs...)
		allArgs = append(allArgs, outerArgs...)
	}
	opts.spawnOpts.WorkDir = opts.workDir
	cmd := core.BuildSpawnCommand(sessionCtx, opts.spawnOpts, opts.cliBin, allArgs...)
	cmd.Dir = opts.workDir
	prepareCmdForKill(cmd)

	env := append([]string{}, os.Environ()...)
	if len(opts.extraEnv) > 0 {
		env = core.MergeEnv(env, opts.extraEnv)
	}
	env = core.FilterEnvForSpawn(env, opts.spawnOpts)
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("codebuddy: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("codebuddy: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	// Same rationale as the Claude Code adapter: cmd.Wait() also waits for
	// stderr's io.Copy goroutine, and a grandchild inheriting the stderr
	// write end would keep the pipe open forever. WaitDelay forces Wait()
	// to return after the deadline regardless.
	cmd.WaitDelay = 3 * time.Second

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("codebuddy: start: %w", err)
	}

	s := &session{
		cmd:                 cmd,
		stdin:               stdin,
		events:              make(chan core.Event, 64),
		workDir:             opts.workDir,
		ctx:                 sessionCtx,
		cancel:              cancel,
		done:                make(chan struct{}),
		gracefulStopTimeout: defaultGracefulStopTimeout,
		startupWarning:      rootDowngradeWarning,
		ctxWindowOverride:   opts.ctxWindowTokens,
		resumeSession:       opts.sessionID != "" && opts.sessionID != core.ContinueSession,
	}
	if s.resumeSession {
		s.resumeReplayAbsorbing.Store(true)
	}
	s.setPermissionMode(opts.mode)
	s.sessionID.Store(opts.sessionID)
	// Latch the main session id for this process. On resume opts.sessionID is a
	// real id; on a fresh session it is "" or ContinueSession and the first
	// system/init event establishes it (see handleLine).
	if opts.sessionID != "" && opts.sessionID != core.ContinueSession {
		s.mainSessionID.Store(opts.sessionID)
	}
	s.alive.Store(true)

	go s.readLoop(stdout, &stderrBuf)

	// CodeBuddy disables interactive tools (AskUserQuestion) in
	// --input-format=stream-json sessions unless the SDK host declares the
	// askUserQuestion capability via an initialize control_request. Without
	// this, a question call fails with "Tool AskUserQuestion is not available
	// in the current environment or configuration" and no can_use_tool
	// control_request is emitted, so messaging-platform option cards cannot
	// work. Older CLIs ignore unknown control_request subtypes.
	if err := s.writeJSON(map[string]any{
		"type":       "control_request",
		"request_id": "cc-connect-init-capabilities",
		"request": map[string]any{
			"subtype":      "initialize",
			"capabilities": map[string]any{"askUserQuestion": true},
		},
	}); err != nil {
		slog.Warn("codebuddy: failed to declare SDK capabilities", "error", err)
	}

	// debugStderr exposes the child's stderr for tests/diagnostics.
	s.debugStderrFn = sync.OnceValue(func() string { return stderrBuf.String() })

	return s, nil
}

func (s *session) setPermissionMode(mode string) {
	s.permissionMode.Store(mode)
	s.autoApprove.Store(mode == "bypassPermissions")
	s.acceptEditsOnly.Store(mode == "acceptEdits")
	s.dontAsk.Store(mode == "dontAsk")
}

func (s *session) readLoop(stdout io.ReadCloser, stderrBuf *bytes.Buffer) {
	waitErrCh, waitDone := s.startReadLoopWait(stdout)
	defer s.finishReadLoop(waitErrCh, stderrBuf)

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		s.handleLine(scanner.Text())
	}
	s.handleScanErr(scanner.Err(), waitDone)
}

func (s *session) startReadLoopWait(stdout io.ReadCloser) (<-chan error, <-chan struct{}) {
	waitErrCh := make(chan error, 1)
	waitDone := make(chan struct{})
	go func() {
		waitErrCh <- s.cmd.Wait()
		close(waitDone)
	}()
	go func() {
		select {
		case <-s.ctx.Done():
			_ = stdout.Close()
			return
		case <-waitDone:
		}
		select {
		case <-s.done:
			return
		case <-time.After(50 * time.Millisecond):
		}
		_ = stdout.Close()
	}()
	return waitErrCh, waitDone
}

func (s *session) finishReadLoop(waitErrCh <-chan error, stderrBuf *bytes.Buffer) {
	err := <-waitErrCh
	s.alive.Store(false)
	if err != nil {
		stderrMsg := strings.TrimSpace(stderrBuf.String())
		if stderrMsg != "" {
			slog.Error("codebuddy: process failed", "error", err, "stderr", stderrMsg)
			evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", stderrMsg)}
			select {
			case s.events <- evt:
			case <-s.ctx.Done():
			}
		}
	}
	close(s.events)
	close(s.done)
}

func (s *session) handleScanErr(err error, waitDone <-chan struct{}) {
	if err == nil {
		return
	}
	select {
	case <-s.ctx.Done():
		return
	case <-waitDone:
		return
	default:
	}
	slog.Error("codebuddy: scanner error", "error", err)
	evt := core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", err)}
	select {
	case s.events <- evt:
	case <-s.ctx.Done():
	}
}

func (s *session) handleLine(line string) {
	if line == "" {
		return
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		slog.Debug("codebuddy: non-JSON line", "line", line)
		return
	}
	eventType, _ := raw["type"].(string)
	// Absorb the --resume transcript replay before any other handling:
	// replayed events must not emit IM events, update usage/model/session
	// state, or trigger permission requests.
	if s.absorbResumeReplay(raw, eventType) {
		return
	}
	// Sub-agent (Task tool) events share the stream-json channel and carry
	// parent_tool_use_id. They belong to the sub-agent's own context: keep them
	// out of the main conversation's text, model, session id and usage.
	if pid, ok := raw["parent_tool_use_id"].(string); ok && pid != "" {
		return
	}
	// A sub-agent's system/init event carries a DIFFERENT session_id but no
	// parent_tool_use_id (confirmed from a real capture), so the check above
	// cannot catch it. Latch the main session id from the first real id and
	// drop ANY event that reports a foreign id entirely — no Store, no
	// EventText, no result/usage side effects.
	if sid, ok := raw["session_id"].(string); ok && sid != "" && sid != core.ContinueSession {
		main, latched := s.mainSessionID.Load().(string)
		if !latched || main == "" {
			s.mainSessionID.Store(sid)
		} else if sid != main {
			slog.Info("codebuddy: dropping foreign session event",
				"type", raw["type"], "session_id", sid, "main_session_id", main)
			return
		}
	}
	switch eventType {
	case "system":
		s.handleSystem(raw)
	case "assistant":
		s.handleAssistant(raw)
	case "user":
		s.handleUser(raw)
	case "result":
		s.handleResult(raw)
	case "control_request":
		s.handleControlRequest(raw)
	case "control_cancel_request":
		requestID, _ := raw["request_id"].(string)
		slog.Debug("codebuddy: permission cancelled", "request_id", requestID)
	default:
		// Never log the raw event map: it can carry prompts, tool results and
		// other sensitive content (cmd/logcheck rejects it). Known fields
		// only; include subtype when present to keep the message diagnostic.
		subtype, _ := raw["subtype"].(string)
		slog.Debug("codebuddy: unrecognized event type", "type", eventType, "subtype", subtype)
	}
}

// absorbResumeReplay drops historical transcript events emitted when a
// session starts with --resume. CodeBuddy replays past assistant text,
// tool_use/tool_result and a synthetic aggregate result before processing
// the first user message of the current turn; forwarding them re-renders
// days-old process cards and replies in the IM.
//
// Verified on CLI 2.192.0 with both a 9 KB and a 3.6 MB (207-turn)
// transcript, when cc-connect declares capabilities via an initialize
// control_request at startup:
//
//	control_response (initialize)
//	system/init model="unknown"          <- replay starts
//	historical user/assistant/tool_* ... <- replay body
//	result (duration_api_ms=0, empty)    <- synthetic replay end
//	system/init model=<resolved>         <- real user turn starts
//
// Without the initialize control_request no replay happens, and the single
// system/init carries the resolved model. Thus replay init is identified by
// model="unknown" and the real turn init by a resolved model after Send().
//
// The absorption window ends at whichever SDK signal arrives first:
//   - the synthetic aggregate result (isResumeReplayResult): definitive
//     end of transcript replay (dropped).
//   - system/init with a resolved model after Send(): start of the real
//     user turn (passed through).
//
// Returns true when the event was absorbed and must not be processed.
func (s *session) absorbResumeReplay(raw map[string]any, eventType string) bool {
	if !s.resumeReplayAbsorbing.Load() {
		return false
	}
	if isResumeReplayResult(raw) {
		s.endResumeReplay("synthetic result", s.resumeReplayDropped.Add(1))
		return true
	}
	if eventType == "system" && resultSubtype(raw) == "init" && s.resumeTurnSent.Load() {
		if model, _ := raw["model"].(string); model != "" && model != "unknown" {
			s.endResumeReplay("turn init", s.resumeReplayDropped.Load())
			return false
		}
	}
	s.resumeReplayDropped.Add(1)
	return true
}

func (s *session) endResumeReplay(boundary string, dropped int64) {
	if s.resumeReplayAbsorbing.Swap(false) && dropped > 0 {
		slog.Info("codebuddy: absorbed resume transcript replay",
			"session_id", s.CurrentSessionID(),
			"dropped_events", dropped,
			"boundary", boundary)
	}
}

func (s *session) handleSystem(raw map[string]any) {
	if model, ok := raw["model"].(string); ok && model != "" {
		s.activeModel.Store(model)
	}
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		s.sessionID.Store(sid)
		// e2e debugging aid: this is the correlation key between a Feishu
		// conversation and the underlying CB process. Without it, a silently
		// broken resume (session_id drift) is invisible.
		slog.Info("codebuddy: session established", "session_id", sid)
		evt := core.Event{Type: core.EventText, SessionID: sid}
		select {
		case s.events <- evt:
		case <-s.ctx.Done():
			return
		}
	}
	// One-shot usage recovery after --resume: the fresh process has no live
	// usage yet but the transcript records the previous process's tail.
	s.recoverUsageOnce.Do(func() {
		if s.GetContextUsage() != nil {
			return
		}
		if u := recoverUsageFromTranscript(s.transcriptPath(), s.ctxWindowOverride); u != nil {
			s.usageMu.Lock()
			if s.lastUsage == nil {
				s.lastUsage = u
				s.usageSource = "transcript-recovered"
			}
			s.usageMu.Unlock()
		}
	})
}

func (s *session) handleAssistant(raw map[string]any) {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}
	if usageRaw, ok := msg["usage"].(map[string]any); ok {
		input, _, cc, cr := parseUsage(usageRaw)
		// CB's stream-json assistant usage.input_tokens is the FULL prompt
		// size — it already includes cache-read/cache-creation tokens
		// (verified against CLI 2.188.1: input_tokens=28278 with
		// cache_read=28160, while result.modelUsage reports the uncached
		// portion as inputTokens=118). Anthropic's API uses disjoint
		// counters, but CB does not: adding cc/cr here double-counts the
		// cached prefix and roughly doubles the footer's ctx%.
		used := input
		if used > 0 {
			window := s.contextWindow(s.GetModel())
			s.usageMu.Lock()
			prevOutput := 0
			if s.lastUsage != nil {
				prevOutput = s.lastUsage.OutputTokens
			}
			s.lastUsage = &core.ContextUsage{
				UsedTokens:               used,
				TotalTokens:              used + prevOutput,
				InputTokens:              input,
				CachedInputTokens:        cr,
				CacheCreationInputTokens: cc,
				OutputTokens:             prevOutput,
				ContextWindow:            window,
			}
			s.usageSource = "event"
			s.usageCompacted = false // a fresh live usage supersedes the compacted count
			s.usageMu.Unlock()
		}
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
		switch contentType, _ := item["type"].(string); contentType {
		case "tool_use":
			toolName, _ := item["name"].(string)
			if toolName == "AskUserQuestion" {
				continue
			}
			evt := core.Event{
				Type:      core.EventToolUse,
				ToolName:  toolName,
				ToolInput: summarizeInput(toolName, item["input"]),
			}
			select {
			case s.events <- evt:
			case <-s.ctx.Done():
				return
			}
		case "thinking":
			if thinking, ok := item["thinking"].(string); ok && thinking != "" {
				evt := core.Event{Type: core.EventThinking, Content: thinking}
				select {
				case s.events <- evt:
				case <-s.ctx.Done():
					return
				}
			}
		case "text":
			if text, ok := item["text"].(string); ok && text != "" {
				evt := core.Event{Type: core.EventText, Content: text}
				select {
				case s.events <- evt:
				case <-s.ctx.Done():
					return
				}
			}
		}
	}
}

// isExplicitCompactCommand matches the slash command cc-connect sends for a
// user-initiated /compact (see Agent.CompressCommand).
func isExplicitCompactCommand(prompt string) bool {
	p := strings.TrimSpace(prompt)
	return p == "/compact" || strings.HasPrefix(p, "/compact ")
}

// compactSummaryFromContent extracts the <cb_summary> payload from a newer
// CodeBuddy compaction message. The payload is an agent-facing reconstruction
// of the whole conversation, NOT a user-facing summary; see
// compactDisplaySummary for what we actually show.
func compactSummaryFromContent(text string) string {
	lower := strings.ToLower(text)
	for _, tag := range []string{"cb_summary", "conversation_history_summary"} {
		open := "<" + tag
		idx := strings.Index(lower, open)
		if idx < 0 {
			continue
		}
		gt := strings.Index(text[idx:], ">")
		if gt < 0 {
			continue
		}
		start := idx + gt + 1
		end := strings.Index(strings.ToLower(text[start:]), "</"+tag)
		if end < 0 {
			continue
		}
		if summary := strings.TrimSpace(text[start : start+end]); summary != "" {
			return summary
		}
	}
	return ""
}

// replayContainerTags are the wrappers CodeBuddy uses to replay past turns
// inside <cb_summary>. A <summary> nested in one of these is a tool
// notification's error text, NOT the human-readable compaction summary.
var replayContainerTags = []string{
	"previous_user_message", "previous_assistant_message",
	"task-notification", "system-reminder",
}

// compactDisplaySummary returns the human-readable <summary> section only.
// CodeBuddy's <cb_summary> replays the conversation for agent continuity;
// showing all of it produces a wall of tool calls instead of a summary. Only
// a <summary> at the TOP level (outside any replay container) qualifies —
// otherwise replayed task-notification errors get mistaken for the summary
// and reported as "摘要生成失败".
func compactDisplaySummary(payload string) string {
	lower := strings.ToLower(payload)
	const tag = "summary"
	open, close := "<"+tag+">", "</"+tag+">"
	for pos := 0; pos < len(lower); {
		nextOpen := strings.Index(lower[pos:], open)
		nextClose := strings.Index(lower[pos:], close)
		if nextOpen < 0 {
			break
		}
		start := pos + nextOpen
		// Walk the container tags before this <summary>; if any replay
		// wrapper is still open, this is nested history — skip it.
		if replayDepth(lower[:start]) > 0 {
			pos = start + len(open)
			continue
		}
		bodyStart := start + len(open)
		end := strings.Index(lower[bodyStart:], close)
		if end < 0 {
			break
		}
		body := strings.TrimSpace(html.UnescapeString(payload[bodyStart : bodyStart+end]))
		if body != "" {
			return body
		}
		pos = bodyStart + end + len(close)
		_ = nextClose // close tags are counted in replayDepth, not here
	}
	return ""
}

// replayDepth counts currently-open replay container tags in text. Tags with
// attributes (e.g. <task-notification data-x="y">) are handled by matching
// only up to '>', and explicit closing tags decrement the depth.
func replayDepth(text string) int {
	depth := 0
	for pos := 0; pos < len(text); {
		l := strings.IndexByte(text[pos:], '<')
		if l < 0 {
			break
		}
		lt := pos + l
		gt := strings.IndexByte(text[lt:], '>')
		if gt < 0 {
			break
		}
		tagEnd := lt + gt
		inner := strings.TrimSpace(strings.ToLower(text[lt+1 : tagEnd]))
		inner = strings.TrimSuffix(inner, "/")
		closing := strings.HasPrefix(inner, "/")
		name := strings.TrimPrefix(inner, "/")
		if i := strings.IndexAny(name, " \t\n\r"); i >= 0 {
			name = name[:i]
		}
		for _, wrapper := range replayContainerTags {
			if name == wrapper {
				if closing {
					depth--
				} else {
					depth++
				}
				break
			}
		}
		pos = tagEnd + 1
	}
	return depth
}

// looksLikeCompactFailure rejects summaries that are obviously a tool error
// replayed by CodeBuddy instead of a generated summary.
func looksLikeCompactFailure(summary string) bool {
	if summary == "" {
		return true
	}
	s := strings.ToLower(summary)
	// Only a SHORT body can be a replayed tool error. A generated summary may
	// legitimately mention "error:", "exit code", "permission denied" or
	// "traceback" mid-sentence, so reject on length + the narrowest markers.
	if utf8.RuneCountInString(summary) > 300 {
		return false
	}
	for _, marker := range []string{
		"failed with exit code",
		"command not found",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// compactContextTokens reads the post-compaction context size from the
// compaction message metadata.
func compactContextTokens(raw map[string]any) int {
	provider, _ := raw["providerData"].(map[string]any)
	if provider == nil {
		if msg, ok := raw["message"].(map[string]any); ok {
			provider, _ = msg["providerData"].(map[string]any)
		}
	}
	tokens, ok := provider["contextTokens"].(float64)
	if !ok || tokens <= 0 {
		return 0
	}
	return int(tokens)
}

func (s *session) applyCompactContextTokens(tokens int) {
	if tokens <= 0 {
		return
	}
	s.usageMu.Lock()
	if s.lastUsage == nil {
		// A recovered session may have no usage yet; the compacted count is
		// authoritative, so create the record instead of dropping it.
		s.lastUsage = &core.ContextUsage{UsedTokens: tokens, TotalTokens: tokens}
	} else {
		s.lastUsage.UsedTokens = tokens
		s.lastUsage.TotalTokens = tokens + s.lastUsage.OutputTokens
	}
	s.usageCompacted = true
	s.usageMu.Unlock()
}

// surfaceCompactResult decides what the user sees for a manual /compact.
// Context compression success is determined by the post-compaction token
// count; summary success requires a non-empty <summary> that is not an error
// replay. Only the summary section is shown — never the full history payload.
func (s *session) surfaceCompactResult(payload string, tokens int) {
	if s.compactSummarySent.Swap(true) {
		return
	}
	before := int(s.compactBeforeTokens.Load())
	// tokens == 0 means the CLI did not report the post-compaction size (older
	// CLI). That is missing information, not a failed compaction — if a summary
	// was generated we still show it.
	hasTokens := tokens > 0
	compressed := hasTokens && (before <= 0 || tokens < before)
	display := compactDisplaySummary(payload)

	var msg string
	switch {
	case hasTokens && !compressed:
		msg = "上下文压缩失败"
	case display == "":
		// No <summary> section at all: CodeBuddy compressed the context but
		// skipped prose summary generation. That is a normal outcome, not an
		// error — keep the wording friendly. Auto-compact stays silent.
		if before <= 0 && !hasTokens {
			return
		}
		msg = "上下文已压缩，本次未生成摘要"
	case looksLikeCompactFailure(display):
		msg = "上下文已压缩，但摘要生成失败"
	default:
		msg = display
	}
	if compressed {
		s.applyCompactContextTokens(tokens)
	}
	evt := core.Event{Type: core.EventText, Content: msg}
	select {
	case s.events <- evt:
	case <-s.ctx.Done():
	}
}

func (s *session) handleUser(raw map[string]any) {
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
		// A synthetic compaction message carries only input_text; surface it
		// as the summary body instead of dropping it.
		if text, _ := item["text"].(string); text != "" {
			if payload := compactSummaryFromContent(text); payload != "" {
				s.surfaceCompactResult(payload, compactContextTokens(raw))
				// Keep scanning: the same message may also carry tool_result
				// items that must still be delivered.
				break
			}
		}
	}
	for _, contentItem := range contentArr {
		item, ok := contentItem.(map[string]any)
		if !ok {
			continue
		}
		if contentType, _ := item["type"].(string); contentType == "tool_result" {
			isError, _ := item["is_error"].(bool)
			var result string
			switch c := item["content"].(type) {
			case string:
				result = c
			case []any:
				var parts []string
				for _, elem := range c {
					if m, ok := elem.(map[string]any); ok {
						if t, _ := m["text"].(string); t != "" {
							parts = append(parts, t)
						}
					}
				}
				result = strings.Join(parts, "\n")
			}
			success := !isError
			code := 0
			if isError {
				code = 1
			}
			evt := core.Event{
				Type:         core.EventToolResult,
				ToolResult:   truncateStr(strings.TrimSpace(result), 500),
				ToolExitCode: &code,
				ToolSuccess:  &success,
			}
			select {
			case s.events <- evt:
			case <-s.ctx.Done():
				return
			}
		}
	}
}

func (s *session) handleResult(raw map[string]any) {
	// A --resume session replays its whole transcript on startup and emits one
	// synthetic aggregate result (num_turns = historical turn count,
	// duration_api_ms = 0, empty result). It is NOT the end of the current
	// user turn: treating it as one ends the active turn prematurely, so
	// subsequent AskUserQuestion control requests land on the unsolicited
	// reader and get denied with "no active user turn".
	if s.resumeSession && isResumeReplayResult(raw) {
		slog.Info("codebuddy: dropping resume transcript replay result",
			"session_id", s.CurrentSessionID(),
			"num_turns", raw["num_turns"])
		return
	}

	var content string
	if result, ok := raw["result"].(string); ok {
		content = result
	}
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		s.sessionID.Store(sid)
	}

	if isEmptyTaskNotificationResult(raw, content) {
		slog.Info("codebuddy: dropping empty task-notification result", "session_id", s.CurrentSessionID())
		return
	}

	explicitCompact := s.compactPending.Load()
	isCompaction := isCompactionResult(raw) || explicitCompact
	if isCompaction {
		s.compactPending.Store(false)
		// Only the explicit /compact path falls back to the transcript. An
		// old CLI already streamed the summary as assistant text, and a new
		// CLI emits the <cb_summary> user message handled above; replaying an
		// older summary here would duplicate it.
		if explicitCompact && !s.compactSummarySent.Load() {
			if payload, tokens := compactSummaryFromTranscript(s.transcriptPath()); payload != "" {
				s.surfaceCompactResult(payload, tokens)
			}
		}
		slog.Info("codebuddy: compaction event; continuing turn", "subtype", resultSubtype(raw))
	}

	var inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens int
	if usage, ok := raw["usage"].(map[string]any); ok {
		inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens = parseUsage(usage)
	}

	if w := modelUsageContextWindow(raw, s.GetModel()); w > 0 {
		s.reportedCtxWindow.Store(int64(w))
	}

	s.usageMu.Lock()
	haveExact := s.lastUsage != nil && s.usageSource == "event"
	compacted := s.usageCompacted
	s.usageMu.Unlock()
	if !haveExact && !compacted {
		if u := recoverUsageFromTranscript(s.transcriptPath(), s.ctxWindowOverride); u != nil {
			s.usageMu.Lock()
			s.lastUsage = u
			s.usageSource = "transcript"
			s.usageMu.Unlock()
		}
	}

	s.usageMu.Lock()
	if s.lastUsage != nil {
		if w := s.knownContextWindow(); w > 0 {
			s.lastUsage.ContextWindow = w
		}
		if outputTokens > 0 {
			s.lastUsage.OutputTokens = outputTokens
			s.lastUsage.TotalTokens = s.lastUsage.UsedTokens + outputTokens
		}
	}
	s.usageMu.Unlock()

	if !isCompaction {
		// e2e debugging aid: marks the end of an agent turn. Paired with
		// the "sending user message" line, a Feishu user can tell whether a
		// turn completed, and with what token usage.
		slog.Info("codebuddy: turn complete",
			"session_id", s.CurrentSessionID(),
			"input_tokens", inputTokens,
			"output_tokens", outputTokens,
			"usage_source", s.GetUsageSource())
	}

	var metadata map[string]any
	if isCompaction {
		// Mirror opencode's convention so the engine can surface a
		// compaction-summary card when the turn completes.
		metadata = map[string]any{"compaction_continue": true}
	}
	evt := core.Event{
		Type:                     core.EventResult,
		Content:                  content,
		SessionID:                s.CurrentSessionID(),
		Done:                     !isCompaction,
		Metadata:                 metadata,
		InputTokens:              inputTokens,
		OutputTokens:             outputTokens,
		CacheCreationInputTokens: cacheCreationTokens,
		CacheReadInputTokens:     cacheReadTokens,
	}
	select {
	case s.events <- evt:
	case <-s.ctx.Done():
	}
}

func (s *session) handleControlRequest(raw map[string]any) {
	requestID, _ := raw["request_id"].(string)
	request, _ := raw["request"].(map[string]any)
	if request == nil {
		return
	}
	subtype, _ := request["subtype"].(string)
	if subtype != "can_use_tool" {
		slog.Debug("codebuddy: unknown control request subtype", "subtype", subtype)
		return
	}

	toolName, _ := request["tool_name"].(string)
	input, _ := request["input"].(map[string]any)
	isAskUserQuestion := toolName == "AskUserQuestion"

	if s.autoApprove.Load() && !isAskUserQuestion {
		_ = s.RespondPermission(requestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: input,
		})
		return
	}
	if s.dontAsk.Load() && !isAskUserQuestion {
		_ = s.RespondPermission(requestID, core.PermissionResult{
			Behavior: "deny",
			Message:  "Permission mode is set to dontAsk.",
		})
		return
	}
	if s.acceptEditsOnly.Load() && isEditTool(toolName) {
		_ = s.RespondPermission(requestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: input,
		})
		return
	}

	slog.Info("codebuddy: permission request", "request_id", requestID, "tool", toolName)
	evt := core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     toolName,
		ToolInput:    summarizeInput(toolName, input),
		ToolInputRaw: input,
	}
	if isAskUserQuestion {
		evt.Questions = parseUserQuestions(input)
	}
	select {
	case s.events <- evt:
	case <-s.ctx.Done():
	}
}

// RespondPermission writes a control_response to CB's stdin.
//
// Shape (spike-verified 2026-10-24 against CB 2.172.1): the allow path reads
// `response.response.allowed` (bool), NOT `behavior` — the CC shape is
// recorded as "Permission denied by SDK". Deny carries `reason`, which CB
// feeds back to the agent as the tool result.
func (s *session) RespondPermission(requestID string, result core.PermissionResult) error {
	if !s.alive.Load() {
		return fmt.Errorf("session process is not running")
	}

	var permResponse map[string]any
	if result.Behavior == "allow" {
		updatedInput := result.UpdatedInput
		if updatedInput == nil {
			updatedInput = make(map[string]any)
		}
		permResponse = map[string]any{
			"allowed":      true,
			"updatedInput": updatedInput,
		}
	} else {
		msg := result.Message
		if msg == "" {
			msg = "The user denied this tool use. Stop and wait for the user's instructions."
		}
		permResponse = map[string]any{
			"allowed": false,
			"reason":  msg,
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
	// Info (not Debug): permission allow/deny decisions are exactly what an
	// operator debugging a stuck Feishu turn needs to see.
	slog.Info("codebuddy: permission response", "request_id", requestID, "allowed", result.Behavior == "allow")
	return s.writeJSON(controlResponse)
}

func (s *session) writeJSON(v any) error {
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if _, err := s.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write stdin: %w", err)
	}
	return nil
}

func isEditTool(toolName string) bool {
	switch toolName {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return true
	}
	return false
}

// Send writes a user message (with optional images and files) to CB's stdin.
//
// Images and files both take the save-to-disk + path-hint route. A 2026-10-25
// integration probe found that inline base64 image blocks make CB 2.172.1
// hunt the filesystem for a nonexistent image file (ls/find/python loops
// until the turn times out), while a real PNG on disk referenced by path is
// read cleanly via the Read tool. Base64 blocks are accepted by the CLI but
// not reliably grounded by the model, so we don't use them.
func (s *session) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !s.alive.Load() {
		return fmt.Errorf("session process is not running")
	}
	// Arm the resume-replay boundary: the next system/init belongs to this
	// real user turn, not to the startup transcript replay.
	s.resumeTurnSent.Store(true)

	if isExplicitCompactCommand(prompt) {
		s.compactPending.Store(true)
		s.compactSummarySent.Store(false)
		if u := s.GetContextUsage(); u != nil {
			s.compactBeforeTokens.Store(int64(u.UsedTokens))
		}
	}

	// e2e debugging aid: every user turn that leaves cc-connect must be
	// visible in the log so a missing Feishu reply can be traced to either
	// "never sent" or "sent but no response".
	slog.Info("codebuddy: sending user message",
		"session_id", s.CurrentSessionID(),
		"prompt_len", len(prompt),
		"images", len(images),
		"files", len(files))

	if len(images) == 0 && len(files) == 0 {
		return s.writeJSON(map[string]any{
			"type":    "user",
			"message": map[string]any{"role": "user", "content": prompt},
		})
	}

	attachDir := filepath.Join(s.workDir, ".cc-connect", "attachments")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		slog.Warn("codebuddy: mkdir attachments failed", "error", err, "path", attachDir)
	}

	var imagePaths []string
	for i, img := range images {
		ext := core.ExtFromMime(img.MimeType)
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			slog.Error("codebuddy: save image failed", "error", err)
			continue
		}
		imagePaths = append(imagePaths, fpath)
	}

	filePaths := core.SaveFilesToDisk(s.workDir, messageID, files)

	if len(imagePaths) == 0 && len(filePaths) == 0 {
		// Everything failed to save — degrade to a plain text turn rather
		// than sending an empty attachment list.
		return s.writeJSON(map[string]any{
			"type":    "user",
			"message": map[string]any{"role": "user", "content": prompt},
		})
	}

	textPart := prompt
	if textPart == "" {
		if len(imagePaths) > 0 {
			textPart = "Please analyze the attached image(s)."
		} else {
			textPart = "Please analyze the attached file(s)."
		}
	}
	if len(imagePaths) > 0 {
		textPart += "\n\nImages saved locally — use the Read tool on them: " + strings.Join(imagePaths, ", ")
	}
	if len(filePaths) > 0 {
		textPart += "\n\nFiles saved locally, please read them: " + strings.Join(filePaths, ", ")
	}

	return s.writeJSON(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": textPart},
	})
}

func (s *session) Events() <-chan core.Event { return s.events }

func (s *session) CurrentSessionID() string {
	if v, ok := s.sessionID.Load().(string); ok {
		return v
	}
	return ""
}

func (s *session) GetModel() string {
	if v, ok := s.activeModel.Load().(string); ok {
		return v
	}
	return ""
}

func (s *session) GetWorkDir() string { return s.workDir }

func (s *session) Alive() bool {
	if s.cmd == nil || s.cmd.Process == nil {
		return false
	}
	return s.alive.Load()
}

func (s *session) GetContextUsage() *core.ContextUsage {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.lastUsage
}

// GetUsageSource implements core.UsageSourceReporter.
func (s *session) GetUsageSource() string {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.usageSource
}

func (s *session) Close() error {
	s.stdinMu.Lock()
	if err := s.stdin.Close(); err != nil {
		slog.Warn("codebuddy: close stdin", "error", err)
	}
	s.stdinMu.Unlock()

	graceful := s.gracefulStopTimeout
	if graceful <= 0 {
		graceful = 8 * time.Second
	}

	select {
	case <-s.done:
		slog.Info("codebuddy: exited cleanly after stdin close")
		return nil
	case <-time.After(graceful):
		slog.Warn("codebuddy: graceful stop timed out, sending SIGTERM", "timeout", graceful)
	}

	if err := signalProcessGroup(s.cmd, syscall.SIGTERM); err != nil {
		slog.Warn("codebuddy: signal SIGTERM", "error", err)
	}
	select {
	case <-s.done:
		slog.Info("codebuddy: exited after SIGTERM")
		return nil
	case <-time.After(5 * time.Second):
		slog.Warn("codebuddy: SIGTERM timed out, sending SIGKILL")
	}

	s.cancel()
	const killAttempts = 3
	var killErr error
	for attempt := 1; attempt <= killAttempts; attempt++ {
		if killErr = forceKillCmd(s.cmd); killErr == nil {
			break
		}
		slog.Warn("codebuddy: force kill attempt failed", "attempt", attempt, "max_attempts", killAttempts, "error", killErr)
		select {
		case <-s.done:
			return nil
		case <-time.After(2 * time.Second):
		}
	}

	select {
	case <-s.done:
		return nil
	case <-time.After(10 * time.Second):
		pid := -1
		if s.cmd != nil && s.cmd.Process != nil {
			pid = s.cmd.Process.Pid
		}
		if killErr != nil {
			return fmt.Errorf("process tree (pid %d) still alive after SIGKILL retries: %w", pid, killErr)
		}
		return fmt.Errorf("process tree (pid %d) still alive 10s after SIGKILL reported success", pid)
	}
}

// transcriptPath resolves ~/.codebuddy/projects/<key>/<session-id>.jsonl from
// the session process env (honoring CODEBUDDY_CONFIG_DIR) and workDir.
func (s *session) transcriptPath() string {
	if s.transcriptOverride != "" {
		return s.transcriptOverride
	}
	sessionID := s.CurrentSessionID()
	if sessionID == "" || s.workDir == "" {
		return ""
	}
	configHome := configHomeFromEnv(s.cmdEnv())
	if configHome == "" {
		return ""
	}
	absWorkDir, err := filepath.Abs(s.workDir)
	if err != nil {
		return ""
	}
	projectDir := findProjectDir(configHome, absWorkDir)
	if projectDir == "" {
		return ""
	}
	return filepath.Join(projectDir, sessionID+".jsonl")
}

func (s *session) cmdEnv() []string {
	if s.cmd == nil || s.cmd.Env == nil {
		return nil
	}
	return s.cmd.Env
}

func (s *session) contextWindow(model string) int {
	if w := s.knownContextWindow(); w > 0 {
		return w
	}
	return defaultContextWindow(model)
}

// knownContextWindow returns the override, else CB's reported window, else 0.
func (s *session) knownContextWindow() int {
	if s.ctxWindowOverride > 0 {
		return s.ctxWindowOverride
	}
	return int(s.reportedCtxWindow.Load())
}

// modelUsageContextWindow extracts the session model's contextWindow from a
// result event's modelUsage map.
func modelUsageContextWindow(raw map[string]any, model string) int {
	byModel, _ := raw["modelUsage"].(map[string]any)
	if len(byModel) == 0 {
		return 0
	}
	windowOf := func(v any) int {
		entry, _ := v.(map[string]any)
		return asInt(entry["contextWindow"])
	}
	if model == "" {
		if len(byModel) == 1 {
			for _, v := range byModel {
				return windowOf(v)
			}
		}
		return 0
	}
	if v, ok := byModel[model]; ok {
		return windowOf(v)
	}
	for k, v := range byModel {
		if strings.EqualFold(k, model) {
			return windowOf(v)
		}
	}
	return 0
}

// defaultContextWindow falls back to the CB-reported 1M window for
// "space-bunny"-class models and 200k otherwise.
func defaultContextWindow(model string) int {
	return 1_000_000
}

// buildAppendSystemPrompt merges the cc-connect prompt, platform hints and
// the user's append text (mirrors the Claude Code adapter).
func buildAppendSystemPrompt(agentPrompt, platformPrompt, userAppend string) string {
	var parts []string
	for _, p := range []string{agentPrompt, platformPrompt, userAppend} {
		if strings.TrimSpace(p) != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n\n")
}

// parseUsage extracts the four token counters from a usage block.
func parseUsage(usage map[string]any) (input, output, cacheCreation, cacheRead int) {
	input = asInt(usage["input_tokens"])
	output = asInt(usage["output_tokens"])
	cacheCreation = asInt(usage["cache_creation_input_tokens"])
	cacheRead = asInt(usage["cache_read_input_tokens"])
	return
}

func asInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// isEmptyTaskNotificationResult mirrors the CC adapter's resume-replay filter.
func isEmptyTaskNotificationResult(raw map[string]any, content string) bool {
	if content != "" {
		return false
	}
	origin, _ := raw["origin"].(map[string]any)
	if kind, _ := origin["kind"].(string); kind != "task-notification" {
		return false
	}
	turns, ok := raw["num_turns"].(float64)
	return ok && turns == 0
}

// isResumeReplayResult detects CodeBuddy's synthetic aggregate result emitted
// while replaying a resumed session's transcript. It has no API time and
// reports the historical turn count rather than the current turn.
func isResumeReplayResult(raw map[string]any) bool {
	apiMs, _ := raw["duration_api_ms"].(float64)
	if apiMs > 0 {
		return false
	}
	turns, ok := raw["num_turns"].(float64)
	if !ok || turns <= 1 {
		return false
	}
	content, _ := raw["result"].(string)
	return content == ""
}

func isCompactionResult(raw map[string]any) bool {
	return resultSubtype(raw) == "compact" || resultSubtype(raw) == "compaction"
}

func resultSubtype(raw map[string]any) string {
	if s, ok := raw["subtype"].(string); ok {
		return s
	}
	return ""
}

// configHomeFromEnv resolves ~/.codebuddy (or CODEBUDDY_CONFIG_DIR) from an
// env slice. Falls back to $HOME/.codebuddy.
func configHomeFromEnv(env []string) string {
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == "CODEBUDDY_CONFIG_DIR" && v != "" {
			return v
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codebuddy")
}

// newLineScanner returns a scanner sized for transcript lines.
func newLineScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 256*1024), 256*1024)
	return sc
}

// shellJoinArgs joins args into a single shell-passthrough string when a
// cmd_args_flag wrapper is in use (mirrors the CC adapter).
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
		b.WriteString(strings.ReplaceAll(a, "'", `'\''`))
		b.WriteByte('\'')
	}
	return b.String()
}
