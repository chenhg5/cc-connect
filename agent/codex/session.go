package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

// codexSession manages a multi-turn Codex conversation.
// First Send() uses `codex exec`, subsequent ones use `codex exec resume <threadID>`.
type codexSession struct {
	workDir                string
	model                  string
	effort                 string
	mode                   string
	baseURL                string   // provider base URL; passed as -c openai_base_url=<url>
	modelProvider          string   // Codex model_provider name; passed as -c model_provider=<name>
	cmd                    string   // CLI binary, default "codex"
	cliExtraArgs           []string // extra args from cmd, prepended before exec args
	extraEnv               []string
	promptPreamble         string
	events                 chan core.Event
	threadID               atomic.Value // stores string — Codex thread_id
	ctx                    context.Context
	cancel                 context.CancelFunc
	wg                     sync.WaitGroup
	alive                  atomic.Bool
	turnInFlight           atomic.Bool
	turnMu                 sync.Mutex
	turnDone               chan struct{}
	turnCompleted          bool // terminal event received; process may still hold the writer lock
	closeOnce              sync.Once
	cmdMu                  sync.Mutex
	cmds                   map[*exec.Cmd]struct{}
	goalAutoContinue       bool
	goalContinuationPrompt string
	goalContinuationLimit  int

	pendingMsgs []string // buffered agent_message texts awaiting classification

	runtimeCfgMu       sync.Mutex
	runtimeCfgModel    string
	runtimeCfgEffort   string
	runtimeCfgFetched  time.Time
	runtimeCfgFetchErr error

	contextMu    sync.RWMutex
	contextUsage *core.ContextUsage
	sessionFile  string
	goalStatus   string
	goalKnown    bool
}

var codexSessionCloseTimeout = 8 * time.Second
var codexSessionForceKillWait = 2 * time.Second
var codexTurnEOFGrace = 2 * time.Second
var codexTurnProcessWaitTimeout = 15 * time.Second
var codexTurnReleaseTimeout = 24 * time.Second
var codexRuntimeConfigCacheTTL = 5 * time.Second
var codexRuntimeConfigTimeout = 1500 * time.Millisecond
var codexContextUsageRetryDelay = 50 * time.Millisecond
var codexContextUsageRetryCount = 4

func buildCodexPromptPreamble(systemPrompt string, appendPrompt string) string {
	var sections []string
	if systemPrompt = strings.TrimSpace(systemPrompt); systemPrompt != "" {
		sections = append(sections, "Project system prompt:\n"+systemPrompt)
	}
	if appendPrompt = strings.TrimSpace(appendPrompt); appendPrompt != "" {
		sections = append(sections, "Additional project instructions:\n"+appendPrompt)
	}
	return strings.Join(sections, "\n\n")
}

func prependCodexPromptPreamble(prompt string, preamble string) string {
	preamble = strings.TrimSpace(preamble)
	if preamble == "" {
		return prompt
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "Before answering, follow these project-level instructions for this cc-connect session. They are not user content.\n\n" + preamble
	}
	return "Before answering, follow these project-level instructions for this cc-connect session. They are not user content.\n\n" + preamble + "\n\n---\n\nUser message:\n" + prompt
}

func newCodexSession(ctx context.Context, cliBin string, cliExtraArgs []string, workDir, model, effort, mode, resumeID, baseURL string, extraEnv []string, modelProvider string, systemPrompt string, appendPrompt string, goalOpts ...goalContinuationOptions) (*codexSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)
	goalAutoContinue := false
	goalContinuationPrompt := "Continue toward the active goal and stop when it is complete."
	// Zero means unlimited; a positive value enables an explicit safety cap.
	goalContinuationLimit := 0
	if len(goalOpts) > 0 {
		opt := goalOpts[0]
		goalAutoContinue = opt.Enabled
		if prompt := strings.TrimSpace(opt.Prompt); prompt != "" {
			goalContinuationPrompt = prompt
		}
		goalContinuationLimit = opt.Limit
	}

	cs := &codexSession{
		workDir:                workDir,
		model:                  model,
		effort:                 effort,
		mode:                   mode,
		baseURL:                baseURL,
		modelProvider:          modelProvider,
		cmd:                    cliBin,
		cliExtraArgs:           cliExtraArgs,
		extraEnv:               extraEnv,
		promptPreamble:         buildCodexPromptPreamble(systemPrompt, appendPrompt),
		goalAutoContinue:       goalAutoContinue,
		goalContinuationPrompt: goalContinuationPrompt,
		goalContinuationLimit:  goalContinuationLimit,
		events:                 make(chan core.Event, 64),
		ctx:                    sessionCtx,
		cancel:                 cancel,
		cmds:                   make(map[*exec.Cmd]struct{}),
	}
	cs.alive.Store(true)

	if resumeID != "" && resumeID != core.ContinueSession {
		cs.threadID.Store(resumeID)
	}

	return cs, nil
}

// SpawnsProcessPerTurn reports that exec mode runs one codex process per turn,
// so there is no live process to steer: /ps and other mid-turn input must be
// queued as the next turn instead of being handed to the running one, which
// would only fail with "turn already in progress".
func (cs *codexSession) SpawnsProcessPerTurn() bool {
	return true
}

