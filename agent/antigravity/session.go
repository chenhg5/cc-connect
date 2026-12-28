package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const agyMaxStderrBytes = 64 * 1024

var agyKillGrace = 2 * time.Second

// antigravitySession manages multi-turn conversations with the Antigravity CLI (agy).
type antigravitySession struct {
	usageMu              sync.Mutex
	usageMeter           *core.UsageMeter
	meterSession         string
	resuming             bool
	usageBaselineKnown   bool
	turnSteps            map[int]agyUsage
	childUsageIncomplete bool
	cmd                  string
	extraArgs            []string // extra args from cmd, prepended before agy args
	workDir              string
	model                string
	effort               string
	mode                 string
	stepProgress         bool
	timeout              time.Duration
	extraEnv             []string
	events               chan core.Event
	closeOnce            sync.Once
	chatID               atomic.Value // stores string
	ctx                  context.Context
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	alive                atomic.Bool
	warnedModel          atomic.Bool
	warnedEffort         atomic.Bool
	permissionBridge     *agyPermissionBridge
}

func newAntigravitySession(ctx context.Context, cmd string, extraArgs []string, workDir, model, effort, mode, resumeID string, extraEnv []string, timeout time.Duration) (*antigravitySession, error) {
	as := newAntigravitySessionState(ctx, cmd, extraArgs, workDir, model, mode, resumeID, extraEnv, timeout)
	as.effort = effort
	if mode == "default" {
		bridge, err := newAgyPermissionBridge(as.ctx, as.events)
		if err != nil {
			as.cancel()
			return nil, fmt.Errorf("antigravity: initialize permission bridge: %w", err)
		}
		as.permissionBridge = bridge
	}

	as.prepareUsageMeter(resumeID)
	return as, nil
}

func newAntigravitySessionState(ctx context.Context, cmd string, extraArgs []string, workDir, model, mode, resumeID string, extraEnv []string, timeout time.Duration) *antigravitySession {
	sessionCtx, cancel := context.WithCancel(ctx)

	as := &antigravitySession{
		cmd:       cmd,
		extraArgs: extraArgs,
		workDir:   workDir,
		model:     model,
		mode:      mode,
		timeout:   timeout,
		extraEnv:  extraEnv,
		events:    make(chan core.Event, 64),
		ctx:       sessionCtx,
		cancel:    cancel,
	}
	as.alive.Store(true)

	if resumeID != "" && resumeID != core.ContinueSession {
		as.chatID.Store(resumeID)
		as.resuming = true
	}

	return as
}

