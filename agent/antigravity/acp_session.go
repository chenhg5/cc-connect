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
	"sync/atomic"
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
	agyACPIdleFlushDelay     = 1500 * time.Millisecond
	agyACPAsyncReplyQueueCap = 64
)

// agyACPCancelSettlementTimeout bounds how long CancelTurn waits for a
// cancelled prompt to reply before fencing the wedged process.
var agyACPCancelSettlementTimeout = 45 * time.Second

// agyACPCancelWriteTimeout bounds how long CancelTurn waits to write
// session/cancel if another write has wedged stdin/writeMu.
var agyACPCancelWriteTimeout = 300 * time.Millisecond

// agyACPPermissionWriteTimeout bounds how long RespondPermission waits to
// acquire writeMu and write a permission reply to stdin before failing the
// wedged transport so inbound loops (e.g. Cloud Web single-reader WS) can
// dispatch subsequent /stop and recover cleanly.
var agyACPPermissionWriteTimeout = 2 * time.Second

// agyACPCancelReuseWait bounds how long a subsequent turn waits for an
// already-cancelled prompt on the same ACP session to settle before retiring
// the transport and letting the engine recycle it cleanly.
var agyACPCancelReuseWait = 200 * time.Millisecond

// agyACPReadEOFWaitGrace bounds how long readACP waits for cmd.Wait after stdout
// closes before concluding the child closed stdout while remaining alive.
var agyACPReadEOFWaitGrace = 200 * time.Millisecond

type agyACPPermission struct {
	id      json.RawMessage
	options []struct {
		ID   string `json:"optionId"`
		Kind string `json:"kind"`
	}
}

type agyACPSession struct {
	*antigravitySession
	effort                       string
	ctxWindowOverride            int
	usageMu                      sync.Mutex
	lastUsage                    *core.ContextUsage
	stdin                        io.WriteCloser
	closeStdinOnce               sync.Once
	asyncReplies                 chan any
	writeMu                      sync.Mutex
	stateMu                      sync.Mutex
	permMu                       sync.Mutex
	nextID                       int64
	waiters                      map[string]chan agyACPReply
	prompts                      map[string]*agyACPPrompt
	promptsDrainedCh             chan struct{}
	permissions                  map[string]agyACPPermission
	inflightPermissions          int
	ready                        bool
	thought                      strings.Builder
	text                         strings.Builder
	usage                        agyACPTokenUsage
	turnError                    error
	turnTimer                    *time.Timer
	turnSequence                 uint64
	activeTurnSeq                atomic.Uint64
	primaryWrittenSeq            atomic.Uint64
	turnCancelledSeq             atomic.Uint64
	suppressCancelledEmitSeq     atomic.Uint64
	turnDeadline                 time.Time
	turnTerminalPending          bool
	transportFailed              bool
	transportFailClaimed         atomic.Bool
	usageIncomplete              bool
	contextPrompt                int64
	reportedContextWindow        int
	idleFlushDelay               time.Duration
	idleTimer                    *time.Timer
	idleTimerGen                 uint64
	idleActive                   bool
	idleActiveFlag               atomic.Bool
	idleTools                    map[string]struct{}
	idleAnonymousTools           int
	idleContextStop              func() bool
	cmd                          *exec.Cmd
	standby                      *agyACPStandbyPool
	standbySpec                  agyACPStandbySpec
	procCancel                   context.CancelFunc
	supportsClose                bool
	testBeforePrimaryPromptWrite func()
}

