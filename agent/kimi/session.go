package kimi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

// kimSession manages multi-turn conversations with the Kimi CLI.
// Each Send() launches a new `kimi --prompt` process (with `--print
// --output-format stream-json` when the installed binary still supports
// --print) and resumes via `--resume` (legacy kimi-cli) or `-r` (Kimi Code
// CLI, #1561) for conversation continuity. The exact flag surface is decided
// by the Agent's one-shot probe; see kimiFlagSupport.
type kimiSession struct {
	cmd         string
	extraArgs   []string // extra args from cmd, prepended before kimi args
	workDir     string
	model       string
	mode        string
	timeout     time.Duration
	extraEnv    []string
	flagSupport kimiFlagSupport
	events      chan core.Event
	sessionID   atomic.Value // stores string — Kimi session ID
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	alive       atomic.Bool

	pendingMsgs []string // buffered assistant text messages
}

func newKimiSession(ctx context.Context, cmd string, extraArgs []string, workDir, model, mode, resumeID string, extraEnv []string, timeout time.Duration, flagSupport kimiFlagSupport) (*kimiSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)

	ks := &kimiSession{
		cmd:         cmd,
		extraArgs:   extraArgs,
		workDir:     workDir,
		model:       model,
		mode:        mode,
		timeout:     timeout,
		extraEnv:    extraEnv,
		flagSupport: flagSupport,
		events:      make(chan core.Event, 64),
		ctx:         sessionCtx,
		cancel:      cancel,
	}
	ks.alive.Store(true)

	if resumeID != "" && resumeID != core.ContinueSession {
		ks.sessionID.Store(resumeID)
	}

	return ks, nil
}

// buildArgs constructs the Kimi CLI argument slice for a single non-interactive
// turn. Extracted from Send() so the version-aware flag selection can be unit
// tested without launching the CLI. The `--print` flag is only emitted when
// the locally installed binary advertises it in `kimi --help`; the newer Kimi
// Code CLI dropped that flag and rejects it outright (see issue #1456).
//
// Dialect notes (#1561):
//   - Session resume: legacy kimi-cli takes `--resume <id>`; the Kimi Code
//     CLI dialect uses `-r <id>` (the command its own resume hint prints).
//   - Quiet mode: never passed as `--quiet`. Legacy kimi-cli documents it as
//     an alias for `--print --output-format text` and rejects it next to
//     `--output-format stream-json` ("Quiet mode implies --output-format
//     text", #806); the Kimi Code CLI dropped it entirely. Quiet mode is
//     emulated locally on both flavors (see suppressIntermediateEvents).
//   - Permission flags: never pass `--yolo`/`--auto`. Bare `--prompt` mode
//     auto-approves tools on both CLI flavors, and Kimi Code CLI rejects
//     `--prompt` combined with `--yolo`/`--auto`.
func (ks *kimiSession) buildArgs(prompt string) []string {
	args := append([]string{}, ks.extraArgs...)
	if ks.flagSupport.Print {
		args = append(args, "--print")
	}
	args = append(args, "--output-format", "stream-json")

	switch ks.mode {
	case "plan":
		args = append(args, "--plan")
	}

	if sid := ks.CurrentSessionID(); sid != "" {
		if ks.flagSupport.isModernFlavor() {
			args = append(args, "-r", sid)
		} else {
			args = append(args, "--resume", sid)
		}
	}
	if ks.model != "" {
		args = append(args, "--model", ks.model)
	}
	if ks.workDir != "" && ks.flagSupport.WorkDir {
		args = append(args, "--work-dir", ks.workDir)
	}

	args = append(args, "--prompt", prompt)
	return args
}

