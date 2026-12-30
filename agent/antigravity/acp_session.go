package antigravity

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// agy 1.5.13 fixed ACP's session working directory and attached file context.
// Earlier CLIs and wrappers without a version surface retain the print adapter.
func supportsAgyACP(ctx context.Context, command string, extraArgs []string, workDir string, env []string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, command, append(append([]string{}, extraArgs...), "--version")...)
	cmd.Dir = workDir
	cmd.Env = core.MergeEnv(os.Environ(), env)
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	var major, minor, patch int
	version := strings.TrimSpace(string(output))
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		return false
	}
	return major > 1 || major == 1 && (minor > 5 || minor == 5 && patch >= 13)
}

type agyACPReply struct {
	result json.RawMessage
	err    error
}

type agyACPPrompt struct {
	// Resolve the send from this prompt's own reply, or once it becomes the
	// sole pending prompt after a predecessor finishes (`turnTerminalPending`
	// and `len(prompts) == 1`) and emits qualifying turn activity
	// (`agent_thought_chunk`, `agent_message_chunk`, `tool_call`, non-empty
	// `plan`, or matching-session `permissionACP`), never from predecessor or
	// session-scoped updates (`usage_update`, `tool_call_update`).
	handover chan error
}

func resolveACPPromptHandover(p *agyACPPrompt, err error) {
	if p.handover != nil {
		p.handover <- err
		p.handover = nil
	}
}

type agyACPRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *agyACPRPCError) Error() string {
	return fmt.Sprintf("%d: %s", e.Code, e.Message)
}

const (
	agyACPDefaultTurnTimeout  = 15 * time.Minute
	agyACPSettlementTimeout   = 45 * time.Second
	agyACPIdleFlushDelay      = 1500 * time.Millisecond
	agyACPModelCatalogRetries = 2
)

// errAgyACPModelCatalogUnavailable marks session startup attempts where agy
// returned no available models (typically due to a transient loadCodeAssist /
// proxy failure cached inside that process) so cc-connect retries with a fresh
// process instead of surfacing a misleading "Unknown model ID" error.
var errAgyACPModelCatalogUnavailable = errors.New("model catalog unavailable")

var agyACPModelCatalogRetryDelay = time.Second

type agyACPSessionMeta struct {
	SessionID       string
	AvailableModels []string
	Tier            string
}