var _ core.AsyncMidTurnInputSender = (*agyACPSession)(nil)
var _ core.TurnSettlementWaiter = (*agyACPSession)(nil)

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
	s := &agyACPSession{
		antigravitySession: newAntigravitySessionState(ctx, command, extraArgs, absDir, model, mode, resumeID, env, timeout),
		asyncReplies:       make(chan any, agyACPAsyncReplyQueueCap),
		effort:             effort, ctxWindowOverride: window, waiters: make(map[string]chan agyACPReply), prompts: make(map[string]*agyACPPrompt), permissions: make(map[string]agyACPPermission),
		idleTools: make(map[string]struct{}),
		standby:   standby,
	}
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
				s.wg.Add(2)
				go s.writeACPReplies()
				go s.readACPClaimed(slot, lines)
				if err := s.initializeACPSession(resumeID, true); err != nil {
					_ = s.Close()
					return nil, err
				}
				s.stateMu.Lock()
				s.ready = true
				s.stateMu.Unlock()
				s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
				return s, nil
			}
			slot.stop()
		}
	}

	cmd := exec.CommandContext(s.ctx, command, args...)
	cmd.Dir = absDir
	cmd.Env = core.MergeEnv(os.Environ(), env)
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.cancel()
		return nil, err
	}
	s.stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		s.cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		s.cancel()
		return nil, fmt.Errorf("antigravity ACP start: %w", err)
	}
	s.cmd = cmd
	s.wg.Add(2)
	go s.writeACPReplies()
	go s.readACP(cmd, stdout)
	if err := s.initializeACPSession(resumeID, false); err != nil {
		_ = s.Close()
		return nil, err
	}
	s.stateMu.Lock()
	s.ready = true
	s.stateMu.Unlock()
	s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
	return s, nil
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
	}
	method := "session/new"
	params := map[string]any{"cwd": s.workDir, "mcpServers": []any{}}
	if resumeID != "" && resumeID != core.ContinueSession {
		method = "session/resume"
		params["sessionId"] = resumeID
	}
	reply, err := s.callACP(method, params)
	if err != nil {
		return err
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(reply, &created); err != nil || created.SessionID == "" {
		return fmt.Errorf("antigravity ACP %s returned no session id", method)
	}
	s.chatID.Store(created.SessionID)
	if s.model != "" {
		if err := s.setACPOption("session/set_model", map[string]any{"sessionId": created.SessionID, "modelId": s.model}, true); err != nil {
			return err
		}
	}
	if s.effort != "" {
		if err := s.setACPOption("session/set_config_option", map[string]any{"sessionId": created.SessionID, "configId": "thought_level", "value": s.effort}, true); err != nil {
			return err
		}
	}
	if s.mode != "yolo" {
		if err := s.setACPOption("session/set_mode", map[string]any{"sessionId": created.SessionID, "modeId": s.mode}, s.mode == "" || s.mode == "default"); err != nil {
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

func (s *agyACPSession) closeStdin() {
	s.closeStdinOnce.Do(func() {
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
	})
}

type countWriter struct {
	w io.Writer
	n int
}

func (cw *countWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += n
	return n, err
}

func (s *agyACPSession) markTurnCancelled(seq uint64) {
	if seq == 0 {
		return
	}
	for {
		cur := s.turnCancelledSeq.Load()
		if cur >= seq {
			return
		}
		if s.turnCancelledSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func (s *agyACPSession) hasPendingOrInflightPermission() bool {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	return len(s.permissions) > 0 || s.inflightPermissions > 0
}

func (s *agyACPSession) writeACPPromptWithCount(ctx context.Context, value any, midTurn bool, promptTurnSeq uint64) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.stdin == nil {
		return 0, io.ErrClosedPipe
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if s.ctx.Err() != nil {
		return 0, s.ctx.Err()
	}
	if cancelledSeq := s.turnCancelledSeq.Load(); cancelledSeq > 0 && cancelledSeq >= promptTurnSeq {
		return 0, fmt.Errorf("antigravity ACP active turn cancelled")
	}
	if midTurn {
		if promptTurnSeq == 0 || s.activeTurnSeq.Load() != promptTurnSeq || s.primaryWrittenSeq.Load() != promptTurnSeq {
			return 0, fmt.Errorf("antigravity ACP primary prompt not yet written")
		}
		if s.hasPendingOrInflightPermission() {
			return 0, fmt.Errorf("antigravity ACP is waiting for a permission or question answer")
		}
	} else if s.activeTurnSeq.Load() != promptTurnSeq {
		return 0, fmt.Errorf("antigravity ACP active turn changed")
	}
	cw := &countWriter{w: s.stdin}
	err := json.NewEncoder(cw).Encode(value)
	if !midTurn && err == nil {
		s.primaryWrittenSeq.Store(promptTurnSeq)
	}
	return cw.n, err
}

func (s *agyACPSession) writeACPAbortable(value any, aborted *atomic.Bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if aborted != nil && aborted.Load() {
		return context.Canceled
	}
	if s.stdin == nil {
		return io.ErrClosedPipe
	}
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	cw := &countWriter{w: s.stdin}
	return json.NewEncoder(cw).Encode(value)
}

func (s *agyACPSession) writeACPWithCount(value any) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.stdin == nil {
		return 0, io.ErrClosedPipe
	}
	cw := &countWriter{w: s.stdin}
	err := json.NewEncoder(cw).Encode(value)
	return cw.n, err
}

func (s *agyACPSession) writeACP(value any) error {
	_, err := s.writeACPWithCount(value)
	return err
}

func (s *agyACPSession) writeACPReplies() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case reply := <-s.asyncReplies:
			if s.ctx.Err() != nil {
				return
			}
			if err := s.writeACP(reply); err != nil {
				if s.ctx.Err() == nil {
					s.failACPTransport(fmt.Errorf("antigravity ACP reply write failed: %w", err))
				}
				return
			}
		}
	}
}

func (s *agyACPSession) enqueueAsyncReply(reply any) {
	if reply == nil || s.stdin == nil || s.ctx.Err() != nil {
		return
	}
	if s.asyncReplies == nil {
		go func() {
			if err := s.writeACP(reply); err != nil && s.ctx.Err() == nil {
				s.failACPTransport(fmt.Errorf("antigravity ACP reply write failed: %w", err))
			}
		}()
		return
	}
	select {
	case s.asyncReplies <- reply:
	default:
		s.failACPTransport(fmt.Errorf("antigravity ACP reply queue overflow"))
	}
}

func (s *agyACPSession) ensurePromptsDrainedChLocked() <-chan struct{} {
	if s.promptsDrainedCh == nil {
		s.promptsDrainedCh = make(chan struct{})
	}
	return s.promptsDrainedCh
}

func (s *agyACPSession) notifyPromptsDrainedLocked() {
	if len(s.prompts) == 0 && s.promptsDrainedCh != nil {
		close(s.promptsDrainedCh)
		s.promptsDrainedCh = nil
	}
}

func (s *agyACPSession) retireCancelledTransport(err error) {
	if err == nil {
		err = context.DeadlineExceeded
	}
	// Fence transport first so a readACP blocked inside emitACP holding stateMu unblocks.
	s.transportFailClaimed.Store(true)
	s.alive.Store(false)
	s.cancel()
	s.closeStdin()

	s.stateMu.Lock()
	s.transportFailed = true
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.turnTerminalPending = false
	for id, ch := range s.waiters {
		delete(s.waiters, id)
		ch <- agyACPReply{err: err}
	}
	handoverErr := fmt.Errorf("%w: %w", core.ErrMidTurnDeliveryUncertain, err)
	for _, pending := range s.prompts {
		resolveACPPromptHandover(pending, handoverErr)
	}
	clear(s.prompts)
	s.notifyPromptsDrainedLocked()
	s.cancelIdleWakeLocked()
	s.stateMu.Unlock()

	s.permMu.Lock()
	clear(s.permissions)
	s.permMu.Unlock()
}

// WaitCancelledTurnSettled waits up to agyACPCancelReuseWait for any prompt from
// an already-cancelled turn on this live session to finish so the next turn starts
// with an empty s.prompts map and an unpoisoned timeout timer. If the old turn
// stays wedged, the transport is retired so the engine spawns a fresh session.
func (s *agyACPSession) WaitCancelledTurnSettled(ctx context.Context) error {
	return s.waitCancelledTurnSettled(ctx)
}

func (s *agyACPSession) waitCancelledTurnSettled(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cancelledSeq := s.turnCancelledSeq.Load()
	if cancelledSeq == 0 {
		return nil
	}
	if activeSeq := s.activeTurnSeq.Load(); activeSeq > 0 && cancelledSeq < activeSeq {
		return nil
	}
	if !s.Alive() || s.ctx.Err() != nil {
		return fmt.Errorf("antigravity ACP session is closed")
	}

	stopWait := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		s.stateMu.Lock()
		for len(s.prompts) > 0 && s.turnCancelledSeq.Load() > 0 && s.turnCancelledSeq.Load() >= s.turnSequence && s.ctx.Err() == nil {
			select {
			case <-stopWait:
				s.stateMu.Unlock()
				done <- fmt.Errorf("antigravity ACP previous cancelled turn did not settle")
				return
			default:
			}
			s.suppressCancelledEmitSeq.Store(s.turnSequence)
			ch := s.ensurePromptsDrainedChLocked()
			s.stateMu.Unlock()

			select {
			case <-ch:
			case <-stopWait:
				done <- fmt.Errorf("antigravity ACP previous cancelled turn did not settle")
				return
			case <-s.ctx.Done():
				done <- fmt.Errorf("antigravity ACP session is closed")
				return
			}

			s.stateMu.Lock()
		}
		alive := s.Alive() && s.ready && s.ctx.Err() == nil
		s.stateMu.Unlock()
		if !alive {
			done <- fmt.Errorf("antigravity ACP session is closed")
			return
		}
		done <- nil
	}()

	waitLimit := agyACPCancelReuseWait
	if waitLimit <= 0 {
		waitLimit = 200 * time.Millisecond
	}
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		close(stopWait)
		return ctx.Err()
	case <-s.ctx.Done():
		close(stopWait)
		return fmt.Errorf("antigravity ACP session is closed")
	case <-timer.C:
		close(stopWait)
		err := fmt.Errorf("antigravity ACP previous cancelled turn did not settle")
		s.retireCancelledTransport(err)
		return err
	}
}