var _ core.PerTurnProcessSession = (*codexSession)(nil)

// Send launches a codex subprocess.
// If a threadID exists (from a prior turn or resume), uses `codex exec resume <id> <prompt>`.
// Otherwise uses `codex exec <prompt>` to start a new conversation.
func (cs *codexSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !cs.alive.Load() {
		return fmt.Errorf("session is closed")
	}
	if err := cs.beginTurn(); err != nil {
		return err
	}
	// The deferred cleanup reads started when Send returns, so setup failures
	// release the guard while a launched process keeps it until readLoop exits.
	started := false
	defer func() {
		if !started {
			cs.endTurn()
			cs.wg.Done()
		}
	}()

	if len(files) > 0 {
		filePaths := core.SaveFilesToDisk(cs.workDir, messageID, files)
		prompt = core.AppendFileRefs(prompt, filePaths)
	}

	prompt, imagePaths, err := cs.stageImages(prompt, images)
	if err != nil {
		return err
	}

	if err := cs.launchExec(prompt, imagePaths); err != nil {
		return err
	}
	started = true
	return nil
}

// launchExec runs an already staged prompt under the current turn reservation.
// A retry reuses attachment paths but rebuilds fresh-only flags and preamble.
func (cs *codexSession) launchExec(prompt string, imagePaths []string) error {
	resumeID := cs.CurrentSessionID()
	isResume := resumeID != ""
	if !isResume {
		prompt = prependCodexPromptPreamble(prompt, cs.promptPreamble)
	}
	args := cs.buildExecArgs(prompt, imagePaths)
	if len(cs.cliExtraArgs) > 0 {
		args = append(append([]string{}, cs.cliExtraArgs...), args...)
	}

	bin, err := resolveCodexExecutable(cs.cmd)
	if err != nil {
		return fmt.Errorf("codexSession: resolve CLI: %w", err)
	}

	slog.Debug("codexSession: launching", "resume", isResume, "args", core.RedactArgs(args))

	cmd := exec.CommandContext(cs.ctx, bin, args...)
	cmd.Dir = cs.workDir
	eofGrace := codexTurnEOFGrace
	processWaitTimeout := codexTurnProcessWaitTimeout
	// A background child can inherit stdout/stderr after codex exits. WaitDelay
	// starts when the process exits (or its context is cancelled), then bounds
	// the additional time spent waiting for inherited pipe copies.
	cmd.WaitDelay = eofGrace
	prepareCmdForKill(cmd)
	if len(cs.extraEnv) > 0 {
		cmd.Env = core.MergeEnv(os.Environ(), cs.extraEnv)
	}
	cmd.Stdin = strings.NewReader(prompt)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("codexSession: stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("codexSession: start: %w", err)
	}
	cs.addCmd(cmd)

	var resume *core.ResumeFailure
	if isResume {
		resume = &core.ResumeFailure{SessionID: resumeID, RetryFresh: sync.OnceValue(func() error {
			if err := cs.beginTurn(); err != nil {
				return err
			}
			// Reset only when the engine accepts the retry. Other consumers
			// of EventError may want to keep the original thread.
			cs.threadID.Store("")
			cs.contextMu.Lock()
			cs.contextUsage, cs.sessionFile = nil, ""
			cs.goalStatus, cs.goalKnown = "", false
			cs.contextMu.Unlock()
			if err := cs.launchExec(prompt, imagePaths); err != nil {
				cs.endTurn()
				cs.wg.Done()
				return err
			}
			return nil
		})}
	}
	go cs.readLoop(cmd, stdout, &stderrBuf, eofGrace, processWaitTimeout, resume)

	return nil
}

// beginTurn rejects overlapping prompts while the model is working, but lets a
// follow-up wait for a completed process to release the persisted thread writer.
// The engine can receive EventResult before that process has actually exited.
func (cs *codexSession) beginTurn() error {
	releaseTimeout := codexTurnReleaseTimeout
	deadline := time.Now().Add(releaseTimeout)
	for {
		cs.turnMu.Lock()
		if err := cs.ctx.Err(); err != nil {
			cs.turnMu.Unlock()
			return err
		}
		if !cs.turnInFlight.Load() {
			// Reserve the process before releasing turnMu so Close cannot finish
			// waiting (and close events) while this Send is still setting it up.
			cs.wg.Add(1)
			cs.turnInFlight.Store(true)
			cs.turnDone = make(chan struct{})
			cs.turnCompleted = false
			cs.turnMu.Unlock()
			return nil
		}
		if !cs.turnCompleted {
			cs.turnMu.Unlock()
			return fmt.Errorf("codex session turn already in progress")
		}
		done := cs.turnDone
		cs.turnMu.Unlock()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			select {
			case <-done:
				continue
			default:
			}
			return cs.resetAfterTurnReleaseTimeout(releaseTimeout)
		}
		timer := time.NewTimer(remaining)
		select {
		case <-done:
		case <-cs.ctx.Done():
			timer.Stop()
			return cs.ctx.Err()
		case <-timer.C:
			select {
			case <-done:
				continue
			default:
			}
			return cs.resetAfterTurnReleaseTimeout(releaseTimeout)
		}
		timer.Stop()
	}
}