func (ks *kimiSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !ks.alive.Load() {
		return fmt.Errorf("session is closed")
	}

	// Save images and files into the workspace so Kimi CLI can access them.
	attachDir := filepath.Join(ks.workDir, ".cc-connect", "attachments")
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
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			slog.Warn("kimiSession: failed to save image", "error", err)
			continue
		}
		imageRefs = append(imageRefs, fpath)
	}

	// File attachments go through the shared core helper for
	// messageID-scoped subdirs, sanitized filenames, and a consistent
	// "(Files saved locally, please read them: …)" reference wording. See
	// issue #1552 for the collision-protection guarantees this brings.
	var filePaths []string
	if len(files) > 0 {
		filePaths = core.SaveFilesToDisk(ks.workDir, messageID, files)
	}

	fullPrompt := prompt
	if len(imageRefs) > 0 {
		if fullPrompt == "" {
			fullPrompt = "Please analyze the attached image(s)."
		}
		fullPrompt += "\n\n[Attached images saved at: " + strings.Join(imageRefs, ", ") + "]"
	}
	fullPrompt = core.AppendFileRefs(fullPrompt, filePaths)

	args := ks.buildArgs(fullPrompt)

	var cancel context.CancelFunc
	var ctx context.Context
	if ks.timeout > 0 {
		ctx, cancel = context.WithTimeout(ks.ctx, ks.timeout)
	} else {
		ctx, cancel = context.WithCancel(ks.ctx)
	}

	started := false
	defer func() {
		if !started {
			cancel()
		}
	}()

	slog.Debug("kimiSession: launching",
		"resume", ks.CurrentSessionID() != "",
		"supports_print", ks.flagSupport.Print,
		"args", core.RedactArgs(args))
	cmd := exec.CommandContext(ctx, ks.cmd, args...)
	cmd.WaitDelay = 1 * time.Second
	cmd.Dir = ks.workDir
	env := os.Environ()
	if len(ks.extraEnv) > 0 {
		env = core.MergeEnv(env, ks.extraEnv)
	}
	cmd.Env = env

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("kimiSession: stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("kimiSession: start: %w", err)
	}

	started = true
	ks.wg.Add(1)
	go func() {
		defer cancel()
		ks.readLoop(ctx, cmd, stdout, &stderrBuf, append(imageRefs, filePaths...))
	}()

	return nil
}

func (ks *kimiSession) readLoop(ctx context.Context, cmd *exec.Cmd, stdout io.ReadCloser, stderrBuf *bytes.Buffer, tempFiles []string) {
	defer ks.wg.Done()
	defer func() {
		for _, f := range tempFiles {
			os.Remove(f)
		}
	}()

	go func() {
		<-ctx.Done()
		stdout.Close()
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	var scanErr error
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		slog.Debug("kimiSession: raw", "line", truncate(line, 500))

		// Kimi prints a non-JSON line at the end: "To resume this session: kimi -r <id>"
		if strings.HasPrefix(line, "To resume this session:") {
			if id := extractResumeSessionID(line); id != "" {
				ks.sessionID.Store(id)
				slog.Debug("kimiSession: session id updated", "session_id", id)
			}
			continue
		}

		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			slog.Debug("kimiSession: non-JSON line", "line", line)
			continue
		}

		ks.handleEvent(raw)
	}
	scanErr = scanner.Err()

	// Wait for process exit before sending any terminal event so the engine
	// never sees EventError after EventResult from the same turn.
	waitErr := cmd.Wait()

	// Kimi writes "To resume this session: kimi -r <uuid>" to stderr (not stdout),
	// so the scanner above never sees it. Extract it from the captured stderr
	// buffer before emitting EventResult so the next turn can pass --resume.
	for _, line := range strings.Split(stderrBuf.String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "To resume this session:") {
			if id := extractResumeSessionID(line); id != "" {
				ks.sessionID.Store(id)
				slog.Debug("kimiSession: session id from stderr", "session_id", id)
			}
			break
		}
	}

	if scanErr != nil {
		slog.Error("kimiSession: scanner error", "error", scanErr)
		evt := core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", scanErr)}
		select {
		case ks.events <- evt:
		case <-ks.ctx.Done():
			return
		}
	}

	if waitErr != nil {
		stderrMsg := strings.TrimSpace(stderrBuf.String())
		if stderrMsg != "" {
			slog.Error("kimiSession: process failed", "error", waitErr, "stderr", stderrMsg)
			evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", stderrMsg)}
			select {
			case ks.events <- evt:
			case <-ks.ctx.Done():
				return
			}
			return
		}
	}

	// Flush any remaining pending messages as text and send result event.
	ks.flushPendingAsText()
	evt := core.Event{Type: core.EventResult, SessionID: ks.CurrentSessionID(), Done: true}
	select {
	case ks.events <- evt:
	case <-ks.ctx.Done():
	}
}