func (as *antigravitySession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !as.alive.Load() {
		return fmt.Errorf("session is closed")
	}

	as.usageMu.Lock()
	as.turnSteps = nil
	as.usageMu.Unlock()
	// Capture existing chat logs so we can identify a new session on first turn
	preEntries := make(map[string]bool)
	homeDir, err := os.UserHomeDir()
	if err == nil {
		slug := antigravityProjectSlug(as.workDir)
		chatsDir := filepath.Join(homeDir, ".gemini", "tmp", slug, "chats")
		if entries, err := os.ReadDir(chatsDir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".jsonl") {
					preEntries[entry.Name()] = true
				}
			}
		}
	}
	preConversations := snapshotAgyConversations()

	// Save images and files into the workspace
	attachDir := filepath.Join(as.workDir, ".cc-connect", "attachments")
	if (len(images) > 0 || len(files) > 0) && os.MkdirAll(attachDir, 0o755) != nil {
		attachDir = os.TempDir()
	}

	var imageRefs []string
	for i, img := range images {
		ext := ".png"
		switch img.MimeType {
		case "image/jpeg":
			ext = ".jpg"
		case "image/gif":
			ext = ".gif"
		case "image/webp":
			ext = ".webp"
		}
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o600); err == nil {
			imageRefs = append(imageRefs, fpath)
		}
	}

	// File attachments go through the shared core helper so we get
	// messageID-scoped subdirectories, sanitized filenames, and a
	// consistent "(Files saved locally, please read them: …)" reference
	// wording shared with the other agents. See issue #1552 for the
	// collision-protection guarantees this brings.
	var filePaths []string
	if len(files) > 0 {
		filePaths = core.SaveFilesToDisk(as.workDir, messageID, files)
	}

	chatID := as.CurrentSessionID()
	isResume := chatID != ""

	// Attach image and file references to prompt
	fullPrompt := prompt
	if len(imageRefs) > 0 {
		if fullPrompt == "" {
			fullPrompt = "Please analyze the attached image(s)."
		}
		fullPrompt += "\n\n[Attached images saved at: " + strings.Join(imageRefs, ", ") + "]"
	}
	fullPrompt = core.AppendFileRefs(fullPrompt, filePaths)
	agyConfigDir := ""
	if as.permissionBridge != nil {
		agyConfigDir = as.permissionBridge.AgyConfigDir()
	}
	model, effort := as.supportedModelAndEffort()
	args := as.buildAntigravityArgs(chatID, isResume, as.mode, agyConfigDir, model, effort, fullPrompt)

	var ctx context.Context
	var cancel context.CancelFunc
	if as.timeout > 0 {
		ctx, cancel = context.WithTimeout(as.ctx, as.timeout)
	} else {
		ctx, cancel = context.WithCancel(as.ctx)
	}

	started := false
	defer func() {
		if !started {
			cancel()
		}
	}()

	slog.Debug("antigravitySession: launching", "resume", isResume, "args", core.RedactArgs(args))
	cmd := exec.CommandContext(ctx, as.cmd, args...)
	turnDone := make(chan struct{})
	grace := agyKillGrace
	prepareCmdForKill(cmd)
	cmd.Cancel = func() error {
		go terminateAgyProcess(cmd, turnDone, grace)
		return nil
	}
	cmd.WaitDelay = grace + time.Second
	cmd.Dir = as.workDir
	env := os.Environ()
	if len(as.extraEnv) > 0 {
		env = core.MergeEnv(env, as.extraEnv)
	}
	if as.permissionBridge != nil {
		env = core.MergeEnv(env, as.permissionBridge.Env())
	}
	cmd.Env = env

	// Keep stdin disconnected: agy --print consumes piped stdin to EOF before
	// processing the prompt, so an open pipe would deadlock the turn.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("antigravitySession: stdout pipe: %w", err)
	}

	stderrBuf := newCappedTailBuffer(agyMaxStderrBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("antigravitySession: start: %w", err)
	}

	started = true
	as.wg.Add(1)
	go func() {
		defer cancel()
		as.readLoop(ctx, cancel, cmd, stdout, stderrBuf, turnDone, append(imageRefs, filePaths...), preEntries, preConversations, time.Now(), strings.TrimSpace(fullPrompt) == "/compact")
	}()

	return nil
}

// supportedModelAndEffort returns the model and effort that the installed agy
// CLI accepts. A value the CLI does not support is dropped with a warning, so
// an older agy keeps working with its default model instead of failing the
// turn on an unknown flag.
func (as *antigravitySession) supportedModelAndEffort() (model, effort string) {
	model = strings.TrimSpace(as.model)
	effort = strings.ToLower(strings.TrimSpace(as.effort))
	if model == "" && effort == "" {
		return "", ""
	}

	env := os.Environ()
	if len(as.extraEnv) > 0 {
		env = core.MergeEnv(env, as.extraEnv)
	}
	caps := agyCapabilitiesFor(as.ctx, as.cmd, as.extraArgs, env)

	if model != "" && !caps.model {
		if as.warnedModel.CompareAndSwap(false, true) {
			slog.Warn("antigravitySession: model is configured but ignored because this agy does not support --model",
				"model", model, "probed", caps.probed)
		}
		model = ""
	}
	if effort != "" && !caps.supportsEffort(effort) {
		if as.warnedEffort.CompareAndSwap(false, true) {
			slog.Warn("antigravitySession: reasoning effort is configured but ignored because this agy does not support it",
				"effort", effort, "supported", caps.supportedEfforts(), "probed", caps.probed)
		}
		effort = ""
	}
	return model, effort
}