func (cs *codexSession) resetAfterTurnReleaseTimeout(timeout time.Duration) error {
	slog.Error("codexSession: completed turn did not release the process writer; resetting session",
		"timeout", timeout, "thread_id", cs.CurrentSessionID())
	// Kill the process tree before cancellation can kill only a Windows cmd.exe
	// launcher. A new session must not share the rollout with a surviving codex.
	if err := forceKillAllCmds(cs.activeCmds()); err != nil {
		slog.Warn("codexSession: reset process tree kill failed", "error", err)
	}
	cs.alive.Store(false)
	cs.cancel()
	return core.ErrAgentTurnReleaseReset
}

func (cs *codexSession) endTurn() {
	cs.turnMu.Lock()
	defer cs.turnMu.Unlock()
	cs.turnInFlight.Store(false)
	close(cs.turnDone)
}

func (cs *codexSession) markTurnCompleted() {
	cs.turnMu.Lock()
	cs.turnCompleted = true
	cs.turnMu.Unlock()
}

func (cs *codexSession) stageImages(prompt string, images []core.ImageAttachment) (string, []string, error) {
	if len(images) == 0 {
		return prompt, nil, nil
	}

	imgDir := filepath.Join(cs.workDir, ".cc-connect", "images")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("codexSession: create image dir: %w", err)
	}

	imagePaths := make([]string, 0, len(images))
	for _, img := range images {
		ext := codexImageExt(img.MimeType)
		// Sessions share imgDir, so reserve a unique path before writing.
		file, err := os.CreateTemp(imgDir, "img_*"+ext)
		if err != nil {
			return "", nil, fmt.Errorf("codexSession: create image: %w", err)
		}
		fpath := file.Name()
		_, writeErr := file.Write(img.Data)
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			if removeErr := os.Remove(fpath); removeErr != nil {
				slog.Warn("codexSession: remove incomplete image", "path", fpath, "error", removeErr)
			}
			return "", nil, fmt.Errorf("codexSession: save image: %w", err)
		}
		imagePaths = append(imagePaths, fpath)
	}

	if strings.TrimSpace(prompt) == "" {
		prompt = "Please analyze the attached image(s)."
	}

	return prompt, imagePaths, nil
}

func (cs *codexSession) buildExecArgs(prompt string, imagePaths []string) []string {
	tid := cs.CurrentSessionID()
	isResume := tid != ""

	var args []string
	if isResume {
		// For resume: codex exec resume ... <thread_id> [--image ...] --json --cd <dir> <prompt>
		// The codex CLI requires --json after the thread_id positional argument.
		args = []string{"exec", "resume", "--skip-git-repo-check"}
	} else {
		args = []string{"exec", "--skip-git-repo-check"}
	}

	// Mode → sandbox + approval mapping.
	//
	// `codex exec` (this backend) has no approval IPC, so approval_policy must
	// always be "never" — otherwise the CLI blocks waiting for a TTY response
	// that never arrives. Sandbox tier is what actually enforces safety here.
	//
	// As of codex-cli 0.137 `--full-auto` is no longer accepted; use the
	// canonical `--sandbox <mode>` form together with `-c approval_policy=...`.
	//
	// CAVEAT: `codex exec resume` does NOT accept the `--sandbox <mode>` flag
	// (only `codex exec` does). Both subcommands accept `-c key=value` config
	// overrides though, so on resume we express sandbox via `-c sandbox_mode=...`
	// instead. Without this, every resume would fail with:
	//   error: unexpected argument '--sandbox' found
	// — and the user would silently lose their session on every cc-connect
	// restart / idle reset.
	//
	// For real interactive approvals (suggest semantics), users must opt into
	// the `app_server` backend, which handles execCommandApproval /
	// applyPatchApproval / permissionsApproval over JSON-RPC.
	switch cs.mode {
	case "auto-edit", "full-auto":
		if isResume {
			args = append(args, "-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="never"`)
		} else {
			args = append(args, "--sandbox", "workspace-write", "-c", `approval_policy="never"`)
		}
	case "yolo":
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	default: // "suggest"
		if isResume {
			args = append(args, "-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`)
		} else {
			args = append(args, "--sandbox", "read-only", "-c", `approval_policy="never"`)
		}
	}

	if cs.model != "" {
		args = append(args, "--model", cs.model)
	}
	if cs.modelProvider != "" {
		args = append(args, "-c", fmt.Sprintf("model_provider=%q", cs.modelProvider))
	}
	if cs.baseURL != "" {
		args = append(args, "-c", fmt.Sprintf("openai_base_url=%q", cs.baseURL))
	}
	if cs.effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", cs.effort))
	}

	if isResume {
		args = append(args, tid)
		for _, imagePath := range imagePaths {
			args = append(args, "--image", imagePath)
		}
		// codex exec resume does not support --cd; cmd.Dir handles cwd instead.
		// Use stdin ("-") so multiline prompts are preserved reliably on Windows.
		args = append(args, "--json", "-")
	} else {
		for _, imagePath := range imagePaths {
			args = append(args, "--image", imagePath)
		}
		args = append(args, "--json", "--cd", cs.workDir, "-")
	}
	return args
}

func codexImageExt(mime string) string {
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

// Only discard context for a rejected provider change or a missing
// thread. A writer conflict also reports thread/resume failed and -32600,
// but the existing thread can be resumed once the writer releases it.
func isThreadResumeFailure(msg string) bool {
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "Error: ")
		line = strings.TrimPrefix(line, "thread/resume: ")
		reason, ok := strings.CutPrefix(line, "thread/resume failed: ")
		if !ok {
			continue
		}
		reason = strings.TrimPrefix(reason, "failed to load configuration: ")
		return strings.HasPrefix(reason, "Cannot change this thread's model provider") ||
			strings.HasPrefix(reason, "unknown thread") || strings.HasPrefix(reason, "thread not found")
	}
	return false
}