func extractResumeSessionID(line string) string {
	// Format: "To resume this session: kimi -r <uuid>"
	parts := strings.Fields(line)
	for i, p := range parts {
		if p == "-r" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// Kimi CLI stream-json message roles:
//   - "assistant": content (think + text), tool_calls
//   - "tool":      content (tool execution result), tool_call_id
//   - "meta":      session metadata (Kimi Code CLI, e.g. session.resume_hint)
//
// Note on content shape (#1561): the legacy kimi-cli wraps message content in
// typed blocks ([{"type":"text","text":...}]), while the Kimi Code CLI emits
// content as a plain string. Both shapes are accepted regardless of probed
// flavor so the parser stays tolerant of future format drift.
func (ks *kimiSession) handleEvent(raw map[string]any) {
	role, _ := raw["role"].(string)

	switch role {
	case "assistant":
		ks.handleAssistant(raw)
	case "tool":
		ks.handleTool(raw)
	case "meta":
		ks.handleMeta(raw)
	default:
		slog.Debug("kimiSession: unhandled role", "role", role)
	}
}

// handleMeta processes Kimi Code CLI meta events. The CLI reports the
// resumable session id as {"role":"meta","type":"session.resume_hint",...}
// on stdout instead of the legacy plain-text/stderr hint; capturing it here
// is what keeps multi-turn continuity working on the modern dialect (#1561).
func (ks *kimiSession) handleMeta(raw map[string]any) {
	metaType, _ := raw["type"].(string)
	if metaType != "session.resume_hint" {
		slog.Debug("kimiSession: unhandled meta type", "type", metaType)
		return
	}
	id, _ := raw["session_id"].(string)
	if id == "" {
		// Fallback: the meta line also carries the legacy plain-text hint.
		if content, _ := raw["content"].(string); content != "" {
			id = extractResumeSessionID(content)
		}
	}
	if id != "" {
		ks.sessionID.Store(id)
		slog.Debug("kimiSession: session id from meta resume hint", "session_id", id)
	}
}

// suppressIntermediateEvents reports whether quiet mode must be emulated
// locally. cc-connect always requests stream-json output, which `--quiet`
// cannot be combined with on legacy kimi-cli (#806) and which the Kimi Code
// CLI does not offer at all, so thinking/tool events are filtered here and
// only the final text reaches the platform on both flavors.
func (ks *kimiSession) suppressIntermediateEvents() bool {
	return ks.mode == "quiet"
}

func (ks *kimiSession) handleAssistant(raw map[string]any) {
	if text, ok := raw["content"].(string); ok {
		// Kimi Code CLI shape: content is a plain string (#1561).
		if text != "" {
			ks.pendingMsgs = append(ks.pendingMsgs, text)
		}
	} else {
		content, _ := raw["content"].([]any)
		for _, item := range content {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "think", "thinking":
				if think, ok := block["think"].(string); ok && think != "" && !ks.suppressIntermediateEvents() {
					evt := core.Event{Type: core.EventThinking, Content: think}
					select {
					case ks.events <- evt:
					case <-ks.ctx.Done():
						return
					}
				}
			case "text":
				if text, ok := block["text"].(string); ok && text != "" {
					ks.pendingMsgs = append(ks.pendingMsgs, text)
				}
			}
		}
	}

	// Handle tool_calls
	toolCalls, _ := raw["tool_calls"].([]any)
	if len(toolCalls) > 0 {
		ks.flushPendingAsThinking()
		for _, tc := range toolCalls {
			tcMap, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			funcBlock, _ := tcMap["function"].(map[string]any)
			toolName, _ := funcBlock["name"].(string)
			args, _ := funcBlock["arguments"].(string)
			toolID, _ := tcMap["id"].(string)

			slog.Debug("kimiSession: tool_call", "tool", toolName, "id", toolID)
			if ks.suppressIntermediateEvents() {
				continue
			}
			evt := core.Event{
				Type:      core.EventToolUse,
				ToolName:  toolName,
				ToolInput: truncate(strings.TrimSpace(args), 500),
				RequestID: toolID,
			}
			select {
			case ks.events <- evt:
			case <-ks.ctx.Done():
				return
			}
		}
	}
}

func (ks *kimiSession) handleTool(raw map[string]any) {
	toolCallID, _ := raw["tool_call_id"].(string)
	var output string
	if text, ok := raw["content"].(string); ok {
		// Kimi Code CLI shape: content is a plain string (#1561).
		output = text
	} else {
		content, _ := raw["content"].([]any)
		var outputParts []string
		for _, item := range content {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := block["type"].(string)
			if blockType == "text" {
				if text, ok := block["text"].(string); ok {
					outputParts = append(outputParts, text)
				}
			}
		}
		output = strings.Join(outputParts, "")
	}

	if output != "" && !ks.suppressIntermediateEvents() {
		slog.Debug("kimiSession: tool result", "tool_call_id", toolCallID)
		evt := core.Event{
			Type:       core.EventToolResult,
			ToolName:   toolCallID,
			ToolResult: truncate(strings.TrimSpace(output), 500),
		}
		select {
		case ks.events <- evt:
		case <-ks.ctx.Done():
			return
		}
	}
}

func (ks *kimiSession) flushPendingAsThinking() {
	if len(ks.pendingMsgs) == 0 {
		return
	}
	text := strings.Join(ks.pendingMsgs, "")
	ks.pendingMsgs = ks.pendingMsgs[:0]
	if text != "" && !ks.suppressIntermediateEvents() {
		evt := core.Event{Type: core.EventThinking, Content: text}
		select {
		case ks.events <- evt:
		case <-ks.ctx.Done():
		}
	}
}

func (ks *kimiSession) flushPendingAsText() {
	if len(ks.pendingMsgs) == 0 {
		return
	}
	text := strings.Join(ks.pendingMsgs, "")
	ks.pendingMsgs = ks.pendingMsgs[:0]
	if text != "" {
		evt := core.Event{Type: core.EventText, Content: text}
		select {
		case ks.events <- evt:
		case <-ks.ctx.Done():
		}
	}
}

// RespondPermission is a no-op — Kimi CLI auto-approves tool calls in
// non-interactive mode. The legacy kimi-cli triggers this via --print's
// implicit --yolo; the newer Kimi Code CLI does it implicitly when invoked
// with --prompt (its "auto" permission default). Either way, cc-connect
// never sees an interactive permission request from Kimi.
func (ks *kimiSession) RespondPermission(_ string, _ core.PermissionResult) error {
	return nil
}

func (ks *kimiSession) Events() <-chan core.Event {
	return ks.events
}

func (ks *kimiSession) CurrentSessionID() string {
	v, _ := ks.sessionID.Load().(string)
	return v
}

func (ks *kimiSession) Alive() bool {
	return ks.alive.Load()
}

// SupportsNativeResume reports true because Kimi CLI supports session resume.
func (ks *kimiSession) SupportsNativeResume() bool { return true }

var _ core.NativeResumeCapable = (*kimiSession)(nil)

func (ks *kimiSession) Close() error {
	ks.alive.Store(false)
	ks.cancel()
	done := make(chan struct{})
	go func() {
		ks.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		close(ks.events)
	case <-time.After(8 * time.Second):
		slog.Warn("kimiSession: close timed out, abandoning wg.Wait")
	}
	return nil
}

func truncate(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "..."
}