// buildAntigravityArgs builds the agy command line. model and effort must
// already be checked against the CLI (see supportedModelAndEffort).
func (as *antigravitySession) buildAntigravityArgs(chatID string, isResume bool, mode, agyConfigDir, model, effort, fullPrompt string) []string {
	// Prepend extra args from cmd so wrappers like "timeout 3600 agy" work.
	// Keep "-p <prompt>" at the very end because agy consumes the immediate next arg.
	args := append([]string{}, as.extraArgs...)
	if agyConfigDir != "" {
		// Antigravity currently names this compatibility flag --gemini_dir.
		args = append(args, "--gemini_dir="+agyConfigDir, "--print-timeout=24h")
	}
	if isResume {
		args = append(args, "--conversation", chatID)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	args = append(args, "--output-format=stream-json")
	switch mode {
	case "yolo":
		args = append(args, "--dangerously-skip-permissions")
	case "plan":
		args = append(args, "--sandbox")
	}
	args = append(args, "-p", fullPrompt)
	return args
}

func terminateAgyProcess(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) {
	_ = signalProcessGroup(cmd, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(grace):
	}
	_ = forceKillCmd(cmd)
}

type cappedTailBuffer struct {
	mu        sync.Mutex
	maxBytes  int
	buf       []byte
	truncated bool
}

func newCappedTailBuffer(maxBytes int) *cappedTailBuffer {
	return &cappedTailBuffer{maxBytes: maxBytes}
}

func (b *cappedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.maxBytes <= 0 {
		return len(p), nil
	}
	if len(p) > b.maxBytes {
		b.buf = append(b.buf[:0], p[len(p)-b.maxBytes:]...)
		b.truncated = true
		return len(p), nil
	}
	excess := len(b.buf) + len(p) - b.maxBytes
	if excess > 0 {
		copy(b.buf, b.buf[excess:])
		b.buf = b.buf[:len(b.buf)-excess]
		b.truncated = true
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *cappedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) == 0 {
		return ""
	}
	if b.truncated {
		return "...(stderr truncated)\n" + string(b.buf)
	}
	return string(b.buf)
}

// agyResultGrace is how long agy may keep running after it printed its
// result event. The turn is over by then; a process that lingers past it is
// stopped so the next message is not queued behind it.
var agyResultGrace = 10 * time.Second

type agyUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
}

// resultEvent maps agy's usage onto cc-connect's. agy's counts overlap: its
// documented sample has total = input + output, with the cache hits inside
// input and the thinking inside output. cc-connect wants input net of cache
// hits, and output with the reasoning included (and also reported apart).
func (u agyUsage) resultEvent(sessionID string) core.Event {
	input := u.InputTokens
	if u.CacheReadTokens > 0 && input >= u.CacheReadTokens {
		input -= u.CacheReadTokens
	}
	return core.Event{
		Type:                  core.EventResult,
		SessionID:             sessionID,
		Done:                  true,
		InputTokens:           input,
		OutputTokens:          u.OutputTokens,
		ReasoningOutputTokens: u.ThinkingTokens,
		CacheReadInputTokens:  u.CacheReadTokens,
	}
}