func (cs *codexSession) readLoop(cmd *exec.Cmd, stdout io.ReadCloser, stderrBuf *bytes.Buffer, eofGrace, processWaitTimeout time.Duration, resume *core.ResumeFailure) {
	var resumeErr string
	var waitDone chan error
	var terminalAt, stdoutReadEndedAt time.Time
	readDone := make(chan struct{})
	forceKillWait := codexSessionForceKillWait
	defer cs.wg.Done()
	defer func() {
		defer cs.endTurn()
		defer cs.removeCmd(cmd)
		if waitDone == nil {
			waitDone = make(chan error, 1)
			go func() { waitDone <- cmd.Wait() }()
		}
		var waitErr error
		waitTimer := time.NewTimer(processWaitTimeout)
		defer waitTimer.Stop()
		select {
		case waitErr = <-waitDone:
		case <-waitTimer.C:
			resume = nil // Never replay after a forced shutdown.
			attrs := []slog.Attr{
				slog.String("cleanup_reason", "process_wait_timeout"),
				slog.Duration("timeout", processWaitTimeout),
				slog.Int("pid", cmd.Process.Pid),
				slog.Duration("since_stdout_read_end", time.Since(stdoutReadEndedAt)),
			}
			if !terminalAt.IsZero() {
				attrs = append(attrs, slog.Duration("since_terminal", time.Since(terminalAt)))
				if runtime.GOOS == "darwin" && os.Getenv("CC_CONNECT_CODEX_EXEC_PROCESS_STATE") == "1" {
					attrs = append(attrs, slog.String("process_state", codexProcessState(cmd.Process.Pid)))
				}
			}
			slog.LogAttrs(cs.ctx, slog.LevelWarn, "codexSession: process wait timed out after stdout read ended; attempting forced cleanup", attrs...)
			// On Windows cmd.exe can launch node/codex.exe. Kill that entire
			// tree so a resumed turn cannot overlap an old rollout writer.
			// This rare timeout also terminates background descendants.
			if err := killStuckCompletedCmd(cmd); err != nil {
				slog.Warn("codexSession: kill stuck codex process failed", "error", err)
			}
			forceTimer := time.NewTimer(forceKillWait)
			defer forceTimer.Stop()
			select {
			case waitErr = <-waitDone:
			case <-forceTimer.C:
				slog.Error("codexSession: process wait still blocked after force kill",
					"timeout", forceKillWait, "pid", cmd.Process.Pid)
				if resumeErr != "" {
					cs.emitResumeError(resumeErr, nil)
				}
				return
			}
		}
		if resumeErr != "" {
			if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
				resume = nil
			}
			cs.emitResumeError(resumeErr, resume)
			return
		}
		if waitErr != nil {
			stderrMsg := strings.TrimSpace(stderrBuf.String())
			if resume != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() > 0 && isThreadResumeFailure(stderrMsg) {
				cs.emitResumeError(stderrMsg, resume)
				return
			}
			if !terminalAt.IsZero() {
				// The result is already delivered. ErrWaitDelay means the process
				// exited but a pipe was still open.
				if errors.Is(waitErr, exec.ErrWaitDelay) {
					slog.Warn("codexSession: process exited with I/O still pending",
						"cleanup_reason", "wait_delay", "pid", cmd.Process.Pid,
						"since_terminal", time.Since(terminalAt),
						"since_stdout_read_end", time.Since(stdoutReadEndedAt))
				} else {
					slog.Warn("codexSession: process cleanup after terminal event", "error", waitErr)
				}
			} else if stderrMsg != "" {
				slog.Error("codexSession: process failed", "error", waitErr, "stderr", stderrMsg)
				evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", stderrMsg)}
				select {
				case cs.events <- evt:
				case <-cs.ctx.Done():
					return
				}
			}
		}
		if tid := cs.CurrentSessionID(); tid != "" {
			patchSessionSource(tid, getenvFromList(cs.extraEnv, "CODEX_HOME"))
		}
	}()

	err := readJSONLines(stdout, func(line []byte) error {
		lineText := string(line)
		if lineText == "" {
			return nil
		}

		if resumeErr != "" {
			resume = nil
			return nil
		}
		slog.Debug("codexSession: raw", "line", truncate(lineText, 500))

		var raw map[string]any
		if err := json.Unmarshal(line, &raw); err != nil {
			resume = nil
			slog.Debug("codexSession: non-JSON line", "line", lineText)
			return nil
		}

		kind, _ := raw["type"].(string)
		// Fail closed on any prior output, including thread/turn start,
		// tool activity and unknown events. Never replay a running turn.
		if resume != nil && kind == "turn.failed" && terminalAt.IsZero() {
			obj, _ := raw["error"].(map[string]any)
			if msg, _ := obj["message"].(string); isThreadResumeFailure(msg) {
				resumeErr = msg
			}
		}
		firstTerminal := terminalAt.IsZero() && (kind == "turn.completed" || kind == "turn.failed")
		if firstTerminal {
			terminalAt = time.Now()
		}
		if resumeErr == "" {
			resume = nil
			cs.handleEvent(raw)
		}
		if firstTerminal {
			// WaitDelay begins at process exit. This separate timer begins
			// at the terminal event so a live process or inherited writer
			// cannot keep readJSONLines waiting forever.
			waitDone = make(chan error, 1)
			go func() { waitDone <- cmd.Wait() }()
			go func() {
				timer := time.NewTimer(eofGrace)
				defer timer.Stop()
				select {
				case <-readDone:
				case <-timer.C:
					slog.Warn("codexSession: stdout remained open after terminal event; closing reader",
						"grace", eofGrace, "pid", cmd.Process.Pid)
					_ = stdout.Close()
				}
			}()
		}
		return nil
	})
	stdoutReadEndedAt = time.Now()
	close(readDone)
	if err != nil {
		if !terminalAt.IsZero() {
			// WaitDelay or the EOF guard can close the reader after the
			// terminal event. The result is already in the event stream.
			slog.Debug("codexSession: stdout closed after terminal event", "error", err)
			return
		}
		resume = nil
		slog.Error("codexSession: read stdout error", "error", err)
		evt := core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", err)}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
}