func (s *agyACPSession) failACPTransport(err error) {
	if err == nil {
		err = io.ErrClosedPipe
	}
	if s.ctx.Err() != nil || !s.transportFailClaimed.CompareAndSwap(false, true) {
		return
	}
	s.alive.Store(false)
	s.closeStdin()

	s.stateMu.Lock()
	if s.transportFailed || s.ctx.Err() != nil {
		s.stateMu.Unlock()
		return
	}
	s.transportFailed = true
	handoverErr := fmt.Errorf("%w: %w", core.ErrMidTurnDeliveryUncertain, err)
	for id, ch := range s.waiters {
		delete(s.waiters, id)
		ch <- agyACPReply{err: err}
	}
	for _, pending := range s.prompts {
		resolveACPPromptHandover(pending, handoverErr)
	}
	if len(s.prompts) > 0 || s.turnTerminalPending {
		s.turnError = err
		s.usageIncomplete = true
		clear(s.prompts)
		s.finishACPTurn()
		s.cancelIdleWakeLocked()
	} else {
		if s.turnTimer != nil {
			s.turnTimer.Stop()
			s.turnTimer = nil
		}
		s.turnDeadline = time.Time{}
		s.turnTerminalPending = false
		clear(s.prompts)
		s.notifyPromptsDrainedLocked()
		if s.idleActive && s.ctx.Err() == nil {
			s.stopIdleTimerLocked()
			s.finishACPIdleWakeLocked(fmt.Errorf("antigravity ACP transport failed during idle wakeup: %w", err))
		} else {
			s.cancelIdleWakeLocked()
		}
	}
	s.stateMu.Unlock()
	s.cancel()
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
	s.stateMu.Unlock()
	err := s.writeACP(request)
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
	return s.SendWithContext(context.Background(), prompt, messageID, images, files)
}