func (as *antigravitySession) readLoop(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, stdout io.ReadCloser, stderrBuf *cappedTailBuffer, turnDone chan struct{}, tempFiles []string, preEntries, preConversations map[string]bool, sendStartedAt time.Time, compact bool) {
	defer as.wg.Done()
	var result *agyStreamResult
	var pendingResultError *core.Event
	hasResponse := false
	reportedError := false
	parser := newAgyOutputParser()
	parser.stepProgress = as.stepProgress
	defer func() {
		for _, f := range tempFiles {
			_ = os.Remove(f)
		}

		err := cmd.Wait()
		// Cancellation closes stdout before the process finishes its SIGTERM cleanup.
		close(turnDone)

		// A terminal result can omit its ID. Recover any still-missing ID
		// after process reaping, when agy has flushed its chat file.
		if as.CurrentSessionID() == "" {
			var sid, rejected string
			exitedAt := time.Now()
			for attempt := 0; attempt < 15; attempt++ {
				sid, rejected = detectNewAgyConversation(preConversations, sendStartedAt, exitedAt)
				if sid == "" {
					sid = as.detectNewSessionID(preEntries, sendStartedAt)
				}
				if sid != "" {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if sid == "" && rejected != "" {
				slog.Debug("antigravitySession: conversation fallback did not pick a file", "reason", rejected)
			}
			if sid != "" {
				as.chatID.Store(sid)
				slog.Debug("antigravitySession: detected session ID", "session_id", sid)
				// Emit an EventText carrying the session ID back to core.
				select {
				case as.events <- core.Event{Type: core.EventText, SessionID: sid}:
				case <-as.ctx.Done():
				}
			}
		}

		sid := as.CurrentSessionID()
		if pendingResultError != nil {
			// A terminal error can precede the chat-file ID. Settle only after
			// recovery so Error and Done share one persisted meter baseline.
			usage := as.turnUsageEvent(sid, result.Usage)
			errorEvent := *pendingResultError
			errorEvent.SessionID = sid
			errorEvent.InputTokens, errorEvent.OutputTokens = usage.InputTokens, usage.OutputTokens
			errorEvent.CacheReadInputTokens, errorEvent.ReasoningOutputTokens = usage.CacheReadInputTokens, usage.ReasoningOutputTokens
			errorEvent.Sidechain, errorEvent.UsageIncomplete = usage.Sidechain, usage.UsageIncomplete
			select {
			case as.events <- errorEvent:
			case <-as.ctx.Done():
			}
		}
		stderrMsg := redactAgyStderr(stderrBuf.String(), cmd.Env)
		var processErr error
		// A successful native /compact can write a checkpoint without any text.
		compacted := compact && parser.checkpointDone && parser.resultSucceeded
		// Only a nonblank terminal response can override a late process error.
		if err != nil && !reportedError && !parser.resultHasResponse {
			if stderrMsg != "" {
				processErr = fmt.Errorf("agy process failed (%w): %s", err, stderrMsg)
			} else {
				processErr = fmt.Errorf("agy process failed: %w", err)
			}
		} else if !hasResponse && !compacted && !reportedError && as.ctx.Err() == nil && (parser.resultReceived || ctx.Err() == nil) {
			if stderrMsg != "" {
				processErr = fmt.Errorf("agy returned no response: %s", stderrMsg)
			} else {
				processErr = fmt.Errorf("agy exited successfully without producing a response")
			}
		}
		if processErr != nil {
			slog.Error("antigravitySession: process failed", "error", processErr)
			// The engine ends this turn on EventError, so its usage belongs on
			// that event. The final Done event must not bill it a second time.
			usage := agyUsage{}
			if result != nil {
				usage = result.Usage
			}
			errorEvent := as.turnUsageEvent(sid, usage)
			errorEvent.Type, errorEvent.Done, errorEvent.Error = core.EventError, false, processErr
			errorEvent.UsageIncomplete = errorEvent.UsageIncomplete || result == nil
			if isAgyQuotaExhaustion(extractAgyStderrErrorLine(stderrMsg)) {
				errorEvent.Error = fmt.Errorf("quota exhausted")
				if errorEvent.Metadata == nil {
					errorEvent.Metadata = map[string]any{}
				}
				errorEvent.Metadata["quota_exhausted"] = true
			}
			select {
			case as.events <- errorEvent:
			case <-as.ctx.Done():
			}
		}

		// Finalize turn.
		done := core.Event{Type: core.EventResult, SessionID: sid, Done: true}
		if result != nil {
			done = as.turnUsageEvent(sid, result.Usage)
		} else {
			done = as.turnUsageEvent(sid, agyUsage{})
			done.UsageIncomplete = true
		}
		select {
		case as.events <- done:
		case <-as.ctx.Done():
		}
	}()

	go func() {
		<-ctx.Done()
		_ = stdout.Close()
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	streamFormatDetected := false
	for scanner.Scan() {
		line := scanner.Bytes()
		isStreamEvent, events := parser.parseLine(line)
		if isStreamEvent {
			streamFormatDetected = true
			if r := parser.Result(); r != nil && result == nil {
				result = r
				time.AfterFunc(agyResultGrace, cancel)
			}
		} else if !streamFormatDetected {
			// Keep compatibility with wrappers or older CLIs that ignore the
			// output-format flag and still write plain text.
			events = []core.Event{{Type: core.EventText, Content: string(line) + "\n"}}
		} else {
			continue
		}
		for _, event := range events {
			// agy reports the conversation ID in its stream; remember it so the
			// next turn passes --conversation instead of starting over.
			if event.SessionID != "" && as.CurrentSessionID() == "" {
				as.chatID.Store(event.SessionID)
			}
			if encoded, ok := event.Metadata["agy_subagents"].(string); ok {
				var children agySubagentInfo
				if json.Unmarshal([]byte(encoded), &children) == nil {
					as.trackSubagentLogs(as.CurrentSessionID(), &children)
				}
				continue
			}
			if encoded, ok := event.Metadata["agy_step_usage"].(string); ok {
				var step agyStepUpdate
				if json.Unmarshal([]byte(encoded), &step) == nil && step.Usage != nil {
					as.usageMu.Lock()
					if as.turnSteps == nil {
						as.turnSteps = map[int]agyUsage{}
					}
					as.turnSteps[step.StepIndex] = *step.Usage
					as.usageMu.Unlock()
				}
				continue
			}
			// Stream text counts as an answer only when the model wrote it;
			// synthetic update_steps progress must not mask an empty response.
			if event.Type == core.EventText && strings.TrimSpace(event.Content) != "" && (!isStreamEvent || parser.hasText) {
				hasResponse = true
			}
			if event.Type == core.EventError {
				reportedError = true
			}
			if event.Type == core.EventError && result != nil {
				if pendingResultError == nil {
					copy := event
					pendingResultError = &copy
				}
				continue
			}
			select {
			case as.events <- event:
			case <-as.ctx.Done():
				return
			}
		}
	}
	if err := scanner.Err(); err != nil && !strings.Contains(err.Error(), "file already closed") && !parser.resultReceived {
		reportedError = true
		slog.Error("antigravitySession: read error", "error", err)
		select {
		case as.events <- core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", err)}:
		case <-as.ctx.Done():
		}
	}
}

func redactAgyStderr(stderr string, env []string) string {
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		key = strings.ToUpper(key)
		if strings.Contains(key, "TOKEN") || strings.Contains(key, "KEY") || strings.Contains(key, "SECRET") || strings.Contains(key, "PASSWORD") {
			stderr = core.RedactToken(stderr, value)
		}
	}
	return strings.TrimSpace(stderr)
}

func (as *antigravitySession) detectNewSessionID(preEntries map[string]bool, sendStartedAt time.Time) string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	slug := antigravityProjectSlug(as.workDir)
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", slug, "chats")

	entries, err := os.ReadDir(chatsDir)
	if err != nil {
		return ""
	}

	type candidate struct {
		sessionID string
		modTime   time.Time
		diff      time.Duration
	}
	var candidates []candidate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		if preEntries[entry.Name()] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		mod := info.ModTime()
		if !sendStartedAt.IsZero() && mod.Before(sendStartedAt.Add(-2*time.Second)) {
			continue
		}

		fpath := filepath.Join(chatsDir, entry.Name())
		file, err := os.Open(fpath)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		if scanner.Scan() {
			var sf struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal([]byte(scanner.Text()), &sf) == nil && sf.SessionID != "" {
				diff := time.Duration(0)
				if !sendStartedAt.IsZero() {
					if mod.After(sendStartedAt) {
						diff = mod.Sub(sendStartedAt)
					} else {
						diff = sendStartedAt.Sub(mod)
					}
				}
				candidates = append(candidates, candidate{
					sessionID: sf.SessionID,
					modTime:   mod,
					diff:      diff,
				})
			}
		}
		_ = file.Close()
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].diff == candidates[j].diff {
			return candidates[i].modTime.After(candidates[j].modTime)
		}
		return candidates[i].diff < candidates[j].diff
	})
	return candidates[0].sessionID
}