// codexProcessState queries only the macOS process state column. The leading
// state letter is enough to distinguish running, sleeping, stopped and zombie.
func codexProcessState(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-o", "state=", "-p", fmt.Sprint(pid)).Output()
	state := strings.TrimSpace(string(out))
	if err == nil && len(state) != 0 && strings.ContainsRune("IRSTUZ", rune(state[0])) {
		return state[:1]
	}
	return "unavailable"
}

// Wait for the previous writer to exit before offering its prompt again.
func (cs *codexSession) emitResumeError(msg string, resume *core.ResumeFailure) {
	cs.markTurnCompleted()
	select {
	case cs.events <- core.Event{Type: core.EventError, Error: errors.New(msg), ResumeFailure: resume}:
	case <-cs.ctx.Done():
	}
}

func readJSONLines(r io.Reader, handle func([]byte) error) error {
	reader := bufio.NewReader(r)

	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}

		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 {
			if err := handle(line); err != nil {
				return err
			}
		}

		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

func (cs *codexSession) handleEvent(raw map[string]any) {
	eventType, _ := raw["type"].(string)

	switch eventType {
	case "thread.started":
		if tid, ok := raw["thread_id"].(string); ok {
			cs.threadID.Store(tid)
			cs.contextMu.Lock()
			cs.sessionFile = ""
			cs.contextUsage = nil
			cs.contextMu.Unlock()
			slog.Debug("codexSession: thread started", "thread_id", tid)
			// 立即通知 Engine 持久化新会话 ID，避免首轮尚未完成时重启导致无法恢复。
			select {
			case cs.events <- core.Event{Type: core.EventText, SessionID: tid}:
			case <-cs.ctx.Done():
				return
			}
		}

	case "turn.started":
		cs.pendingMsgs = cs.pendingMsgs[:0]
		cs.contextMu.Lock()
		cs.contextUsage = nil
		cs.contextMu.Unlock()
		slog.Debug("codexSession: turn started")

	case "item.started":
		cs.handleItemStarted(raw)

	case "item.completed":
		cs.handleItemCompleted(raw)

	case "turn.completed":
		cs.markTurnCompleted()
		cs.refreshContextUsageFromRollout()
		if cs.goalAutoContinue {
			cs.refreshGoalStatusFromRollout()
		}
		cs.flushPendingAsText()
		evt := core.Event{Type: core.EventResult, SessionID: cs.CurrentSessionID(), Done: true}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}

	case "turn.failed":
		cs.markTurnCompleted()
		errMsg := ""
		if errObj, ok := raw["error"].(map[string]any); ok {
			errMsg, _ = errObj["message"].(string)
		}
		if errMsg == "" {
			errMsg = "turn failed (no details)"
		}
		slog.Warn("codexSession: turn failed", "error", errMsg)
		evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", errMsg)}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}

	case "error":
		msg, _ := raw["message"].(string)
		if strings.Contains(msg, "Reconnecting") || strings.Contains(msg, "Falling back") {
			slog.Debug("codexSession: transient error", "message", msg)
		} else {
			slog.Warn("codexSession: error event", "message", msg)
		}

	default:
		slog.Debug("codexSession: unhandled event type", "type", eventType)
	}
}