func (s *agyACPSession) SendWithContext(ctx context.Context, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if ctx == nil {
		ctx = context.Background()
	}
	done, err := s.startACPPrompt(ctx, prompt, messageID, images, files, false)
	if err != nil || done == nil {
		return err
	}
	return s.waitACPPromptHandover(done)
}

// SpawnsProcessPerTurn overrides the embedded print-mode session: every
// prompt goes to the one long-lived `agy acp` process.
func (s *agyACPSession) SpawnsProcessPerTurn() bool {
	return false
}

func (s *agyACPSession) SendMidTurn(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	done, err := s.startACPPrompt(context.Background(), prompt, messageID, images, files, true)
	if err != nil {
		return err
	}
	return s.waitACPPromptHandover(done)
}

// StartMidTurn dispatches a prompt into an active ACP turn synchronously so
// arrival order is preserved, while returning the request-correlated handover
// channel for asynchronous settlement waiting without blocking caller loops.
func (s *agyACPSession) StartMidTurn(ctx context.Context, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (<-chan error, error) {
	return s.startACPPrompt(ctx, prompt, messageID, images, files, true)
}

func (s *agyACPSession) startACPPrompt(ctx context.Context, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment, midTurn bool) (<-chan error, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !midTurn {
		if err := s.waitCancelledTurnSettled(ctx); err != nil {
			return nil, err
		}
	}
	s.stateMu.Lock()
	for !midTurn && len(s.prompts) > 0 && s.turnCancelledSeq.Load() > 0 && s.turnCancelledSeq.Load() >= s.turnSequence {
		s.stateMu.Unlock()
		if err := s.waitCancelledTurnSettled(ctx); err != nil {
			return nil, err
		}
		s.stateMu.Lock()
	}
	if !s.Alive() || !s.ready || s.ctx.Err() != nil {
		s.stateMu.Unlock()
		return nil, fmt.Errorf("antigravity ACP session is closed")
	}
	if ctx != nil && ctx.Err() != nil {
		s.stateMu.Unlock()
		return nil, ctx.Err()
	}
	if midTurn {
		if len(s.prompts) == 0 {
			s.stateMu.Unlock()
			return nil, fmt.Errorf("antigravity ACP active turn changed")
		}
		if cancelledSeq := s.turnCancelledSeq.Load(); cancelledSeq > 0 && cancelledSeq >= s.turnSequence {
			s.stateMu.Unlock()
			return nil, fmt.Errorf("antigravity ACP active turn cancelled")
		}
	} else if len(s.prompts) > 0 && (s.turnCancelledSeq.Load() == 0 || s.turnCancelledSeq.Load() < s.turnSequence) {
		// /ps or direct Send while a non-cancelled turn is live supplements it.
		midTurn = true
	}
	if midTurn && (s.turnSequence == 0 || s.primaryWrittenSeq.Load() != s.turnSequence) {
		s.stateMu.Unlock()
		return nil, fmt.Errorf("antigravity ACP primary prompt not yet written")
	}
	if midTurn && s.hasPendingOrInflightPermission() {
		s.stateMu.Unlock()
		return nil, fmt.Errorf("antigravity ACP is waiting for a permission or question answer")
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
	if ctx != nil && ctx.Err() != nil {
		s.stateMu.Unlock()
		return nil, ctx.Err()
	}
	var cancelledPermissions []any
	if !midTurn {
		// A foreground prompt claims the event stream. Cancel idle settlement
		// and drop events the idle wakeup already left on the shared channel:
		// the unsolicited reader may have stopped before this Send, so a
		// debounced result would otherwise be mistaken for the foreground turn.
		s.cancelIdleWakeLocked()
		s.discardBufferedEventsLocked()
		cancelledPermissions = s.cancelPendingPermissionsLocked()
	}
	id, request := s.requestACP("session/prompt", map[string]any{"sessionId": s.CurrentSessionID(), "prompt": blocks})
	pending := &agyACPPrompt{}
	if midTurn {
		pending.handover = make(chan error, 1)
	}
	handover := pending.handover
	s.prompts[id] = pending
	if !midTurn {
		s.turnSequence++
		s.activeTurnSeq.Store(s.turnSequence)
		s.turnTerminalPending = false
		if s.turnTimer != nil {
			s.turnTimer.Stop()
			s.turnTimer = nil
		}
		s.turnDeadline = time.Time{}
		if s.timeout > 0 {
			s.armACPTurnTimeout(s.timeout)
		}
	}
	promptTurnSeq := s.turnSequence
	s.stateMu.Unlock()
	for _, reply := range cancelledPermissions {
		s.enqueueAsyncReply(reply)
	}
	if !midTurn && s.testBeforePrimaryPromptWrite != nil {
		s.testBeforePrimaryPromptWrite()
	}
	if written, err := s.writeACPPromptWithCount(ctx, request, midTurn, promptTurnSeq); err != nil {
		s.stateMu.Lock()
		if s.prompts[id] == pending {
			delete(s.prompts, id)
			if len(s.prompts) == 0 {
				if s.turnTerminalPending && s.ctx.Err() == nil {
					// Preceding prompt(s) finished via dispatchACP while this mid-turn
					// prompt was still registered, so finishACPTurn was deferred.
					s.finishACPTurn()
				} else {
					if s.turnTimer != nil {
						s.turnTimer.Stop()
						s.turnTimer = nil
					}
					s.turnDeadline = time.Time{}
					s.turnTerminalPending = false
					s.notifyPromptsDrainedLocked()
				}
			}
		}
		s.stateMu.Unlock()
		if midTurn && written > 0 {
			return nil, fmt.Errorf("%w: %w", core.ErrMidTurnDeliveryUncertain, err)
		}
		return nil, err
	}
	return handover, nil
}

func (s *agyACPSession) waitACPPromptHandover(handover <-chan error) error {
	if handover == nil {
		return nil
	}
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

// Called with stateMu held. When a preceding prompt already ended the turn and
// this mid-turn prompt is the only remaining entry in s.prompts, qualifying turn
// activity proves agy has handed over execution to it, even though agy keeps its
// session/prompt RPC open until this new turn ends.
func (s *agyACPSession) confirmSoleMidTurnHandoverLocked() {
	if !s.turnTerminalPending || len(s.prompts) != 1 || s.ctx.Err() != nil {
		return
	}
	if cancelled := s.turnCancelledSeq.Load(); cancelled > 0 && cancelled >= s.turnSequence {
		return
	}
	for _, p := range s.prompts {
		if p.handover != nil {
			resolveACPPromptHandover(p, nil)
			if s.turnTimer != nil {
				s.turnTimer.Stop()
				s.turnTimer = nil
			}
			s.turnDeadline = time.Time{}
			if s.timeout > 0 {
				s.armACPTurnTimeout(s.timeout)
			}
		}
	}
}

// Called with stateMu held. Tightening a deadline never extends the turn.
func (s *agyACPSession) armACPTurnTimeout(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	if s.turnTimer != nil {
		if !s.turnDeadline.IsZero() && !deadline.Before(s.turnDeadline) {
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
		handoverErr := fmt.Errorf("%w: %w", core.ErrMidTurnDeliveryUncertain, err)
		// Fence the process: late responses or updates must not contaminate
		// the next turn. Flush buffered text and counters before stopping it.
		s.transportFailClaimed.Store(true)
		s.transportFailed = true
		s.alive.Store(false)
		s.closeStdin()
		for _, pending := range s.prompts {
			resolveACPPromptHandover(pending, handoverErr)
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
	s.idleActiveFlag.Store(false)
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

// cancelPendingPermissionsLocked removes pending permission requests whose
// events were dropped at the foreground handoff and builds cancel replies for
// the caller to enqueue outside stateMu. Leaving the agent waiting on one
// would stall the new turn even though its request can no longer reach the user.
func (s *agyACPSession) cancelPendingPermissionsLocked() []any {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	if len(s.permissions) == 0 {
		return nil
	}
	replies := make([]any, 0, len(s.permissions))
	for key, request := range s.permissions {
		if s.stdin != nil {
			replyID := append(json.RawMessage(nil), request.id...)
			replies = append(replies, map[string]any{
				"jsonrpc": "2.0", "id": replyID,
				"result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
			})
		}
		delete(s.permissions, key)
	}
	return replies
}

func (s *agyACPSession) hasPendingIdleWorkLocked() bool {
	return len(s.idleTools) > 0 || s.idleAnonymousTools > 0 || s.hasPendingOrInflightPermission()
}

func (s *agyACPSession) noteIdleActivityLocked() {
	s.idleActive = true
	s.idleActiveFlag.Store(true)
	s.stopIdleTimerLocked()
	delay := s.idleFlushDelayValue()
	if s.hasPendingIdleWorkLocked() {
		if s.timeout <= 0 {
			return
		}
		delay = s.timeout
	}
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
			s.transportFailClaimed.Store(true)
			s.transportFailed = true
			s.alive.Store(false)
			s.closeStdin()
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
		s.permMu.Lock()
		clear(s.permissions)
		s.permMu.Unlock()
	}
	s.emitACP(core.Event{
		Type: core.EventResult, Done: true,
		Metadata: map[string]any{"agy_usage_incomplete": true},
	})
	s.idleActive = false
	s.idleActiveFlag.Store(false)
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
	scanErr := scanner.Err()
	// Claim terminal EOF settlement before closing stdin so writeACPReplies
	// unblocked by closeStdin cannot race ahead with failACPTransport.
	eofClaimed := s.transportFailClaimed.CompareAndSwap(false, true)
	// Mark the session dead and close stdin as soon as stdout closes so new
	// prompts fail fast even if a child lingers after closing stdout.
	s.alive.Store(false)
	s.closeStdin()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var err error
	exited := false
	timer := time.NewTimer(agyACPReadEOFWaitGrace)
	select {
	case err = <-waitDone:
		exited = true
	case <-timer.C:
		err = scanErr
	case <-s.ctx.Done():
		err = s.ctx.Err()
	}
	timer.Stop()
	if !exited {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		waitErr := <-waitDone
		if err == nil {
			err = waitErr
		}
	}
	if err == nil {
		err = scanErr
	}
	if err == nil {
		err = io.EOF
	}
	s.finishACPRead(err, eofClaimed)
}

func (s *agyACPSession) readACPClaimed(slot *agyACPStandbySlot, lines <-chan []byte) {
	defer s.wg.Done()
	for line := range lines {
		s.dispatchACP(line)
	}
	// Claim terminal EOF settlement before closing stdin so writeACPReplies
	// unblocked by closeStdin cannot race ahead with failACPTransport.
	eofClaimed := s.transportFailClaimed.CompareAndSwap(false, true)
	s.alive.Store(false)
	s.closeStdin()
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
	s.finishACPRead(err, eofClaimed)
}

func (s *agyACPSession) finishACPRead(err error, eofClaimed bool) {
	handoverErr := fmt.Errorf("%w: %w", core.ErrMidTurnDeliveryUncertain, err)

	if eofClaimed {
		s.stateMu.Lock()
		s.alive.Store(false)
		for id, ch := range s.waiters {
			delete(s.waiters, id)
			ch <- agyACPReply{err: err}
		}
		for _, pending := range s.prompts {
			resolveACPPromptHandover(pending, handoverErr)
		}
		if (len(s.prompts) > 0 || s.turnTerminalPending) && !s.transportFailed && s.ctx.Err() == nil {
			s.transportFailed = true
			s.turnError = fmt.Errorf("antigravity ACP stream closed before turn completion: %w", err)
			s.usageIncomplete = true
			clear(s.prompts)
			s.finishACPTurn()
		} else {
			s.transportFailed = true
			if s.turnTimer != nil {
				s.turnTimer.Stop()
				s.turnTimer = nil
			}
			s.turnDeadline = time.Time{}
			clear(s.prompts)
			s.turnTerminalPending = false
			s.notifyPromptsDrainedLocked()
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
		s.cancel()
	}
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
	if s.ctx.Err() != nil {
		s.stateMu.Unlock()
		return
	}
	if message.Method != "" {
		var asyncReply any
		if message.Method == "session/update" && s.ready {
			s.updateACP(message.Params)
		}
		if message.Method == "session/request_permission" {
			asyncReply = s.permissionACP(message.ID, message.Params)
		}
		if message.Method != "session/request_permission" && len(message.ID) > 0 && string(message.ID) != "null" {
			replyID := append(json.RawMessage(nil), message.ID...)
			asyncReply = map[string]any{"jsonrpc": "2.0", "id": replyID, "error": map[string]any{"code": -32601, "message": "Method not supported"}}
		}
		s.stateMu.Unlock()
		if asyncReply != nil {
			s.enqueueAsyncReply(asyncReply)
		}
		return
	}
	defer s.stateMu.Unlock()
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
	}
}

func (s *agyACPSession) finishACPTurn() {
	s.turnTerminalPending = false
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	suppressed := s.suppressCancelledEmitSeq.Load() > 0 && s.suppressCancelledEmitSeq.Load() >= s.turnSequence
	if suppressed {
		s.thought.Reset()
		s.text.Reset()
	} else {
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
	}
	s.usage = agyACPTokenUsage{}
	s.turnError = nil
	s.usageIncomplete = false
	s.permMu.Lock()
	clear(s.permissions)
	s.permMu.Unlock()
	s.notifyPromptsDrainedLocked()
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
	// Context usage describes the session, even between prompt turns.
	if idle {
		switch u.Kind {
		case "agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update", "plan":
		case "usage_update":
		default:
			return
		}
	} else if s.suppressCancelledEmitSeq.Load() > 0 && s.suppressCancelledEmitSeq.Load() >= s.turnSequence && u.Kind != "usage_update" {
		return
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

func (s *agyACPSession) permissionACP(id json.RawMessage, params json.RawMessage) any {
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
	if json.Unmarshal(params, &request) != nil || request.SessionID != s.CurrentSessionID() ||
		(len(s.prompts) > 0 && s.suppressCancelledEmitSeq.Load() > 0 && s.suppressCancelledEmitSeq.Load() >= s.turnSequence) {
		replyID := append(json.RawMessage(nil), id...)
		return map[string]any{"jsonrpc": "2.0", "id": replyID, "result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}}
	}
	s.confirmSoleMidTurnHandoverLocked()
	s.flushACPThought()
	replyID := append(json.RawMessage(nil), id...)
	key := string(replyID)
	s.permMu.Lock()
	s.permissions[key] = agyACPPermission{id: replyID, options: request.Options}
	s.permMu.Unlock()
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
	return nil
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
	s.permMu.Lock()
	request, ok := s.permissions[id]
	if ok {
		delete(s.permissions, id)
		s.inflightPermissions++
	}
	s.permMu.Unlock()
	if !ok {
		return fmt.Errorf("antigravity ACP unknown permission %q", id)
	}
	releaseInflight := func() {
		s.permMu.Lock()
		s.inflightPermissions--
		s.permMu.Unlock()
	}
	if s.ctx.Err() != nil {
		releaseInflight()
		return s.ctx.Err()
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
	replyMsg := map[string]any{"jsonrpc": "2.0", "id": request.id, "result": map[string]any{"outcome": outcome}}
	var aborted atomic.Bool
	done := make(chan error, 1)
	go func() {
		writeErr := func() error {
			defer releaseInflight()
			return s.writeACPAbortable(replyMsg, &aborted)
		}()
		done <- writeErr
	}()
	timer := time.NewTimer(agyACPPermissionWriteTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			if s.ctx.Err() == nil {
				go s.failACPTransport(fmt.Errorf("antigravity ACP permission reply write failed: %w", err))
			}
			return err
		}
		if s.idleActiveFlag.Load() {
			refreshIdle := func() {
				if len(s.prompts) == 0 && s.idleActive && s.ctx.Err() == nil {
					s.noteIdleActivityLocked()
				}
				s.stateMu.Unlock()
			}
			if s.stateMu.TryLock() {
				refreshIdle()
			} else {
				go func() {
					s.stateMu.Lock()
					refreshIdle()
				}()
			}
		}
		return nil
	case <-s.ctx.Done():
		aborted.Store(true)
		s.closeStdin()
		return s.ctx.Err()
	case <-timer.C:
		aborted.Store(true)
		err := fmt.Errorf("antigravity ACP permission reply write timed out")
		s.closeStdin()
		go s.failACPTransport(err)
		return err
	}
}

func (s *agyACPSession) CancelTurn() error {
	// Fence mid-turn prompt writes immediately before acquiring any lock.
	if seq := s.activeTurnSeq.Load(); seq > 0 {
		s.markTurnCancelled(seq)
	}
	var aborted atomic.Bool
	done := make(chan error, 1)
	go func() {
		s.stateMu.Lock()
		if aborted.Load() || s.ctx.Err() != nil {
			s.stateMu.Unlock()
			if err := s.ctx.Err(); err != nil {
				done <- err
			} else {
				done <- context.Canceled
			}
			return
		}
		if s.turnSequence == 0 && len(s.prompts) > 0 {
			s.turnSequence = 1
			s.activeTurnSeq.Store(1)
		}
		if s.turnSequence > 0 {
			s.markTurnCancelled(s.turnSequence)
		}
		if len(s.prompts) > 0 {
			s.armACPTurnTimeout(agyACPCancelSettlementTimeout)
		}
		s.stateMu.Unlock()

		cancelMsg := map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": s.CurrentSessionID()}}
		done <- s.writeACPAbortable(cancelMsg, &aborted)
	}()
	timer := time.NewTimer(agyACPCancelWriteTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-s.ctx.Done():
		aborted.Store(true)
		s.closeStdin()
		return s.ctx.Err()
	case <-timer.C:
		aborted.Store(true)
		s.closeStdin()
		return fmt.Errorf("antigravity ACP cancel timed out")
	}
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
	s.transportFailClaimed.Store(true)
	s.alive.Store(false)
	if s.idleContextStop != nil {
		s.idleContextStop()
	}
	s.cancel()
	if s.procCancel != nil {
		s.procCancel()
	}
	s.closeStdin()
	handoverErr := fmt.Errorf("%w: %w", core.ErrMidTurnDeliveryUncertain, context.Canceled)
	s.stateMu.Lock()
	s.transportFailed = true
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.turnTerminalPending = false
	for _, pending := range s.prompts {
		resolveACPPromptHandover(pending, handoverErr)
	}
	clear(s.prompts)
	s.notifyPromptsDrainedLocked()
	s.cancelIdleWakeLocked()
	s.stateMu.Unlock()
	s.permMu.Lock()
	clear(s.permissions)
	s.permMu.Unlock()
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