func (as *antigravitySession) RespondPermission(requestID string, result core.PermissionResult) error {
	if !as.alive.Load() {
		return fmt.Errorf("session is closed")
	}
	if as.permissionBridge == nil {
		return fmt.Errorf("antigravity: permission responses are only available in default mode")
	}
	return as.permissionBridge.RespondPermission(requestID, result)
}

func (as *antigravitySession) Events() <-chan core.Event {
	return as.events
}

func (as *antigravitySession) CurrentSessionID() string {
	v, _ := as.chatID.Load().(string)
	return v
}

func (as *antigravitySession) Alive() bool {
	return as.alive.Load()
}

// SpawnsProcessPerTurn reports that each Send runs its own `agy -p` process.
// Two of them on one conversation each keep their own copy of it: steps
// written by both under the same index overwrite each other, and the later
// process consumes the inbox notices (background task results) the earlier
// one is waiting on, leaving it running until --print-timeout.
func (as *antigravitySession) SpawnsProcessPerTurn() bool {
	return true
}

var _ core.PerTurnProcessSession = (*antigravitySession)(nil)

func (as *antigravitySession) Close() error {
	as.alive.Store(false)
	as.cancel()
	if as.permissionBridge != nil {
		as.permissionBridge.Close()
	}
	done := make(chan struct{})
	go func() {
		as.wg.Wait()
		as.closeOnce.Do(func() {
			close(as.events)
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		slog.Warn("antigravitySession: close timed out")
	}
	return nil
}