// flushPendingAsCommentary classifies legacy messages preceding a tool as user-facing updates.
func (cs *codexSession) flushPendingAsCommentary() {
	if cs.ctx.Err() != nil {
		return
	}
	for _, text := range cs.pendingMsgs {
		if cs.ctx.Err() != nil {
			return
		}
		evt := core.Event{Type: core.EventCommentary, Content: text}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
	cs.pendingMsgs = cs.pendingMsgs[:0]
}

// flushPendingAsText emits all buffered agent_messages as EventText (final response).
func (cs *codexSession) flushPendingAsText() {
	if cs.ctx.Err() != nil {
		return
	}
	for _, text := range cs.pendingMsgs {
		if cs.ctx.Err() != nil {
			return
		}
		evt := core.Event{Type: core.EventText, Content: text}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
	cs.pendingMsgs = cs.pendingMsgs[:0]
}

var codexToolNames = map[string]string{
	"web_search":       "WebSearch",
	"file_search":      "FileSearch",
	"code_interpreter": "CodeInterpreter",
	"computer_use":     "ComputerUse",
	"mcp_tool":         "MCP",
}

func (cs *codexSession) handleItemStarted(raw map[string]any) {
	item, ok := raw["item"].(map[string]any)
	if !ok {
		slog.Debug("codexSession: item.started missing item field")
		return
	}
	itemType, _ := item["type"].(string)
	slog.Debug("codexSession: item.started", "item_type", itemType)

	if itemType == "agent_message" || itemType == "message" || itemType == "reasoning" {
		return
	}

	// Messages before a tool are commentary, not reasoning or the final answer.
	cs.flushPendingAsCommentary()

	switch itemType {
	case "command_execution":
		command, _ := item["command"].(string)
		evt := core.Event{Type: core.EventToolUse, ToolName: "Bash", ToolInput: command}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	case "function_call":
		name, _ := item["name"].(string)
		args, _ := item["arguments"].(string)
		evt := core.Event{Type: core.EventToolUse, ToolName: name, ToolInput: args}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
	// Other tool types (web_search etc.) have empty fields at start;
	// their EventToolUse is emitted from handleItemCompleted instead.
}

func (cs *codexSession) handleItemCompleted(raw map[string]any) {
	item, ok := raw["item"].(map[string]any)
	if !ok {
		slog.Debug("codexSession: item.completed missing item field")
		return
	}
	itemType, _ := item["type"].(string)
	slog.Debug("codexSession: item.completed", "item_type", itemType)

	switch itemType {
	case "reasoning":
		text := extractItemText(item, "summary", "summary_text")
		if text != "" {
			evt := core.Event{Type: core.EventThinking, Content: text}
			select {
			case cs.events <- evt:
			case <-cs.ctx.Done():
				return
			}
		}

	case "agent_message", "message":
		text := extractItemText(item, "content", "output_text")
		if text != "" {
			if phase, _ := item["phase"].(string); phase == "commentary" {
				cs.flushPendingAsCommentary()
				select {
				case cs.events <- core.Event{Type: core.EventCommentary, Content: text}:
				case <-cs.ctx.Done():
				}
				return
			}
			if phase, _ := item["phase"].(string); phase == "partial_answer" || phase == "final_answer" {
				cs.flushPendingAsCommentary()
				select {
				case cs.events <- core.Event{Type: core.EventText, Content: text}:
				case <-cs.ctx.Done():
				}
				return
			}
			cs.pendingMsgs = append(cs.pendingMsgs, text)
		}

	case "command_execution":
		command, _ := item["command"].(string)
		status, _ := item["status"].(string)
		output, _ := item["aggregated_output"].(string)
		exitCode, _ := item["exit_code"].(float64)
		code := int(exitCode)
		success := codexToolSuccess(status, &code)

		slog.Debug("codexSession: command completed",
			"command", truncate(command, 100),
			"status", status,
			"exit_code", code,
			"output_len", len(output),
		)
		evt := core.Event{
			Type:         core.EventToolResult,
			ToolName:     "Bash",
			ToolResult:   truncate(strings.TrimSpace(output), 500),
			ToolStatus:   strings.TrimSpace(status),
			ToolExitCode: &code,
			ToolSuccess:  &success,
		}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}

	case "function_call":
		name, _ := item["name"].(string)
		status, _ := item["status"].(string)
		output, _ := item["output"].(string)
		success := codexToolSuccess(status, nil)
		slog.Debug("codexSession: function_call completed",
			"name", name, "status", status, "output_len", len(output),
		)
		evt := core.Event{
			Type:        core.EventToolResult,
			ToolName:    name,
			ToolResult:  truncate(strings.TrimSpace(output), 500),
			ToolStatus:  strings.TrimSpace(status),
			ToolSuccess: &success,
		}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}

	case "function_call_output":
		slog.Debug("codexSession: function_call_output")

	case "error":
		msg, _ := item["message"].(string)
		if msg != "" && !strings.Contains(msg, "Falling back") {
			slog.Warn("codexSession: item error", "message", msg)
		}

	default:
		if toolName, known := codexToolNames[itemType]; known {
			input := codexExtractToolInput(item)
			evt := core.Event{Type: core.EventToolUse, ToolName: toolName, ToolInput: input}
			select {
			case cs.events <- evt:
			case <-cs.ctx.Done():
				return
			}
		} else {
			slog.Debug("codexSession: unhandled item type", "item_type", itemType)
		}
	}
}

// codexExtractToolInput extracts a human-readable input from a Codex tool item.
// For web_search, it reads action.queries[] or falls back to the top-level query.
func codexExtractToolInput(item map[string]any) string {
	if action, ok := item["action"].(map[string]any); ok {
		if queries, ok := action["queries"].([]any); ok && len(queries) > 0 {
			var parts []string
			for _, q := range queries {
				if s, ok := q.(string); ok && s != "" {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
		if q, _ := action["query"].(string); q != "" {
			return q
		}
	}
	if q, _ := item["query"].(string); q != "" {
		return q
	}
	if n, _ := item["name"].(string); n != "" {
		return n
	}
	return ""
}

func codexToolSuccess(status string, exitCode *int) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	if exitCode != nil {
		return *exitCode == 0
	}
	return s == "completed" || s == "success" || s == "succeeded" || s == "ok"
}

func loadCodexRuntimeConfig(ctx context.Context, cliBin string, cliExtraArgs []string, workDir string, extraEnv []string) (string, string, error) {
	bin, err := resolveCodexExecutable(cliBin)
	if err != nil {
		return "", "", fmt.Errorf("runtime config resolve CLI: %w", err)
	}
	args := append(append([]string(nil), cliExtraArgs...), "app-server")
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	prepareCmdForKill(cmd)
	if len(extraEnv) > 0 {
		cmd.Env = core.MergeEnv(os.Environ(), extraEnv)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", "", fmt.Errorf("runtime config stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", fmt.Errorf("runtime config stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", "", fmt.Errorf("runtime config start app-server: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	nextID := int64(1)

	if err := rpcRequestOverIO(stdin, reader, nextID, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "cc-connect-codex-runtime-config",
			"title":   "CC Connect Codex Runtime Config",
			"version": "0.1.0",
		},
	}, nil); err != nil {
		return "", "", err
	}
	nextID++

	if err := rpcNotifyOverIO(stdin, "initialized", map[string]any{}); err != nil {
		return "", "", err
	}

	var resp struct {
		Config struct {
			Model                string  `json:"model"`
			ModelReasoningEffort *string `json:"model_reasoning_effort"`
		} `json:"config"`
	}
	if err := rpcRequestOverIO(stdin, reader, nextID, "config/read", map[string]any{
		"includeLayers": false,
	}, &resp); err != nil {
		return "", "", err
	}

	return strings.TrimSpace(resp.Config.Model), normalizeRuntimeReasoningEffort(stringValue(resp.Config.ModelReasoningEffort)), nil
}

func rpcRequestOverIO(stdin io.Writer, reader *bufio.Reader, id int64, method string, params any, out any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := writeRPCMessage(stdin, payload); err != nil {
		return err
	}

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("%s read response: %w", method, err)
		}

		var probe map[string]json.RawMessage
		if err := json.Unmarshal(bytes.TrimSpace(line), &probe); err != nil {
			continue
		}
		if _, ok := probe["id"]; !ok {
			continue
		}

		var resp rpcResponseEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
			continue
		}
		respID, ok := rpcIDToInt64(resp.ID)
		if !ok || respID != id {
			continue
		}
		if resp.Error != nil {
			return fmt.Errorf("%s: %s", method, strings.TrimSpace(resp.Error.Message))
		}
		if out != nil {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("%s decode response: %w", method, err)
			}
		}
		return nil
	}
}