func parseACPSessionMetadata(reply json.RawMessage) agyACPSessionMeta {
	var out agyACPSessionMeta
	if len(reply) == 0 {
		return out
	}
	var env struct {
		SessionID string `json:"sessionId"`
		Models    *struct {
			AvailableModels      []json.RawMessage `json:"availableModels"`
			AvailableModelsSnake []json.RawMessage `json:"available_models"`
		} `json:"models"`
		ConfigOptions      []json.RawMessage `json:"configOptions"`
		ConfigOptionsSnake []json.RawMessage `json:"config_options"`
		Meta               struct {
			Antigravity struct {
				Tier json.RawMessage `json:"tier"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	if json.Unmarshal(reply, &env) != nil {
		return out
	}
	out.SessionID = env.SessionID
	appendModelEntry := func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if id := strings.TrimSpace(s); id != "" {
				out.AvailableModels = append(out.AvailableModels, id)
			}
			return
		}
		var obj struct {
			ModelID      string `json:"modelId"`
			ModelIDSnake string `json:"model_id"`
			ID           string `json:"id"`
			Value        string `json:"value"`
		}
		if json.Unmarshal(raw, &obj) == nil {
			for _, candidate := range []string{obj.ModelID, obj.ModelIDSnake, obj.ID, obj.Value} {
				if id := strings.TrimSpace(candidate); id != "" {
					out.AvailableModels = append(out.AvailableModels, id)
					return
				}
			}
		}
	}
	if env.Models != nil {
		entries := env.Models.AvailableModels
		if len(entries) == 0 {
			entries = env.Models.AvailableModelsSnake
		}
		for _, entry := range entries {
			appendModelEntry(entry)
		}
	}
	if len(out.AvailableModels) == 0 {
		configs := env.ConfigOptions
		if len(configs) == 0 {
			configs = env.ConfigOptionsSnake
		}
		for _, rawCfg := range configs {
			var cfg struct {
				ID      string            `json:"id"`
				Options []json.RawMessage `json:"options"`
			}
			if json.Unmarshal(rawCfg, &cfg) != nil || cfg.ID != "model" {
				continue
			}
			for _, opt := range cfg.Options {
				appendModelEntry(opt)
			}
			if len(out.AvailableModels) > 0 {
				break
			}
		}
	}
	if len(env.Meta.Antigravity.Tier) > 0 {
		var tierStr string
		if json.Unmarshal(env.Meta.Antigravity.Tier, &tierStr) == nil {
			out.Tier = strings.TrimSpace(tierStr)
		} else {
			var tierObj struct {
				DisplayName     string `json:"displayName"`
				TierDisplayName string `json:"tierDisplayName"`
				Name            string `json:"name"`
				ID              string `json:"id"`
			}
			if json.Unmarshal(env.Meta.Antigravity.Tier, &tierObj) == nil {
				for _, candidate := range []string{tierObj.DisplayName, tierObj.TierDisplayName, tierObj.Name, tierObj.ID} {
					if v := strings.TrimSpace(candidate); v != "" {
						out.Tier = v
						break
					}
				}
			}
		}
	}
	return out
}

func isAgyACPUnknownModelError(err error) bool {
	var rpcErr *agyACPRPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rpcErr.Message)), "unknown model id")
}

func formatAgyACPModelCatalogUnavailableError(method, model string) error {
	if model != "" {
		return fmt.Errorf("antigravity ACP %s returned empty model catalog for model %q: %w (transient loadCodeAssist/proxy failure; retry later)", method, model, errAgyACPModelCatalogUnavailable)
	}
	return fmt.Errorf("antigravity ACP %s returned empty model catalog: %w (transient loadCodeAssist/proxy failure; retry later)", method, errAgyACPModelCatalogUnavailable)
}

type agyACPPermission struct {
	id      json.RawMessage
	options []struct {
		ID   string `json:"optionId"`
		Kind string `json:"kind"`
	}
}

type agyACPSession struct {
	*antigravitySession
	effort                  string
	ctxWindowOverride       int
	usageMu                 sync.Mutex
	lastUsage               *core.ContextUsage
	stdin                   io.WriteCloser
	writeMu                 sync.Mutex
	stateMu                 sync.Mutex
	nextID                  int64
	waiters                 map[string]chan agyACPReply
	prompts                 map[string]*agyACPPrompt
	permissions             map[string]agyACPPermission
	ready                   bool
	thought                 strings.Builder
	text                    strings.Builder
	usage                   agyACPTokenUsage
	turnError               error
	turnTimer               *time.Timer
	turnSequence            uint64
	turnCancelledSeq        uint64
	turnDeadline            time.Time
	turnTerminalPending     bool
	usageIncomplete         bool
	contextPrompt           int64
	reportedContextWindow   int
	idleFlushDelay          time.Duration
	idleTimer               *time.Timer
	idleTimerGen            uint64
	idleActive              bool
	idleTools               map[string]struct{}
	idleAnonymousTools      int
	idleContextStop         func() bool
	cmd                     *exec.Cmd
	standby                 *agyACPStandbyPool
	standbySpec             agyACPStandbySpec
	procCancel              context.CancelFunc
	supportsClose           bool
	supportsAntigravityTier bool
}

func buildAgyACPArgs(extraArgs []string, mode string) []string {
	args := append(append([]string{}, extraArgs...), "acp")
	switch mode {
	case "yolo":
		args = append(args, "--dangerously-skip-permissions")
	case "plan":
		args = append(args, "--sandbox")
	}
	return args
}

func newAgyACPSession(ctx context.Context, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env []string, timeout time.Duration, window int) (*agyACPSession, error) {
	return newAgyACPSessionWithStandby(ctx, command, extraArgs, workDir, model, effort, mode, resumeID, env, timeout, window, nil)
}

func newAgyACPSessionWithStandby(ctx context.Context, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env []string, timeout time.Duration, window int, standby *agyACPStandbyPool) (*agyACPSession, error) {
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	args := buildAgyACPArgs(extraArgs, mode)
	newState := func() *agyACPSession {
		return &agyACPSession{
			antigravitySession: newAntigravitySessionState(ctx, command, extraArgs, absDir, model, mode, resumeID, env, timeout),
			effort:             effort,
			ctxWindowOverride:  window,
			waiters:            make(map[string]chan agyACPReply),
			prompts:            make(map[string]*agyACPPrompt),
			permissions:        make(map[string]agyACPPermission),
			idleTools:          make(map[string]struct{}),
			standby:            standby,
		}
	}
	s := newState()
	if standby != nil {
		s.standbySpec = buildAgyACPStandbySpec(command, args, absDir, env)
		if slot := standby.claim(s.standbySpec); slot != nil {
			if lines, ok := slot.attach(); ok {
				s.cmd = slot.cmd
				s.stdin = slot.stdin
				s.nextID = slot.nextID
				stopWatch := context.AfterFunc(s.ctx, slot.terminate)
				s.procCancel = func() {
					stopWatch()
					slot.terminate()
				}
				s.supportsClose = slot.supportsClose
				s.supportsAntigravityTier = slot.supportsAntigravityTier
				s.wg.Add(1)
				go s.readACPClaimed(slot, lines)
				if err := s.initializeACPSession(resumeID, true); err != nil {
					_ = s.Close()
					if errors.Is(err, errAgyACPModelCatalogUnavailable) && ctx.Err() == nil {
						slog.Warn("antigravity ACP standby returned empty model catalog; falling back to cold spawn",
							"pid", slot.pid(),
							"error", err)
						standbySpec := s.standbySpec
						s = newState()
						s.standbySpec = standbySpec
					} else {
						return nil, err
					}
				} else {
					s.stateMu.Lock()
					s.ready = true
					s.stateMu.Unlock()
					s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
					return s, nil
				}
			} else {
				slot.stop()
			}
		}
	}

	standbySpec := s.standbySpec
	resuming := resumeID != "" && resumeID != core.ContinueSession
	startCold := func(sess *agyACPSession) error {
		cmd := exec.CommandContext(sess.ctx, command, args...)
		cmd.Dir = absDir
		cmd.Env = core.MergeEnv(os.Environ(), env)
		cmd.WaitDelay = time.Second
		stdin, err := cmd.StdinPipe()
		if err != nil {
			sess.cancel()
			return err
		}
		sess.stdin = stdin
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			sess.cancel()
			return err
		}
		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			sess.cancel()
			return fmt.Errorf("antigravity ACP start: %w", err)
		}
		sess.cmd = cmd
		sess.wg.Add(1)
		go sess.readACP(cmd, stdout)
		if err := sess.initializeACPSession(resumeID, false); err != nil {
			_ = sess.Close()
			return err
		}
		sess.stateMu.Lock()
		sess.ready = true
		sess.stateMu.Unlock()
		sess.idleContextStop = context.AfterFunc(sess.ctx, sess.cancelIdleWakeOnContext)
		return nil
	}

	catalogRetries := 0
	for {
		err := startCold(s)
		if err == nil {
			return s, nil
		}
		if catalogRetries < agyACPModelCatalogRetries && errors.Is(err, errAgyACPModelCatalogUnavailable) && ctx.Err() == nil {
			catalogRetries++
			delay := agyACPModelCatalogRetryDelay * time.Duration(catalogRetries)
			slog.Warn("antigravity ACP returned empty model catalog; retrying with fresh process",
				"resume", resuming,
				"retry", catalogRetries,
				"max_retries", agyACPModelCatalogRetries,
				"delay_ms", delay.Milliseconds(),
				"error", err)
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			}
			s = newState()
			s.standbySpec = standbySpec
			continue
		}
		return nil, err
	}
}

func (s *agyACPSession) initializeACP(resumeID string) error {
	return s.initializeACPSession(resumeID, false)
}

func (s *agyACPSession) initializeACPSession(resumeID string, skipInitialize bool) error {
	if !skipInitialize {
		initResult, err := s.callACP("initialize", map[string]any{
			"protocolVersion": 1, "clientCapabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "cc-connect", "version": "1"},
		})
		if err != nil {
			return err
		}
		s.supportsClose = parseInitSupportsSessionClose(initResult)
		s.supportsAntigravityTier = parseInitSupportsAntigravityTier(initResult)
	}
	method := "session/new"
	params := map[string]any{"cwd": s.workDir, "mcpServers": []any{}}
	resuming := resumeID != "" && resumeID != core.ContinueSession
	if resuming {
		method = "session/resume"
		params["sessionId"] = resumeID
	}
	reply, err := s.callACP(method, params)
	if err != nil {
		return err
	}
	meta := parseACPSessionMetadata(reply)
	if meta.SessionID == "" {
		return fmt.Errorf("antigravity ACP %s returned no session id", method)
	}
	if s.supportsAntigravityTier && len(meta.AvailableModels) == 0 {
		if !resuming {
			cleanupEmptyWarmupBrainDir(resolveStandbyStateRoot(core.MergeEnv(os.Environ(), s.extraEnv)), meta.SessionID)
		}
		return formatAgyACPModelCatalogUnavailableError(method, s.model)
	}
	s.chatID.Store(meta.SessionID)
	if s.model != "" {
		if err := s.setACPOption("session/set_model", map[string]any{"sessionId": meta.SessionID, "modelId": s.model}, true); err != nil {
			if len(meta.AvailableModels) == 0 && isAgyACPUnknownModelError(err) {
				if !resuming {
					cleanupEmptyWarmupBrainDir(resolveStandbyStateRoot(core.MergeEnv(os.Environ(), s.extraEnv)), meta.SessionID)
				}
				return formatAgyACPModelCatalogUnavailableError(method, s.model)
			}
			if len(meta.AvailableModels) > 0 && isAgyACPUnknownModelError(err) {
				diag := fmt.Sprintf("available_models=%d", len(meta.AvailableModels))
				if meta.Tier != "" {
					diag += fmt.Sprintf(", tier=%s", meta.Tier)
				}
				err = fmt.Errorf("%w (%s)", err, diag)
			}
			return err
		}
	}
	if s.effort != "" {
		if err := s.setACPOption("session/set_config_option", map[string]any{"sessionId": meta.SessionID, "configId": "thought_level", "value": s.effort}, true); err != nil {
			return err
		}
	}
	if s.mode != "yolo" {
		if err := s.setACPOption("session/set_mode", map[string]any{"sessionId": meta.SessionID, "modeId": s.mode}, s.mode == "" || s.mode == "default"); err != nil {
			return err
		}
	}
	return nil
}

func (s *agyACPSession) setACPOption(method string, params map[string]any, optional bool) error {
	_, err := s.callACP(method, params)
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var rpcErr *agyACPRPCError
	if optional && errors.As(err, &rpcErr) &&
		(rpcErr.Code == -32601 || rpcErr.Code == -32603 &&
			strings.EqualFold(strings.TrimSpace(rpcErr.Message), "method not supported by this agent")) {
		slog.Warn("antigravity ACP option unsupported, using agent default", "method", method)
		return nil
	}
	return err
}

// ACP agents may echo a numeric request ID as a JSON string.
func agyACPResponseID(raw json.RawMessage) string {
	value := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return ""
		}
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func (s *agyACPSession) writeACP(value any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return json.NewEncoder(s.stdin).Encode(value)
}

func (s *agyACPSession) requestACP(method string, params any) (string, map[string]any) {
	s.nextID++
	id := strconv.FormatInt(s.nextID, 10)
	return id, map[string]any{"jsonrpc": "2.0", "id": s.nextID, "method": method, "params": params}
}

func (s *agyACPSession) callACP(method string, params any) (json.RawMessage, error) {
	return s.callACPWithTimeout(method, params, 45*time.Second)
}

func (s *agyACPSession) callACPWithTimeout(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	s.stateMu.Lock()
	id, request := s.requestACP(method, params)
	ch := make(chan agyACPReply, 1)
	s.waiters[id] = ch
	err := s.writeACP(request)
	s.stateMu.Unlock()
	defer func() { s.stateMu.Lock(); delete(s.waiters, id); s.stateMu.Unlock() }()
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case reply := <-ch:
		if reply.err != nil {
			return nil, fmt.Errorf("antigravity ACP %s: %w", method, reply.err)
		}
		return reply.result, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("antigravity ACP %s timed out", method)
	}
}

func (s *agyACPSession) Send(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	return s.sendACPPrompt(prompt, messageID, images, files, false)
}

// SpawnsProcessPerTurn overrides the embedded print-mode session: every
// prompt goes to the one long-lived `agy acp` process.
func (s *agyACPSession) SpawnsProcessPerTurn() bool {
	return false
}

func (s *agyACPSession) SendMidTurn(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	return s.sendACPPrompt(prompt, messageID, images, files, true)
}

func (s *agyACPSession) sendACPPrompt(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment, midTurn bool) error {
	s.stateMu.Lock()
	if !s.Alive() || !s.ready {
		s.stateMu.Unlock()
		return fmt.Errorf("antigravity ACP session is closed")
	}
	if midTurn && len(s.prompts) == 0 {
		s.stateMu.Unlock()
		return fmt.Errorf("antigravity ACP active turn changed")
	}
	if len(s.prompts) == 0 {
		// A foreground prompt claims the event stream. Cancel idle settlement
		// and drop events the idle wakeup already left on the shared channel:
		// the unsolicited reader may have stopped before this Send, so a
		// debounced result would otherwise be mistaken for the foreground turn.
		s.cancelIdleWakeLocked()
		s.discardBufferedEventsLocked()
		s.cancelPendingPermissionsLocked()
	}
	// /ps uses the normal Send entry point to supplement a live turn.
	midTurn = len(s.prompts) > 0
	if midTurn && len(s.permissions) > 0 {
		s.stateMu.Unlock()
		return fmt.Errorf("antigravity ACP is waiting for a permission or question answer")
	}
	paths := core.SaveFilesToDisk(s.workDir, messageID, files)
	prompt = core.AppendFileRefs(prompt, paths)
	blocks := []any{map[string]any{"type": "text", "text": prompt}}
	for _, img := range images {
		mime := img.MimeType
		if mime == "" {
			mime = "image/png"
		}
		blocks = append(blocks, map[string]any{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(img.Data)})
	}
	id, request := s.requestACP("session/prompt", map[string]any{"sessionId": s.CurrentSessionID(), "prompt": blocks})
	pending := &agyACPPrompt{}
	if midTurn {
		pending.handover = make(chan error, 1)
	}
	handover := pending.handover
	s.prompts[id] = pending
	if err := s.writeACP(request); err != nil {
		delete(s.prompts, id)
		s.stateMu.Unlock()
		return err
	}
	if !midTurn {
		s.turnSequence++
		s.turnTerminalPending = false
		s.resetACPTurnTimeoutLocked(s.acpTurnTimeout())
	}
	s.stateMu.Unlock()
	if handover != nil {
		select {
		case err := <-handover:
			return err
		case <-s.ctx.Done():
			// Timeout may have delivered the definitive outcome before
			// stopping the process; prefer that result over context cancellation.
			select {
			case err := <-handover:
				return err
			default:
				return s.ctx.Err()
			}
		}
	}
	return nil
}

func (s *agyACPSession) acpTurnTimeout() time.Duration {
	if s.timeout > 0 {
		return s.timeout
	}
	return agyACPDefaultTurnTimeout
}

// Called with stateMu held. Replaces any active timer (including shortening or
// restoring a longer deadline after a handover is confirmed).
func (s *agyACPSession) resetACPTurnTimeoutLocked(timeout time.Duration) {
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.armACPTurnTimeout(timeout)
}

// Called with stateMu held. When a preceding prompt already ended the turn and
// this mid-turn prompt is the only remaining entry in s.prompts, qualifying turn
// activity proves agy has handed over execution to it, even though agy keeps its
// session/prompt RPC open until this new turn ends.
func (s *agyACPSession) confirmSoleMidTurnHandoverLocked() {
	if !s.turnTerminalPending || len(s.prompts) != 1 || s.ctx.Err() != nil {
		return
	}
	if s.turnCancelledSeq > 0 && s.turnCancelledSeq >= s.turnSequence {
		return
	}
	for _, p := range s.prompts {
		if p.handover != nil {
			resolveACPPromptHandover(p, nil)
			s.resetACPTurnTimeoutLocked(s.acpTurnTimeout())
		}
	}
}

// Called with stateMu held. Tightening a deadline never extends the turn.
func (s *agyACPSession) armACPTurnTimeout(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	if s.turnTimer != nil {
		if !deadline.Before(s.turnDeadline) {
			return
		}
		s.turnTimer.Stop()
	}
	s.turnDeadline = deadline
	sequence := s.turnSequence
	s.turnTimer = time.AfterFunc(time.Until(deadline), func() {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if sequence != s.turnSequence || s.turnDeadline != deadline || len(s.prompts) == 0 || s.ctx.Err() != nil {
			return
		}
		err := errors.New("antigravity ACP prompt timed out before a terminal response")
		// Fence the process: late responses or updates must not contaminate
		// the next turn. Flush buffered text and counters before stopping it.
		s.alive.Store(false)
		for _, pending := range s.prompts {
			resolveACPPromptHandover(pending, err)
		}
		clear(s.prompts)
		s.turnError = err
		s.usageIncomplete = true
		s.finishACPTurn()
		s.cancel()
	})
}

func (s *agyACPSession) emitACP(event core.Event) {
	event.SessionID = s.CurrentSessionID()
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

func (s *agyACPSession) flushACPThought() {
	if s.thought.Len() == 0 {
		return
	}
	if content := strings.TrimRight(s.thought.String(), "\r\n"); strings.TrimSpace(content) != "" {
		s.emitACP(core.Event{Type: core.EventThinking, Content: content})
	}
	s.thought.Reset()
}

func (s *agyACPSession) flushACPText(kind core.EventType) {
	if s.text.Len() == 0 {
		return
	}
	s.emitACP(core.Event{Type: kind, Content: s.text.String()})
	s.text.Reset()
}

func (s *agyACPSession) idleFlushDelayValue() time.Duration {
	if s.idleFlushDelay > 0 {
		return s.idleFlushDelay
	}
	return agyACPIdleFlushDelay
}

func (s *agyACPSession) cancelIdleWakeOnContext() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.cancelIdleWakeLocked()
}

func (s *agyACPSession) stopIdleTimerLocked() {
	s.idleTimerGen++
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

func (s *agyACPSession) cancelIdleWakeLocked() {
	s.stopIdleTimerLocked()
	s.thought.Reset()
	s.text.Reset()
	s.idleActive = false
	clear(s.idleTools)
	s.idleAnonymousTools = 0
	s.usageIncomplete = false
}

// discardBufferedEventsLocked drops events queued on the shared channel.
// Idle wakeups emit directly to that channel, and without a reader a
// debounced EventResult (with any text flushed alongside it) can sit there
// until the next foreground Send. Callers hold stateMu, so no emitACP can
// interleave with the drain.
func (s *agyACPSession) discardBufferedEventsLocked() {
	for {
		select {
		case _, ok := <-s.events:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

// cancelPendingPermissionsLocked answers permission requests whose events were
// dropped at the foreground handoff. Leaving the agent waiting on one would
// stall the new turn even though its request can no longer reach the user.
func (s *agyACPSession) cancelPendingPermissionsLocked() {
	for key, request := range s.permissions {
		if s.stdin != nil {
			_ = s.writeACP(map[string]any{
				"jsonrpc": "2.0", "id": request.id,
				"result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
			})
		}
		delete(s.permissions, key)
	}
}

func (s *agyACPSession) hasPendingIdleWorkLocked() bool {
	return len(s.idleTools) > 0 || s.idleAnonymousTools > 0 || len(s.permissions) > 0
}

func (s *agyACPSession) noteIdleActivityLocked() {
	s.idleActive = true
	delay := s.idleFlushDelayValue()
	if s.hasPendingIdleWorkLocked() {
		delay = s.timeout
		if delay <= 0 {
			delay = agyACPDefaultTurnTimeout
		}
	}
	s.stopIdleTimerLocked()
	gen := s.idleTimerGen
	s.idleTimer = time.AfterFunc(delay, func() {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if gen != s.idleTimerGen || s.ctx.Err() != nil || len(s.prompts) != 0 ||
			!s.idleActive {
			return
		}
		s.idleTimer = nil
		if s.hasPendingIdleWorkLocked() {
			s.alive.Store(false)
			s.finishACPIdleWakeLocked(errors.New("antigravity ACP idle wakeup timed out waiting for tool completion"))
			s.cancel()
			return
		}
		s.finishACPIdleWakeLocked(nil)
	})
}

func (s *agyACPSession) finishACPIdleWakeLocked(turnErr error) {
	s.idleTimer = nil
	s.flushACPThought()
	s.flushACPText(core.EventText)
	if turnErr != nil {
		s.emitACP(core.Event{Type: core.EventError, Error: turnErr})
	}
	s.emitACP(core.Event{
		Type: core.EventResult, Done: true,
		Metadata: map[string]any{"agy_usage_incomplete": true},
	})
	s.idleActive = false
	clear(s.idleTools)
	s.idleAnonymousTools = 0
	s.usageIncomplete = false
}

func (s *agyACPSession) acpContextWindow() int {
	if s.ctxWindowOverride > 0 {
		return s.ctxWindowOverride
	}
	if s.reportedContextWindow > 0 {
		return s.reportedContextWindow
	}
	return antigravityContextWindow(s.model, 0)
}

func (s *agyACPSession) readACP(cmd *exec.Cmd, stdout io.ReadCloser) {
	defer s.wg.Done()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		s.dispatchACP(scanner.Bytes())
	}
	err := cmd.Wait()
	if err == nil {
		err = io.EOF
	}
	s.finishACPRead(err)
}

func (s *agyACPSession) readACPClaimed(slot *agyACPStandbySlot, lines <-chan []byte) {
	defer s.wg.Done()
	for line := range lines {
		s.dispatchACP(line)
	}
	s.alive.Store(false)
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	timer := time.NewTimer(agyACPReadEOFWaitGrace)
	exited := false
	var err error
	select {
	case <-slot.exited:
		exited = true
		err = slot.exitError()
	case <-timer.C:
	case <-s.ctx.Done():
		err = s.ctx.Err()
	}
	timer.Stop()
	if !exited {
		slot.terminate()
		if slot.cmd != nil && slot.cmd.Process != nil {
			_ = slot.cmd.Process.Kill()
		}
		<-slot.exited
		if err == nil {
			err = slot.exitError()
		}
	}
	if err == nil {
		err = io.EOF
	}
	s.finishACPRead(err)
}

func (s *agyACPSession) finishACPRead(err error) {
	s.stateMu.Lock()
	s.alive.Store(false)
	for _, ch := range s.waiters {
		ch <- agyACPReply{err: err}
	}
	for _, pending := range s.prompts {
		resolveACPPromptHandover(pending, err)
	}
	if len(s.prompts) > 0 && s.ctx.Err() == nil {
		s.turnError = fmt.Errorf("antigravity ACP stream closed before turn completion: %w", err)
		s.usageIncomplete = true
		clear(s.prompts)
		s.finishACPTurn()
	}
	if len(s.prompts) == 0 {
		if s.idleActive && s.ctx.Err() == nil {
			s.stopIdleTimerLocked()
			s.finishACPIdleWakeLocked(fmt.Errorf("antigravity ACP stream closed during idle wakeup: %w", err))
		} else {
			s.cancelIdleWakeLocked()
		}
	}
	s.stateMu.Unlock()
}

func (s *agyACPSession) dispatchACP(line []byte) {
	var message struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *agyACPRPCError `json:"error"`
	}
	if json.Unmarshal(line, &message) != nil {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	if message.Method != "" {
		if message.Method == "session/update" && s.ready {
			s.updateACP(message.Params)
		}
		if message.Method == "session/request_permission" {
			s.permissionACP(message.ID, message.Params)
		}
		if message.Method != "session/request_permission" && len(message.ID) > 0 && string(message.ID) != "null" {
			_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32601, "message": "Method not supported"}})
		}
		return
	}
	id := agyACPResponseID(message.ID)
	if id == "" {
		return
	}
	var rpcErr error
	if message.Error != nil {
		rpcErr = message.Error
	}
	if ch, ok := s.waiters[id]; ok {
		delete(s.waiters, id)
		ch <- agyACPReply{result: message.Result, err: rpcErr}
		return
	}
	pending, ok := s.prompts[id]
	if !ok {
		return
	}
	delete(s.prompts, id)
	var response struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			Input      int `json:"inputTokens"`
			Output     int `json:"outputTokens"`
			Cache      int `json:"cachedReadTokens"`
			CacheWrite int `json:"cachedWriteTokens"`
			Thought    int `json:"thoughtTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(message.Result, &response); rpcErr == nil && (err != nil || response.StopReason == "") {
		rpcErr = fmt.Errorf("antigravity ACP prompt returned no valid stopReason")
	}
	if pending.handover != nil {
		resolveACPPromptHandover(pending, rpcErr)
		if rpcErr != nil {
			// No prior completion can acknowledge this send. A rejected supplement
			// never replaces the original turn's result, regardless of reply order.
			if len(s.prompts) == 0 {
				s.finishACPTurn()
			}
			return
		}
	}
	if rpcErr != nil {
		s.turnError = rpcErr
	}
	if response.Usage != nil {
		u := response.Usage
		s.usage.Add(agyACPTokenUsage{InputTokens: u.Input, OutputTokens: u.Output, CacheReadInputTokens: u.Cache, CacheCreationInputTokens: u.CacheWrite, ReasoningOutputTokens: u.Thought})
		promptID, _ := strconv.ParseInt(id, 10, 64)
		if promptID >= s.contextPrompt {
			s.contextPrompt = promptID
			s.usageMu.Lock()
			s.lastUsage = &core.ContextUsage{UsedTokens: u.Input + u.Cache, TotalTokens: u.Input + u.Cache + u.Output, InputTokens: u.Input, CachedInputTokens: u.Cache, OutputTokens: u.Output, ReasoningOutputTokens: u.Thought, ContextWindow: s.acpContextWindow()}
			s.usageMu.Unlock()
		}
	} else {
		s.usageIncomplete = true
	}
	// A superseded prompt answers end_turn immediately. Its reply must not
	// finish the engine turn, cancel its permissions, or drain queued input.
	if len(s.prompts) == 0 {
		s.finishACPTurn()
	} else {
		s.turnTerminalPending = true
		s.armACPTurnTimeout(agyACPSettlementTimeout)
	}
}

func (s *agyACPSession) finishACPTurn() {
	s.turnTerminalPending = false
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.flushACPThought()
	s.flushACPText(core.EventText)
	if s.turnError != nil {
		ev := core.Event{Type: core.EventError, Error: s.turnError}
		if isAgyQuotaExhaustion(s.turnError.Error()) {
			ev.Error = fmt.Errorf("quota exhausted")
			ev.Metadata = map[string]any{"quota_exhausted": true}
		}
		s.emitACP(ev)
	}
	event := core.Event{Type: core.EventResult, Done: true, Metadata: map[string]any{"agy_usage_incomplete": s.usageIncomplete}}
	s.usage.Apply(&event)
	s.emitACP(event)
	s.usage = agyACPTokenUsage{}
	s.turnError = nil
	s.usageIncomplete = false
	clear(s.permissions)
}

type acpPlanEntry struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

func (s *agyACPSession) updateACP(params json.RawMessage) {
	var notification struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind      string          `json:"sessionUpdate"`
			ID        string          `json:"toolCallId"`
			Name      string          `json:"name"`
			Title     string          `json:"title"`
			Status    string          `json:"status"`
			RawInput  json.RawMessage `json:"rawInput"`
			RawOutput json.RawMessage `json:"rawOutput"`
			Content   json.RawMessage `json:"content"`
			Entries   json.RawMessage `json:"entries"`
			Used      json.RawMessage `json:"used"`
			Size      json.RawMessage `json:"size"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &notification) != nil || notification.SessionID != s.CurrentSessionID() {
		return
	}
	u := notification.Update
	idle := len(s.prompts) == 0
	idleActivity := false
	if idle {
		switch u.Kind {
		case "agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update", "plan":
		case "usage_update":
		default:
			return
		}
	}
	switch u.Kind {
	case "agent_thought_chunk":
		if text, ok := extractACPTextBlock(u.Content); ok {
			if text != "" {
				s.confirmSoleMidTurnHandoverLocked()
			}
			s.thought.WriteString(text)
			idleActivity = idle && text != "" && (strings.TrimSpace(text) != "" || s.idleActive)
		}
	case "agent_message_chunk":
		s.flushACPThought()
		if text, ok := extractACPTextBlock(u.Content); ok {
			if idle {
				// The background reader must own text before a foreground claim
				// cancels it; only the settlement result waits for the debounce.
				s.emitACP(core.Event{Type: core.EventText, Content: text})
				idleActivity = text != ""
			} else {
				if text != "" {
					s.confirmSoleMidTurnHandoverLocked()
				}
				s.text.WriteString(text)
			}
		}
	case "tool_call":
		s.confirmSoleMidTurnHandoverLocked()
		s.flushACPThought()
		s.flushACPText(core.EventText)
		toolName := firstNonEmptyACP(u.Name, u.Title)
		if toolName == "invoke_subagent" || toolName == "manage_subagents" || toolName == "swarm" {
			s.usageIncomplete = true
		}
		toolInput, rawInputMap := formatACPToolInput(u.RawInput)
		s.emitACP(core.Event{
			Type:         core.EventToolUse,
			ToolName:     toolName,
			ToolInput:    toolInput,
			ToolInputRaw: rawInputMap,
		})
		if idle {
			if u.ID == "" {
				s.idleAnonymousTools++
			} else {
				if s.idleTools == nil {
					s.idleTools = make(map[string]struct{})
				}
				s.idleTools[u.ID] = struct{}{}
			}
		}
		idleActivity = idle
	case "tool_call_update":
		if u.Status != "completed" && u.Status != "failed" {
			if idle {
				if !s.idleActive {
					return
				}
				s.noteIdleActivityLocked()
			}
			return
		}
		s.flushACPThought()
		// ACP rawOutput can be any JSON value, not just an object.
		outputFields := decodeACPObject(u.RawOutput)
		exitCode := extractACPExitCode(outputFields)
		success := u.Status == "completed" && (exitCode == nil || *exitCode == 0)
		s.emitACP(core.Event{
			Type:         core.EventToolResult,
			ToolName:     firstNonEmptyACP(u.Name, u.Title),
			ToolStatus:   u.Status,
			ToolResult:   extractACPToolResult(u.Content, u.RawOutput, outputFields),
			ToolExitCode: exitCode,
			ToolSuccess:  &success,
		})
		if idle {
			if u.ID == "" {
				if s.idleAnonymousTools > 0 {
					s.idleAnonymousTools--
				}
			} else {
				delete(s.idleTools, u.ID)
			}
		}
		idleActivity = idle
	case "plan":
		var entries []acpPlanEntry
		if json.Unmarshal(u.Entries, &entries) == nil {
			if formatted := formatACPPlan(entries); formatted != "" {
				s.confirmSoleMidTurnHandoverLocked()
				s.flushACPThought()
				s.emitACP(core.Event{Type: core.EventThinking, Content: formatted})
				idleActivity = idle
			}
		}
	case "usage_update":
		size, hasSize := parseACPInt(u.Size)
		if hasSize && size > 0 {
			s.reportedContextWindow = size
		}
		used, hasUsed := parseACPInt(u.Used)
		ctxWin := s.acpContextWindow()
		s.usageMu.Lock()
		if hasUsed && used > 0 {
			if s.lastUsage == nil {
				s.lastUsage = &core.ContextUsage{
					UsedTokens:    used,
					TotalTokens:   used,
					ContextWindow: ctxWin,
				}
			} else {
				updated := *s.lastUsage
				updated.UsedTokens = used
				if used > updated.TotalTokens {
					updated.TotalTokens = used
				}
				updated.ContextWindow = ctxWin
				s.lastUsage = &updated
			}
		} else if hasSize && size > 0 && s.lastUsage != nil {
			updated := *s.lastUsage
			updated.ContextWindow = ctxWin
			s.lastUsage = &updated
		}
		s.usageMu.Unlock()
	}
	if idleActivity {
		s.noteIdleActivityLocked()
	}
}

func (s *agyACPSession) permissionACP(id json.RawMessage, params json.RawMessage) {
	var request struct {
		SessionID string `json:"sessionId"`
		Tool      struct {
			Name     string          `json:"name"`
			Title    string          `json:"title"`
			RawInput json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &request) != nil || request.SessionID != s.CurrentSessionID() {
		_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}})
		return
	}
	s.confirmSoleMidTurnHandoverLocked()
	s.flushACPThought()
	key := string(id)
	s.permissions[key] = agyACPPermission{id: id, options: request.Options}
	toolInput, rawInputMap := formatACPToolInput(request.Tool.RawInput)
	s.emitACP(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    key,
		ToolName:     firstNonEmptyACP(request.Tool.Name, request.Tool.Title),
		ToolInput:    toolInput,
		ToolInputRaw: rawInputMap,
	})
	if len(s.prompts) == 0 && s.ready {
		s.noteIdleActivityLocked()
	}
}

var acpToolInputKeys = []string{
	"CommandLine",
	"command",
	"Path",
	"path",
	"TargetFile",
	"file_path",
	"Query",
	"query",
	"Pattern",
	"pattern",
	"SearchPath",
	"SearchDirectory",
	"DirectoryPath",
	"AbsolutePath",
	"Url",
	"url",
}

func firstNonEmptyACP(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func decodeACPObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	return obj
}

func parseACPInt(raw json.RawMessage) (int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var n float64
	if err := json.Unmarshal([]byte(trimmed), &n); err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return int(n), true
}

func extractACPTextBlock(raw json.RawMessage) (string, bool) {
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &block) == nil && block.Type == "text" {
		return block.Text, true
	}
	return "", false
}

func formatACPToolInput(raw json.RawMessage) (string, map[string]any) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	if obj := decodeACPObject(raw); obj != nil {
		return formatACPToolInputMap(obj), obj
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), nil
	}
	if trimmed == "{}" || trimmed == "[]" {
		return "", nil
	}
	return trimmed, nil
}

func formatACPToolInputMap(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	var queryVal, pathVal string
	for _, k := range []string{"Query", "query", "Pattern", "pattern"} {
		if val, ok := input[k].(string); ok && strings.TrimSpace(val) != "" {
			queryVal = val
			break
		}
	}
	for _, k := range []string{"SearchPath", "SearchDirectory", "DirectoryPath"} {
		if val, ok := input[k].(string); ok && strings.TrimSpace(val) != "" {
			pathVal = val
			break
		}
	}
	if queryVal != "" && pathVal != "" {
		return queryVal + " @ " + pathVal
	}
	for _, key := range acpToolInputKeys {
		if val, ok := input[key].(string); ok && strings.TrimSpace(val) != "" {
			return val
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return string(raw)
}

func extractACPToolContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	type contentItem struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	extractItem := func(item contentItem) string {
		if item.Type == "text" && item.Text != "" {
			return item.Text
		}
		if item.Type == "content" && len(item.Content) > 0 {
			if text, ok := extractACPTextBlock(item.Content); ok {
				return text
			}
		}
		return ""
	}
	var items []contentItem
	if json.Unmarshal(raw, &items) == nil {
		var parts []string
		for _, item := range items {
			if text := extractItem(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	var single contentItem
	if json.Unmarshal(raw, &single) == nil {
		if text := extractItem(single); text != "" {
			return text
		}
	}
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain
	}
	return ""
}

func extractACPToolResult(content, rawOutput json.RawMessage, outputFields map[string]any) string {
	if text := extractACPToolContentText(content); text != "" {
		return text
	}
	if len(outputFields) == 0 {
		var plain string
		_ = json.Unmarshal(rawOutput, &plain)
		return plain
	}
	var parts []string
	for _, key := range []string{"output", "stdout", "stderr", "error", "message", "result"} {
		if val, ok := outputFields[key].(string); ok && val != "" {
			parts = append(parts, val)
		}
	}
	return strings.Join(parts, "\n")
}

func extractACPExitCode(rawOutput map[string]any) *int {
	for _, key := range []string{"exit_code", "exitCode"} {
		val, ok := rawOutput[key]
		if !ok || val == nil {
			continue
		}
		switch n := val.(type) {
		case float64:
			code := int(n)
			return &code
		case int:
			code := n
			return &code
		case int64:
			code := int(n)
			return &code
		}
	}
	return nil
}

func formatACPPlan(entries []acpPlanEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var lines []string
	for _, entry := range entries {
		content := strings.TrimSpace(entry.Content)
		if content == "" {
			continue
		}
		status := strings.TrimSpace(entry.Status)
		if status != "" {
			lines = append(lines, "["+status+"] "+content)
		} else {
			lines = append(lines, content)
		}
	}
	return strings.Join(lines, "\n")
}

func (s *agyACPSession) RespondPermission(id string, result core.PermissionResult) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	request, ok := s.permissions[id]
	if !ok {
		return fmt.Errorf("antigravity ACP unknown permission %q", id)
	}
	kind := "reject_once"
	if result.Behavior == "allow" {
		kind = "allow_once"
	}
	outcome := map[string]any{"outcome": "cancelled"}
	for _, option := range request.options {
		if option.Kind == kind {
			outcome = map[string]any{"outcome": "selected", "optionId": option.ID}
			break
		}
	}
	if err := s.writeACP(map[string]any{"jsonrpc": "2.0", "id": request.id, "result": map[string]any{"outcome": outcome}}); err != nil {
		return err
	}
	delete(s.permissions, id)
	if len(s.prompts) == 0 && s.idleActive {
		s.noteIdleActivityLocked()
	}
	return nil
}

func (s *agyACPSession) CancelTurn() error {
	s.stateMu.Lock()
	if len(s.prompts) > 0 && s.ctx.Err() == nil {
		s.turnCancelledSeq = s.turnSequence
		s.armACPTurnTimeout(agyACPSettlementTimeout)
	}
	s.stateMu.Unlock()
	return s.writeACP(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": s.CurrentSessionID()}})
}

func (s *agyACPSession) Close() error {
	var cleanClose, supportsClose bool
	var sessionID string
	// Never block on stateMu before s.cancel(): readACP may hold stateMu while
	// blocked in emitACP into an undrained event buffer.
	if s.stateMu.TryLock() {
		cleanClose = s.ready && len(s.prompts) == 0 && s.ctx.Err() == nil && s.alive.Load() && s.turnError == nil
		sessionID = s.CurrentSessionID()
		supportsClose = s.supportsClose
		s.stateMu.Unlock()
		cleanClose = cleanClose && sessionID != ""
	}
	if cleanClose && supportsClose {
		_, _ = s.callACPWithTimeout("session/close", map[string]any{"sessionId": sessionID}, 200*time.Millisecond)
	}

	// Unblock a reader emitting into a full event buffer before taking its
	// state lock; the engine may have stopped consuming events already.
	s.alive.Store(false)
	if s.idleContextStop != nil {
		s.idleContextStop()
	}
	s.cancel()
	if s.procCancel != nil {
		s.procCancel()
	}
	s.stateMu.Lock()
	s.turnTerminalPending = false
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.cancelIdleWakeLocked()
	s.stateMu.Unlock()
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	closeErr := s.antigravitySession.Close()
	if closeErr == nil && cleanClose && s.standby != nil && s.standbySpec.Key != "" {
		s.standby.scheduleWarm(s.standbySpec)
	}
	return closeErr
}

// These are disjoint ACP per-prompt counters, not cumulative session totals.
type agyACPTokenUsage struct {
	InputTokens, OutputTokens, CacheReadInputTokens, CacheCreationInputTokens, ReasoningOutputTokens int
}

func (u *agyACPTokenUsage) Add(v agyACPTokenUsage) {
	u.InputTokens += v.InputTokens
	u.OutputTokens += v.OutputTokens
	u.CacheReadInputTokens += v.CacheReadInputTokens
	u.CacheCreationInputTokens += v.CacheCreationInputTokens
	u.ReasoningOutputTokens += v.ReasoningOutputTokens
}
func (u agyACPTokenUsage) Apply(e *core.Event) {
	e.InputTokens = u.InputTokens
	e.OutputTokens = u.OutputTokens
	e.CacheReadInputTokens = u.CacheReadInputTokens
	e.CacheCreationInputTokens = u.CacheCreationInputTokens
}
func (s *agyACPSession) GetContextUsage() *core.ContextUsage {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if s.lastUsage == nil {
		return nil
	}
	usage := *s.lastUsage
	return &usage
}
func (s *agyACPSession) GetUsageSource() string {
	if s.GetContextUsage() == nil {
		return ""
	}
	return "event"
}

func antigravityContextWindow(model string, override int) int {
	if override > 0 {
		return override
	}
	lower := strings.ToLower(strings.TrimSpace(model))
	if lower == "" {
		return 1_000_000
	}
	if strings.Contains(lower, "[2m]") {
		return 2_000_000
	}
	if strings.Contains(lower, "[1m]") {
		return 1_000_000
	}
	if strings.Contains(lower, "gemini-1.5-pro") {
		return 2_000_000
	}
	if strings.Contains(lower, "gemini-2.5-pro") || strings.Contains(lower, "gemini-2.5") {
		return 1_048_576
	}
	if strings.Contains(lower, "gemini") {
		return 1_000_000
	}
	if strings.Contains(lower, "claude") {
		return 200_000
	}
	if strings.Contains(lower, "o1") || strings.Contains(lower, "o3") {
		return 200_000
	}
	if strings.Contains(lower, "gpt-4") {
		return 128_000
	}
	return 1_000_000
}