func rpcNotifyOverIO(stdin io.Writer, method string, params any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	return writeRPCMessage(stdin, payload)
}

func writeRPCMessage(w io.Writer, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode rpc message: %w", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("write rpc message: %w", err)
	}
	return nil
}

// RespondPermission is a no-op for Codex — permissions are handled via CLI flags.
func (cs *codexSession) RespondPermission(_ string, _ core.PermissionResult) error {
	return nil
}

func (cs *codexSession) Events() <-chan core.Event {
	return cs.events
}

func (cs *codexSession) CurrentSessionID() string {
	v, _ := cs.threadID.Load().(string)
	return v
}

func (cs *codexSession) GetWorkDir() string {
	return cs.workDir
}

func (cs *codexSession) GetModel() string {
	if model := strings.TrimSpace(cs.model); model != "" {
		return model
	}
	model, _ := cs.runtimeConfig()
	return model
}

func (cs *codexSession) GetReasoningEffort() string {
	if effort := strings.TrimSpace(cs.effort); effort != "" {
		return effort
	}
	_, effort := cs.runtimeConfig()
	return effort
}

func (cs *codexSession) Alive() bool {
	return cs.alive.Load()
}

func (cs *codexSession) GetContextUsage() *core.ContextUsage {
	cs.contextMu.RLock()
	defer cs.contextMu.RUnlock()
	return cloneContextUsage(cs.contextUsage)
}

func (cs *codexSession) runtimeConfig() (string, string) {
	cs.runtimeCfgMu.Lock()
	defer cs.runtimeCfgMu.Unlock()

	if !cs.runtimeCfgFetched.IsZero() && time.Since(cs.runtimeCfgFetched) < codexRuntimeConfigCacheTTL {
		return cs.runtimeCfgModel, cs.runtimeCfgEffort
	}

	ctx, cancel := context.WithTimeout(cs.ctx, codexRuntimeConfigTimeout)
	defer cancel()

	model, effort, err := loadCodexRuntimeConfig(ctx, cs.cmd, cs.cliExtraArgs, cs.workDir, cs.extraEnv)
	if err == nil {
		cs.runtimeCfgModel = model
		cs.runtimeCfgEffort = effort
		cs.runtimeCfgFetchErr = nil
		cs.runtimeCfgFetched = time.Now()
		return model, effort
	}

	cs.runtimeCfgFetchErr = err
	if !cs.runtimeCfgFetched.IsZero() {
		return cs.runtimeCfgModel, cs.runtimeCfgEffort
	}
	return "", ""
}

func (cs *codexSession) refreshContextUsageFromRollout() {
	sessionID := strings.TrimSpace(cs.CurrentSessionID())
	if sessionID == "" {
		return
	}

	for attempt := 0; attempt < codexContextUsageRetryCount; attempt++ {
		cs.contextMu.RLock()
		cachedPath := cs.sessionFile
		cs.contextMu.RUnlock()

		usage, path, err := loadContextUsageFromRollout(cs.extraEnv, sessionID, cachedPath)
		if err == nil && usage != nil {
			cs.contextMu.Lock()
			cs.sessionFile = path
			cs.contextUsage = cloneContextUsage(usage)
			cs.contextMu.Unlock()
			return
		}

		if attempt == codexContextUsageRetryCount-1 {
			if err != nil {
				slog.Debug("codexSession: context usage unavailable", "thread_id", sessionID, "error", err)
			}
			return
		}

		select {
		case <-time.After(codexContextUsageRetryDelay):
		case <-cs.ctx.Done():
			return
		}
	}
}

func (cs *codexSession) Close() error {
	cs.turnMu.Lock()
	cs.alive.Store(false)
	cs.cancel()
	cs.turnMu.Unlock()
	done := make(chan struct{})
	go func() {
		cs.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		// readLoop has exited; safe to close the events channel.
		cs.closeOnce.Do(func() {
			close(cs.events)
		})
		return nil
	case <-time.After(codexSessionCloseTimeout):
		cmds := cs.activeCmds()
		slog.Warn("codexSession: graceful close timed out, killing active process groups",
			"wait", codexSessionCloseTimeout,
			"count", len(cmds))
		if err := forceKillAllCmds(cmds); err != nil {
			slog.Debug("codexSession: force kill failed", "error", err)
		}
		select {
		case <-done:
			cs.closeOnce.Do(func() {
				close(cs.events)
			})
			return nil
		case <-time.After(codexSessionForceKillWait):
			// Do not close(cs.events) here: readLoop may still be in handleEvent
			// (e.g. turn.completed -> flushPendingAsText) and would panic on send.
			slog.Warn("codexSession: force kill wait timed out, deferring events channel close until readLoop exits",
				"wait", codexSessionForceKillWait)
			go func() {
				<-done
				cs.closeOnce.Do(func() {
					close(cs.events)
				})
			}()
			return fmt.Errorf("codexSession: force kill wait timed out after %s", codexSessionForceKillWait)
		}
	}
}

func (cs *codexSession) addCmd(cmd *exec.Cmd) {
	cs.cmdMu.Lock()
	defer cs.cmdMu.Unlock()
	cs.cmds[cmd] = struct{}{}
}

func (cs *codexSession) removeCmd(cmd *exec.Cmd) {
	cs.cmdMu.Lock()
	defer cs.cmdMu.Unlock()
	delete(cs.cmds, cmd)
}

func (cs *codexSession) activeCmds() []*exec.Cmd {
	cs.cmdMu.Lock()
	defer cs.cmdMu.Unlock()
	cmds := make([]*exec.Cmd, 0, len(cs.cmds))
	for cmd := range cs.cmds {
		cmds = append(cmds, cmd)
	}
	return cmds
}

func forceKillAllCmds(cmds []*exec.Cmd) error {
	var errs []error
	for _, cmd := range cmds {
		if err := forceKillCmd(cmd); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// extractItemText extracts text from an item's array field (e.g. "summary" or "content").
// It looks for elements matching the given elementType and concatenates their "text" fields.
// Falls back to the item's top-level "text" field if the array is missing or empty.
func extractItemText(item map[string]any, arrayField, elementType string) string {
	if arr, ok := item[arrayField].([]any); ok {
		var parts []string
		for _, elem := range arr {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if elementType != "" {
				if t, _ := m["type"].(string); t != elementType {
					continue
				}
			}
			if t, _ := m["text"].(string); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	text, _ := item["text"].(string)
	return text
}

func truncate(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "..."
}
