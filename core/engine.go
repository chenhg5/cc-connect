package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxPlatformMessageLen = 4000
const telegramBotCommandLimit = 100
const defaultMaxQueuedMessages = 5  // default cap for queued messages per session
const defaultMaxBackgroundTasks = 3 // default cap for concurrently running /bg tasks when enabled

// defaultPendingRestartTimeout is how long the post-restart notify
// dispatcher waits for the target platform to reach ready before
// dropping the notify with a warning. 10s covers the typical 2-3s
// Telegram connect window with margin and is short enough that a stuck
// platform does not block startup logging indefinitely.
const defaultPendingRestartTimeout = 10 * time.Second

// previewText truncates s to maxRunes runes for safe inclusion in debug logs.
// Truncation uses runes (not bytes) so multi-byte characters render cleanly.
// Newlines are replaced with literal "\n" to keep each log entry on one line.
func previewText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	truncated := false
	if len(r) > maxRunes {
		r = r[:maxRunes]
		truncated = true
	}
	out := strings.ReplaceAll(string(r), "\n", "\\n")
	if truncated {
		out += "...(truncated)"
	}
	return out
}

const (
	defaultThinkingMaxLen = 300
	defaultToolMaxLen     = 500
	defaultHistoryMaxLen  = 1000
)

// Slow-operation thresholds. Operations exceeding these durations produce a
// slog.Warn so operators can quickly pinpoint bottlenecks.
const (
	slowPlatformSend    = 2 * time.Second  // platform Reply / Send
	slowAgentStart      = 5 * time.Second  // agent.StartSession
	slowAgentClose      = 3 * time.Second  // agentSession.Close
	slowAgentSend       = 2 * time.Second  // agentSession.Send
	slowAgentFirstEvent = 15 * time.Second // time from send to first agent event
)

// platformSendTimeout bounds how long a single platform Send/Reply may take
// before the engine gives up. This prevents an unresponsive platform API from
// blocking the agent event loop (backpressure through the events channel into
// readLoop and eventually into the agent process itself). 15 s allows for one
// resolveMentions cache-miss (≤10 s internally) plus the actual HTTP reply
// with retries. It is a var so tests can drive the deadline quickly.
var platformSendTimeout = 15 * time.Second

// closeTimeout bounds a single agent session teardown. It must cover the
// agent's own graceful shutdown sequence: stdin close → Stop hooks
// (claude-mem summary etc.) → SIGTERM → SIGKILL (with retries). Claude Code's
// Stop hooks can take up to 120s (claude-mem uses a sonnet summarizer), so the
// 150s budget covers the 120s graceful phase + 5s SIGTERM + ~16s of bounded
// SIGKILL retries/confirmation + buffer. The wait ends early if the process
// exits sooner — this is the ceiling, not the typical duration.
var closeTimeout = 150 * time.Second

// defaultModelListFetchTimeout bounds model list retrieval from agents that
// do not declare a longer timeout through ModelListTimeoutProvider.
const defaultModelListFetchTimeout = 3 * time.Second

func modelListTimeoutFor(agent Agent, fallback time.Duration) time.Duration {
	if p, ok := agent.(ModelListTimeoutProvider); ok {
		if d := p.ModelListTimeout(); d > 0 {
			return d
		}
	}
	return fallback
}

// turnDrainTimeout bounds Engine.Stop's wait for in-flight turn goroutines.
// A turn observes context cancellation in milliseconds; the bound exists only
// so a wedged platform or agent call cannot hang daemon shutdown forever.
// File safety does not depend on this deadline: SessionManager.Close is the
// final persistence barrier, so even a turn that outlives the wait cannot
// write the session store after Stop returns.
const turnDrainTimeout = 10 * time.Second

const (
	replyFooterUsageTimeout  = 1500 * time.Millisecond
	replyFooterUsageCacheTTL = 30 * time.Second
)

const (
	messageRecallCheckTimeout  = 2 * time.Second
	messageRecallPollInterval  = 2 * time.Second
	messageRecallProbeCooldown = time.Minute
	recalledStopLockWait       = 2 * time.Second
)

// VersionInfo is set by main at startup so that /version works.
var VersionInfo string

// CurrentVersion is the semver tag (e.g. "v1.2.0-beta.1"), set by main.
var CurrentVersion string

// ErrAttachmentSendDisabled indicates that side-channel image/file delivery is disabled by config.
var ErrAttachmentSendDisabled = errors.New("attachment send is disabled by config")

// RestartRequest carries info needed to send a post-restart notification.
type RestartRequest struct {
	SessionKey string `json:"session_key"`
	Platform   string `json:"platform"`
}

type replyFooterUsageCache struct {
	text      string
	fetchedAt time.Time
}

// SaveRestartNotify persists restart info so the new process can send
// a "restart successful" message after startup.
func SaveRestartNotify(dataDir string, req RestartRequest) error {
	dir := filepath.Join(dataDir, "run")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Warn("SaveRestartNotify: mkdir failed", "dir", dir, "error", err)
	}
	data, _ := json.Marshal(req)
	return os.WriteFile(filepath.Join(dir, "restart_notify"), data, 0o644)
}

// ConsumeRestartNotify reads and deletes the restart notification file.
// Returns nil if no notification is pending.
func ConsumeRestartNotify(dataDir string) *RestartRequest {
	p := filepath.Join(dataDir, "run", "restart_notify")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	os.Remove(p)
	var req RestartRequest
	if json.Unmarshal(data, &req) != nil {
		return nil
	}
	return &req
}

// SendRestartNotification sends a "restart successful" message to the
// platform/session that initiated the restart. For async-recoverable
// platforms that may not be ready yet at startup, the call is queued
// and dispatched on the first OnPlatformReady for the matching platform
// (see issue #1383).
func (e *Engine) SendRestartNotification(platformName, sessionKey string) {
	req := &RestartRequest{Platform: platformName, SessionKey: sessionKey}
	e.SetPendingRestartNotify(req)
}

// SetPendingRestartNotify queues a restart notification for dispatch
// when the target platform becomes ready. Replaces any previously queued
// notify. If the target platform is already ready, the notify is
// dispatched on a background goroutine with retry on send failure.
func (e *Engine) SetPendingRestartNotify(req *RestartRequest) {
	if req == nil {
		return
	}
	e.pendingRestartMu.Lock()
	e.pendingRestartNotify = req
	e.pendingRestartFiredCh = make(chan struct{})
	firedCh := e.pendingRestartFiredCh
	e.pendingRestartMu.Unlock()

	// If the target platform is already ready, fire the dispatch on a
	// goroutine so the caller (main startup) is not blocked. If not yet
	// ready, OnPlatformReady will pick it up. A safety goroutine drops
	// the notify after a timeout if the platform never reaches ready.
	go e.runPendingRestartNotify(req, firedCh)
}

// ConsumePendingRestartNotify returns the currently queued notify (if any)
// and clears it. Used by tests.
func (e *Engine) ConsumePendingRestartNotify() *RestartRequest {
	e.pendingRestartMu.Lock()
	defer e.pendingRestartMu.Unlock()
	req := e.pendingRestartNotify
	e.pendingRestartNotify = nil
	return req
}

// SetPendingRestartTimeout overrides the safety timeout used by
// runPendingRestartNotify. Production code uses defaultPendingRestartTimeout
// (10s); tests use this to exercise the timeout path quickly.
func (e *Engine) SetPendingRestartTimeout(d time.Duration) {
	e.pendingRestartTimeout = d
}

// runPendingRestartNotify dispatches the notify for a platform that is
// already ready, with bounded retry on transient send failure. The fired
// channel is closed when the notify is fully resolved (success, exhausted
// retries, or platform dropped from engine). This is called from
// SetPendingRestartNotify on a background goroutine and from
// onPlatformReady (also on a goroutine).
func (e *Engine) runPendingRestartNotify(req *RestartRequest, firedCh chan struct{}) {
	defer close(firedCh)

	// Recover from any panic inside dispatch (ReconstructReplyCtx / Send) so a
	// platform-side panic cannot take down the whole cc-connect process.
	// See #1686 P1-A. Without this defer, a panic in the restart-notify
	// goroutine kills the daemon because no higher-level recover exists.
	defer func() {
		if r := recover(); r != nil {
			const maxStackBytes = 8192
			stack := make([]byte, maxStackBytes)
			n := runtime.Stack(stack, false)
			slog.Error("restart notify panic",
				"platform", req.Platform,
				"session", req.SessionKey,
				"panic", r,
				"stack", string(stack[:n]))
		}
	}()

	// Wait briefly for the platform to reach ready if it's not already.
	// Upper bound: matches the typical Telegram 2-3 s connect window
	// with margin (see defaultPendingRestartTimeout), and short enough
	// that a stuck platform does not block startup logging forever.
	timeout := e.pendingRestartTimeout
	if timeout <= 0 {
		timeout = defaultPendingRestartTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		e.pendingRestartMu.Lock()
		stillQueued := e.pendingRestartNotify == req
		e.pendingRestartMu.Unlock()
		if !stillQueued {
			return
		}
		if e.lookupReadyPlatform(req.Platform) != nil {
			break
		}
		if time.Now().After(deadline) {
			slog.Warn("restart notify: target platform did not reach ready in time, dropping",
				"platform", req.Platform, "session", req.SessionKey, "timeout", timeout)
			e.clearPendingRestart(req)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}

	if err := e.dispatchRestartNotify(req); err != nil {
		slog.Warn("restart notify: dispatch failed after retries",
			"platform", req.Platform, "session", req.SessionKey, "error", err)
	}
	e.clearPendingRestart(req)
}

// lookupReadyPlatform returns the platform with the given name if it has
// reached ready state, otherwise nil.
func (e *Engine) lookupReadyPlatform(platformName string) Platform {
	e.platformLifecycleMu.Lock()
	defer e.platformLifecycleMu.Unlock()
	for p, ready := range e.platformReady {
		if ready && p.Name() == platformName {
			return p
		}
	}
	return nil
}

// clearPendingRestart removes the queued notify if it is still the same
// request (avoids clearing a newer notify that replaced this one).
func (e *Engine) clearPendingRestart(req *RestartRequest) {
	e.pendingRestartMu.Lock()
	if e.pendingRestartNotify == req {
		e.pendingRestartNotify = nil
	}
	e.pendingRestartMu.Unlock()
}

// dispatchRestartNotify sends the notify to the target platform with up
// to 3 attempts (initial + 2 retries) on transient failure. The
// platform must already be ready when this is called.
func (e *Engine) dispatchRestartNotify(req *RestartRequest) error {
	p := e.lookupReadyPlatform(req.Platform)
	if p == nil {
		return fmt.Errorf("platform %q not ready", req.Platform)
	}
	rc, ok := p.(ReplyContextReconstructor)
	if !ok {
		return fmt.Errorf("platform %q does not support ReconstructReplyCtx", req.Platform)
	}
	rctx, err := rc.ReconstructReplyCtx(req.SessionKey)
	if err != nil {
		return fmt.Errorf("reconstruct reply ctx: %w", err)
	}
	text := e.i18n.T(MsgRestartSuccess)
	if CurrentVersion != "" {
		text += fmt.Sprintf(" (%s)", CurrentVersion)
	}

	backoffs := []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond}
	var lastErr error
	for attempt, wait := range backoffs {
		if wait > 0 {
			time.Sleep(wait)
		}
		if err := e.waitOutgoing(p); err != nil {
			lastErr = fmt.Errorf("wait outgoing: %w", err)
			slog.Warn("restart notify: wait outgoing failed",
				"platform", req.Platform, "attempt", attempt+1, "error", err)
			continue
		}
		sendCtx, cancel := e.platformCallContext()
		err := p.Send(sendCtx, rctx, text)
		ctxErr := sendCtx.Err()
		cancel()
		if err != nil {
			lastErr = err
			if ctxErr != nil {
				// The platform may still have delivered the notification, so a
				// retry would duplicate it. Report and stop.
				logPlatformSendError("send", p, ctxErr, err, len(text))
				return err
			}
			slog.Warn("restart notify: send failed, will retry",
				"platform", req.Platform, "session", req.SessionKey,
				"attempt", attempt+1, "max_attempts", len(backoffs), "error", err)
			continue
		}
		if attempt > 0 {
			slog.Info("restart notify: send succeeded after retry",
				"platform", req.Platform, "session", req.SessionKey, "attempt", attempt+1)
		}
		return nil
	}
	return lastErr
}

// RestartCh is signaled when /restart is invoked. main listens on it
// to perform a graceful shutdown followed by syscall.Exec.
var RestartCh = make(chan RestartRequest, 1)

// DisplayCfg controls how intermediate messages are surfaced.
// A value of -1 means "use default", 0 means "no truncation".
type DisplayCfg struct {
	Mode             string // "full" (default), "compact", or "quiet" — thinking/tool visibility
	CardMode         string // "legacy" (default) or "rich" (Card 2.0 Feishu)
	ThinkingMessages bool
	ThinkingMaxLen   int // max runes for thinking preview; 0 = no truncation
	ToolMaxLen       int // max runes for tool use preview; 0 = no truncation
	ToolMessages     bool
	HistoryMaxLen    *int   // max runes for /history entries; nil = default, 0 = no truncation
	HideAgentFooter  bool   // strip model/token footer lines emitted as agent text
	Narration        string // "message" (default) or "progress"; see narrationInProgress
}

// InstantReplyCfg controls the immediate confirmation reply sent when a message
// is received, before the agent starts processing.
type InstantReplyCfg struct {
	Enabled bool
	Content string // custom reply text; empty = use i18n MsgStarting default
}

// RateLimitCfg controls per-session message rate limiting.
type RateLimitCfg struct {
	MaxMessages int           // max messages per window; 0 = disabled
	Window      time.Duration // sliding window size
}

// Engine routes messages between platforms and the agent for a single project.
type Engine struct {
	permissionReview      atomic.Pointer[permissionReviewPolicy]
	modelMu               sync.Mutex // serializes runtime model/effort updates within this worker
	runtimeConfigGen      atomic.Uint64
	name                  string
	agent                 Agent
	platformsMu           sync.RWMutex
	platforms             []Platform
	sessions              *SessionManager
	ctx                   context.Context
	cancel                context.CancelFunc
	i18n                  *I18n
	speech                SpeechCfg
	tts                   *TTSCfg
	display               DisplayCfg
	injectSender          bool
	sentAtCfg             atomic.Pointer[sentAtConfig]
	attachmentSendEnabled bool
	startedAt             time.Time

	providerSaveFunc        func(providerName string) error
	providerAddSaveFunc     func(p ProviderConfig) error
	providerRemoveSaveFunc  func(name string) error
	providerModelSaveFunc   func(providerName, model string) error
	providerRefsSaveFunc    func(refs []string) error
	listGlobalProvidersFunc func(agentType string) ([]ProviderConfig, error)
	modelSaveFunc           func(model string) error

	ttsSaveFunc func(mode string) error

	commandSaveAddFunc func(name, description, prompt, exec, workDir string) error
	commandSaveDelFunc func(name string) error

	displaySaveFunc  func(mode *string, thinkingMessages *bool, thinkingMaxLen, toolMaxLen *int, toolMessages *bool) error
	configReloadFunc func() (*ConfigReloadResult, error)

	hooks              *HookManager
	cronScheduler      *CronScheduler
	timerScheduler     *TimerScheduler
	heartbeatScheduler *HeartbeatScheduler

	// stopHookEvent is the hook event emitted when /stop ends an agent turn.
	// Defaults to HookEventSessionEnded (the historical behavior); set it to
	// HookEventTurnCancelled to receive the more specific event instead.
	// See SetStopHookEvent.
	stopHookEvent atomic.Value // HookEventType

	commands *CommandRegistry
	skills   *SkillRegistry
	aliases  map[string]string // trigger → command (e.g. "帮助" → "/help")
	aliasMu  sync.RWMutex

	aliasSaveAddFunc func(name, command string) error
	aliasSaveDelFunc func(name string) error

	bannedWords []string
	bannedMu    sync.RWMutex

	disabledCmds map[string]bool
	adminFrom    string           // comma-separated user IDs for privileged commands; "*" = all allowed users; "" = deny
	userRoles    *UserRoleManager // nil = legacy mode (no per-user policies)
	userRolesMu  sync.RWMutex     // protects userRoles, disabledCmds, and adminFrom

	rateLimiter         *RateLimiter
	outgoingRL          *OutgoingRateLimiter
	dedupMu             sync.RWMutex
	dedup               *MessageDedup
	replayEnabled       bool
	streamPreview       StreamPreviewCfg
	instantReply        InstantReplyCfg
	references          ReferenceRenderCfg
	relayManager        *RelayManager
	eventIdleTimeout    time.Duration
	staleLockBreakAfter time.Duration // busy-lock stale-break threshold; 0 disables
	maxTurnTime         time.Duration // absolute wall-clock cap per turn (0 = disabled)
	// agentSessionIdleTimeoutNanos 在单轮正常结束后关闭空闲的 live agent 进程，
	// 同时保留已保存的 session ID，便于下次继续恢复。
	agentSessionIdleTimeoutNanos atomic.Int64
	agentSessionIdleSeq          atomic.Uint64
	maxQueuedMessages            int
	backgroundLimit              atomic.Int64
	backgroundRejections         atomic.Uint64
	dirHistory                   *DirHistory
	baseWorkDir                  string
	projectState                 *ProjectStateStore

	// Cross-crash ownership ledger & transient scope coordinator (opt-in).
	coordMu                 sync.Mutex
	processIsolationEnabled bool
	coord                   *runtimeCoord
	coordUnreg              func()

	// Auto-compress settings
	autoCompressEnabled        bool
	autoCompressMaxTokens      int
	autoCompressMinGap         time.Duration
	autoCompressOverheadTokens int
	historyBootstrapMu         sync.RWMutex
	historyBootstrapEnabled    bool
	historyBootstrapMaxEntries int
	historyBootstrapMaxTokens  int
	// autoCompressAllowHeuristic permits a trigger decision built from the
	// text-length heuristic (1 token / 4 runes of cc-connect's own history) on a
	// turn where an agent that CAN report exact usage has not reported it yet.
	// The heuristic ignores tool_use/tool_result blocks and only approximates
	// system-prompt+tools overhead, so it can be several times off in
	// either direction — measured at 574,797 while the same session never
	// exceeded 229,783 real tokens.
	//
	// Default false: such a turn makes no decision at all, leaving
	// lastAutoCompressAt untouched so the NEXT turn — which does carry the exact
	// number — decides on real data. Agents with no ContextUsageReporter are
	// unaffected and always use the heuristic; see the gate in
	// processInteractiveEvents.
	autoCompressAllowHeuristic bool
	resetOnIdle                time.Duration
	// autoNameSessions names new sessions after the chat/sender identity of
	// their first message (config: auto_name_sessions). It is atomic because a
	// config reload sets it while sessions read it in processMessage.
	autoNameSessions atomic.Bool
	busyMessageSteer atomic.Bool

	// modelScopeSession reports whether /model switch pins the model to the
	// current session only (model_scope = "session"). When false (the
	// default, ModelScopeGlobal) it switches the shared agent model for the
	// current and future sessions. Atomic because config reload writes it
	// while message goroutines read it.
	modelScopeSession atomic.Bool

	// runModelSwitchAsync starts the asynchronous half of a card-driven model
	// switch. Nil means a plain goroutine; tests replace it to run that half
	// at a chosen moment.
	runModelSwitchAsync func(run func())

	// Reply footer composition flags. The footer renders up to two lines:
	//   line 1 — model · [effort ·] out/in/cw/cr · ctx%   (gated by showContextIndicator)
	//   line 2 — workspace directory                       (gated by showWorkdirIndicator)
	// replyFooterEnabled is the master toggle: when false, no footer is emitted
	// regardless of the per-line flags.
	showContextIndicator bool
	showWorkdirIndicator bool
	replyFooterEnabled   bool

	// When true, /list etc. only show sessions tracked by cc-connect,
	// hiding sessions created by direct CLI usage in the same work_dir.
	// Default false = show all sessions.
	filterExternalSessions bool

	// Shell configuration for /shell, cron exec, hooks, webhook exec
	shell        string // shell binary path (e.g. "sh", "/bin/zsh")
	shellFlag    string // shell flag (e.g. "-c", "-Command", "/C")
	shellProfile string // prepended to every command (e.g. "source ~/.zshrc;")

	// Multi-workspace mode
	multiWorkspace               bool
	baseDir                      string
	skipGit                      bool
	workspaceInitAllowLocalPaths bool
	workspaceBindings            *WorkspaceBindingManager
	workspacePool                *workspacePool
	initFlows                    map[string]*workspaceInitFlow // workspace channel key → init state
	initFlowsMu                  sync.Mutex
	sendWorkDirMu                sync.RWMutex
	sendWorkDirs                 map[string]string // sessionKey → work_dir assigned by send --cwd

	// Terminal observation (--observe)
	observeEnabled    bool
	observeProjectDir string // ~/.claude/projects/{projectKey}
	observeSessionKey string // e.g. "slack:C123:U456" — target for forwarding
	observeCancel     context.CancelFunc

	// Short-lived cache of the agent's native session listing, used by the
	// management API to resolve display names without a scan per request.
	mgmtAgentSessionsMu   sync.Mutex
	mgmtAgentSessions     []AgentSessionInfo
	mgmtAgentSessionsAt   time.Time
	mgmtAgentSessionsScan *mgmtAgentSessionsScan // in-flight listing, nil when idle

	// Interactive agent session management
	interactiveMu     sync.Mutex
	interactiveStates map[string]*interactiveState // key = sessionKey
	relayStoppedMu    sync.Mutex
	relayStopped      map[string]bool
	taskStatuses      *TaskStatusStore
	replayClaims      *replayStore
	admissions        *inboundAdmissions // opt-in; nil keeps the existing inbound path
	timerRuns         sync.Map           // timer job ID → interactive key of the running agent turn

	// Turn lifecycle tracking. Every goroutine (or external caller) that can
	// still process a turn registers through beginTurn before touching state;
	// Stop closes admission under turnMu, then waits for this group before it
	// tears sessions down. Keep Add and the turnClosing check under the same
	// mutex so a turn can never be added after Stop has started waiting.
	turnMu      sync.Mutex
	turnWG      sync.WaitGroup
	turnClosing bool

	// Teardown tracking. A session's state is removed from interactiveStates
	// as soon as /stop is issued, but its OS process can live on for up to
	// closeTimeout while it drains stdin and runs Stop hooks. Without the two
	// maps below, a message arriving in that window spawns a second process
	// that resumes the *same* agent session ID — two live agents then share
	// one conversation lineage, each acting on it independently.
	closingMu          sync.Mutex
	closingSessions    map[string]chan struct{}       // sessionKey → closed when teardown finishes
	closingSessionRefs map[string]int                 // overlapping and nested teardowns for each key
	unsafeResume       map[string]map[string]struct{} // sessionKey → agent session IDs that must start fresh, not resume

	platformLifecycleMu sync.Mutex
	platformReady       map[Platform]bool
	platformStarted     bool
	stopping            bool
	replyFooterMu       sync.Mutex
	replyFooterUsage    replyFooterUsageCache

	// pendingRestartNotify is queued at startup if a /restart was consumed
	// from the run/restart_notify file. It is dispatched on the first
	// OnPlatformReady for the matching platform name, so async platforms
	// (Telegram, Weixin, Matrix, Discord) have a chance to actually connect
	// before the post-restart message is sent. See issue #1383.
	pendingRestartMu      sync.Mutex
	pendingRestartNotify  *RestartRequest
	pendingRestartFiredCh chan struct{} // closed when the notify is dispatched (success or exhausted)

	// pendingRestartTimeout is how long the dispatcher waits for the
	// target platform to reach ready before dropping the notify with a
	// warning. Default 10s; tests may override.
	pendingRestartTimeout time.Duration

	// /web command callbacks
	webSetupFunc  func() (port int, token string, needRestart bool, err error)
	webStatusFunc func() (url string)

	// Data directory for socket path injection
	dataDir string

	// unsolicitedStopTimeoutOverride lets deterministic tests shorten
	// unsolicitedReaderStopTimeout without modifying package-level globals.
	unsolicitedStopTimeoutOverride time.Duration
}

func (e *Engine) unsolicitedStopTimeout() time.Duration {
	if e != nil && e.unsolicitedStopTimeoutOverride > 0 {
		return e.unsolicitedStopTimeoutOverride
	}
	return unsolicitedReaderStopTimeout
}

// DefaultAutoCompressOverheadTokens preserves the historical text-only
// estimate until an operator opts into a fixed prompt/tool allowance.
const DefaultAutoCompressOverheadTokens = 0

// workspaceInitFlow tracks a channel that is being onboarded to a workspace.
type workspaceInitFlow struct {
	state       string // "awaiting_url", "awaiting_confirm"
	repoURL     string
	cloneTo     string
	channelName string
}

// queuedMessage holds a message that arrived while the session was busy.
// The message is NOT sent to agent stdin at queue time; the event loop
// sends it after the current turn completes to avoid mid-turn interference.
type queuedMessage struct {
	receiptSent             <-chan struct{}
	steerWhenReady          bool
	accepted                <-chan struct{}
	alreadySent             bool // ACK confirmed a new run; consume its events without replay.
	messageID               string
	platform                Platform
	replyCtx                any
	content                 string
	images                  []ImageAttachment
	files                   []FileAttachment
	fromVoice               bool
	committedVoice          bool // Core claimed the original delivery before STT
	committedVoiceReceipt   *InboundCommittedReceipt
	committedInboundReceipt *InboundCommittedReceipt
	silentEmpty             bool
	userID                  string
	userName                string // sender's display name for sender injection
	msgPlatform             string // platform name for sender injection
	msgSessionKey           string // session key for extracting chat ID
	channelKey              string // platform-provided channel identifier (preferred over sessionKey extraction)
	userMessageTimeMs       int64  // Feishu create_time ms (optional); see Message.UserMessageTimeMs
	sentAtMs                int64  // display-only send time for the sender header; see Message.SentAtMs
}

// typingStopHandle makes a platform typing indicator's stop function
// idempotent. Platform stop funcs close a channel and panic on a second call,
// while /bg may stop typing concurrently with the turn's own cleanup.
type typingStopHandle struct {
	once sync.Once
	stop func()
}

func (h *typingStopHandle) Stop() {
	if h == nil || h.stop == nil {
		return
	}
	h.once.Do(h.stop)
}

// interactiveState tracks a running interactive agent session and its permission state.
type contextTurnSender interface {
	SendWithContext(ctx context.Context, prompt string, messageID string, images []ImageAttachment, files []FileAttachment) error
}

type interactiveState struct {
	goalMu                 sync.Mutex // serializes explicit native-goal commands
	goalSessionStore       *SessionManager
	agentSession           AgentSession
	steerInputTimeMs       int64
	steerDispatcherRunning bool
	steerPending           chan struct{} // closed by the input sender after resolving its reservation
	steerStarting          bool
	steerHandoff           bool // startup or reader handoff forbids even explicit supplements
	steerAdmissionClosed   bool // terminal delivery / queue handoff owns the stream
	steerUncertain         bool // unknown delivery: only reset/stop may admit further input

	// harnessIDs records the agent session IDs the engine saved for this
	// state's harness (see noteAgentSessionID).
	harnessIDs   harnessIDs
	startErr     error
	resumeChoice *resumeChoice
	// busySession is the core.Session whose busy lock guards the in-flight
	// turn. Set by getOrCreateInteractiveStateWith so /stop can release the
	// lock after tearing the turn down (#1830).
	busySession              *Session
	platform                 Platform
	replyCtx                 any
	currentMessageID         string
	currentActorID           string
	currentTaskSessionKey    string
	lastRecallProbeMessageID string
	lastRecallProbeAt        time.Time
	recallProbeInFlight      bool
	workspaceDir             string
	agent                    Agent
	mu                       sync.Mutex
	asyncMidTurnMu           sync.Mutex // serializes async mid-turn replies with /stop and teardown (outside interactiveMu/state.mu)
	stopCh                   chan struct{}
	stopped                  bool
	cancelingTurns           int                // >0 while graceful /stop is clearing queue, running CancelTurn, and unlocking session
	turnCancelled            bool               // set when a graceful ACP CancelTurn aborted the live turn
	cancelGen                uint64             // incremented under mu on every stop/cancel so stale async /ps replies are suppressed
	fgEventsCancel           context.CancelFunc // cancels the active processInteractiveEvents loop on graceful /stop
	fgEventsDone             chan struct{}      // closed when the active processInteractiveEvents loop exits
	fgEventsLockGen          uint64             // session busy lockGen of the active processInteractiveEvents loop
	fgEventsSession          *Session           // session whose busy lock owned the active processInteractiveEvents loop
	fgTurnCtx                context.Context    // cancelled alongside fgTurnCancel when this turn is stopped or retired
	fgTurnCancel             context.CancelFunc // cancels active foreground turn barrier
	fgTurnDone               chan struct{}      // closed when the active foreground turn barrier exits
	fgTurnLockGen            uint64             // session busy lockGen of the active foreground turn barrier
	fgTurnSession            *Session           // session whose busy lock owned the active foreground turn barrier
	turnSendCancel           context.CancelFunc // cancels pre-send/in-flight turn dispatch on /stop
	pending                  *pendingPermission
	pendingUserInput         *pendingUserInput
	pendingMessages          []queuedMessage  // messages queued while session was busy
	committedVoiceSlots      map[string]int64 // claimed voices still transcribing
	queuedDispatch           *queuedMessage   // popped but not yet handed to AgentSession.Send
	asyncDispatchQueue       []func()         // ordered off-thread StartMidTurn dispatches
	asyncDispatchRunning     bool
	midTurnSeq               uint64             // monotonic turn scope ID; bumped on every turn begin/end/cancel
	midTurnLockGen           uint64             // session busy lockGen bound to midTurnCtx
	midTurnCtx               context.Context    // cancelled immediately when the bound turn ends or is stopped
	midTurnCancel            context.CancelFunc // cancels midTurnCtx
	restartQueuedOnExit      bool               // recover queued turns when the agent process dies
	approveAll               bool               // when true, auto-approve all permission requests for this session
	fromVoice                bool               // true if current turn originated from voice transcription
	deliveryLabel            string             // label for this automated turn's final reply

	// /bg lane context. laneKey/baseSessionKey are set once per turn from the
	// SessionManager lane bucket; background is toggled by /bg and /fg while the
	// turn goroutine keeps running (guarded by mu).
	laneKey         string
	laneID          int
	baseSessionKey  string
	background      atomic.Bool
	currentQuestion string
	// completionDelivered suppresses the second delivery of an EventError +
	// terminal EventResult pair for the same turn. stoppedByUser makes
	// /bg stop authoritative: the cancelled turn must not deliver again or
	// overwrite the persisted Stopped status.
	completionDelivered    bool
	stoppedByUser          bool
	typingStop             *typingStopHandle // nil when no indicator is running
	sideText               string
	silentEmpty            bool // suppress fallback reply for an empty synthetic turn
	deleteMode             *deleteModeState
	modelSwitch            *modelSwitchState
	pendingProviderAdd     *pendingProviderAddState
	lastAutoCompressAt     time.Time
	lastAutoCompressTokens int

	// sessionModel is the per-session model override the live agent session
	// was started with (model_scope = "session"); empty means the agent
	// default. Used to recycle the process when the session's model changes.
	sessionModel string
	// sessionEffort is the per-session reasoning effort the live agent
	// session was started with (model_scope = "session"); empty means the
	// agent default. Used to recycle the process when it changes.
	sessionEffort string

	// Unsolicited event reader: a background goroutine that consumes agent
	// events between user-initiated turns (e.g. background task completions).
	// Cancel unsolicitedCancel to stop the reader; wait on unsolicitedDone
	// to confirm it has exited before starting a new foreground turn.
	unsolicitedCancel            context.CancelFunc // nil when no reader is running
	unsolicitedDone              chan struct{}      // closed when the reader goroutine exits
	unsolicitedTimedOutDone      chan struct{}      // reader that did not stop within the bounded wait
	unsolicitedRecoveryScheduled bool
	unsolicitedTurnActive        bool // work between user turns does not hold Session.busy
	// unsolicitedFlushDone is closed once any partial-turn text flushed by
	// the exiting reader has been handed to the platform (or immediately on
	// exit when there was nothing to flush). stopUnsolicitedReader waits on
	// it, within the same bounded timeout, so a flushed reply is delivered
	// before the next foreground turn's reply.
	unsolicitedFlushDone chan struct{}

	// agentSessionIdleCancel 取消当前会话的 idle 关闭计时器。
	agentSessionIdleCancel context.CancelFunc
	agentSessionIdleToken  uint64

	// eventsNeedResync is true when buffered events should be drained before
	// the next turn (e.g. after an abnormal exit). Defaults to true (safe);
	// cleared after EventResult or a turn error on a still-live session.
	eventsNeedResync bool

	// lastCompletedUserMessageTimeMs is the max platform user-message create time
	// (ms) for which an agent turn has finished with EventResult.
	lastCompletedUserMessageTimeMs int64
	// currentTurnUserMessageTimeMs is the UserMessageTimeMs for the in-flight
	// foreground turn (including a queued turn after EventResult).
	currentTurnUserMessageTimeMs int64
	goalContinuations            int

	// restartAfterTurn is set by /model (and by session-scoped /reasoning)
	// when it arrives while a turn is in flight: instead of killing the
	// running agent process (and losing its reply), drainPendingMessages
	// restarts the session once the session goes idle so the next turn picks
	// up the new model or reasoning effort.
	restartAfterTurn bool

	// Runtime model/effort active when this state's agentSession was started;
	// checked on reuse so POST /model recycles warm idle sessions cleanly.
	hasRuntimeConfig bool
	spawnedModel     string
	spawnedEffort    string
	spawnedConfigGen uint64
}

// currentQuestionSnapshot returns the user prompt that started the in-flight
// turn (or the queued turn now being processed).
func (s *interactiveState) currentQuestionSnapshot() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentQuestion
}

// userStopped reports whether /bg stop already ended this lane's turn.
func (s *interactiveState) userStopped() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stoppedByUser
}

// laneIDSnapshot returns the lane id used in background labels.
func (s *interactiveState) laneIDSnapshot() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.laneID
}

// laneKeySnapshot returns the SessionManager bucket for this lane.
func (s *interactiveState) laneKeySnapshot() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.laneKey
}

// backgroundState reports whether /bg moved this lane to the background.
func (s *interactiveState) backgroundState() bool {
	if s == nil {
		return false
	}
	return s.background.Load()
}

// wrapTypingStop stores the current typing indicator's stop function on the
// state and returns an idempotent version for the event loop to call.
func (s *interactiveState) wrapTypingStop(stop func()) func() {
	if s == nil || stop == nil {
		return stop
	}
	handle := &typingStopHandle{stop: stop}
	s.mu.Lock()
	previous := s.typingStop
	s.typingStop = handle
	s.mu.Unlock()
	if previous != nil {
		previous.Stop()
	}
	return handle.Stop
}

// stopTypingIndicator stops the lane's current typing indicator exactly once.
// /bg calls it when muting a lane mid-turn; the event loop's own stop calls
// the same once-guarded handle.
func (s *interactiveState) stopTypingIndicator() {
	if s == nil {
		return
	}
	s.mu.Lock()
	handle := s.typingStop
	s.typingStop = nil
	s.mu.Unlock()
	handle.Stop()
}

// setBackgroundState toggles quiet output for a lane. laneID only changes when
// entering the background (it labels the completion message).
func (s *interactiveState) setBackgroundState(background bool, laneID int) {
	if s == nil {
		return
	}
	s.background.Store(background)
	if background && laneID > 0 {
		s.mu.Lock()
		s.laneID = laneID
		s.mu.Unlock()
	}
}

// latestUserMessageWatermarkLocked returns the highest UserMessageTimeMs among
// completed turns, the in-flight turn, and queued messages for this session.
// state.mu must be held by the caller.
func latestUserMessageWatermarkLocked(state *interactiveState) int64 {
	if state == nil {
		return 0
	}
	wm := state.lastCompletedUserMessageTimeMs
	if state.currentTurnUserMessageTimeMs > wm {
		wm = state.currentTurnUserMessageTimeMs
	}
	for _, q := range state.pendingMessages {
		if q.userMessageTimeMs > wm {
			wm = q.userMessageTimeMs
		}
	}
	for _, ms := range state.committedVoiceSlots {
		if ms > wm {
			wm = ms
		}
	}
	if state.steerInputTimeMs > wm {
		wm = state.steerInputTimeMs
	}
	return wm
}

type userMessageWatermarkSnapshot struct {
	maxMs            int64
	completedMs      int64
	inFlightMs       int64
	queuedMaxMs      int64
	committedVoiceMs int64
}

// userMessageWatermarkSnapshotLocked captures the per-source watermark values.
// state.mu must be held by the caller.
func userMessageWatermarkSnapshotLocked(state *interactiveState) userMessageWatermarkSnapshot {
	if state == nil {
		return userMessageWatermarkSnapshot{}
	}
	snap := userMessageWatermarkSnapshot{
		completedMs: state.lastCompletedUserMessageTimeMs,
		inFlightMs:  state.currentTurnUserMessageTimeMs,
	}
	for _, q := range state.pendingMessages {
		if q.userMessageTimeMs > snap.queuedMaxMs {
			snap.queuedMaxMs = q.userMessageTimeMs
		}
	}
	for _, ms := range state.committedVoiceSlots {
		if ms > snap.committedVoiceMs {
			snap.committedVoiceMs = ms
		}
	}
	snap.maxMs = latestUserMessageWatermarkLocked(state)
	return snap
}

// acceptReason describes which accepted message makes an older create_time stale.
func (s userMessageWatermarkSnapshot) acceptReason() string {
	if s.maxMs <= 0 {
		return "none"
	}
	// Prefer the most specific active state when multiple sources tie.
	if s.inFlightMs == s.maxMs && s.inFlightMs > 0 {
		return "processing"
	}
	if s.queuedMaxMs == s.maxMs && s.queuedMaxMs > 0 {
		return "queued"
	}
	if s.committedVoiceMs == s.maxMs && s.committedVoiceMs > 0 {
		return "transcribing"
	}
	if s.completedMs == s.maxMs && s.completedMs > 0 {
		return "completed"
	}
	return "unknown"
}

func (e *Engine) logStaleUserMessageDropped(action string, msg *Message, interactiveKey string, snap userMessageWatermarkSnapshot) {
	if msg == nil {
		return
	}
	slog.Info("stale user message dropped: received from platform but create_time older than accepted watermark",
		"action", action,
		"platform", msg.Platform,
		"session", msg.SessionKey,
		"interactive_key", interactiveKey,
		"msg_id", msg.MessageID,
		"msg_create_time_ms", msg.UserMessageTimeMs,
		"watermark_ms", snap.maxMs,
		"watermark_reason", snap.acceptReason(),
		"watermark_processing_ms", snap.inFlightMs,
		"watermark_queued_max_ms", snap.queuedMaxMs,
		"watermark_transcribing_ms", snap.committedVoiceMs,
		"watermark_completed_ms", snap.completedMs,
	)
	slog.Debug("stale user message dropped detail",
		"action", action,
		"msg_id", msg.MessageID,
		"msg_create_time_ms", msg.UserMessageTimeMs,
		"watermark_ms", snap.maxMs,
		"watermark_reason", snap.acceptReason(),
		"content_len", len(msg.Content),
	)
}

type pendingProviderAddState struct {
	phase            string // "preset" = waiting for API key; "other" = waiting for name api_key base_url [model]
	name             string
	baseURL          string
	model            string
	inviteURL        string
	codexWireAPI     string
	codexHTTPHeaders map[string]string
}

type deleteModeState struct {
	page        int
	selectedIDs map[string]struct{}
	phase       string
	hint        string
	result      string
}

type modelSwitchState struct {
	phase  string
	target string
	result string
}

// pendingPermission represents a permission request waiting for user response.
type pendingPermission struct {
	review          *permissionReview
	RequestID       string
	ActorID         string     // authenticated sender captured for this prompt
	CallbackID      string     // unique per prompt, including across agent restarts
	respondMu       sync.Mutex // serializes decisions for this prompt
	ToolName        string
	ToolInput       map[string]any
	InputPreview    string
	QuestionQuoteID string
	Questions       []UserQuestion // non-nil for AskUserQuestion
	Answers         map[int]string // collected answers keyed by question index
	CurrentQuestion int            // index of the question currently being asked
	Resolved        chan struct{}  // closed when user responds
	resolveOnce     sync.Once
}

func (s *interactiveState) stopSignal() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopCh == nil {
		s.stopCh = make(chan struct{})
		if s.stopped {
			close(s.stopCh)
		}
	}
	return s.stopCh
}

func (s *interactiveState) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *interactiveState) isStoppedOrCanceling() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped || s.cancelingTurns > 0
}

func (s *interactiveState) hasUnsolicitedReaderLocked() bool {
	return s.unsolicitedCancel != nil || s.unsolicitedDone != nil || s.unsolicitedTimedOutDone != nil
}

func (s *interactiveState) enqueueAsyncMidTurnDispatchLocked(fn func()) {
	s.asyncDispatchQueue = append(s.asyncDispatchQueue, fn)
	if s.asyncDispatchRunning {
		return
	}
	s.asyncDispatchRunning = true
	go s.runAsyncMidTurnDispatch()
}

func (s *interactiveState) runAsyncMidTurnDispatch() {
	for {
		s.mu.Lock()
		if len(s.asyncDispatchQueue) == 0 {
			s.asyncDispatchRunning = false
			s.mu.Unlock()
			return
		}
		fn := s.asyncDispatchQueue[0]
		s.asyncDispatchQueue[0] = nil
		s.asyncDispatchQueue = s.asyncDispatchQueue[1:]
		s.mu.Unlock()
		fn()
	}
}

func (s *interactiveState) beginMidTurnScopeLocked(parent context.Context, lockGen uint64) uint64 {
	if s.midTurnCancel != nil {
		s.midTurnCancel()
		s.midTurnCancel = nil
	}
	if parent == nil {
		parent = context.Background()
	}
	s.midTurnSeq++
	s.midTurnLockGen = lockGen
	s.midTurnCtx, s.midTurnCancel = context.WithCancel(parent)
	return s.midTurnSeq
}

func (s *interactiveState) cancelMidTurnScopeLocked() {
	if s.midTurnCancel != nil {
		s.midTurnCancel()
		s.midTurnCancel = nil
	}
	s.midTurnCtx = nil
	s.midTurnLockGen = 0
	s.midTurnSeq++
}

func (s *interactiveState) cancelMidTurnScopeIfLockGenLocked(lockGen uint64) {
	if s.midTurnLockGen != 0 && s.midTurnLockGen != lockGen {
		return
	}
	s.cancelMidTurnScopeLocked()
}

func (s *interactiveState) captureMidTurnScopeLocked(parent context.Context, session *Session) (context.Context, uint64, uint64) {
	curLockGen := sessionBusyLockGen(session)
	if s.midTurnCtx == nil || (curLockGen != 0 && s.midTurnLockGen != 0 && s.midTurnLockGen != curLockGen) {
		s.beginMidTurnScopeLocked(parent, curLockGen)
	}
	return s.midTurnCtx, s.midTurnSeq, curLockGen
}

func (s *interactiveState) beginTurnSendLocked(parent context.Context) context.Context {
	if s.turnSendCancel != nil {
		s.turnSendCancel()
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	s.turnSendCancel = cancel
	return ctx
}

func (s *interactiveState) cancelTurnSendLocked() {
	if s.turnSendCancel != nil {
		s.turnSendCancel()
		s.turnSendCancel = nil
	}
}

func (s *interactiveState) acquireForegroundTurnBarrierLocked(parent context.Context, session *Session, lockGen uint64) (context.Context, context.CancelFunc, chan struct{}, bool) {
	if s.fgEventsDone != nil && (s.fgEventsSession != session || (lockGen != 0 && s.fgEventsLockGen != lockGen)) {
		return nil, nil, nil, false
	}
	if s.fgTurnDone != nil {
		if s.fgTurnSession == session && (lockGen == 0 || s.fgTurnLockGen == lockGen) {
			return s.fgTurnCtx, nil, s.fgTurnDone, false
		}
		return nil, nil, nil, false
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	s.fgTurnCtx = ctx
	s.fgTurnCancel = cancel
	s.fgTurnDone = done
	s.fgTurnLockGen = lockGen
	s.fgTurnSession = session
	return ctx, cancel, done, true
}

func (s *interactiveState) releaseForegroundTurnBarrier(cancel context.CancelFunc, done chan struct{}) {
	if cancel != nil {
		cancel()
	}
	s.mu.Lock()
	if s.fgTurnDone == done {
		s.fgTurnCtx = nil
		s.fgTurnCancel = nil
		s.fgTurnDone = nil
		s.fgTurnLockGen = 0
		s.fgTurnSession = nil
	}
	s.mu.Unlock()
	close(done)
}

func (e *Engine) isInteractiveCanceling(interactiveKey string) bool {
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	if state == nil {
		e.interactiveMu.Unlock()
		return false
	}
	state.mu.Lock()
	e.interactiveMu.Unlock()
	canceling := state.cancelingTurns > 0
	state.mu.Unlock()
	return canceling
}

func sessionIsHeldBy(s *Session, gen uint64) bool {
	if gen == 0 {
		return true
	}
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy && s.lockGen == gen
}

func sessionBusyLockGen(s *Session) uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy {
		return 0
	}
	return s.lockGen
}

func forceUnlockSessionIfHeldBy(s *Session, gen uint64) bool {
	if s == nil || gen == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy || s.lockGen != gen {
		return false
	}
	s.busy = false
	s.busySince = time.Time{}
	s.lockGen++
	return true
}

func (s *interactiveState) markStopped() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelMidTurnScopeLocked()
	if s.stopped {
		return
	}
	s.stopped = true
	s.cancelGen++
	if s.stopCh == nil {
		s.stopCh = make(chan struct{})
	}
	close(s.stopCh)
}

// resolve safely closes the Resolved channel exactly once.
func (pp *pendingPermission) resolve() {
	pp.resolveOnce.Do(func() { close(pp.Resolved) })
}

func NewEngine(name string, ag Agent, platforms []Platform, sessionStorePath string, lang Language) *Engine {
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		name:                       name,
		agent:                      ag,
		platforms:                  platforms,
		sessions:                   NewSessionManager(sessionStorePath),
		ctx:                        ctx,
		cancel:                     cancel,
		i18n:                       NewI18n(lang),
		attachmentSendEnabled:      true,
		display:                    DisplayCfg{Mode: "full", ThinkingMessages: true, ThinkingMaxLen: defaultThinkingMaxLen, ToolMaxLen: defaultToolMaxLen, ToolMessages: true, CardMode: "legacy"},
		commands:                   NewCommandRegistry(),
		skills:                     NewSkillRegistry(),
		aliases:                    make(map[string]string),
		interactiveStates:          make(map[string]*interactiveState),
		relayStopped:               make(map[string]bool),
		taskStatuses:               NewTaskStatusStore(taskStatusPath(sessionStorePath)),
		replayClaims:               newReplayStore(replayStorePath(sessionStorePath)),
		replayEnabled:              true,
		closingSessions:            make(map[string]chan struct{}),
		closingSessionRefs:         make(map[string]int),
		unsafeResume:               make(map[string]map[string]struct{}),
		sendWorkDirs:               make(map[string]string),
		platformReady:              make(map[Platform]bool),
		startedAt:                  time.Now(),
		streamPreview:              DefaultStreamPreviewCfg(),
		references:                 DefaultReferenceRenderCfg(),
		eventIdleTimeout:           defaultEventIdleTimeout,
		staleLockBreakAfter:        busyStaleLockMaxHeld,
		maxQueuedMessages:          defaultMaxQueuedMessages,
		showContextIndicator:       true,
		showWorkdirIndicator:       true,
		shell:                      defaultShell(),
		shellFlag:                  defaultShellFlag(),
		pendingRestartTimeout:      defaultPendingRestartTimeout,
		historyBootstrapEnabled:    true,
		historyBootstrapMaxEntries: 20,
		historyBootstrapMaxTokens:  4000,
		autoCompressOverheadTokens: DefaultAutoCompressOverheadTokens,
	}

	e.agentSessionIdleTimeoutNanos.Store(unsetAgentSessionIdleTimeout)
	e.SetBackgroundConfig(false, defaultMaxBackgroundTasks)
	if ag != nil {
		e.sessions.InvalidateForAgent(ag.Name())
	}

	if cp, ok := ag.(CommandProvider); ok {
		e.commands.SetAgentDirs(cp.CommandDirs())
	}
	if sp, ok := ag.(SkillProvider); ok {
		e.skills.SetDirs(sp.SkillDirs())
	}

	return e
}

// DefaultWorkspaceIdleTimeout is the default time a workspace can be idle
// before the reaper reclaims it.
const DefaultWorkspaceIdleTimeout = 15 * time.Minute

// SetMultiWorkspace enables multi-workspace mode for the engine.
func (e *Engine) SetMultiWorkspace(baseDir, bindingStorePath string) {
	e.multiWorkspace = true
	e.baseDir = baseDir
	e.workspaceBindings = NewWorkspaceBindingManager(bindingStorePath)
	e.workspacePool = newWorkspacePool(DefaultWorkspaceIdleTimeout)
	e.initFlows = make(map[string]*workspaceInitFlow)
	go e.runIdleReaper()
}

// SetWorkspaceIdleTimeout overrides the workspace idle reaper timeout.
// Must be called after SetMultiWorkspace. A zero value disables reaping.
func (e *Engine) SetWorkspaceIdleTimeout(d time.Duration) {
	if e.workspacePool != nil {
		e.workspacePool.mu.Lock()
		e.workspacePool.idleTimeout = d
		e.workspacePool.mu.Unlock()
	}
}

// SetWorkspaceInitAllowLocalPaths controls whether workspace init accepts
// existing local directories as targets. When false, init remains git-URL only.
func (e *Engine) SetWorkspaceInitAllowLocalPaths(allow bool) {
	e.workspaceInitAllowLocalPaths = allow
}

func (e *Engine) runIdleReaper() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.reapIdleWorkspaces()
		}
	}
}

func (e *Engine) reapIdleWorkspaces() {
	if e.workspacePool == nil {
		return
	}

	reaped := e.workspacePool.ReapIdle()
	if len(reaped) == 0 {
		return
	}

	reapedSet := make(map[string]struct{}, len(reaped))
	for _, ws := range reaped {
		reapedSet[ws] = struct{}{}
	}

	type cleanupTarget struct {
		key   string
		state *interactiveState
	}

	var targets []cleanupTarget
	e.interactiveMu.Lock()
	for key, state := range e.interactiveStates {
		if _, ok := reapedSet[state.workspaceDir]; ok {
			targets = append(targets, cleanupTarget{key: key, state: state})
		}
	}
	e.interactiveMu.Unlock()

	for _, target := range targets {
		e.cleanupInteractiveState(target.key, target.state)
	}
	for _, ws := range reaped {
		slog.Info("workspace idle-reaped", "workspace", ws)
	}
}

// SetHooks configures the lifecycle event hook manager.
func (e *Engine) SetHooks(hm *HookManager) {
	e.hooks = hm
}

// SetShell configures the shell binary, flag, and shell profile used for exec.
func (e *Engine) SetShell(shell, flag, shellProfile string) {
	e.shell = shell
	e.shellFlag = flag
	e.shellProfile = shellProfile
}

func (e *Engine) SetSpeechConfig(cfg SpeechCfg) {
	e.speech = cfg
}

// SetTTSConfig configures the text-to-speech subsystem.
func (e *Engine) SetTTSConfig(cfg *TTSCfg) {
	e.tts = cfg
}

// SetTTSSaveFunc registers a callback that persists TTS mode changes.
func (e *Engine) SetTTSSaveFunc(fn func(mode string) error) {
	e.ttsSaveFunc = fn
}

// SetDisplayConfig overrides the default truncation settings.
func (e *Engine) SetDisplayConfig(cfg DisplayCfg) {
	e.display = cfg
}

// SetInstantReply configures the immediate confirmation reply.
func (e *Engine) SetInstantReply(cfg InstantReplyCfg) {
	e.instantReply = cfg
}

// SetReferenceConfig configures local reference normalization/rendering.
func (e *Engine) SetReferenceConfig(cfg ReferenceRenderCfg) {
	e.references = normalizeReferenceRenderCfg(cfg)
}

// estimateTokens provides a rough token estimate for a set of history entries.
func estimateTokens(entries []HistoryEntry) int {
	return estimateTokensWithPendingAssistant(entries, "")
}

// estimateTokensWithPendingAssistant is like estimateTokens but includes an assistant
// message not yet written to history (used at EventResult before AddHistory).
func estimateTokensWithPendingAssistant(entries []HistoryEntry, pendingAssistant string) int {
	// Heuristic: ~1 token per 4 characters in mixed English/Chinese.
	count := 0
	for _, h := range entries {
		count += len([]rune(h.Content))
	}
	if pendingAssistant != "" {
		count += len([]rune(pendingAssistant))
	}
	if count == 0 {
		return 0
	}
	return (count + 3) / 4
}

// SetAutoCompressConfig configures automatic context compression.
func (e *Engine) SetAutoCompressConfig(enabled bool, maxTokens int, minGap time.Duration) {
	e.SetAutoCompressConfigWithSource(enabled, maxTokens, minGap, false)
}

// SetAutoCompressConfigWithSource is SetAutoCompressConfig plus the
// allowHeuristic escape hatch. Pass allowHeuristic=true only to restore the
// legacy behavior of deciding from the text-length heuristic when no exact
// API-reported usage exists; the default (false) makes such turns wait for
// exact data instead of guessing.
func (e *Engine) SetAutoCompressConfigWithSource(enabled bool, maxTokens int, minGap time.Duration, allowHeuristic bool) {
	e.autoCompressEnabled = enabled
	e.autoCompressMaxTokens = maxTokens
	e.autoCompressAllowHeuristic = allowHeuristic
	if minGap <= 0 {
		minGap = 30 * time.Minute
	}
	e.autoCompressMinGap = minGap
}

// SetAutoCompressOverheadTokens sets the fixed prompt/tool allowance used only
// when the auto-compress decision relies on a text-length estimate.
func (e *Engine) SetAutoCompressOverheadTokens(tokens int) {
	e.autoCompressOverheadTokens = max(0, tokens)
}

// Model scopes accepted by SetModelScope (project option model_scope).
const (
	// ModelScopeGlobal makes /model switch change the agent's model, so the
	// current session and every future session use it. This is the default.
	ModelScopeGlobal = "global"
	// ModelScopeSession makes /model switch pin the model to the current
	// session only. Other sessions keep their model and new sessions start
	// with the agent's configured default model.
	ModelScopeSession = "session"
)

// SetModelScope configures whether /model switch applies globally (default)
// or only to the current session. Unknown values fall back to global.
func (e *Engine) SetModelScope(scope string) {
	e.modelScopeSession.Store(strings.EqualFold(strings.TrimSpace(scope), ModelScopeSession))
}

func (e *Engine) sessionModelScope() bool {
	return e.modelScopeSession.Load()
}

// SetAutoNameSessions enables naming new sessions after the chat and sender
// identity of their first message instead of leaving them unnamed. It is safe
// to call while messages are being processed.
func (e *Engine) SetAutoNameSessions(enabled bool) {
	e.autoNameSessions.Store(enabled)
}

// SetResetOnIdle configures automatic session rotation after prolonged inactivity.
// A zero or negative duration disables the behavior.
func (e *Engine) SetResetOnIdle(d time.Duration) {
	if d <= 0 {
		e.resetOnIdle = 0
		return
	}
	e.resetOnIdle = d
}

// SetAgentSessionIdleTimeout 配置单轮正常结束后的 live agent 空闲关闭时间。
// 小于等于 0 表示禁用。
func (e *Engine) SetAgentSessionIdleTimeout(d time.Duration) {
	e.setAgentSessionIdlePolicy(max(d, 0))
}

// SetShowContextIndicator controls whether the reply footer's first line
// (model / reasoning effort / token counts / context %) is rendered.
// Subordinate to SetReplyFooterEnabled — when the footer is disabled overall,
// this flag has no effect.
func (e *Engine) SetShowContextIndicator(show bool) {
	e.showContextIndicator = show
}

// SetShowWorkdirIndicator controls whether the reply footer's second line
// (workspace directory) is rendered. Subordinate to SetReplyFooterEnabled.
func (e *Engine) SetShowWorkdirIndicator(show bool) {
	e.showWorkdirIndicator = show
}

// SetReplyFooterEnabled is the master toggle for the per-turn reply footer.
// When false, no footer (statusline-style or single-line) is emitted, and the
// per-line flags (SetShowContextIndicator / SetShowWorkdirIndicator) become
// no-ops.
func (e *Engine) SetReplyFooterEnabled(show bool) {
	e.replyFooterEnabled = show
}

// SetFilterExternalSessions retains the legacy configuration setting.
// Session commands now always require unambiguous conversation ownership;
// disabling this legacy option cannot grant access to unknown or foreign IDs.
func (e *Engine) SetFilterExternalSessions(v bool) {
	e.filterExternalSessions = v
}

func (e *Engine) SetWebSetupFunc(fn func() (int, string, bool, error)) { e.webSetupFunc = fn }
func (e *Engine) SetWebStatusFunc(fn func() string)                    { e.webStatusFunc = fn }

func (e *Engine) SetSkipGit(skipGit bool) {
	e.skipGit = skipGit
}

// SetInjectSender controls whether sender identity (platform and user ID) is
// prepended to each message before forwarding it to the agent. When enabled,
// the agent receives a preamble line like:
//
//	[cc-connect sender_id=ou_abc123 platform=feishu]
//
// This allows the agent to identify who sent the message and adjust behavior
// accordingly (e.g. personal task views, role-based access control).
// With SetInjectSentAt, sent_at="..." is appended to the same line.
func (e *Engine) SetInjectSender(v bool) {
	e.injectSender = v
}

// SetInjectSentAt controls whether the sender header also carries the time the
// platform says the user sent the message (sent_at). It only applies when
// sender injection is on and the platform supplied a send time. loc selects the
// time zone used for display; nil means the host's local time zone.
//
// The switch and the zone are stored together as one immutable snapshot so a
// config reload can run while message goroutines are building prompts: a
// reader always sees a matching (enabled, zone) pair, never half of an update.
func (e *Engine) SetInjectSentAt(v bool, loc *time.Location) {
	e.sentAtCfg.Store(&sentAtConfig{enabled: v, loc: loc})
}

// sentAtConfig is the immutable inject_sent_at / sent_at_timezone snapshot.
// A nil snapshot (never configured) means sent_at injection is off.
type sentAtConfig struct {
	enabled bool
	loc     *time.Location
}

// SetAttachmentSendEnabled controls whether side-channel image/file delivery is allowed.
func (e *Engine) SetAttachmentSendEnabled(v bool) {
	e.attachmentSendEnabled = v
}

// SetObserveConfig enables terminal session observation.
// projectDir is the Claude Code project directory containing session JSONL files.
// sessionKey identifies the Slack channel to forward messages to.
func (e *Engine) SetObserveConfig(projectDir, sessionKey string) {
	e.observeEnabled = true
	e.observeProjectDir = projectDir
	e.observeSessionKey = sessionKey
}

func (e *Engine) SetLanguageSaveFunc(fn func(Language) error) {
	e.i18n.SetSaveFunc(fn)
}

// findObserverTarget returns the first platform that implements ObserverTarget,
// or nil if none do.
func (e *Engine) findObserverTarget() ObserverTarget {
	for _, p := range e.platformSnapshot() {
		if ot, ok := p.(ObserverTarget); ok {
			return ot
		}
	}
	return nil
}

func (e *Engine) SetProviderSaveFunc(fn func(providerName string) error) {
	e.providerSaveFunc = fn
}

func (e *Engine) SetProviderAddSaveFunc(fn func(ProviderConfig) error) {
	e.providerAddSaveFunc = fn
}

func (e *Engine) SetProviderRemoveSaveFunc(fn func(string) error) {
	e.providerRemoveSaveFunc = fn
}

func (e *Engine) SetProviderModelSaveFunc(fn func(providerName, model string) error) {
	e.providerModelSaveFunc = fn
}

func (e *Engine) SetProviderRefsSaveFunc(fn func(refs []string) error) {
	e.providerRefsSaveFunc = fn
}

func (e *Engine) SetListGlobalProvidersFunc(fn func(agentType string) ([]ProviderConfig, error)) {
	e.listGlobalProvidersFunc = fn
}

func (e *Engine) SetModelSaveFunc(fn func(model string) error) {
	e.modelSaveFunc = fn
}

// AddPlatform appends an already configured platform to the engine.
func (e *Engine) AddPlatform(p Platform) {
	e.platformsMu.Lock()
	defer e.platformsMu.Unlock()
	e.platforms = append(e.platforms, p)
}

// platformSnapshot returns a read-only view. AddPlatform only appends, so
// concurrent readers can continue to use the existing elements.
func (e *Engine) platformSnapshot() []Platform {
	e.platformsMu.RLock()
	defer e.platformsMu.RUnlock()
	return e.platforms
}

func (e *Engine) SetCronScheduler(cs *CronScheduler) {
	e.cronScheduler = cs
}

func (e *Engine) SetTimerScheduler(ts *TimerScheduler) {
	e.timerScheduler = ts
}

func (e *Engine) SetHeartbeatScheduler(hs *HeartbeatScheduler) {
	e.heartbeatScheduler = hs
}

func (e *Engine) SetCommandSaveAddFunc(fn func(name, description, prompt, exec, workDir string) error) {
	e.commandSaveAddFunc = fn
}

func (e *Engine) SetCommandSaveDelFunc(fn func(name string) error) {
	e.commandSaveDelFunc = fn
}

func (e *Engine) SetDisplaySaveFunc(fn func(mode *string, thinkingMessages *bool, thinkingMaxLen, toolMaxLen *int, toolMessages *bool) error) {
	e.displaySaveFunc = fn
}

// ConfigReloadResult describes what was updated by a config reload.
type ConfigReloadResult struct {
	DisplayUpdated   bool
	ProvidersUpdated int
	CommandsUpdated  int
}

func (e *Engine) SetConfigReloadFunc(fn func() (*ConfigReloadResult, error)) {
	e.configReloadFunc = fn
}

// GetAgent returns the engine's agent (for type assertions like ProviderSwitcher).
func (e *Engine) GetAgent() Agent {
	return e.agent
}

// GetSessions returns the Engine's session manager (for testing).
func (e *Engine) GetSessions() *SessionManager {
	return e.sessions
}

// AddCommand registers a custom slash command. An optional quiet flag marks an
// exec command quiet atomically on registration (see CustomCommand.Quiet).
func (e *Engine) AddCommand(name, description, prompt, exec, workDir, source string, quiet ...bool) {
	e.commands.Add(name, description, prompt, exec, workDir, source, quiet...)
}

// ClearCommands removes all commands from the given source.
func (e *Engine) ClearCommands(source string) {
	e.commands.ClearSource(source)
}

// AddAlias registers a command alias.
func (e *Engine) AddAlias(name, command string) {
	e.aliasMu.Lock()
	defer e.aliasMu.Unlock()
	e.aliases[name] = command
}

func (e *Engine) SetAliasSaveAddFunc(fn func(name, command string) error) {
	e.aliasSaveAddFunc = fn
}

func (e *Engine) SetAliasSaveDelFunc(fn func(name string) error) {
	e.aliasSaveDelFunc = fn
}

// ClearAliases removes all aliases (for config reload).
func (e *Engine) ClearAliases() {
	e.aliasMu.Lock()
	defer e.aliasMu.Unlock()
	e.aliases = make(map[string]string)
}

// resolveDisabledCmds resolves a list of command names (including "*" wildcard)
// to a set of canonical command IDs.
func resolveDisabledCmds(cmds []string) map[string]bool {
	m := make(map[string]bool, len(cmds))
	for _, c := range cmds {
		c = strings.ToLower(strings.TrimPrefix(c, "/"))
		if c == "delete-mode" {
			// The delete-mode card performs /delete; see cardActionCommandID.
			c = "delete"
		}
		if c == "*" {
			for _, bc := range builtinCommands {
				m[bc.id] = true
			}
			return m
		}
		if id := matchBuiltinCommand(c); id != "" {
			m[id] = true
		} else {
			m[c] = true
		}
	}
	return m
}

// GetDisabledCommands returns the list of disabled command IDs for this project.
func (e *Engine) GetDisabledCommands() []string {
	e.userRolesMu.RLock()
	defer e.userRolesMu.RUnlock()
	out := make([]string, 0, len(e.disabledCmds))
	for k := range e.disabledCmds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// SetDisabledCommands sets the list of command IDs that are disabled for this project.
func (e *Engine) SetDisabledCommands(cmds []string) {
	e.userRolesMu.Lock()
	defer e.userRolesMu.Unlock()
	e.disabledCmds = resolveDisabledCmds(cmds)
}

// SetUserRoles configures per-user role-based policies. Pass nil to disable.
func (e *Engine) SetUserRoles(urm *UserRoleManager) {
	e.userRolesMu.Lock()
	defer e.userRolesMu.Unlock()
	if e.userRoles != nil {
		e.userRoles.Stop()
	}
	e.userRoles = urm
}

// SetAdminFrom sets the admin allowlist for privileged commands.
// "*" means all users who pass allow_from are admins.
// Empty string means privileged commands are denied for everyone.
func (e *Engine) SetAdminFrom(adminFrom string) {
	e.userRolesMu.Lock()
	e.adminFrom = strings.TrimSpace(adminFrom)
	af := e.adminFrom
	shellDisabled := e.disabledCmds["shell"]
	e.userRolesMu.Unlock()
	if af == "" && !shellDisabled {
		slog.Warn("admin_from is not set — privileged commands (/shell, /show, /dir, /restart, /upgrade) are blocked. "+
			"Set admin_from in config to enable them, or use disabled_commands to hide them.",
			"project", e.name)
	}
}

// privilegedCommands are commands that require admin_from authorization.
var privilegedCommands = map[string]bool{
	"shell":   true,
	"show":    true,
	"dir":     true,
	"restart": true,
	"upgrade": true,
	"web":     true,
	"diff":    true,
}

// isPrivilegedCommandInvocation extends the privilegedCommands map to
// also gate specific destructive subcommands. Currently:
//
//   - /commands addexec ...    — registers a custom shell-exec command
//   - /cron    addexec ...     — schedules a recurring shell-exec
//
// Both effectively create new admin-only commands at runtime; if a
// non-admin can call addexec, they can install arbitrary shell commands
// for any future user to trigger. Sibling subcommands (list, add, del,
// etc.) remain non-privileged.
//
// Returns true when the cmdID itself is in privilegedCommands, or when
// the (cmdID, args[0]) pair matches one of the explicitly-gated
// subcommands above.
func isPrivilegedCommandInvocation(cmdID string, args []string) bool {
	if privilegedCommands[cmdID] {
		return true
	}
	if len(args) == 0 {
		return false
	}
	sub := strings.ToLower(args[0])
	switch cmdID {
	case "commands":
		return matchSubCommand(sub, []string{
			"list", "add", "addexec", "del", "delete", "rm", "remove",
		}) == "addexec"
	case "cron":
		return matchSubCommand(sub, []string{
			"add", "addexec", "list", "del", "delete", "rm", "remove", "enable", "disable", "mute", "unmute", "setup",
		}) == "addexec"
	default:
		return false
	}
}

// isAdmin checks whether the given user ID is authorized for privileged commands.
// Unlike AllowList, empty adminFrom means deny-all (fail-closed).
func (e *Engine) isAdmin(userID string) bool {
	e.userRolesMu.RLock()
	af := e.adminFrom
	e.userRolesMu.RUnlock()
	if af == "" {
		return false
	}
	if af == "*" {
		return true
	}
	for _, id := range strings.Split(af, ",") {
		if strings.EqualFold(strings.TrimSpace(id), userID) {
			return true
		}
	}
	return false
}

// SetBannedWords replaces the banned words list.
func (e *Engine) SetBannedWords(words []string) {
	e.bannedMu.Lock()
	defer e.bannedMu.Unlock()
	lower := make([]string, len(words))
	for i, w := range words {
		lower[i] = strings.ToLower(w)
	}
	e.bannedWords = lower
}

// SetRateLimitCfg configures per-session message rate limiting.
// It stops the previous rate limiter's background goroutine before replacing it.
func (e *Engine) SetRateLimitCfg(cfg RateLimitCfg) {
	if e.rateLimiter != nil {
		e.rateLimiter.Stop()
	}
	e.rateLimiter = NewRateLimiter(cfg.MaxMessages, cfg.Window)
}

// SetOutgoingRateLimitCfg configures per-platform outgoing message throttling.
func (e *Engine) SetOutgoingRateLimitCfg(defaults OutgoingRateLimitCfg, overrides map[string]OutgoingRateLimitCfg) {
	e.outgoingRL = NewOutgoingRateLimiter(defaults, overrides)
}

// SetDedupConfig configures the engine-level retry window. A disabled cache
// accepts every delivery; a non-positive window uses the package default.
func (e *Engine) SetDedupConfig(enabled bool, window time.Duration) {
	e.platformLifecycleMu.Lock()
	defer e.platformLifecycleMu.Unlock()
	if !enabled && e.admissions != nil {
		// An active strict ledger is shared with unconverted adapters. Turning
		// replay off here would let their legacy route bypass durable claims.
		slog.Warn("cannot disable durable replay while strict inbound admission is enabled")
		return
	}
	if window <= 0 {
		window = DefaultDedupTTL
	}
	e.dedupMu.Lock()
	defer e.dedupMu.Unlock()
	e.replayEnabled = enabled
	if !enabled {
		e.dedup = nil
		return
	}
	if e.dedup != nil && e.dedup.TTL() == window {
		return
	}
	e.dedup = NewMessageDedup(window)
}

// checkRateLimit returns true if the message is allowed, false if rate-limited.
// It checks per-user role-based limits first, then falls back to the global limiter.
func (e *Engine) checkRateLimit(msg *Message) bool {
	e.userRolesMu.RLock()
	urm := e.userRoles
	e.userRolesMu.RUnlock()

	// Try role-specific rate limit first
	if urm != nil {
		// Use userID if available, else fall back to sessionKey for unidentified users.
		// NOTE: sessionKey fallback means anonymous users get separate buckets per
		// session, which is less strict than per-user limiting. Platforms should
		// provide UserID for effective rate limiting.
		rateKey := msg.UserID
		if rateKey == "" {
			rateKey = msg.SessionKey
			slog.Debug("rate limit: no UserID, falling back to sessionKey", "session_key", msg.SessionKey)
		}
		allowed, handled := urm.AllowRate(rateKey)
		if handled {
			return allowed
		}
		// Role has no rate_limit config — fall through to global, keyed by user
	}
	// Global rate limiter
	if e.rateLimiter == nil {
		return true
	}
	// When users config active: key by userID (per-user); otherwise sessionKey (legacy)
	key := msg.SessionKey
	if urm != nil && msg.UserID != "" {
		key = msg.UserID
	}
	return e.rateLimiter.Allow(key)
}

// SetStreamPreviewCfg configures the streaming preview behavior.
func (e *Engine) SetStreamPreviewCfg(cfg StreamPreviewCfg) {
	e.streamPreview = cfg
}

// SetMaxTurnTime sets an absolute wall-clock limit on how long a single agent turn
// may run. Unlike SetEventIdleTimeout (which resets on every event), this timer is
// not reset by tool-call activity. When it fires, the session is terminated and the
// user is notified. A value of 0 disables the limit (default).
//
// This is the primary mitigation for #1091: long-running bash commands that generate
// periodic tool events keep the idle timer alive indefinitely; the turn timer caps them.
func (e *Engine) SetMaxTurnTime(d time.Duration) {
	e.maxTurnTime = d
}

// SetStaleLockBreakAfter sets how long the busy lock may be held by a dead
// agent process before recovery breaks it. 0 disables.
func (e *Engine) SetStaleLockBreakAfter(d time.Duration) {
	e.staleLockBreakAfter = d
}

// SetEventIdleTimeout sets the maximum time to wait between consecutive agent events.
// 0 disables the timeout entirely.
func (e *Engine) SetEventIdleTimeout(d time.Duration) {
	e.eventIdleTimeout = d
}

// SetStopHookEvent selects which hook event is emitted when /stop ends an
// agent turn.
//
// Historically /stop always emitted "session.ended", because stopping a turn
// also tore the agent session down. Graceful cancellation (CancelTurn) keeps
// the session alive, so "turn.cancelled" describes the situation more
// precisely — but existing hook rules listen for "session.ended", and
// switching the event name silently would break them.
//
// To stay backward compatible the default remains "session.ended"; opt in to
// "turn.cancelled" explicitly. Unknown values are ignored and leave the
// current setting untouched.
func (e *Engine) SetStopHookEvent(ev HookEventType) {
	switch ev {
	case HookEventSessionEnded, HookEventTurnCancelled:
		e.stopHookEvent.Store(ev)
	default:
		slog.Warn("ignoring unknown stop hook event", "event", string(ev))
	}
}

// stopHookEventType returns the hook event to emit when /stop ends a turn.
// Falls back to HookEventSessionEnded if nothing was configured.
func (e *Engine) stopHookEventType() HookEventType {
	if v, ok := e.stopHookEvent.Load().(HookEventType); ok {
		return v
	}
	return HookEventSessionEnded
}

// SetMaxQueuedMessages sets the per-session message queue depth.
// Values <= 0 are ignored.
func (e *Engine) SetMaxQueuedMessages(n int) {
	if n > 0 {
		e.maxQueuedMessages = n
	}
}

// SetBackgroundConfig controls /bg and /fg. maxTasks caps concurrently running
// background lanes per chat; 0 disables the feature; a negative value means
// unlimited.
func (e *Engine) SetBackgroundConfig(enabled bool, maxTasks int) {
	if !enabled {
		maxTasks = 0
	} else if maxTasks < 0 {
		maxTasks = -1
	}
	e.backgroundLimit.Store(int64(maxTasks))
}

func (e *Engine) SetRelayManager(rm *RelayManager) {
	e.relayManager = rm
}

func (e *Engine) RelayManager() *RelayManager {
	return e.relayManager
}

func (e *Engine) SetDirHistory(dh *DirHistory) {
	e.dirHistory = dh
}

func (e *Engine) SetBaseWorkDir(dir string) {
	e.baseWorkDir = dir
}

func (e *Engine) SetProjectStateStore(store *ProjectStateStore) {
	e.projectState = store
}

func (e *Engine) SetDataDir(dir string) {
	e.coordMu.Lock()
	e.dataDir = dir
	enabled := e.processIsolationEnabled
	e.coordMu.Unlock()
	if enabled {
		e.ensureRuntimeCoord(true, false)
	}
}

func (e *Engine) ensureRuntimeCoord(enableOSIsolation, delegatedCg bool) *runtimeCoord {
	if e == nil {
		return nil
	}
	e.coordMu.Lock()
	defer e.coordMu.Unlock()
	if strings.TrimSpace(e.dataDir) == "" {
		return nil
	}
	canon := canonicalDataDir(e.dataDir)
	if e.coord != nil && e.coord.dataDir == canon && e.coord.project == e.name {
		if enableOSIsolation {
			e.coord.upgradeIsolation(delegatedCg)
		}
		return e.coord
	}
	if e.coordUnreg != nil {
		e.coordUnreg()
		e.coordUnreg = nil
	}
	if e.coord != nil {
		e.coord.currentScope().Close()
		if e.coord.ledger != nil {
			e.coord.ledger.Close()
		}
	}
	rc := newRuntimeCoord(e.name, e.dataDir, enableOSIsolation, delegatedCg)
	e.coord = rc
	e.coordUnreg = registerRuntimeCoord(e.name, rc)
	return rc
}

// EnableProcessIsolation opts this Engine into cross-crash process ledger
// tracking, startup orphan reaping, and OS-level transient scope / Windows Job
// Object isolation for spawned child commands when supported.
func (e *Engine) EnableProcessIsolation() {
	if e == nil {
		return
	}
	e.coordMu.Lock()
	e.processIsolationEnabled = true
	e.coordMu.Unlock()
	e.ensureRuntimeCoord(true, false)
}

func (e *Engine) runtimeCoord() *runtimeCoord {
	if e == nil {
		return nil
	}
	e.coordMu.Lock()
	rc := e.coord
	e.coordMu.Unlock()
	return rc
}

// RemoveCommand removes a custom command by name. Returns false if not found.
func (e *Engine) RemoveCommand(name string) bool {
	return e.commands.Remove(name)
}

func (e *Engine) ProjectName() string {
	return e.name
}

// ListSkills returns all discovered skills for this engine's project.
func (e *Engine) ListSkills() []*Skill {
	return e.skillsForAgent(e.agent).ListAll()
}

// SkillDirs returns the configured skill directories for this engine.
func (e *Engine) SkillDirs() []string {
	return e.skills.Dirs()
}

// AgentTypeName returns the agent type name (e.g. "claudecode", "codex").
func (e *Engine) AgentTypeName() string {
	if e.agent != nil {
		return e.agent.Name()
	}
	return ""
}

// ActiveSessionKeys returns the session keys of all active interactive sessions.
func (e *Engine) ActiveSessionKeys() []string {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	var keys []string
	for key, state := range e.interactiveStates {
		if state.platform != nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// ExecuteCronJob runs a cron job by injecting a synthetic message into the engine.
// It finds the platform that owns the session key, reconstructs a reply context,
// and processes the message as if the user sent it.
func (e *Engine) ExecuteCronJob(job *CronJob) error {
	// The scheduler runs jobs in detached goroutines that Stop does not wait
	// for. Once admission is closed, refuse up front: workspace resolution
	// below would be rejected by the shutdown fence anyway, and the turn would
	// be dropped at admission, so the only outcome of continuing would be a
	// spurious delivery attempt against stopped platforms.
	if e.shutdownAdmissionClosed() {
		return fmt.Errorf("cron job %q rejected: engine shutting down", job.ID)
	}

	e.hooks.Emit(HookEvent{
		Event:      HookEventCronTriggered,
		SessionKey: job.SessionKey,
		Content:    job.Prompt,
		Extra:      map[string]any{"job_id": job.ID, "job_description": job.Description},
	})

	sessionKey := job.SessionKey
	platformName := ""
	if idx := strings.Index(sessionKey, ":"); idx > 0 {
		platformName = sessionKey[:idx]
	}

	var targetPlatform Platform
	for _, p := range e.platformSnapshot() {
		if p.Name() == platformName {
			targetPlatform = p
			break
		}
	}
	// Fallback: in multi-workspace mode the stored session key may be prefixed
	// with the workspace path (e.g. "/home/user/project:slack:C123:U456").
	// Search for a known platform name within the key and strip the prefix.
	if targetPlatform == nil {
		for _, p := range e.platformSnapshot() {
			needle := ":" + p.Name() + ":"
			if idx := strings.Index(sessionKey, needle); idx >= 0 {
				targetPlatform = p
				platformName = p.Name()
				sessionKey = sessionKey[idx+1:] // strip workspace prefix
				break
			}
		}
	}
	if targetPlatform == nil {
		return fmt.Errorf("platform %q not found for session %q", platformName, sessionKey)
	}

	rc, ok := targetPlatform.(ReplyContextReconstructor)
	if !ok {
		return fmt.Errorf("platform %q does not support proactive messaging (cron)", platformName)
	}

	runSessionKey := sessionKey
	var replyCtx any
	var err error
	if !job.Mute {
		if resolver, ok := targetPlatform.(CronReplyTargetResolver); ok {
			resolvedSessionKey, resolvedReplyCtx, err := resolver.ResolveCronReplyTarget(sessionKey, cronRunTitle(job))
			if err != nil {
				if !errors.Is(err, ErrNotSupported) {
					return fmt.Errorf("resolve cron reply target: %w", err)
				}
			} else {
				if resolvedSessionKey != "" {
					runSessionKey = resolvedSessionKey
				}
				if resolvedReplyCtx != nil {
					replyCtx = resolvedReplyCtx
				}
			}
		}
	}
	if replyCtx == nil {
		replyCtx, err = rc.ReconstructReplyCtx(BaseKeyForLaneKey(runSessionKey))
		if err != nil {
			return fmt.Errorf("reconstruct reply context: %w", err)
		}
	}

	// Wrap platform to discard all outgoing messages when muted
	effectivePlatform := targetPlatform
	if job.Mute {
		effectivePlatform = &mutePlatform{Platform: targetPlatform, kind: "cron", jobID: job.ID, sessionKey: sessionKey}
	}

	silent := job.Silent != nil && *job.Silent
	if e.cronScheduler != nil {
		silent = e.cronScheduler.IsSilent(job)
	}

	// Notify user that a cron job is executing (unless silent/muted)
	// Note: this notification uses targetPlatform directly, not the tracking wrapper,
	// so it won't count as a "meaningful delivery" for empty response detection.
	if !job.Mute {
		if !silent {
			desc := job.Description
			if desc == "" {
				if job.IsShellJob() {
					desc = truncateStr(job.Exec, 40)
				} else {
					desc = truncateStr(job.Prompt, 40)
				}
			}
			if err := e.sendWithError(targetPlatform, replyCtx, fmt.Sprintf("⏰ %s", desc)); err != nil {
				return fmt.Errorf("cron start notification: %w", err)
			}
		}
	}

	if job.IsShellJob() {
		return e.executeCronShell(effectivePlatform, replyCtx, job)
	}

	content := job.Prompt

	msg := &Message{
		SessionKey:    sessionKey,
		Platform:      platformName,
		UserID:        "cron",
		UserName:      "cron",
		Content:       content,
		ReplyCtx:      replyCtx,
		SilentEmpty:   silent,
		ModeOverride:  job.Mode,
		DeliveryLabel: cronDeliveryLabel(job),
	}

	// Resolve workspace-specific agent and sessions for multi-workspace mode.
	// Priority: job.WorkDir (explicit) > workspace binding > global agent fallback.
	agent := e.agent
	sessions := e.sessions
	workspaceDir := ""

	if e.multiWorkspace {
		channelID := extractChannelID(sessionKey)
		if channelID != "" {
			workspace, _, err := e.resolveWorkspace(targetPlatform, channelID)
			if err == nil && workspace != "" {
				wsAgent, wsSessions, _, effectiveDir, err := e.workspaceContext(workspace, sessionKey)
				if err == nil {
					agent = wsAgent
					sessions = wsSessions
					workspaceDir = effectiveDir
				}
			}
		}
	}

	if job.WorkDir != "" {
		wsAgent, wsSessions, err := e.getOrCreateWorkspaceAgent(job.WorkDir)
		if err == nil {
			agent = wsAgent
			sessions = wsSessions
			workspaceDir = job.WorkDir
		} else {
			slog.Warn("cron: workspace agent creation failed, using global",
				"work_dir", job.WorkDir, "session_key", sessionKey, "error", err)
		}
	}

	if strings.HasPrefix(content, "/") {
		parts := strings.Fields(content)
		if len(parts) > 0 {
			cmd := strings.ToLower(strings.TrimPrefix(parts[0], "/"))
			if skill := e.skillsForAgent(agent).Resolve(cmd); skill != nil {
				content = BuildSkillInvocationPrompt(skill, parts[1:])
			}
		}
	}
	msg.Content = content

	useNewSession := false
	if e.cronScheduler != nil {
		useNewSession = e.cronScheduler.UsesNewSession(job)
	} else {
		useNewSession = job.UsesNewSessionPerRun()
	}

	if useNewSession {
		msg.SessionKey = runSessionKey
		session := sessions.NewSideSession(runSessionKey, "cron-"+job.ID)
		lockGen, locked := session.TryLock()
		if !locked {
			return fmt.Errorf("session %q is busy", runSessionKey)
		}
		iKey := fmt.Sprintf("%s#cron:%s", runSessionKey, session.ID)
		if workspaceDir != "" {
			iKey = workspaceDir + ":" + iKey
		}
		prevHistLen := session.HistoryLen()
		e.processInteractiveMessageWith(effectivePlatform, msg, session, agent, sessions, iKey, workspaceDir, runSessionKey, runSessionKey, lockGen)
		e.cleanupInteractiveState(iKey)
		// This one-off run is finished. Retain its transcript for audit and
		// provider recovery, but remove it from the normal session picker.
		session.mu.Lock()
		session.HiddenFromList = true
		session.mu.Unlock()
		sessions.Save()
		// Empty-response detection via session history delta: processInteractiveMessageWith
		// always adds a "user" entry (prevHistLen+1), then an "assistant" entry on success
		// (prevHistLen+2). This approach correctly detects empty responses across all
		// delivery modes (plain text, cards, rich cards, DingTalk AI streaming) because
		// AddHistory("assistant",...) is called before any platform-specific rendering path.
		if !job.Mute && session.HistoryLen() < prevHistLen+2 {
			return fmt.Errorf("cron job %q %w", job.ID, ErrCronEmptyResponse)
		}
		return nil
	}

	// Reuse-mode jobs target the chat's current foreground lane after /bg;
	// scheduled work belongs to the conversation the user is looking at.
	lane := sessions.ForegroundLane(sessionKey)
	laneKey := lane.Key
	msg.LaneKey = laneKey
	msg.LaneID = lane.ID
	sessions.SetLaneQuestion(laneKey, content)
	session := sessions.GetOrCreateActive(laneKey)
	lockGen, locked := session.TryLock()
	if !locked {
		return fmt.Errorf("session %q is busy", laneKey)
	}

	iKey := laneKey
	if workspaceDir != "" {
		iKey = workspaceDir + ":" + laneKey
	}
	prevHistLen := session.HistoryLen()
	e.processInteractiveMessageWith(effectivePlatform, msg, session, agent, sessions, iKey, workspaceDir, sessionKey, laneKey, lockGen)
	// Same empty-response detection as the useNewSession path above.
	if !job.Mute && session.HistoryLen() < prevHistLen+2 {
		return fmt.Errorf("cron job %q %w", job.ID, ErrCronEmptyResponse)
	}
	return nil
}

// ExecuteTimerJob fires a one-shot timer job: resolves the platform, sends a
// notification (unless muted), and either runs a shell command or injects a
// synthetic message into the agent session.
func (e *Engine) ExecuteTimerJob(job *TimerJob) error {
	// Same shutdown fence as ExecuteCronJob: timer jobs run in detached
	// goroutines outside turn admission, so once Stop has closed admission the
	// job can only fail later and noisier.
	if e.shutdownAdmissionClosed() {
		return fmt.Errorf("timer job %q rejected: engine shutting down", job.ID)
	}

	e.hooks.Emit(HookEvent{
		Event:      HookEventTimerTriggered,
		SessionKey: job.SessionKey,
		Content:    job.Prompt,
		Extra:      map[string]any{"job_id": job.ID, "job_description": job.Description},
	})

	sessionKey := job.SessionKey
	platformName := ""
	if idx := strings.Index(sessionKey, ":"); idx > 0 {
		platformName = sessionKey[:idx]
	}

	var targetPlatform Platform
	for _, p := range e.platformSnapshot() {
		if p.Name() == platformName {
			targetPlatform = p
			break
		}
	}
	// Multi-workspace fallback: strip workspace prefix from session key.
	if targetPlatform == nil {
		for _, p := range e.platformSnapshot() {
			needle := ":" + p.Name() + ":"
			if idx := strings.Index(sessionKey, needle); idx >= 0 {
				targetPlatform = p
				platformName = p.Name()
				sessionKey = sessionKey[idx+1:]
				break
			}
		}
	}
	if targetPlatform == nil {
		return fmt.Errorf("platform %q not found for session %q", platformName, sessionKey)
	}

	rc, ok := targetPlatform.(ReplyContextReconstructor)
	if !ok {
		return fmt.Errorf("platform %q does not support proactive messaging (timer)", platformName)
	}

	runSessionKey := sessionKey
	var replyCtx any
	var err error
	if !job.Mute {
		if resolver, ok := targetPlatform.(CronReplyTargetResolver); ok {
			resolvedSessionKey, resolvedReplyCtx, err := resolver.ResolveCronReplyTarget(sessionKey, timerRunTitle(job))
			if err != nil {
				if !errors.Is(err, ErrNotSupported) {
					return fmt.Errorf("resolve timer reply target: %w", err)
				}
			} else {
				if resolvedSessionKey != "" {
					runSessionKey = resolvedSessionKey
				}
				if resolvedReplyCtx != nil {
					replyCtx = resolvedReplyCtx
				}
			}
		}
	}
	if replyCtx == nil {
		replyCtx, err = rc.ReconstructReplyCtx(BaseKeyForLaneKey(runSessionKey))
		if err != nil {
			return fmt.Errorf("reconstruct reply context: %w", err)
		}
	}

	effectivePlatform := targetPlatform
	if job.Mute {
		effectivePlatform = &mutePlatform{Platform: targetPlatform, kind: "timer", jobID: job.ID, sessionKey: sessionKey}
	}

	// Notify user unless muted or silent
	if !job.Mute {
		silent := false
		if e.timerScheduler != nil {
			silent = e.timerScheduler.IsSilent(job)
		}
		if !silent {
			desc := job.Description
			if desc == "" {
				if job.IsShellJob() {
					desc = truncateStr(job.Exec, 40)
				} else {
					desc = truncateStr(job.Prompt, 40)
				}
			}
			e.send(targetPlatform, replyCtx, fmt.Sprintf("⏰ %s", desc))
		}
	}

	if job.IsShellJob() {
		return e.executeTimerShell(effectivePlatform, replyCtx, job)
	}

	content := job.Prompt

	msg := &Message{
		SessionKey:   sessionKey,
		Platform:     platformName,
		UserID:       "timer",
		UserName:     "timer",
		Content:      content,
		ReplyCtx:     replyCtx,
		ModeOverride: job.Mode,
	}

	agent := e.agent
	sessions := e.sessions
	workspaceDir := ""

	if e.multiWorkspace {
		channelID := extractChannelID(sessionKey)
		if channelID != "" {
			workspace, _, err := e.resolveWorkspace(targetPlatform, channelID)
			if err == nil && workspace != "" {
				wsAgent, wsSessions, _, effectiveDir, err := e.workspaceContext(workspace, sessionKey)
				if err == nil {
					agent = wsAgent
					sessions = wsSessions
					workspaceDir = effectiveDir
				}
			}
		}
	}

	if job.WorkDir != "" {
		wsAgent, wsSessions, err := e.getOrCreateWorkspaceAgent(job.WorkDir)
		if err == nil {
			agent = wsAgent
			sessions = wsSessions
			workspaceDir = job.WorkDir
		} else {
			slog.Warn("timer: workspace agent creation failed, using global",
				"work_dir", job.WorkDir, "session_key", sessionKey, "error", err)
		}
	}

	if strings.HasPrefix(content, "/") {
		parts := strings.Fields(content)
		if len(parts) > 0 {
			cmd := strings.ToLower(strings.TrimPrefix(parts[0], "/"))
			if skill := e.skillsForAgent(agent).Resolve(cmd); skill != nil {
				content = BuildSkillInvocationPrompt(skill, parts[1:])
			}
		}
	}
	msg.Content = content

	useNewSession := false
	if e.timerScheduler != nil {
		useNewSession = e.timerScheduler.UsesNewSession(job)
	} else {
		useNewSession = job.UsesNewSessionPerRun()
	}

	if useNewSession {
		msg.SessionKey = runSessionKey
		session := sessions.NewSideSession(runSessionKey, "timer-"+job.ID)
		lockGen, locked := session.TryLock()
		if !locked {
			return fmt.Errorf("session %q is busy", runSessionKey)
		}
		iKey := fmt.Sprintf("%s#timer:%s", runSessionKey, session.ID)
		if workspaceDir != "" {
			iKey = workspaceDir + ":" + iKey
		}
		defer e.trackTimerRun(job.ID, iKey)()
		e.processInteractiveMessageWith(effectivePlatform, msg, session, agent, sessions, iKey, workspaceDir, runSessionKey, runSessionKey, lockGen)
		e.cleanupInteractiveState(iKey)
		return nil
	}

	// Reuse-mode timers target the chat's current foreground lane after /bg.
	lane := sessions.ForegroundLane(sessionKey)
	laneKey := lane.Key
	msg.LaneKey = laneKey
	msg.LaneID = lane.ID
	sessions.SetLaneQuestion(laneKey, content)
	session := sessions.GetOrCreateActive(laneKey)
	lockGen, locked := session.TryLock()
	if !locked {
		return fmt.Errorf("session %q is busy", laneKey)
	}

	iKey := laneKey
	if workspaceDir != "" {
		iKey = workspaceDir + ":" + laneKey
	}
	defer e.trackTimerRun(job.ID, iKey)()
	e.processInteractiveMessageWith(effectivePlatform, msg, session, agent, sessions, iKey, workspaceDir, sessionKey, laneKey, lockGen)
	return nil
}

func timerRunTitle(job *TimerJob) string {
	if job == nil {
		return "timer"
	}
	if job.Description != "" {
		return job.Description
	}
	if job.IsShellJob() {
		return truncateStr(job.Exec, 40)
	}
	return truncateStr(job.Prompt, 40)
}

// executeTimerShell runs a shell command for a timer job and sends the output.
func (e *Engine) executeTimerShell(p Platform, replyCtx any, job *TimerJob) error {
	workDir := job.WorkDir
	if workDir == "" {
		if wd, ok := e.agent.(interface{ GetWorkDir() string }); ok {
			workDir = wd.GetWorkDir()
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	timeout := job.ExecutionTimeout()
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	cmdLabel := truncateStr(job.Exec, 60)

	ctx, cancel := context.WithTimeout(e.ctx, timeout)
	defer cancel()

	shellCmd := shellExecCommand(ctx, e.shell, e.shellFlag, e.shellProfile, job.Exec)
	shellCmd.Dir = workDir

	stdout, err := shellCmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("shell: stdout pipe: %w", err)
	}
	stderr, err := shellCmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("shell: stderr pipe: %w", err)
	}

	if err := shellCmd.Start(); err != nil {
		e.send(p, replyCtx, fmt.Sprintf("⏰ ❌ `%s`\nerror: failed to start: %v", cmdLabel, err))
		return fmt.Errorf("shell: start: %w", err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	doneCh := make(chan struct{})

	readPipe := func(r io.Reader) {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 64*1024), 64*1024)
		for scanner.Scan() {
			mu.Lock()
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(scanner.Text())
			mu.Unlock()
		}
	}
	var pipeWg sync.WaitGroup
	pipeWg.Add(2)
	go func() { defer pipeWg.Done(); readPipe(stdout) }()
	go func() { defer pipeWg.Done(); readPipe(stderr) }()

	go func() {
		pipeWg.Wait()
		_ = shellCmd.Wait()
		close(doneCh)
	}()

	select {
	case <-doneCh:
		return e.finishCronShell(p, replyCtx, shellCmd, &mu, &buf, cmdLabel)
	case <-ctx.Done():
		killAndWait(shellCmd, doneCh)
		mu.Lock()
		output := buf.String()
		mu.Unlock()
		msg := fmt.Sprintf("⏰ ⚠️ timeout: `%s`", cmdLabel)
		if output != "" {
			msg = fmt.Sprintf("⏰ ⚠️ timeout: `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
		}
		e.send(p, replyCtx, msg)
		return fmt.Errorf("shell command timed out")
	case <-time.After(quickFinishTimeout):
	}

	// Long-running command — try in-place updates
	var previewHandle any
	var useUpdate bool
	if _, ok := p.(MessageUpdater); ok {
		if starter, ok := p.(PreviewStarter); ok {
			mu.Lock()
			output := buf.String()
			mu.Unlock()
			progressMsg := fmt.Sprintf("⏰ ⏳ `%s`", cmdLabel)
			if output != "" {
				progressMsg = fmt.Sprintf("⏰ ⏳ `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
			}
			handle, err := starter.SendPreviewStart(e.ctx, replyCtx, progressMsg)
			if err == nil && handle != nil {
				previewHandle = handle
				useUpdate = true
			}
		}
	}
	if !useUpdate {
		e.send(p, replyCtx, fmt.Sprintf("⏰ ⏳ `%s`", cmdLabel))
	}

	updateDone := make(chan struct{})
	if useUpdate {
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					mu.Lock()
					output := buf.String()
					mu.Unlock()
					msg := fmt.Sprintf("⏰ ⏳ `%s`", cmdLabel)
					if output != "" {
						msg = fmt.Sprintf("⏰ ⏳ `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
					}
					_ = updaterFor(p).UpdateMessage(e.ctx, previewHandle, msg)
				case <-updateDone:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	select {
	case <-doneCh:
		close(updateDone)
		return e.finishCronShell(p, replyCtx, shellCmd, &mu, &buf, cmdLabel, useUpdate, previewHandle)
	case <-ctx.Done():
		close(updateDone)
		killAndWait(shellCmd, doneCh)
		mu.Lock()
		output := buf.String()
		mu.Unlock()
		msg := fmt.Sprintf("⏰ ⚠️ timeout: `%s`", cmdLabel)
		if output != "" {
			msg = fmt.Sprintf("⏰ ⚠️ timeout: `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
		}
		if useUpdate {
			_ = updaterFor(p).UpdateMessage(e.ctx, previewHandle, msg)
		} else {
			e.send(p, replyCtx, msg)
		}
		return fmt.Errorf("shell command timed out")
	}
}

func cronRunTitle(job *CronJob) string {
	if job == nil {
		return "cron"
	}
	if desc := strings.TrimSpace(job.Description); desc != "" {
		return truncateStr(desc, 60)
	}
	if job.IsShellJob() {
		if cmd := strings.TrimSpace(job.Exec); cmd != "" {
			return truncateStr(cmd, 60)
		}
		return "cron"
	}
	if prompt := strings.TrimSpace(job.Prompt); prompt != "" {
		return truncateStr(prompt, 60)
	}
	return "cron"
}

// cronDeliveryLabel identifies a result without copying the job prompt or
// shell command into the final reply (silent jobs have no start notice).
func cronDeliveryLabel(job *CronJob) string {
	if job == nil {
		return "⏰"
	}
	if desc := strings.TrimSpace(job.Description); desc != "" {
		return fmt.Sprintf("⏰ [%s] %s", job.ID, truncateStr(desc, 40))
	}
	return fmt.Sprintf("⏰ [%s]", job.ID)
}

// executeCronShell runs a shell command for a cron job and sends the output.
func (e *Engine) executeCronShell(p Platform, replyCtx any, job *CronJob) error {
	workDir := job.WorkDir
	if workDir == "" {
		if wd, ok := e.agent.(interface{ GetWorkDir() string }); ok {
			workDir = wd.GetWorkDir()
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	timeout := job.ExecutionTimeout()
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	cmdLabel := fmt.Sprintf("%s [%s]", truncateStr(job.Exec, 48), job.ID)

	ctx, cancel := context.WithTimeout(e.ctx, timeout)
	defer cancel()

	shellCmd := shellExecCommand(ctx, e.shell, e.shellFlag, e.shellProfile, job.Exec)
	shellCmd.Dir = workDir

	stdout, err := shellCmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("shell: stdout pipe: %w", err)
	}
	stderr, err := shellCmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("shell: stderr pipe: %w", err)
	}

	if err := shellCmd.Start(); err != nil {
		e.send(p, replyCtx, fmt.Sprintf("⏰ ❌ `%s`\nerror: failed to start: %v", cmdLabel, err))
		return fmt.Errorf("shell: start: %w", err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	doneCh := make(chan struct{})

	readPipe := func(r io.Reader) {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 64*1024), 64*1024)
		for scanner.Scan() {
			mu.Lock()
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(scanner.Text())
			mu.Unlock()
		}
	}
	// Use a WaitGroup so both pipe-reader goroutines drain completely before
	// doneCh is closed. Without this, shellCmd.Wait() can return (closing the
	// pipe write-ends) while the scanners still have unread data in the OS
	// buffer, causing finishCronShell to read a truncated output.
	var pipeWg sync.WaitGroup
	pipeWg.Add(2)
	go func() { defer pipeWg.Done(); readPipe(stdout) }()
	go func() { defer pipeWg.Done(); readPipe(stderr) }()

	go func() {
		pipeWg.Wait()
		_ = shellCmd.Wait()
		close(doneCh)
	}()

	// Wait briefly to see if the command finishes quickly
	select {
	case <-doneCh:
		return e.finishCronShell(p, replyCtx, shellCmd, &mu, &buf, cmdLabel)
	case <-ctx.Done():
		killAndWait(shellCmd, doneCh)
		mu.Lock()
		output := buf.String()
		mu.Unlock()
		msg := fmt.Sprintf("⏰ ⚠️ timeout: `%s`", cmdLabel)
		if output != "" {
			msg = fmt.Sprintf("⏰ ⚠️ timeout: `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
		}
		e.send(p, replyCtx, msg)
		return fmt.Errorf("shell command timed out")
	case <-time.After(quickFinishTimeout):
		// Still running — fall through to progress mode
	}

	// Long-running command. Try in-place updates.
	var previewHandle any
	var useUpdate bool
	if _, ok := p.(MessageUpdater); ok {
		if starter, ok := p.(PreviewStarter); ok {
			mu.Lock()
			output := buf.String()
			mu.Unlock()
			progressMsg := fmt.Sprintf("⏰ ⏳ `%s`", cmdLabel)
			if output != "" {
				progressMsg = fmt.Sprintf("⏰ ⏳ `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
			}
			handle, err := starter.SendPreviewStart(e.ctx, replyCtx, progressMsg)
			if err == nil && handle != nil {
				previewHandle = handle
				useUpdate = true
			}
		}
	}
	if !useUpdate {
		e.send(p, replyCtx, fmt.Sprintf("⏰ ⏳ `%s`", cmdLabel))
	}

	updateDone := make(chan struct{})
	if useUpdate {
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					mu.Lock()
					output := buf.String()
					mu.Unlock()
					msg := fmt.Sprintf("⏰ ⏳ `%s`", cmdLabel)
					if output != "" {
						msg = fmt.Sprintf("⏰ ⏳ `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
					}
					_ = updaterFor(p).UpdateMessage(e.ctx, previewHandle, msg)
				case <-updateDone:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	select {
	case <-doneCh:
		close(updateDone)
		return e.finishCronShell(p, replyCtx, shellCmd, &mu, &buf, cmdLabel, useUpdate, previewHandle)
	case <-ctx.Done():
		close(updateDone)
		killAndWait(shellCmd, doneCh)
		mu.Lock()
		output := buf.String()
		mu.Unlock()
		msg := fmt.Sprintf("⏰ ⚠️ timeout: `%s`", cmdLabel)
		if output != "" {
			msg = fmt.Sprintf("⏰ ⚠️ timeout: `%s`\n\n%s", cmdLabel, truncateStr(output, 3000))
		}
		if useUpdate {
			_ = updaterFor(p).UpdateMessage(e.ctx, previewHandle, msg)
		} else {
			e.send(p, replyCtx, msg)
		}
		return fmt.Errorf("shell command timed out")
	}
}

func (e *Engine) finishCronShell(p Platform, replyCtx any, cmd *exec.Cmd, mu *sync.Mutex, buf *bytes.Buffer, cmdLabel string, opts ...any) error {
	mu.Lock()
	output := buf.String()
	mu.Unlock()

	exitOK := cmd.ProcessState.ExitCode() == 0

	var finalMsg string
	if exitOK {
		result := strings.TrimSpace(output)
		if result == "" {
			result = "(no output)"
		}
		finalMsg = fmt.Sprintf("⏰ ✅ `%s`\n\n%s", cmdLabel, truncateStr(result, 3000))
	} else {
		errMsg := output
		if errMsg != "" {
			finalMsg = fmt.Sprintf("⏰ ❌ `%s`\n\n%s\n\nerror: exit code %d", cmdLabel, truncateStr(errMsg, 3000), cmd.ProcessState.ExitCode())
		} else {
			finalMsg = fmt.Sprintf("⏰ ❌ `%s`\n\nerror: exit code %d", cmdLabel, cmd.ProcessState.ExitCode())
		}
	}

	if len(opts) >= 2 {
		if useUpdate, ok := opts[0].(bool); ok && useUpdate {
			if handle := opts[1]; handle != nil {
				_ = updaterFor(p).UpdateMessage(e.ctx, handle, finalMsg)
				if !exitOK {
					return fmt.Errorf("shell: exit code %d", cmd.ProcessState.ExitCode())
				}
				return nil
			}
		}
	}

	e.send(p, replyCtx, finalMsg)
	if !exitOK {
		return fmt.Errorf("shell: exit code %d", cmd.ProcessState.ExitCode())
	}
	return nil
}

// ExecuteHeartbeat runs a heartbeat check by injecting a synthetic message
// into the main session, similar to cron but designed for periodic awareness.
func (e *Engine) ExecuteHeartbeat(sessionKey, prompt string, silent bool) error {
	return e.executeHeartbeat(e.ctx, sessionKey, prompt, silent, false)
}

func (e *Engine) executeHeartbeat(admissionCtx context.Context, sessionKey, prompt string, silent, onlyWhenIdle bool) error {
	// Same shutdown fence as ExecuteCronJob: heartbeats run in detached
	// goroutines outside turn admission, so once Stop has closed admission the
	// run can only fail later and noisier.
	if e.shutdownAdmissionClosed() {
		return fmt.Errorf("heartbeat rejected: engine shutting down")
	}

	platformName := ""
	if idx := strings.Index(sessionKey, ":"); idx > 0 {
		platformName = sessionKey[:idx]
	}

	var targetPlatform Platform
	for _, p := range e.platformSnapshot() {
		if p.Name() == platformName {
			targetPlatform = p
			break
		}
	}
	// Fallback: in multi-workspace mode the stored session key may be prefixed
	// with the workspace path (e.g. "/home/user/project:slack:C123:U456").
	// Search for a known platform name within the key and strip the prefix.
	if targetPlatform == nil {
		for _, p := range e.platformSnapshot() {
			needle := ":" + p.Name() + ":"
			if idx := strings.Index(sessionKey, needle); idx >= 0 {
				targetPlatform = p
				platformName = p.Name()
				sessionKey = sessionKey[idx+1:] // strip workspace prefix
				break
			}
		}
	}
	if targetPlatform == nil {
		return fmt.Errorf("platform %q not found for session %q", platformName, sessionKey)
	}

	rc, ok := targetPlatform.(ReplyContextReconstructor)
	if !ok {
		return fmt.Errorf("platform %q does not support proactive messaging (heartbeat)", platformName)
	}

	replyCtx, err := rc.ReconstructReplyCtx(BaseKeyForLaneKey(sessionKey))
	if err != nil {
		return fmt.Errorf("reconstruct reply context: %w", err)
	}

	if !silent && !onlyWhenIdle {
		e.send(targetPlatform, replyCtx, "💓 heartbeat")
	}

	msg := &Message{
		SessionKey:  sessionKey,
		Platform:    platformName,
		UserID:      "heartbeat",
		UserName:    "heartbeat",
		Content:     prompt,
		ReplyCtx:    replyCtx,
		SilentEmpty: silent,
	}

	agent, sessions := e.sessionContextForKey(sessionKey)
	if sessions == nil {
		sessions = e.sessions
	}
	if agent == nil {
		agent = e.agent
	}
	var lane *Lane
	var session *Session
	var lockGen uint64
	if onlyWhenIdle {
		// Test and acquire the current foreground turn in one operation.
		lane = sessions.ForegroundLane(sessionKey)
		session = sessions.GetOrCreateActive(lane.Key)
		var locked bool
		lockGen, locked = session.TryLock()
		if !locked {
			return errHeartbeatBusy
		}
		if err := admissionCtx.Err(); err != nil {
			session.UnlockWithoutUpdate(lockGen)
			return err
		}
		if !silent {
			e.send(targetPlatform, replyCtx, "💓 heartbeat")
		}
	} else {
		lane, session, lockGen, err = sessions.lockScheduledForeground(admissionCtx, sessionKey)
		if err != nil {
			return err
		}
	}
	laneKey := lane.Key
	msg.LaneKey = laneKey
	msg.LaneID = lane.ID

	e.processInteractiveMessageWith(targetPlatform, msg, session, agent, sessions,
		e.interactiveKeyForMessage(msg), "", sessionKey, laneKey, lockGen)
	return nil
}

func (e *Engine) Start() error {
	platforms := e.platformSnapshot()
	e.coordMu.Lock()
	isolationEnabled := e.processIsolationEnabled
	rc := e.coord
	e.coordMu.Unlock()
	if isolationEnabled && rc != nil {
		rc.startupReap(e.ctx)
	}
	for _, p := range platforms {
		if strict, ok := p.(StrictInboundAdmissionPlatform); ok && strict.RequiresStrictInboundAdmission() {
			if e.admissions == nil {
				if err := e.EnableStrictInboundAdmission(); err != nil {
					return fmt.Errorf("start strict inbound platform %s: %w", p.Name(), err)
				}
			}
			if binder, ok := p.(StrictInboundAdmissionBinder); ok {
				binder.BindStrictInboundEngine(e)
			}
		}
	}
	e.platformLifecycleMu.Lock()
	e.platformStarted = true
	e.platformLifecycleMu.Unlock()
	var startErrs []error
	readyCount := 0
	pendingCount := 0
	for _, p := range platforms {
		_, isAsync := p.(AsyncRecoverablePlatform)
		if async, ok := p.(AsyncRecoverablePlatform); ok {
			async.SetLifecycleHandler(e)
		}
		if err := p.Start(e.handleMessage); err != nil {
			if IsAddrInUseError(err) {
				slog.Warn("platform start failed", "startup_cause", "listener_addr_in_use", "project", e.name, "platform", p.Name(), "error", err)
			} else {
				slog.Warn("platform start failed", "project", e.name, "platform", p.Name(), "error", err)
			}
			startErrs = append(startErrs, fmt.Errorf("[%s] start platform %s: %w", e.name, p.Name(), err))
			continue
		}
		if isAsync {
			pendingCount++
			slog.Info("platform recovery loop started", "project", e.name, "platform", p.Name())
			continue
		}
		e.onPlatformReady(p)
		readyCount++
	}

	// Log summary
	if len(startErrs) > 0 || pendingCount > 0 {
		slog.Warn("engine started with partial readiness",
			"project", e.name,
			"agent", e.agent.Name(),
			"ready", readyCount,
			"pending", pendingCount,
			"failed", len(startErrs))
	} else {
		slog.Info("engine started", "project", e.name, "agent", e.agent.Name(), "platforms", len(platforms))
	}

	// Only return error if ALL platforms failed
	if len(startErrs) == len(platforms) && len(platforms) > 0 {
		return startErrs[0] // Return first error
	}

	e.startObserver()
	return nil
}

// beginTurn registers an in-flight turn with Engine.Stop. It returns false
// once shutdown has closed admission; callers must then release any busy lock
// they own and return without touching engine state. Add and the closing check
// share turnMu, so a turn cannot slip in after Stop has begun waiting.
func (e *Engine) beginTurn() bool {
	e.turnMu.Lock()
	defer e.turnMu.Unlock()
	if e.turnClosing {
		return false
	}
	e.turnWG.Add(1)
	return true
}

func (e *Engine) endTurn() {
	e.turnWG.Done()
}

// shutdownAdmissionClosed reports whether Stop has closed turn admission.
// Unlike beginTurn it does not register anything, so paths that only prepare
// resources — workspace stores, cron job resolution — can refuse work that
// would otherwise slip past the bounded drain and write after teardown.
func (e *Engine) shutdownAdmissionClosed() bool {
	e.turnMu.Lock()
	defer e.turnMu.Unlock()
	return e.turnClosing
}

// waitForTurns waits until every registered turn has returned. The wait is
// bounded so a turn wedged in a platform/agent call cannot hang shutdown; the
// SessionManager.Close barrier still guarantees no late store write.
func (e *Engine) waitForTurns() {
	done := make(chan struct{})
	go func() {
		e.turnWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(turnDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		slog.Error("engine.Stop: timed out waiting for in-flight turns; proceeding with teardown",
			"project", e.name, "timeout", turnDrainTimeout)
	}
}

func (e *Engine) Stop() error {
	// Close admission first. A turn that registers after this point would not
	// be covered by the wait below; beginTurn rejects it and releases its lock.
	e.turnMu.Lock()
	e.turnClosing = true
	e.turnMu.Unlock()

	e.platformLifecycleMu.Lock()
	e.stopping = true
	admissions := e.admissions
	e.platformLifecycleMu.Unlock()

	// Cancel first so late lifecycle callbacks observe shutdown immediately.
	e.cancel()
	if admissions != nil {
		admissions.close()
	}
	e.taskStatuses.Close()
	e.replayClaims.Close()

	if e.observeCancel != nil {
		e.observeCancel()
	}

	// Stop platforms after cancellation so they can unwind against the closed
	// context. This also unblocks turns sitting in a platform Send.
	var errs []error
	for _, p := range e.platformSnapshot() {
		if err := p.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stop platform %s: %w", p.Name(), err))
		}
	}

	// Wake turns blocked on channels that do not select on e.ctx, and stop
	// unsolicited readers that could persist flushed text. State entries stay
	// in the map for now so a turn that is unwinding can still clean up its own
	// agent session; Stop takes whatever is left after the wait.
	e.interactiveMu.Lock()
	states := make(map[string]*interactiveState, len(e.interactiveStates))
	for k, v := range e.interactiveStates {
		states[k] = v
	}
	e.interactiveMu.Unlock()

	for _, state := range states {
		state.markStopped()
		e.stopUnsolicitedReader(state)

		state.mu.Lock()
		pending := state.pending
		state.pending = nil
		idleCancel := state.agentSessionIdleCancel
		state.agentSessionIdleCancel = nil
		state.mu.Unlock()
		if idleCancel != nil {
			idleCancel()
		}
		if pending != nil {
			pending.resolve()
		}
	}

	// Ordering fix: turns used to keep running (and calling sessions.Save)
	// after Stop returned, racing t.TempDir() removal in tests. Wait for every
	// registered turn chain - including orphan-queue drains - to unwind.
	e.waitForTurns()

	// Persistence barrier: flush once, then make every later Save a no-op.
	// Do this immediately after the wait so the guarantee does not depend on
	// agent/session teardown finishing. It also covers writers Stop does not
	// own directly, such as an agent Send goroutine that returns after shutdown.
	e.sessions.Close()
	if e.workspacePool != nil {
		for _, ws := range e.workspacePool.All() {
			ws.mu.Lock()
			sessions := ws.sessions
			ws.mu.Unlock()
			if sessions != nil {
				sessions.Close()
			}
		}
	}

	// Tear down whatever state the turns did not clean up themselves. Detach
	// the agent session under state.mu so a concurrent cleanup that already
	// took it cannot make us close the same session twice.
	e.interactiveMu.Lock()
	states = make(map[string]*interactiveState, len(e.interactiveStates))
	for k, v := range e.interactiveStates {
		states[k] = v
		delete(e.interactiveStates, k)
	}
	e.interactiveMu.Unlock()

	for key, state := range states {
		state.markStopped()
		e.stopUnsolicitedReader(state)
		state.mu.Lock()
		agentSession := state.agentSession
		state.agentSession = nil
		state.mu.Unlock()
		if agentSession != nil {
			slog.Debug("engine.Stop: closing agent session", "session", key)
			if err := agentSession.Close(); err != nil {
				slog.Warn("engine.Stop: close agent session failed", "session", key, "error", err)
			}
		}
	}

	if e.rateLimiter != nil {
		e.rateLimiter.Stop()
	}
	e.userRolesMu.Lock()
	if e.userRoles != nil {
		e.userRoles.Stop()
	}
	e.userRolesMu.Unlock()

	if e.agent != nil {
		if wp, ok := e.agent.(WarmStandbyProvider); ok {
			wp.DrainWarmStandby()
		}
		if err := e.agent.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stop agent %s: %w", e.agent.Name(), err))
		}
	}
	e.coordMu.Lock()
	rc := e.coord
	unreg := e.coordUnreg
	e.coord = nil
	e.coordUnreg = nil
	e.coordMu.Unlock()
	if unreg != nil {
		unreg()
	}
	if rc != nil {
		rc.currentScope().Close()
		if rc.ledger != nil {
			rc.ledger.Close()
		}
	}
	// Drain background session writes so shutdown cannot be followed by a
	// late save that rewrites a directory the caller is already tearing down.
	// Workspace-scoped managers use the same async writer and must be drained
	// too, otherwise multi-workspace sessions can still write after Stop.
	if e.sessions != nil {
		e.sessions.FlushAsyncSave()
	}
	e.interactiveMu.Lock()
	pool := e.workspacePool
	e.interactiveMu.Unlock()
	if pool != nil {
		for _, ws := range pool.All() {
			ws.mu.Lock()
			sm := ws.sessions
			ws.mu.Unlock()
			if sm != nil {
				sm.FlushAsyncSave()
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("engine stop errors: %v", errs)
	}
	return nil
}

// OnPlatformReady marks an async platform as ready and initializes platform-level
// capabilities once per ready cycle.
func (e *Engine) OnPlatformReady(p Platform) {
	e.onPlatformReady(p)
}

// OnPlatformUnavailable marks an async platform as unavailable.
func (e *Engine) OnPlatformUnavailable(p Platform, err error) {
	if !e.markPlatformUnavailable(p) {
		return
	}
	slog.Warn("platform unavailable", "project", e.name, "platform", p.Name(), "error", err)
}

// ReceiveMessage delivers a message from a platform to the engine.
// This is a public wrapper for use in integration tests and external callers.
func (e *Engine) ReceiveMessage(p Platform, msg *Message) {
	e.handleMessage(p, msg)
}

// ReceiveTimestampFreeOriginal synchronously accepts a trusted original with
// no provider timestamp. The result is true only after its durable claim, so
// adapters can defer irreversible callback UI changes until admission succeeds.
func (e *Engine) ReceiveTimestampFreeOriginal(p Platform, msg *Message) bool {
	strict, ok := p.(StrictInboundAdmissionPlatform)
	if msg == nil || !msg.ProviderTimestampAbsent || !ok || !strict.RequiresStrictInboundAdmission() {
		return false
	}
	msg.strictLegacyClaimed = false
	e.handleMessage(p, msg)
	return msg.strictLegacyClaimed
}

func (e *Engine) onPlatformReady(p Platform) {
	if !e.markPlatformReady(p) {
		return
	}
	slog.Info("platform ready", "project", e.name, "platform", p.Name())
	e.initPlatformCapabilities(p)
	go e.restoreNativeGoals(p)
}

func (e *Engine) markPlatformReady(p Platform) bool {
	e.platformLifecycleMu.Lock()
	defer e.platformLifecycleMu.Unlock()

	if e.stopping || e.ctx.Err() != nil {
		return false
	}
	if e.platformReady[p] {
		return false
	}
	e.platformReady[p] = true
	return true
}

func (e *Engine) markPlatformUnavailable(p Platform) bool {
	e.platformLifecycleMu.Lock()
	defer e.platformLifecycleMu.Unlock()

	if e.stopping || e.ctx.Err() != nil {
		return false
	}
	if !e.platformReady[p] {
		return false
	}
	e.platformReady[p] = false
	return true
}

func (e *Engine) initPlatformCapabilities(p Platform) {
	if registrar, ok := p.(CommandRegistrar); ok {
		commands, skillsOmitted := e.menuCommandsForPlatform(p.Name())
		if skillsOmitted && strings.EqualFold(p.Name(), "telegram") {
			slog.Info("telegram: omitting skill commands from menu due to command limit", "project", e.name)
		}
		if err := registrar.RegisterCommands(commands); err != nil {
			slog.Error("platform command registration failed", "project", e.name, "platform", p.Name(), "error", err)
		} else {
			slog.Debug("platform commands registered", "project", e.name, "platform", p.Name(), "count", len(commands))
		}
	}

	if nav, ok := p.(UserAwareCardNavigable); ok {
		nav.SetUserAwareCardNavigationHandler(func(action, key, actor string) *Card {
			return e.handleCardNavWithPlatform(p, action, key, actor)
		})
	} else if nav, ok := p.(CardNavigable); ok {
		nav.SetCardNavigationHandler(e.handleCardNav)
	}
	if la, ok := p.(LocalizerAware); ok {
		la.SetLocalizer(e.i18n.T)
	}
	if welcome, ok := p.(ChatWelcomeAware); ok {
		welcome.SetChatWelcomeProvider(func(key, actor string) string { return e.prepareChatWelcome(p, key, actor) })
	}
	if aq, ok := p.(AskQuestionStateAware); ok {
		aq.SetAskQuestionLiveCheck(e.askQuestionCallbackLive)
	}
}

// matchBannedWord returns the first banned word found in content, or "".
func (e *Engine) matchBannedWord(content string) string {
	e.bannedMu.RLock()
	defer e.bannedMu.RUnlock()
	if len(e.bannedWords) == 0 {
		return ""
	}
	lower := strings.ToLower(content)
	for _, w := range e.bannedWords {
		if strings.Contains(lower, w) {
			return w
		}
	}
	return ""
}

// resolveAlias checks if the content (or its first word) matches an alias and replaces it.
func (e *Engine) resolveAlias(content string) string {
	e.aliasMu.RLock()
	defer e.aliasMu.RUnlock()

	if len(e.aliases) == 0 {
		return content
	}

	// Exact match on full content
	if cmd, ok := e.aliases[content]; ok {
		return cmd
	}

	// Match first word, append remaining args
	parts := strings.SplitN(content, " ", 2)
	if cmd, ok := e.aliases[parts[0]]; ok {
		if len(parts) > 1 {
			return cmd + " " + parts[1]
		}
		return cmd
	}
	return content
}

func (e *Engine) handleMessageRecall(p Platform, msg *Message) {
	messageID := strings.TrimSpace(msg.MessageID)
	if messageID == "" {
		slog.Debug("message recall ignored without message id", "platform", msg.Platform)
		return
	}

	if sessionKey, ok := e.findCurrentMessageSession(messageID); ok {
		if e.stopInteractiveSessionSilently(sessionKey) {
			slog.Info("active message recalled; session stopped",
				"platform", p.Name(),
				"msg_id", messageID,
				"session", sessionKey,
			)
			return
		}
	}

	if sessionKey, ok := e.removeQueuedMessageByID(messageID); ok {
		slog.Info("queued message recalled; removed from pending queue",
			"platform", p.Name(),
			"msg_id", messageID,
			"session", sessionKey,
		)
		return
	}

	slog.Debug("message recall ignored; no active or queued message matched",
		"platform", p.Name(),
		"msg_id", messageID,
	)
}

func (e *Engine) findCurrentMessageSession(messageID string) (string, bool) {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()

	for sessionKey, state := range e.interactiveStates {
		if state == nil {
			continue
		}
		state.mu.Lock()
		currentMessageID := state.currentMessageID
		state.mu.Unlock()
		if currentMessageID == messageID {
			return sessionKey, true
		}
	}
	return "", false
}

func (e *Engine) removeQueuedMessageByID(messageID string) (string, bool) {
	e.interactiveMu.Lock()
	states := make(map[string]*interactiveState, len(e.interactiveStates))
	for sessionKey, state := range e.interactiveStates {
		states[sessionKey] = state
	}
	e.interactiveMu.Unlock()

	for sessionKey, state := range states {
		if state == nil {
			continue
		}
		state.mu.Lock()
		pending := state.pendingMessages
		if len(pending) == 0 {
			state.mu.Unlock()
			continue
		}
		filtered := pending[:0]
		removed := false
		for _, queued := range pending {
			if queued.messageID == messageID {
				e.taskStatuses.Transition(queued.msgSessionKey, queued.messageID, TaskFailed)
				removed = true
				continue
			}
			filtered = append(filtered, queued)
		}
		if removed {
			state.pendingMessages = filtered
			state.mu.Unlock()
			return sessionKey, true
		}
		state.mu.Unlock()
	}
	return "", false
}

// isStaleUserMessageLocked reports whether timeMs is strictly older than the
// latest user message already accepted for this session (completed, in-flight,
// or queued). state.mu must be held by the caller. timeMs <= 0 is never stale.
func (e *Engine) isStaleUserMessageLocked(state *interactiveState, timeMs int64) bool {
	if timeMs <= 0 {
		return false
	}
	wm := latestUserMessageWatermarkLocked(state)
	return wm > 0 && timeMs < wm
}

// isQueuedUserMessageStaleForDrainLocked reports whether a queued message is
// older than an already processed or currently in-flight turn. It intentionally
// ignores other queued messages so a FIFO queue with increasing create_time
// does not drop earlier queued messages just because later queued messages
// have already been accepted.
func (e *Engine) isQueuedUserMessageStaleForDrainLocked(state *interactiveState, timeMs int64) bool {
	if timeMs <= 0 {
		return false
	}
	wm := state.lastCompletedUserMessageTimeMs
	if state.currentTurnUserMessageTimeMs > wm {
		wm = state.currentTurnUserMessageTimeMs
	}
	return wm > 0 && timeMs < wm
}

// noteUserTurnCompleted advances lastCompletedUserMessageTimeMs after an
// agent turn ends with EventResult.
func (e *Engine) noteUserTurnCompleted(state *interactiveState) {
	state.mu.Lock()
	t := state.currentTurnUserMessageTimeMs
	if t > 0 && t > state.lastCompletedUserMessageTimeMs {
		state.lastCompletedUserMessageTimeMs = t
	}
	state.mu.Unlock()
}

// noteUserMessageAccepted records that a user message was accepted for this
// session (direct processing). Queued messages update the watermark via
// pendingMessages instead. This closes the window before processInteractiveMessageWith
// starts where a redelivery could slip through while the session lock is held.
func (e *Engine) noteUserMessageAccepted(interactiveKey string, timeMs int64) {
	if timeMs <= 0 {
		return
	}
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if !ok || state == nil {
		return
	}
	state.mu.Lock()
	if timeMs > state.currentTurnUserMessageTimeMs {
		state.currentTurnUserMessageTimeMs = timeMs
	}
	state.mu.Unlock()
}

// discardStaleUserMessageIfNeeded returns true when the message is dropped
// because a newer user message is already in progress, queued, or completed
// for this interactive session (e.g. Feishu redelivery with a new message_id
// but an older create_time).
func (e *Engine) discardStaleUserMessageIfNeeded(interactiveKey string, msg *Message) bool {
	if msg == nil || msg.UserMessageTimeMs <= 0 {
		return false
	}
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if !ok || state == nil {
		return false
	}
	state.mu.Lock()
	stale := e.isStaleUserMessageLocked(state, msg.UserMessageTimeMs)
	snap := userMessageWatermarkSnapshotLocked(state)
	state.mu.Unlock()
	if !stale {
		return false
	}
	e.logStaleUserMessageDropped("reject_before_handle", msg, interactiveKey, snap)
	return true
}

func (e *Engine) stopCurrentMessageIfRecalled(sessionKey string) bool {
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[sessionKey]
	e.interactiveMu.Unlock()
	if !ok || state == nil {
		return false
	}

	state.mu.Lock()
	platform := state.platform
	replyCtx := state.replyCtx
	messageID := state.currentMessageID
	if platform == nil || replyCtx == nil || messageID == "" {
		state.mu.Unlock()
		return false
	}
	detector, ok := platform.(MessageRecallDetector)
	if !ok {
		state.mu.Unlock()
		return false
	}
	if state.recallProbeInFlight {
		state.mu.Unlock()
		slog.Debug("message recall fallback probe skipped; probe already in flight",
			"platform", platform.Name(),
			"msg_id", messageID,
			"session", sessionKey,
		)
		return false
	}
	now := time.Now()
	if state.lastRecallProbeMessageID == messageID && now.Sub(state.lastRecallProbeAt) < messageRecallProbeCooldown {
		nextProbeIn := messageRecallProbeCooldown - now.Sub(state.lastRecallProbeAt)
		state.mu.Unlock()
		slog.Debug("message recall fallback probe throttled",
			"platform", platform.Name(),
			"msg_id", messageID,
			"session", sessionKey,
			"next_probe_in", nextProbeIn,
		)
		return false
	}
	state.recallProbeInFlight = true
	state.lastRecallProbeMessageID = messageID
	state.lastRecallProbeAt = now
	state.mu.Unlock()

	defer func() {
		state.mu.Lock()
		if state.currentMessageID == messageID {
			state.recallProbeInFlight = false
		}
		state.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(e.ctx, messageRecallCheckTimeout)
	defer cancel()
	recalled, err := detector.IsMessageRecalled(ctx, replyCtx)
	if err != nil {
		slog.Debug("message recall fallback check failed",
			"platform", platform.Name(),
			"msg_id", messageID,
			"session", sessionKey,
			"error", err,
		)
		return false
	}
	if !recalled {
		return false
	}
	if e.stopInteractiveSessionSilently(sessionKey) {
		slog.Info("active message recalled by fallback probe; session stopped",
			"platform", platform.Name(),
			"msg_id", messageID,
			"session", sessionKey,
		)
		return true
	}
	return false
}

func (e *Engine) waitForSessionLock(session *Session, timeout time.Duration) (uint64, bool) {
	deadline := time.Now().Add(timeout)
	for {
		if gen, ok := session.TryLock(); ok {
			return gen, true
		}
		if time.Now().After(deadline) {
			return 0, false
		}
		select {
		case <-e.ctx.Done():
			return 0, false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// sanitizeFileToken reduces a session key to a filename-safe token.
func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
		if b.Len() > 60 {
			break
		}
	}
	return b.String()
}

// dumpGoroutineStacks writes all goroutine stacks to path for post-mortem
// diagnosis of a wedged turn. Guarded by a timeout so a wedged runtime
// (GC stall) cannot block recovery itself.
func dumpGoroutineStacks(path string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1<<22)
		n := runtime.Stack(buf, true)
		if err := os.WriteFile(path, buf[:n], 0o0600); err != nil {
			slog.Warn("busy lock: failed to write goroutine stack dump", "path", path, "error", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		slog.Warn("busy lock: goroutine stack dump timed out; continuing recovery")
	}
}

// staleLockDumpKeep is how many busy-stale-*.txt goroutine dumps are retained
// in the dump dir; older ones are pruned on each new dump.
const staleLockDumpKeep = 5

// staleLockDumpDir returns the private directory stale-lock goroutine dumps
// are written to (0700 under the OS temp dir). Goroutine stacks can embed
// message text, so dumps must not be world-readable in a shared /tmp, and the
// private dir narrows (not fully defeats — MkdirAll does not verify ownership
// of a pre-existing directory; an ownership check is follow-up material)
// symlink planting under predictable filenames. For a single cc-connect
// instance prune sees only its own files; if several instances of the same
// user share the host, they share this dir and the 5-dump retention becomes
// a global cap — still bounded, just not per-process.
func staleLockDumpDir() (string, error) {
	dir := filepath.Join(os.TempDir(), "busy-stale-dumps")
	if err := os.MkdirAll(dir, 0o0700); err != nil {
		return "", err
	}
	return dir, nil
}

// staleLockDumpName renders a dump filename. The zero-padded fixed-width
// 13-digit timestamp prefix makes lexicographic order chronological across
// sessions (modulo local clock skew), regardless of session key.
func staleLockDumpName(ts int64, sessionKey string) string {
	return fmt.Sprintf("busy-stale-%013d-%s.txt", ts, sanitizeFileToken(sessionKey))
}

// dumpStaleLockStacks writes the goroutine dump for a stale-lock self-heal
// event into staleLockDumpDir() — never the process working directory, which
// may be a source checkout or the data dir — and prunes old dumps. The write
// itself is async and best-effort: a hard daemon exit before it completes
// loses that dump, which is acceptable (recovery never depends on it).
func dumpStaleLockStacks(sessionKey string) {
	dir, err := staleLockDumpDir()
	if err != nil {
		slog.Debug("busy lock: cannot create dump dir", "error", err)
		return
	}
	dumpGoroutineStacks(filepath.Join(dir, staleLockDumpName(time.Now().Unix(), sessionKey)))
	pruneStaleLockDumps(dir, staleLockDumpKeep)
}

// pruneStaleLockDumps removes the oldest busy-stale-*.txt dumps beyond keep.
// Best-effort and lock-free: two prunes racing to remove the same file is
// fine (IsNotExist ignored), and a dump written after this prune's ReadDir
// simply survives one extra cycle. Failures only log at debug level —
// retention is housekeeping, never a recovery blocker.
func pruneStaleLockDumps(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Debug("busy lock: prune readdir failed", "dir", dir, "error", err)
		return
	}
	var dumps []os.DirEntry
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "busy-stale-") || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		dumps = append(dumps, e)
	}
	if len(dumps) <= keep {
		return
	}
	sort.Slice(dumps, func(i, j int) bool { return dumps[i].Name() < dumps[j].Name() })
	for _, e := range dumps[:len(dumps)-keep] {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !os.IsNotExist(err) {
			slog.Debug("busy lock: failed to prune stale stack dump", "file", e.Name(), "error", err)
		}
	}
}

func (e *Engine) startMessageRecallMonitor(sessionKey string) context.CancelFunc {
	ctx, cancel := context.WithCancel(e.ctx)
	go func() {
		ticker := time.NewTicker(messageRecallPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if e.stopCurrentMessageIfRecalled(sessionKey) {
					return
				}
			}
		}
	}()
	return cancel
}

func (e *Engine) handleMessage(p Platform, msg *Message) {
	if msg.Recalled {
		e.handleMessageRecall(p, msg)
		return
	}
	if strict, ok := p.(StrictInboundAdmissionPlatform); ok && strict.RequiresStrictInboundAdmission() && msg.committedInboundReceipt == nil {
		if e.admissions == nil || !msg.ProviderTimestampAbsent || msg.UserMessageTimeMs != 0 || msg.MessageID == "" || len(msg.ReplayIDs) != 0 {
			slog.Error("strict inbound platform used legacy message handler without timestamp-free original", "platform", p.Name())
			return
		}
	}
	if !sessionActorAllowed(p, msg.SessionKey, msg.UserID) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCardRequesterOnly))
		return
	}
	if msg.committedInboundReceipt == nil && (msg.MessageID != "" || len(msg.ReplayIDs) != 0) {
		e.dedupMu.RLock()
		dedup := e.dedup
		replayEnabled := e.replayEnabled
		e.dedupMu.RUnlock()
		namespace := msg.SessionKey
		if msg.ChatID != "" {
			namespace = msg.ChatID
		} else if msg.ChannelKey != "" {
			namespace = msg.ChannelKey
		}
		ids := append(append([]string(nil), msg.ReplayIDs...), msg.MessageID)
		key := p.Name() + "\x00" + namespace + "\x00" + msg.MessageID
		if msg.MessageID != "" && dedup.IsDuplicate(key) {
			slog.Info("duplicate message dropped", "platform", p.Name(), "session", msg.SessionKey, "msg_id", msg.MessageID)
			return
		}
		if replayEnabled {
			// Records written by earlier versions must also suppress a replay
			// after restart; new deliveries use the dedicated durable claim below.
			if prior, ok := e.taskStatuses.Get(msg.SessionKey, msg.MessageID); ok {
				slog.Info("accepted task replay dropped", "platform", p.Name(), "session", msg.SessionKey,
					"msg_id", msg.MessageID, "phase", prior.Phase)
				return
			}
			claimed, err := e.replayClaims.claimBatch(p.Name(), namespace, msg.SessionKey, msg.UserID, ids)
			if err != nil {
				slog.Error("message admission failed closed", "platform", p.Name(), "session", msg.SessionKey, "error", err)
				// Keep the read-only recovery view available when the replay ledger
				// is unavailable. It cannot create a task or enqueue work.
				if strings.TrimSpace(msg.Content) == "/status" {
					e.cmdStatus(p, msg)
					return
				}
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMessageAdmissionUnavailable))
				return
			}
			if !claimed {
				slog.Info("durable duplicate message dropped", "platform", p.Name(), "session", msg.SessionKey, "msg_id", msg.MessageID)
				return
			}
			if strict, ok := p.(StrictInboundAdmissionPlatform); ok && strict.RequiresStrictInboundAdmission() && msg.ProviderTimestampAbsent {
				msg.strictLegacyClaimed = true
			}
		}
	}

	// Arrival logging and the message.received hook run once per platform
	// delivery, here, so engine-internal re-dispatches (voice after
	// transcription) don't fire them a second time.
	slog.Info("message received",
		"platform", msg.Platform, "msg_id", msg.MessageID,
		"session", msg.SessionKey, "user", msg.UserName,
		"content_len", len(msg.Content),
		"has_images", len(msg.Images) > 0, "has_audio", msg.Audio != nil, "has_files", len(msg.Files) > 0,
	)
	// DEBUG: full message content for in-depth debugging (release-gate testing).
	// Gated behind DEBUG level so production INFO logs don't leak user text.
	if slog.Default().Enabled(e.ctx, slog.LevelDebug) {
		slog.Debug("message content",
			"platform", msg.Platform, "msg_id", msg.MessageID,
			"session", msg.SessionKey, "user", msg.UserName,
			"content", previewText(msg.Content, 500),
		)
	}

	e.hooks.Emit(HookEvent{
		Event:      HookEventMessageReceived,
		SessionKey: msg.SessionKey,
		Platform:   msg.Platform,
		UserID:     msg.UserID,
		UserName:   msg.UserName,
		Content:    msg.Content,
		// Not yet merged into Content (below): a reply that only
		// mentions the bot carries its whole request here.
		ExtraContent: msg.ExtraContent,
	})
	e.processMessage(p, msg)
}

// processMessage handles an inbound message after handleMessage has applied
// retry dedup, arrival logging and the message.received hook. Engine-internal
// re-dispatches of the same delivery (e.g. a voice message after
// transcription) enter here so they are neither dropped as duplicates of
// themselves nor reported as a second arrival.
func (e *Engine) processMessage(p Platform, msg *Message) {
	// Voice message: transcribe to text first
	if msg.Audio != nil {
		// If STT is configured, use it for transcription (more accurate)
		if e.speech.Enabled && e.speech.STT != nil {
			e.handleVoiceMessage(p, msg)
			return
		}
		// Fallback: use platform-provided recognition text if available
		if msg.Content == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgVoiceNotEnabled))
			return
		}
		// Use platform recognition with a hint, then continue processing
		slog.Info("using platform-provided voice recognition",
			"platform", msg.Platform, "content_len", len(msg.Content))
		if msg.FromVoice {
			// Use platform name as parameter for the message
			// Capitalize first letter for better presentation
			if platformName := msg.Platform; len(platformName) > 0 {
				// Safe capitalization that handles multi-word names
				r := []rune(platformName)
				if len(r) > 0 {
					r[0] = []rune(strings.ToUpper(string(r[0])))[0]
				}
				platformName = string(r)
				e.send(p, msg.ReplyCtx, e.i18n.Tf(MsgVoiceUsingPlatformRecognition, platformName))
			}
		}
		// Continue processing with the platform-provided text content
	}

	content := strings.TrimSpace(msg.Content)
	// A claimed STT continuation is a prompt. Command and control flows can
	// send directly to an agent before the receipt's final handoff check.
	strictVoicePrompt := msg.committedVoiceReceipt != nil
	if content == "" && msg.ExtraContent == "" && len(msg.Images) == 0 && len(msg.Files) == 0 && msg.Location == nil {
		return
	}

	// Resolve aliases on user text BEFORE merging ExtraContent, so reply
	// quotes and platform context survive alias resolution (PR #420 fix).
	content = e.resolveAlias(content)
	if msg.ExtraContent != "" {
		if content == "" {
			msg.Content = msg.ExtraContent
		} else {
			msg.Content = msg.ExtraContent + "\n" + content
		}
	} else {
		msg.Content = content
	}

	// Rate limit check (per-user role-based, then global fallback)
	if !e.checkRateLimit(msg) {
		slog.Info("message rate limited",
			"session", msg.SessionKey, "user_id", msg.UserID, "user", msg.UserName)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRateLimited))
		return
	}

	// Banned words check (skip for slash commands and ! shell shortcut)
	if strictVoicePrompt || (!strings.HasPrefix(content, "/") && !strings.HasPrefix(content, "!")) {
		if word := e.matchBannedWord(content); word != "" {
			slog.Info("message blocked by banned word", "word", word, "user", msg.UserName)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBannedWordBlocked))
			return
		}
	}

	// Multi-workspace resolution
	var wsAgent Agent
	var wsSessions *SessionManager
	var resolvedWorkspace string
	if e.multiWorkspace {
		if !strictVoicePrompt {
			e.migrateLegacyWorkspaceBindings(msg)
		}
		// Workspace management can repair an unavailable binding. Dispatch
		// through the ordinary role/command gates before resolving or starting
		// its current agent, which may be exactly what the user needs to fix.
		if !strictVoicePrompt && strings.HasPrefix(content, "/") {
			parts := splitCommandArgs(content)
			cmdID := matchPrefix(strings.ToLower(strings.TrimPrefix(parts[0], "/")), builtinCommands)
			if cmdID == "workspace" || cmdID == "ws" {
				channelKey := e.effectiveWorkspaceChannelKey(msg)
				e.initFlowsMu.Lock()
				delete(e.initFlows, channelKey)
				e.initFlowsMu.Unlock()
				if e.handleCommand(p, msg, content) {
					return
				}
			}
		}
	}
	if forcedWorkDir := e.sendWorkDirForSession(msg.SessionKey); forcedWorkDir != "" {
		e.bindSendWorkDir(msg.SessionKey, forcedWorkDir)
		var err error
		wsAgent, wsSessions, err = e.getOrCreateWorkspaceAgent(forcedWorkDir)
		if err != nil {
			slog.Error("failed to create send work_dir agent", "work_dir", forcedWorkDir, "err", err)
			e.reply(p, msg.ReplyCtx, fmt.Sprintf("Failed to initialize workspace: %v", err))
			return
		}
		resolvedWorkspace = forcedWorkDir
	} else if e.multiWorkspace {
		channelID := effectiveChannelID(msg)
		channelKey := e.effectiveWorkspaceChannelKey(msg)
		workspace, channelName, err := e.resolveWorkspace(p, channelID)
		if err != nil {
			slog.Error("workspace resolution failed", "err", err)
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
			return
		}
		if workspace == "" {
			if strictVoicePrompt {
				return // a committed transcript cannot run workspace init before Agent handoff
			}
			// No workspace — handle init flow (unless it's a /workspace command)
			if !strings.HasPrefix(content, "/workspace") && !strings.HasPrefix(content, "/ws ") {
				if e.handleWorkspaceInitFlow(p, msg, channelName) {
					return
				}
			} else {
				// Workspace command bypassed the init flow; clean up any stale flow
				// so it doesn't interfere if the channel becomes unbound again later.
				e.initFlowsMu.Lock()
				delete(e.initFlows, channelKey)
				e.initFlowsMu.Unlock()
			}
			// If init flow didn't consume, only workspace commands work
			if !strings.HasPrefix(content, "/") {
				return
			}
		} else {
			// Touch for idle tracking
			if ws := e.workspacePool.Get(workspace); ws != nil {
				ws.Touch()
			}

			var effectiveWorkspace string
			wsAgent, wsSessions, _, effectiveWorkspace, err = e.workspaceContext(workspace, msg.SessionKey)
			if err != nil {
				slog.Error("failed to create workspace agent", "workspace", workspace, "err", err)
				e.reply(p, msg.ReplyCtx, fmt.Sprintf("Failed to initialize workspace: %v", err))
				return
			}
			// /dir stores its override under "<workspace>:<laneKey>". Resolve
			// the foreground lane first, then re-resolve the workspace context
			// with that key so the agent, workdir and interactive key all agree
			// (lane 1 is the base key and needs no second pass).
			if wsSessions != nil {
				if msg.LaneKey == "" {
					lane := wsSessions.ForegroundLane(msg.SessionKey)
					msg.LaneKey = lane.Key
					msg.LaneID = lane.ID
					if lane.Workspace == "" {
						wsSessions.SetLaneWorkspace(lane.Key, effectiveWorkspace)
					}
				}
				if laneKey := e.messageLaneKey(msg); laneKey != "" && laneKey != msg.SessionKey {
					wsAgent, wsSessions, _, effectiveWorkspace, err = e.workspaceContext(workspace, laneKey)
					if err != nil {
						slog.Error("failed to create lane workspace agent", "workspace", workspace, "lane_key", laneKey, "err", err)
						e.reply(p, msg.ReplyCtx, fmt.Sprintf("Failed to initialize workspace: %v", err))
						return
					}
				}
			}
			resolvedWorkspace = effectiveWorkspace
		}
	}

	// Select session manager and agent based on workspace mode
	sessions := e.sessions
	agent := e.agent
	if resolvedWorkspace != "" && wsSessions != nil {
		sessions = wsSessions
		agent = wsAgent
	}

	// Resolve the chat's foreground conversation lane. Each /bg lane owns an
	// independent Session/AgentSession/busy lock, so this message must land on
	// the foreground lane while background lanes keep running under their own
	// keys. msg.SessionKey deliberately stays the platform chat identity: reply
	// context reconstruction, dedup and cron/timer storage depend on it.
	//
	// A voice re-dispatch reuses the same Message (and therefore LaneKey), so
	// it keeps the lane that was foreground when the voice arrived.
	if msg.LaneKey == "" {
		lane := sessions.ForegroundLane(msg.SessionKey)
		msg.LaneKey = lane.Key
		msg.LaneID = lane.ID
		if lane.Workspace == "" && resolvedWorkspace != "" {
			sessions.SetLaneWorkspace(lane.Key, resolvedWorkspace)
		}
	}
	laneKey := e.messageLaneKey(msg)
	interactiveKey := laneKey
	if resolvedWorkspace != "" && wsSessions != nil {
		interactiveKey = resolvedWorkspace + ":" + laneKey
	}

	if !strictVoicePrompt && strings.HasPrefix(content, ResumeChoicePrefix) {
		e.handleResumeChoice(p, msg, content, interactiveKey, resolvedWorkspace, sessions, agent)
		return
	}

	if !strictVoicePrompt && strings.HasPrefix(content, "/") {
		if e.handleCommand(p, msg, content) {
			return
		}
		// Unrecognized slash command — fall through to agent as normal message
	}

	if !e.activeSessionOwned(sessions, laneKey) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
		return
	}

	// Permission responses bypass the session lock.
	// Must be after workspace resolution so interactiveKey is correct.
	// A web message aimed at a session that is not active answers that
	// session's side run, never a prompt of the chat's active turn.
	// After a /switch to that session its web turn still runs under the
	// side-run key, so answers sent with it picked keep going there.
	answerKey := interactiveKey
	if msg.TargetSessionID != "" {
		webKey := interactiveKey + webSideRunMarker + msg.TargetSessionID
		if msg.TargetSessionID != sessions.ActiveSessionID(laneKey) || e.hasInteractiveState(webKey) {
			answerKey = webKey
		}
	}
	var userInputHandled bool
	questionContent := content
	if !strictVoicePrompt {
		content, userInputHandled = e.handleAsyncUserInput(p, msg, content, answerKey, sessions)
	}
	if userInputHandled {
		return
	}
	if content != questionContent {
		// A composed answer is agent input, even when the question begins
		// with a command prefix.
		msg.Content = content
		e.dispatchAgentMessage(p, msg, agent, sessions, interactiveKey, resolvedWorkspace)
		return
	}
	if !strictVoicePrompt && e.handlePendingPermission(p, msg, content, answerKey) {
		return
	}

	// "!" prefix: treat as shell command (same as /shell)
	// Placed after permission handling so "!yes" doesn't hijack permission responses.
	if !strictVoicePrompt && strings.HasPrefix(content, "!") {
		shellCmd := strings.TrimSpace(content[1:])
		if shellCmd != "" {
			// Check disabled / admin just like handleCommand does for "shell"
			e.userRolesMu.RLock()
			disabledCmds := e.disabledCmds
			urm := e.userRoles
			e.userRolesMu.RUnlock()
			if urm != nil {
				if role := urm.ResolveRole(msg.UserID); role != nil {
					disabledCmds = role.DisabledCmds
				}
			}
			if disabledCmds["shell"] {
				e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandDisabled), "!"))
				return
			}
			if !e.isAdmin(msg.UserID) {
				e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "!"))
				return
			}
			slog.Info("audit: command_executed",
				"user_id", msg.UserID, "platform", msg.Platform,
				"project", e.name, "command", "shell")
			e.cmdShell(p, msg, "/shell "+shellCmd)
			return
		}
	}

	// Pending provider add (card-driven multi-step flow)
	if !strictVoicePrompt && e.handlePendingProviderAdd(p, msg, content, interactiveKey) {
		return
	}

	if e.rejectUncertainSteer(p, msg, interactiveKey) {
		return
	}
	e.dispatchAgentMessage(p, msg, agent, sessions, interactiveKey, resolvedWorkspace)
}

// dispatchAgentMessage starts or queues a prompt after inbound checks. An async
// answer has already passed those checks and must not consume another request.
func (e *Engine) dispatchAgentMessage(p Platform, msg *Message, agent Agent, sessions *SessionManager, interactiveKey, resolvedWorkspace string) {
	laneKey := e.messageLaneKey(msg)
	if msg.committedVoiceReceipt == nil && msg.committedInboundReceipt == nil && e.discardStaleUserMessageIfNeeded(interactiveKey, msg) {
		return
	}

	if msg.TargetSessionID != "" && msg.TargetSessionID != sessions.ActiveSessionID(laneKey) {
		e.runTargetSessionTurn(p, msg, agent, sessions, interactiveKey, resolvedWorkspace)
		return
	}

	session := sessions.GetOrCreateActive(laneKey)
	chatID := msg.ChatID
	if chatID == "" {
		chatID = msg.ChannelID
	}
	sessions.UpdateUserIdentity(msg.SessionKey, UserMeta{
		UserID: msg.UserID, UserName: msg.UserName, ChatID: chatID,
		ChatName: msg.ChatName, ChatType: msg.ChatType,
	})
	if e.autoNameSessions.Load() {
		sessions.ApplyAutoName(session, sessionAutoName(msg))
	}
	// Ensure an interactiveState entry exists before taking the session lock.
	// Without this, concurrent messages can observe the session as busy during
	// startup but still find no state to queue into.
	e.ensureInteractiveStateForQueueing(interactiveKey, p, msg.ReplyCtx)
	var lockGen uint64
	if gen, locked := session.TryLock(); locked {
		lockGen = gen
		if e.isInteractiveCanceling(interactiveKey) {
			session.UnlockWithoutUpdate(lockGen)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
			return
		}
	} else {
		// The session was picked in the web UI and made active (/switch)
		// while its web turn runs. That turn drains only its own key, so a
		// message queued here could wait for nobody.
		if e.hasInteractiveState(interactiveKey + webSideRunMarker + session.ID) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
			return
		}
		if e.stopCurrentMessageIfRecalled(interactiveKey) {
			if g, ok := e.waitForSessionLock(session, recalledStopLockWait); ok {
				lockGen = g
				goto sessionLocked
			}
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
			return
		}
		// ── busy stale-lock self-heal (custom 2026-09-12) ──────────────────
		// Agent process dead + busy flag still held = black-hole turn (leaked
		// lock). Break it and process this message in a fresh turn instead of
		// queueing into a session nobody will ever drain. Live agents never
		// hit this (Alive() gate); the held-threshold keeps us clear of
		// graceful-stop waits. An agent that is hung but still PID-alive also
		// falls through to normal queueing by design — breaking a live
		// process's lock is out of scope for this path. Lock order:
		// interactiveMu → st.mu / session.mu, never reversed.
		e.interactiveMu.Lock()
		st, hasSt := e.interactiveStates[interactiveKey]
		var agentAlive, establishedDead, canceling bool
		if hasSt && st != nil {
			st.mu.Lock()
			agentAlive = st.agentSession != nil && st.agentSession.Alive()
			establishedDead = st.agentSession != nil && !agentAlive
			canceling = st.cancelingTurns > 0
			st.mu.Unlock()
		}
		e.interactiveMu.Unlock()
		if !agentAlive && !canceling && e.staleLockBreakAfter > 0 {
			if since, broken := session.BreakStaleLock(e.staleLockBreakAfter); broken {
				heldFor := time.Since(since).Round(time.Second)
				slog.Warn("busy-stale-lock: agent process dead but lock held; broken (self-heal)",
					"session", msg.SessionKey,
					"interactive_key", interactiveKey,
					"held_for", heldFor,
				)
				// Dump only when a break actually fired: a message arriving
				// while the lock is busy-but-not-yet-breakable must not churn
				// megabyte dumps, and only the goroutine that won the break
				// writes one (same-second filename collisions are impossible).
				dumpStaleLockStacks(msg.SessionKey)
				if g, ok := session.TryLock(); ok {
					lockGen = g
					e.reply(p, msg.ReplyCtx, fmt.Sprintf("⚠️ 会话卡锁已自动恢复（进程已退出但锁未释放，挂了 %s），本条消息继续处理。", heldFor))
					goto sessionLocked
				}
			}
		}
		// ── end self-heal; queueing path below is unchanged ────────────────
		if e.busyMessageSteer.Load() && e.enqueueBusyInput(p, msg, interactiveKey, true, MsgSteerFallbackQueue, session, sessions) {
			if g, ok := session.TryLock(); ok {
				go e.drainOrphanedQueue(session, sessions, interactiveKey, agent, resolvedWorkspace, g)
			} else if establishedDead && e.staleLockBreakAfter > 0 {
				e.scheduleDeadQueueRecovery(session, sessions, st, interactiveKey, agent, resolvedWorkspace)
			}
			return
		}
		// Session is busy — try to queue the message for the running turn
		// so the agent processes it immediately after the current turn ends.
		if e.queueMessageForBusySession(p, msg, interactiveKey) {
			// Race guard: the drain loop in processInteractiveMessageWith may
			// have just finished (session unlocked) between our TryLock failure
			// and the queue append. Re-try TryLock — if it succeeds, no one is
			// draining the queue so we must start a processor ourselves.
			if g, ok := session.TryLock(); ok {
				go e.drainOrphanedQueue(session, sessions, interactiveKey, agent, resolvedWorkspace, g)
			} else if st != nil && e.staleLockBreakAfter > 0 {
				// The foreground process may die after this message is queued,
				// without closing its event stream. Arm recovery while the lock
				// is held; the timer only breaks this generation if the process
				// is dead and the queued message is still waiting.
				e.scheduleDeadQueueRecovery(session, sessions, st, interactiveKey, agent, resolvedWorkspace)
			}
			return
		}
		// Cleanup may have completed between the failed TryLock and the
		// rejected queue append. A free lock means this turn can proceed.
		if g, ok := session.TryLock(); ok {
			lockGen = g
			goto sessionLocked
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}

sessionLocked:
	if e.rejectUncertainSteer(p, msg, interactiveKey) {
		session.Unlock(lockGen)
		return
	}
	if e.isInteractiveCanceling(interactiveKey) {
		session.UnlockWithoutUpdate(lockGen)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}
	if msg.MessageID != "" && !e.taskStatuses.TransitionForActor(msg.SessionKey, msg.MessageID, msg.UserID, TaskReceived) {
		// A concurrent delivery may have passed the early replay check before
		// its peer recorded the accepted task. Only one can start a turn.
		session.Unlock(lockGen)
		return
	}
	if rotated, rgen := e.maybeAutoResetSessionOnIdle(p, msg, sessions, interactiveKey, session, lockGen); rotated != nil {
		session = rotated
		lockGen = rgen
	}
	// Record that a real user message is being processed. This keeps
	// LastUserActivity separate from UpdatedAt (bumped by every Unlock), so
	// reset_on_idle_mins is not defeated by heartbeats or unsolicited agent
	// output running between user messages (#1115).
	session.TouchUserActivity()
	// Record the lane's current question/status before the turn goroutine
	// starts. /bg can then capture a meaningful question even if it races the
	// very first agent event, and /bg list shows the task as running.
	_, bgLimit := e.backgroundSettings()
	if !sessions.beginLaneTurn(laneKey, msg.Content, bgLimit) {
		session.Unlock(lockGen)
		e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		e.reply(p, msg.ReplyCtx, e.backgroundLimitMessage())
		return
	}

	// Ensure an interactiveState entry exists before launching the async
	// processor so messages arriving during session startup can be queued
	// instead of dropped (issue #565). This is still needed after idle auto-
	// reset because cleanupInteractiveState may remove the early placeholder.
	e.ensureInteractiveStateForQueueing(interactiveKey, p, msg.ReplyCtx)
	e.noteUserMessageAccepted(interactiveKey, msg.UserMessageTimeMs)
	runMessageAccepted(msg)
	slog.Debug("user message accepted for processing",
		"platform", msg.Platform,
		"session", msg.SessionKey,
		"interactive_key", interactiveKey,
		"msg_id", msg.MessageID,
		"msg_create_time_ms", msg.UserMessageTimeMs,
	)

	slog.Info("processing message",
		"platform", msg.Platform,
		"user", msg.UserName,
		"session", session.ID,
	)

	if msg.committedVoiceReceipt != nil {
		msg.committedVoiceReceipt.voiceTransferred = true
	}
	if msg.committedInboundReceipt != nil {
		msg.committedInboundReceipt.inboundTransferred = true
	}
	go e.processInteractiveMessageWith(p, msg, session, agent, sessions, interactiveKey, resolvedWorkspace, msg.SessionKey, laneKey, lockGen)
}

// webSideRunMarker separates the interactive key of a web side run from the
// chat's own key: "<interactiveKey>#web:<sessionID>".
const webSideRunMarker = "#web:"

// sideRunMarkers are the interactive-key suffix markers of turns that run
// beside a chat's active session. Permission and question callbacks only
// carry the chat's key, so they fall back to these.
var sideRunMarkers = []string{"#cron:", webSideRunMarker}

// hasInteractiveState reports whether a live interactive state exists for key.
func (e *Engine) hasInteractiveState(key string) bool {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	_, ok := e.interactiveStates[key]
	return ok
}

// runTargetSessionTurn runs msg in msg.TargetSessionID, a session of
// msg.SessionKey that is not the active one. It works like a cron side run:
// the turn gets its own agent process under "<key>#web:<sessionID>", so the
// active session and its process stay untouched, and the process is closed
// when the turn ends. A second message for the same session while it is busy
// is refused, not queued.
func (e *Engine) runTargetSessionTurn(p Platform, msg *Message, agent Agent, sessions *SessionManager, interactiveKey, workspaceDir string) {
	var target *Session
	for _, s := range sessions.ListSessions(msg.SessionKey) {
		if s.ID == msg.TargetSessionID {
			target = s
			break
		}
	}
	if target == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTargetSessionNotFound))
		return
	}
	lockGen, locked := target.TryLock()
	if !locked {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}
	if sessions.ActiveSessionID(e.messageLaneKey(msg)) == target.ID {
		// Switched to this session between the check in processMessage and
		// the lock. A side run would now hold the active session's lock
		// before its state exists, so a chat message could queue behind a
		// turn that never drains it. Rare; ask the user to send again.
		target.Unlock(lockGen)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}
	if msg.MessageID != "" && !e.taskStatuses.TransitionForActor(msg.SessionKey, msg.MessageID, msg.UserID, TaskReceived) {
		target.Unlock(lockGen)
		return
	}
	target.TouchUserActivity()
	runMessageAccepted(msg)
	if msg.committedVoiceReceipt != nil {
		msg.committedVoiceReceipt.voiceTransferred = true
	}
	if msg.committedInboundReceipt != nil {
		msg.committedInboundReceipt.inboundTransferred = true
	}
	iKey := interactiveKey + webSideRunMarker + target.ID
	slog.Info("processing message in selected session",
		"platform", msg.Platform, "session_key", msg.SessionKey, "session", target.ID)
	go func() {
		e.processInteractiveMessageWith(p, msg, target, agent, sessions, iKey, workspaceDir, msg.SessionKey, msg.SessionKey, lockGen)
		e.cleanupInteractiveState(iKey)
	}()
}

// scheduleDeadQueueRecovery covers a dead foreground turn that never releases
// its lock. The generation and state checks prevent a late timer from breaking
// a newer turn or a replacement agent session.
func (e *Engine) scheduleDeadQueueRecovery(session *Session, sessions *SessionManager, expected *interactiveState, interactiveKey string, agent Agent, workspaceDir string) {
	gen, since := session.busyLockSnapshot()
	if gen == 0 || since.IsZero() {
		return
	}
	wait := time.Until(since.Add(e.staleLockBreakAfter)) + time.Millisecond
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	go func() {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-e.ctx.Done():
				return
			case <-timer.C:
			}
			e.interactiveMu.Lock()
			state := e.interactiveStates[interactiveKey]
			if state != expected {
				e.interactiveMu.Unlock()
				return
			}
			state.mu.Lock()
			currentGen, _ := session.busyLockSnapshot()
			queued := len(state.pendingMessages) > 0 || state.queuedDispatch != nil
			dead := state.agentSession != nil && !state.agentSession.Alive() && state.cancelingTurns == 0
			var broken bool
			if queued && dead && currentGen == gen {
				_, broken = session.breakStaleLockIfGeneration(e.staleLockBreakAfter, gen)
			}
			state.mu.Unlock()
			e.interactiveMu.Unlock()
			if broken {
				slog.Warn("dead session queue lock recovered after grace period", "session", interactiveKey)
				if nextGen, ok := session.TryLock(); ok {
					e.drainOrphanedQueue(session, sessions, interactiveKey, agent, workspaceDir, nextGen)
				}
				return
			}
			if !queued || currentGen != gen {
				return
			}
			// No dead process has been confirmed yet. It can die later
			// without closing Events, so keep watching this lock generation.
			// The threshold was already reached; bound detection delay to five
			// seconds without changing the minimum time before a lock breaks.
			recheckAfter := e.staleLockBreakAfter
			if recheckAfter > 5*time.Second {
				recheckAfter = 5 * time.Second
			}
			timer.Reset(recheckAfter)
		}
	}()
}

func runMessageAccepted(msg *Message) {
	if msg == nil || msg.OnAccepted == nil {
		return
	}
	callback := msg.OnAccepted
	msg.OnAccepted = nil
	callback()
}

func (e *Engine) maybeAutoResetSessionOnIdle(p Platform, msg *Message, sessions *SessionManager, interactiveKey string, session *Session, lockGen uint64) (*Session, uint64) {
	if e.resetOnIdle <= 0 || session == nil {
		return nil, 0
	}

	hasBackend := session.GetAgentSessionID() != ""
	hasHistory := len(session.GetHistory(1)) > 0
	if !hasBackend && !hasHistory {
		return nil, 0
	}

	// Prefer LastUserActivity for idle tracking: it is only updated on actual
	// user messages, so heartbeats and unsolicited agent output don't prevent
	// idle reset from firing (#1115). Fall back to UpdatedAt for sessions
	// created before this field was introduced.
	lastActive := session.GetLastUserActivity()
	if lastActive.IsZero() {
		lastActive = session.GetUpdatedAt()
	}
	// Issue #1731: when the user has explicitly chosen this session via
	// /switch (or any other intentional selection), the idle baseline is the
	// explicit-activation time, not the last message in the session — otherwise
	// the first message after /switch into a long-idle session would be
	// wrongly rotated away. ExplicitActivationTTL caps how long that
	// exemption can last so a long-abandoned session cannot permanently
	// occupy the active slot.
	if explicitAt := session.GetExplicitActivatedAt(); !explicitAt.IsZero() {
		switch {
		case lastActive.IsZero() || explicitAt.After(lastActive):
			lastActive = explicitAt
		case time.Since(explicitAt) > ExplicitActivationTTL:
			// Explicit activation has expired — fall back to the standard
			// idle baseline so the session can finally be rotated.
			// lastActive is already set above.
		}
	}
	if lastActive.IsZero() || time.Since(lastActive) < e.resetOnIdle {
		return nil, 0
	}

	slog.Info("auto-resetting idle session",
		"session_key", msg.SessionKey,
		"session_id", session.ID,
		"idle_for", time.Since(lastActive),
		"threshold", e.resetOnIdle,
	)

	// Check if the old session has an agent process that needs graceful
	// shutdown. If so, tell the user we're wrapping up before blocking.
	e.interactiveMu.Lock()
	state, hasState := e.interactiveStates[interactiveKey]
	hasAgent := hasState && state != nil && state.agentSession != nil && state.agentSession.Alive()
	e.interactiveMu.Unlock()

	if hasAgent {
		// Notify the user before the potentially long close. The close
		// returns as soon as the process exits (usually seconds), but
		// Stop hooks can take up to 120s.
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionClosingGraceful))
	}

	// Lock the replacement session BEFORE releasing the old one (#1847 /
	// #1832). If the new lock fails we must return with the old session
	// still locked — the caller assumes the session it passed in stays
	// locked when we return nil. Releasing first allowed concurrent turns
	// on one session. Generation counters (#1838) are used for the unlock.
	newSession := sessions.NewSession(e.messageLaneKey(msg), "")
	newGen, ok := newSession.TryLock()
	if !ok {
		slog.Error("failed to lock new session after idle auto-reset; keeping the current session locked",
			"session_key", msg.SessionKey, "new_session", newSession.ID)
		return nil, 0
	}

	// New session is locked — now safe to release the old one.
	e.cleanupInteractiveState(interactiveKey)
	session.UnlockWithoutUpdate(lockGen)

	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSessionAutoResetIdle, int(e.resetOnIdle/time.Minute)))
	return newSession, newGen
}

// queueMessageForBusySession queues a message for later delivery when the
// session is busy. The message is NOT sent to agent stdin at queue time;
// the event loop sends it after the current turn's EventResult is received.
// Returns true if the message was successfully queued, false otherwise.
func (e *Engine) queueMessageForBusySession(p Platform, msg *Message, interactiveKey string) bool {
	return e.queueMessageForBusySessionWithNotice(p, msg, interactiveKey, MsgMessageQueued)
}

// queueBusySessionMessage is queueMessageForBusySession with the reply sent
// once the message is queued. It routes through the busy-input queue so the
// steer/receipt bookkeeping stays consistent for every queued message.
func (e *Engine) queueBusySessionMessage(p Platform, msg *Message, interactiveKey string, notice MsgKey) bool {
	return e.queueMessageForBusySessionWithNotice(p, msg, interactiveKey, notice)
}

func (e *Engine) queueMessageForBusySessionWithNotice(p Platform, msg *Message, key string, notice MsgKey) bool {
	return e.enqueueBusyInput(p, msg, key, false, notice, nil, nil)
}

// ensureInteractiveStateForQueueing creates a placeholder interactiveState
// entry if none exists. This allows messages arriving while the agent session
// is still starting up to be queued instead of dropped (issue #565).
// The placeholder has agentSession==nil; getOrCreateInteractiveStateWith will
// replace it with a fully initialized state once the agent process is spawned.
func (e *Engine) ensureInteractiveStateForQueueing(key string, p Platform, replyCtx any) {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	if state := e.interactiveStates[key]; state != nil {
		state.mu.Lock()
		// A dead-process restart keeps its queue. An explicit reset drops
		// it, so messages for the new session need a separate placeholder.
		acceptsQueued := !state.stopped || state.restartQueuedOnExit
		state.mu.Unlock()
		if acceptsQueued {
			return
		}
	}
	e.interactiveStates[key] = &interactiveState{
		platform:         p,
		replyCtx:         replyCtx,
		eventsNeedResync: true,
	}
}

// drainOrphanedQueue is called when a message was queued but the drain loop
// has already exited. It processes all pending messages in the state, similar
// to the drain loop in processInteractiveMessageWith but as a standalone
// goroutine.
func (e *Engine) drainOrphanedQueue(session *Session, sessions *SessionManager, interactiveKey string, agent Agent, workspaceDir string, lockGen uint64, expected ...*interactiveState) {
	unlocked := false

	// A drain is a turn chain: it can send prompts and persist history, so it
	// must be covered by Engine.Stop's wait. If admission is already closed,
	// release the lock the caller acquired and drop the queue.
	if !e.beginTurn() {
		session.Unlock(lockGen)
		return
	}
	defer e.endTurn()
	defer func() {
		if !unlocked {
			session.Unlock(lockGen)
		}
	}()
	if !session.ownsBusyLock(lockGen) {
		return
	}

	if gen, _ := session.busyLockSnapshot(); lockGen != 0 && gen != lockGen {
		return // /stop or stale-lock recovery has transferred ownership
	}
	if agent == nil {
		agent = e.agent
	}
	var state *interactiveState
	var waitedAgentSession AgentSession
	var hasAgentSession, dead, queued, afterRecycle bool
	for {
		if !sessionIsHeldBy(session, lockGen) {
			return
		}
		e.interactiveMu.Lock()
		state = e.interactiveStates[interactiveKey]
		if state == nil || (!afterRecycle && len(expected) > 0 && state != expected[0]) {
			e.interactiveMu.Unlock()
			return
		}
		state.mu.Lock()
		if afterRecycle && state.busySession != session {
			state.mu.Unlock()
			e.interactiveMu.Unlock()
			return
		}
		if state.stopped || state.cancelingTurns > 0 || (state.busySession != nil && state.busySession != session) {
			state.mu.Unlock()
			e.interactiveMu.Unlock()
			return
		}
		hasAgentSession = state.agentSession != nil
		dead = !hasAgentSession || !state.agentSession.Alive()
		if !dead {
			var fgDone chan struct{}
			var fgCancel context.CancelFunc
			var fgTurnCancel context.CancelFunc
			var fgSession *Session
			var fgLockGen uint64
			if state.fgEventsDone != nil {
				fgDone = state.fgEventsDone
				fgCancel = state.fgEventsCancel
				fgSession = state.fgEventsSession
				fgLockGen = state.fgEventsLockGen
			} else if state.fgTurnDone != nil {
				fgDone = state.fgTurnDone
				fgCancel = state.fgTurnCancel
				fgSession = state.fgTurnSession
				fgLockGen = state.fgTurnLockGen
			}
			if fgDone != nil {
				if !isForegroundLoopRetired(fgSession, fgLockGen, session, lockGen) {
					state.mu.Unlock()
					e.interactiveMu.Unlock()
					return
				}
				if state.fgTurnDone != nil && isForegroundLoopRetired(state.fgTurnSession, state.fgTurnLockGen, session, lockGen) {
					fgTurnCancel = state.fgTurnCancel
				}
				if fgCancel != nil {
					fgCancel()
				}
				if fgTurnCancel != nil {
					fgTurnCancel()
				}
				pendingPerm := state.pending
				state.pending = nil
				state.mu.Unlock()
				e.interactiveMu.Unlock()
				if !e.stopForegroundEventsWait(nil, fgDone, pendingPerm) {
					if !sessionIsHeldBy(session, lockGen) {
						return
					}
					slog.Warn("previous foreground event loop did not exit before orphaned queue drain; recycling session",
						"session_key", interactiveKey)
					if !e.cleanupInteractiveStateForRestartForLockGen(interactiveKey, state, session, lockGen) {
						if !sessionIsHeldBy(session, lockGen) {
							return
						}
					}
					expected = nil
					afterRecycle = true
				}
				continue
			}
			if state.hasUnsolicitedReaderLocked() {
				state.mu.Unlock()
				e.interactiveMu.Unlock()
				res := e.stopUnsolicitedReaderForLockGen(state, session, lockGen)
				if res == unsolicitedStopLostLock {
					return
				}
				if res == unsolicitedStopTimedOut {
					slog.Warn("unsolicited reader did not exit before orphaned queue drain; recycling session",
						"session_key", interactiveKey)
					if !e.cleanupInteractiveStateForRestartForLockGen(interactiveKey, state, session, lockGen) {
						if !sessionIsHeldBy(session, lockGen) {
							return
						}
					}
					expected = nil
					afterRecycle = true
				}
				continue
			}
			if state.agentSession != nil && state.agentSession != waitedAgentSession {
				if waiter, isWaiter := state.agentSession.(TurnSettlementWaiter); isWaiter {
					waitedAgentSession = state.agentSession
					state.mu.Unlock()
					e.interactiveMu.Unlock()
					if err := waiter.WaitCancelledTurnSettled(e.ctx); err != nil {
						if !sessionIsHeldBy(session, lockGen) {
							return
						}
						slog.Warn("cancelled turn did not settle before orphaned queue drain; recycling session",
							"session_key", interactiveKey, "error", err)
						if !e.cleanupInteractiveStateForRestartForLockGen(interactiveKey, state, session, lockGen) {
							if !sessionIsHeldBy(session, lockGen) {
								return
							}
						}
						expected = nil
						afterRecycle = true
					}
					continue
				}
			}
		}
		state.mu.Unlock()
		e.interactiveMu.Unlock()
		break
	}
	e.sealBusySteerHandoff(state)
	if e.dropQueueForUncertainSteer(state) {
		return
	}
	state.mu.Lock()
	hasAgentSession = state.agentSession != nil
	dead = !hasAgentSession || !state.agentSession.Alive()
	queued = len(state.pendingMessages) > 0 || state.queuedDispatch != nil
	state.mu.Unlock()
	if dead {
		if !queued {
			return
		}
		if hasAgentSession {
			if !e.cleanupInteractiveStateForRestartForLockGen(interactiveKey, state, session, lockGen) {
				return
			}
			e.interactiveMu.Lock()
			state = e.interactiveStates[interactiveKey]
			e.interactiveMu.Unlock()
			if state == nil {
				return
			}
		}
		// The old foreground turn has released the session lock. Start a
		// fresh process for the first queued message; the new state adopts
		// the rest of the queue and drains it in order.
		state.mu.Lock()
		if len(state.pendingMessages) == 0 || (hasAgentSession && state.busySession != session) {
			state.mu.Unlock()
			return
		}
		first := state.pendingMessages[0]
		state.pendingMessages = state.pendingMessages[1:]
		state.mu.Unlock()
		if !session.ownsBusyLock(lockGen) {
			state.mu.Lock()
			state.pendingMessages = append([]queuedMessage{first}, state.pendingMessages...)
			state.mu.Unlock()
			return
		}
		if !e.waitBusyInputAccepted(state, first) {
			return
		}
		if !session.ownsBusyLock(lockGen) {
			return
		}
		// Defensive: no already-accepted run may become a fresh prompt.
		if first.alreadySent {
			e.replyBusyInput(first, MsgSteerRunInterrupted)
			e.drainOrphanedQueue(session, sessions, interactiveKey, agent, workspaceDir, lockGen)
			unlocked = true
			return
		}
		msg := &Message{MessageID: first.messageID, Platform: first.msgPlatform,
			SessionKey: first.msgSessionKey, ChannelKey: first.channelKey,
			Content: first.content, Images: first.images, Files: first.files,
			FromVoice: first.fromVoice, SilentEmpty: first.silentEmpty,
			UserID: first.userID, UserName: first.userName, ReplyCtx: first.replyCtx,
			UserMessageTimeMs: first.userMessageTimeMs, SentAtMs: first.sentAtMs, committedVoiceReceipt: first.committedVoiceReceipt}
		msg.committedInboundReceipt = first.committedInboundReceipt
		// The queue belongs to a lane, which may differ from the platform chat
		// key after /bg. Keep the base key for CC_SESSION_KEY and platform
		// identity, but validate/advance the lane's Session bucket.
		ownerKey := first.msgSessionKey
		if laneKey := state.laneKeySnapshot(); laneKey != "" {
			ownerKey = laneKey
			msg.LaneKey = laneKey
		}
		e.processInteractiveMessageWith(first.platform, msg, session, agent, sessions, interactiveKey, workspaceDir, first.msgSessionKey, ownerKey, lockGen)
		unlocked = true
		return
	}

	// Stop unsolicited reader before draining — drainPendingMessages reads
	// from Events() and we must not have concurrent readers.
	if res := e.stopUnsolicitedReaderForLockGen(state, session, lockGen); res != unsolicitedStopOK {
		if res == unsolicitedStopTimedOut {
			slog.Warn("unsolicited reader did not exit before orphaned queue drain; recycling session",
				"session_key", interactiveKey)
			if e.cleanupInteractiveStateForRestartForLockGen(interactiveKey, state, session, lockGen) && sessionIsHeldBy(session, lockGen) {
				e.drainOrphanedQueue(session, sessions, interactiveKey, agent, workspaceDir, lockGen)
				unlocked = true
			}
		}
		return
	}

	state.mu.Lock()
	if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
		state.mu.Unlock()
		return
	}
	state.busySession = session
	state.mu.Unlock()

	unlocked = e.drainPendingMessages(state, session, sessions, interactiveKey, lockGen, func() {
		e.startIdleUnsolicitedReaderForLockGen(state, session, sessions, interactiveKey, workspaceDir, lockGen)
	})
}

// ──────────────────────────────────────────────────────────────
// Voice message handling
// ──────────────────────────────────────────────────────────────

func (e *Engine) handleVoiceMessage(p Platform, msg *Message) {
	if !e.speech.Enabled || e.speech.STT == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgVoiceNotEnabled))
		return
	}
	// Decide whether the original delivery is stale before asynchronous STT.
	// A voice accepted here may be transcribed after a newer text advances the
	// watermark, but a fresh-ID replay of an older voice must not bypass it.
	if msg.committedVoiceReceipt == nil && e.discardStaleUserMessageIfNeeded(e.interactiveKeyForSessionKey(msg.SessionKey), msg) {
		return
	}

	audio := msg.Audio
	if NeedsConversion(audio.Format) && !HasFFmpeg() {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgVoiceNoFFmpeg))
		return
	}

	slog.Info("transcribing voice message",
		"platform", msg.Platform, "user", msg.UserName,
		"format", audio.Format, "size", len(audio.Data),
	)
	e.send(p, msg.ReplyCtx, e.i18n.T(MsgVoiceTranscribing))

	text, err := TranscribeAudio(e.ctx, e.speech.STT, audio, e.speech.Language)
	if err != nil {
		if msg.committedVoiceReceipt != nil {
			if completionErr := e.replayClaims.finishStrictReceipt(msg.committedVoiceReceipt.id, DeliveryFailed); completionErr != nil {
				slog.Error("strict voice failure receipt update failed", "error", completionErr)
			}
		}
		slog.Error("speech transcription failed", "error", err)
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgVoiceTranscribeFailed), err))
		return
	}

	text = strings.TrimSpace(text)
	if text == "" {
		if msg.committedVoiceReceipt != nil {
			if completionErr := e.replayClaims.finishStrictReceipt(msg.committedVoiceReceipt.id, DeliveryFailed); completionErr != nil {
				slog.Error("strict voice empty receipt update failed", "error", completionErr)
			}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgVoiceEmpty))
		return
	}
	if msg.committedVoiceReceipt != nil {
		// A token only covers the original ordering decision. Access can change
		// while STT runs and must be checked again before transcript dispatch.
		if !e.strictVoiceCurrentAccess(p, msg) {
			if err := e.replayClaims.finishStrictReceipt(msg.committedVoiceReceipt.id, DeliveryNotApplicable); err != nil {
				slog.Error("strict voice access receipt update failed", "error", err)
			}
			return
		}
		if err := e.admissions.continueVoice(msg.committedVoiceReceipt); err != nil {
			return
		}
	}

	slog.Info("voice transcribed", "text_len", len(text))
	e.send(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgVoiceTranscribed), text))

	// Replace audio with transcribed text and re-dispatch
	msg.Audio = nil
	msg.Content = text
	msg.FromVoice = true
	if msg.committedVoiceReceipt != nil {
		e.processMessage(p, msg)
		return
	}
	// This delivery was received before STT began. A newer text can advance
	// the session watermark while STT runs, so its original platform timestamp
	// is no longer a valid ordering hint for the re-dispatch.
	msg.UserMessageTimeMs = 0
	e.processMessage(p, msg)
}

// ──────────────────────────────────────────────────────────────
// Permission handling
// ──────────────────────────────────────────────────────────────

func (e *Engine) handlePendingPermission(p Platform, msg *Message, content string, interactiveKey string) bool {
	iKey := interactiveKey
	if iKey == "" {
		iKey = e.interactiveKeyForMessage(msg)
	}

	var state *interactiveState
	var pending *pendingPermission
	backgroundFallback := false
	requestID, questionValue, scopedQuestion := splitSyncQuestionCallback(content)
	if scopedQuestion {
		content = questionValue
	}
	_, _, isQuestion := parseAskQuestionCallback(content)

	// A scoped button must never fall back to the foreground request if
	// the prompt is gone, even if the new prompt asks an identical question.
	if scopedQuestion {
		state, pending = e.pendingPermissionByCallbackID(msg.SessionKey, requestID)
		if pending == nil || !isQuestion {
			e.dropStaleAskQuestionCallback(p, msg, content)
			return true
		}
		goto found
	}
	if msg.IsPermissionResponse && strings.HasPrefix(content, "perm:") {
		id, action, valid := ParsePermissionButton(content)
		if !valid || id == "" {
			return true
		}
		state, pending = e.pendingPermissionByCallbackID(msg.SessionKey, id)
		if pending == nil {
			return true
		}
		requestID = id
		content = strings.ReplaceAll(action, "_", " ")
		goto found
	}
	if msg.TargetSessionID != "" && !strings.Contains(iKey, webSideRunMarker) {
		// A click from the web carries the session it was shown in; a
		// turn of that session started from the web runs under its
		// side-run key, even after the session became the active one.
		// (For a non-active pick iKey already is that side-run key.)
		if st, pd := e.lookupPending(iKey + webSideRunMarker + msg.TargetSessionID); st != nil && pd != nil {
			state, pending = st, pd
			goto found
		}
	}
	state, pending = e.lookupPending(iKey)

	if state == nil || pending == nil {
		// Fallback: cron new-per-run sessions and web side runs use
		// composite keys like "key#cron:sid" / "key#web:sid" which won't
		// match the plain sessionKey from platform permission button
		// callbacks.
		cronKeys := e.sideRunInteractiveKeys(iKey)
		// If multiple cron runs coexist for the same session, pick
		// the first with a pending permission. In practice only one
		// cron run per session should be in the pending state at a
		// time, so this loop is bounded and deterministic for the
		// expected case.
		for _, k := range cronKeys {
			// A web side run's prompt is shown only in the web view of
			// its own session (handled above via TargetSessionID). Plain
			// text typed elsewhere ("ok", "fix the bug") belongs to the
			// current conversation and must not answer it.
			if strings.Contains(k, webSideRunMarker) && !msg.IsPermissionResponse && !isQuestion {
				continue
			}
			state, pending = e.lookupPending(k)
			if state != nil && pending != nil {
				goto found
			}
		}

		// Only legacy button clicks may cross lanes. Words such as "ok"
		// and "好的" belong to the current conversation.
		if msg.IsPermissionResponse || isQuestion {
			candidates := e.pendingPermissionStates(iKey, msg.SessionKey)
			if len(candidates) == 1 {
				state = candidates[0]
				state.mu.Lock()
				pending = state.pending
				state.mu.Unlock()
				if pending != nil {
					backgroundFallback = true
					goto found
				}
			} else if len(candidates) > 1 {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgMultiplePending))
				return true
			}
		}

		// Stale platform-callback permission click (e.g. user tapped an old
		// "Allow"/"Deny" button after the session was reset, the bot was
		// restarted, or the card message ID was redelivered). Drop silently so
		// the synthesized "allow"/"deny" payload is not forwarded to the
		// agent as user input (issue #826). Only applies to permission
		// callbacks — plain text "allow"/"deny" from a real user falls
		// through to the normal message handler below.
		if msg.IsPermissionResponse {
			slog.Debug("dropping stale permission callback (no interactive state)",
				"session", msg.SessionKey, "content_len", len(content))
			return true
		}
		// Same for an AskUserQuestion option click that arrives after its
		// question was answered some other way (e.g. by a chat message), or
		// after a restart: forwarding "askq:0:1" as user input would queue
		// it for the agent as literal text.
		if isQuestion {
			e.dropStaleAskQuestionCallback(p, msg, content)
			return true
		}
		return false
	}
found:
	if !backgroundFallback && requestID == "" && (msg.IsPermissionResponse || isQuestion) {
		if others := e.pendingPermissionStates(iKey, msg.SessionKey); len(others) > 0 {
			if isQuestion {
				e.dropStaleAskQuestionCallback(p, msg, content)
			} else {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgMultiplePending))
			}
			return true
		}
	}
	if msg.IsPermissionResponse && len(pending.Questions) > 0 {
		return true
	}
	if !msg.IsPermissionResponse && !isQuestion && state.backgroundState() {
		return false
	}
	if pending.review != nil {
		if !msg.IsPermissionResponse {
			return false
		}
		return e.acceptPermissionReview(p, msg, pending, requestID != "", content)
	}
	if !promptActorAllowed(p, pending.ActorID, msg.UserID) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCardRequesterOnly))
		return true
	}
	pending.respondMu.Lock()
	defer pending.respondMu.Unlock()
	state.mu.Lock()
	current := state.pending == pending && !state.stopped
	as := state.agentSession
	state.mu.Unlock()
	if !current || as == nil {
		return true
	}

	// An option click from an AskUserQuestion card is never a permission
	// decision, and a click on an earlier question's card must not answer
	// the question being asked now.
	if qIdx, hasQIdx, ok := parseAskQuestionCallback(content); ok {
		if !pendingQuestionMatches(pending, content, qIdx, hasQIdx) {
			e.dropStaleAskQuestionCallback(p, msg, content)
			return true
		}
	}

	// AskUserQuestion: interpret user response as an answer, not a permission decision
	if len(pending.Questions) > 0 {
		// Reject empty or whitespace-only content: some platforms echo delivery
		// receipts or read-notifications as zero-length messages, and they must
		// not be accepted as answers — otherwise the tool gets empty answers
		// within ~500ms before the user has a chance to respond (#1086).
		if strings.TrimSpace(content) == "" {
			return false
		}

		curIdx := pending.CurrentQuestion
		if !matchesQuestionReply(msg, pending.QuestionQuoteID, curIdx) {
			return false
		}
		q := pending.Questions[curIdx]
		if option, ok := selectedAskQuestionOption(q, content); ok && isCustomAnswerOption(option) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgAskQuestionCustomInput))
			return true
		}
		answer := e.resolveAskQuestionAnswer(q, content)

		if pending.Answers == nil {
			pending.Answers = make(map[int]string)
		}
		pending.Answers[curIdx] = answer

		// More questions remaining — advance to next and send new card
		if curIdx+1 < len(pending.Questions) {
			pending.CurrentQuestion = curIdx + 1
			// A card click already had its card replaced in place by the
			// platform's callback response, so echoing the answer as a chat
			// message would show the same answer twice.
			if !msg.CardAnswerRendered {
				e.reply(p, msg.ReplyCtx, fmt.Sprintf("✅ %s: **%s**", q.Question, answer))
			}
			e.sendLaneQuestion(state, p, msg.ReplyCtx, pending.Questions, curIdx+1, syncQuestionID(pending), pending.QuestionQuoteID)
			return true
		}

		// All questions answered — build response and resolve
		updatedInput := buildAskQuestionResponse(pending.ToolInput, pending.Questions, pending.Answers)

		if err := as.RespondPermission(pending.RequestID, PermissionResult{
			Behavior:     "allow",
			UpdatedInput: updatedInput,
		}); err != nil {
			slog.Error("failed to send AskUserQuestion response", "error", err)
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgError), err))
		} else if !msg.CardAnswerRendered {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf("✅ %s: **%s**", q.Question, answer))
		}

		state.mu.Lock()
		state.pending = nil
		state.mu.Unlock()
		pending.resolve()
		return true
	}

	lower := strings.ToLower(strings.TrimSpace(content))

	if isApproveAllResponse(lower) {
		state.mu.Lock()
		state.approveAll = true
		state.mu.Unlock()

		if err := as.RespondPermission(pending.RequestID, PermissionResult{
			Behavior:     "allow",
			UpdatedInput: pending.ToolInput,
		}); err != nil {
			slog.Error("failed to send permission response", "error", err)
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgError), err))
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPermissionApproveAll))
		}
	} else if isAllowResponse(lower) {
		if err := as.RespondPermission(pending.RequestID, PermissionResult{
			Behavior:     "allow",
			UpdatedInput: pending.ToolInput,
		}); err != nil {
			slog.Error("failed to send permission response", "error", err)
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgError), err))
		} else if _, hasButtons := p.(InlineButtonSender); !hasButtons {
			// Platforms with native inline buttons already acknowledge the click
			// client-side (visited state); an extra text confirmation is noise.
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPermissionAllowed))
		}
	} else if isDenyResponse(lower) {
		if err := as.RespondPermission(pending.RequestID, PermissionResult{
			Behavior: "deny",
			Message:  "User denied this tool use.",
		}); err != nil {
			slog.Error("failed to send deny response", "error", err)
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPermissionDenied))
	} else {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPermissionHint))
		return true
	}

	state.mu.Lock()
	state.pending = nil
	state.mu.Unlock()
	pending.resolve()

	return true
}

// pendingPermissionStates returns every live state (except excludeKey) in the
// same platform chat that is waiting for a permission decision. /bg lanes need
// this fallback because platform permission buttons carry no request id: when
// exactly one lane is waiting we can route safely; multiple lanes require the
// explicit /bg allow|deny form. The base-key filter is mandatory: without it a
// pending permission in one chat would capture messages from every other chat
// served by the same Engine.
func (e *Engine) pendingPermissionStates(excludeKey, baseSessionKey string) []*interactiveState {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	var out []*interactiveState
	for key, state := range e.interactiveStates {
		if key == excludeKey || state == nil {
			continue
		}
		state.mu.Lock()
		hasPending := state.pending != nil && !state.stopped
		sameChat := state.baseSessionKey == baseSessionKey
		state.mu.Unlock()
		if hasPending && sameChat {
			out = append(out, state)
		}
	}
	return out
}

// pendingPermissionByCallbackID resolves a permission card click by its
// unique callback id across every same-chat lane. Without it a click on a
// background lane's card can be dropped (or misapplied) when the foreground
// lane is also waiting on a different request.
func (e *Engine) pendingPermissionByCallbackID(baseSessionKey, callbackID string) (*interactiveState, *pendingPermission) {
	if callbackID == "" {
		return nil, nil
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	for _, state := range e.interactiveStates {
		if state == nil {
			continue
		}
		state.mu.Lock()
		pending := state.pending
		match := pending != nil && !state.stopped && state.baseSessionKey == baseSessionKey && pending.CallbackID == callbackID
		state.mu.Unlock()
		if match {
			return state, pending
		}
	}
	return nil, nil
}

// lookupPending returns the interactive state and its pending permission for
// the given key, or nil/nil if the state is absent or has no pending. Caller
// must NOT hold interactiveMu.
func (e *Engine) lookupPending(iKey string) (*interactiveState, *pendingPermission) {
	e.interactiveMu.Lock()
	state := e.interactiveStates[iKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return nil, nil
	}
	state.mu.Lock()
	pending := state.pending
	state.mu.Unlock()
	return state, pending
}

// parseAskQuestionCallback recognizes the value an AskUserQuestion option
// button sends back: "askq:qIdx:optIdx", or the legacy "askq:optIdx".
// hasQIdx reports whether the question index was present. ok is false for
// anything else, including free text that merely starts with "askq:".
func parseAskQuestionCallback(content string) (qIdx int, hasQIdx bool, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(content), "askq:")
	if !found {
		return 0, false, false
	}
	parts := strings.Split(rest, ":")
	for _, part := range parts {
		if n, err := strconv.Atoi(part); err != nil || n < 0 {
			return 0, false, false
		}
	}
	switch len(parts) {
	case 1:
		return 0, false, true
	case 2:
		qIdx, _ = strconv.Atoi(parts[0])
		return qIdx, true, true
	}
	return 0, false, false
}

// splitSyncQuestionCallback strips the synchronous request binding before
// passing the question and option indices to the legacy option parser.
func splitSyncQuestionCallback(content string) (id, value string, scoped bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(content), "askq:"+syncQuestionPrefix)
	if !ok {
		return "", content, false
	}
	id, indices, _ := strings.Cut(rest, ":")
	return id, "askq:" + indices, true
}

// Caller holds pending.respondMu, which protects CurrentQuestion.
func pendingQuestionMatches(pending *pendingPermission, content string, index int, hasIndex bool) bool {
	if len(pending.Questions) == 0 || (hasIndex && index != pending.CurrentQuestion) {
		return false
	}
	_, ok := selectedAskQuestionOption(pending.Questions[pending.CurrentQuestion], content)
	return ok
}

// sideRunInteractiveKeys lists the live side-run keys (cron, web) of iKey in
// a stable order.
func (e *Engine) sideRunInteractiveKeys(iKey string) []string {
	e.interactiveMu.Lock()
	var keys []string
	for k := range e.interactiveStates {
		for _, m := range sideRunMarkers {
			if strings.HasPrefix(k, iKey+m) {
				keys = append(keys, k)
				break
			}
		}
	}
	e.interactiveMu.Unlock()
	sort.Strings(keys)
	return keys
}

// askQuestionCallbackLive reports whether an AskUserQuestion option click
// would answer the question that is waiting now. It applies the same rules
// as handlePendingPermission, so a platform can avoid rendering an answer
// that the engine is about to drop. Content that is not an option click is
// reported live.
func (e *Engine) askQuestionCallbackLive(sessionKey, content string) bool {
	base := BaseKeyForLaneKey(sessionKey)
	id, value, scoped := splitSyncQuestionCallback(content)
	qIdx, hasQIdx, ok := parseAskQuestionCallback(value)
	if !ok {
		parts := strings.Split(content, ":")
		if scoped || len(parts) != 4 || parts[0] != "askq" {
			return !scoped
		}
		state := e.findAsyncUserInputState(base, parts[1])
		if state == nil {
			return false
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		pending := state.pendingUserInput
		return pending != nil && !pending.responding && pending.id == parts[1] && pending.matches(parts)
	}
	var state *interactiveState
	var pending *pendingPermission
	if scoped {
		state, pending = e.pendingPermissionByCallbackID(base, id)
	} else {
		iKey := e.interactiveKeyForSessionKey(sessionKey)
		state, pending = e.lookupPending(iKey)
		candidates := e.pendingPermissionStates(iKey, base)
		if len(candidates) > 1 || (pending != nil && len(candidates) > 0) {
			return false
		}
		if len(candidates) == 1 {
			state = candidates[0]
			state.mu.Lock()
			pending = state.pending
			state.mu.Unlock()
		}
	}
	if pending == nil {
		return false
	}
	pending.respondMu.Lock()
	defer pending.respondMu.Unlock()
	state.mu.Lock()
	current := state.pending == pending && !state.stopped
	state.mu.Unlock()
	return current && pendingQuestionMatches(pending, value, qIdx, hasQIdx)
}

// dropStaleAskQuestionCallback tells the user that an option click arrived
// for a question that is no longer waiting for an answer, instead of passing
// the click on to the agent.
func (e *Engine) dropStaleAskQuestionCallback(p Platform, msg *Message, content string) {
	slog.Info("dropping stale ask-question callback",
		"session", msg.SessionKey, "content_len", len(content))
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgAskQuestionStale))
}

func selectedAskQuestionOption(q UserQuestion, input string) (UserQuestionOption, bool) {
	input = strings.TrimSpace(input)
	if strings.HasPrefix(input, "askq:") {
		parts := strings.Split(input, ":")
		input = parts[len(parts)-1]
	}
	if q.MultiSelect {
		for _, part := range strings.FieldsFunc(input, func(r rune) bool { return r == ',' || r == '，' || r == ' ' }) {
			if index, err := strconv.Atoi(part); err == nil && index >= 1 && index <= len(q.Options) && isCustomAnswerOption(q.Options[index-1]) {
				return q.Options[index-1], true
			}
		}
	}
	if index, err := strconv.Atoi(input); err == nil && index >= 1 && index <= len(q.Options) {
		return q.Options[index-1], true
	}
	for _, option := range q.Options {
		if strings.EqualFold(input, option.Label) {
			return option, true
		}
	}
	return UserQuestionOption{}, false
}

func isCustomAnswerOption(option UserQuestionOption) bool {
	label := strings.ToLower(strings.TrimSpace(option.Label))
	for {
		trimmed := label
		for _, suffix := range []string{"...", "…", ":", "："} {
			trimmed = strings.TrimSuffix(trimmed, suffix)
		}
		if trimmed == label {
			break
		}
		label = strings.TrimSpace(trimmed)
	}
	switch label {
	case "other", "others", "custom", "custom answer", "something else", "type your own",
		"其他", "其它", "自定义", "自由输入", "その他", "自由入力",
		"otro", "otra", "personalizado", "personalizada":
		return true
	}
	return false
}

// resolveAskQuestionAnswer converts user input into answer text.
// It handles button callbacks ("askq:qIdx:optIdx"), numeric selections ("1", "1,3"), and free text.
func (e *Engine) resolveAskQuestionAnswer(q UserQuestion, input string) string {
	input = strings.TrimSpace(input)

	// Handle card button callback: "askq:qIdx:optIdx"
	if strings.HasPrefix(input, "askq:") {
		parts := strings.SplitN(input, ":", 3)
		if len(parts) == 3 {
			if idx, err := strconv.Atoi(parts[2]); err == nil && idx >= 1 && idx <= len(q.Options) {
				return q.Options[idx-1].Label
			}
		}
		// Legacy format "askq:N"
		if len(parts) == 2 {
			if idx, err := strconv.Atoi(parts[1]); err == nil && idx >= 1 && idx <= len(q.Options) {
				return q.Options[idx-1].Label
			}
		}
	}

	// Try numeric index(es)
	if q.MultiSelect {
		parts := strings.FieldsFunc(input, func(r rune) bool { return r == ',' || r == '，' || r == ' ' })
		var labels []string
		allNumeric := true
		for _, p := range parts {
			p = strings.TrimSpace(p)
			idx, err := strconv.Atoi(p)
			if err != nil || idx < 1 || idx > len(q.Options) {
				allNumeric = false
				break
			}
			labels = append(labels, q.Options[idx-1].Label)
		}
		if allNumeric && len(labels) > 0 {
			return strings.Join(labels, ", ")
		}
	} else {
		if idx, err := strconv.Atoi(input); err == nil && idx >= 1 && idx <= len(q.Options) {
			return q.Options[idx-1].Label
		}
	}

	return input
}

// buildAskQuestionResponse constructs the updatedInput for AskUserQuestion control_response.
func buildAskQuestionResponse(originalInput map[string]any, questions []UserQuestion, collected map[int]string) map[string]any {
	result := make(map[string]any)
	for k, v := range originalInput {
		result[k] = v
	}
	answers := make(map[string]any)
	for idx, ans := range collected {
		if idx >= 0 && idx < len(questions) {
			answers[questions[idx].Question] = ans
		}
	}
	result["answers"] = answers
	return result
}

// permissionTokenSeparator reports whether r is a token boundary for
// permission keyword matching. It splits on Unicode whitespace plus the
// punctuation users typically write around an @mention or as filler in
// a chat reply, including full-width / Chinese variants.
//
// `@` is intentionally a separator so `@bot 允许` tokenises to
// ["bot", "允许"] without the keyword swallowing the mention prefix.
//
// We deliberately do not split on every Unicode punctuation rune (e.g. `'`
// inside contractions) — only the ones that show up in real IM messages
// — so unrelated words stay intact.
func permissionTokenSeparator(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '@', '＠',
		',', '，',
		'.', '。',
		'!', '！',
		'?', '？',
		':', '：',
		';', '；',
		'(', ')', '（', '）',
		'[', ']', '【', '】',
		'"', '\'', '“', '”', '‘', '’',
		'、', '·':
		return true
	}
	return false
}

// splitPermissionTokens lower-cases s and tokenises it on
// permissionTokenSeparator boundaries. Returns nil for the empty input
// so callers can range over it without a length check.
func splitPermissionTokens(s string) []string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return nil
	}
	return strings.FieldsFunc(s, permissionTokenSeparator)
}

// matchPermissionKeyword reports whether s contains any of the
// single-token keywords in `keywords`, OR equals any of the
// multi-token phrases in `phrases` (matched by joining the tokens
// with a single ASCII space, which canonicalises full-width spacing
// and adjacent @mentions).
//
// Single-token keywords are matched per-token (strict equality on a
// token boundary) so that "@bot 允许", "允许 @bot", "好的 allow" all
// match while "禁止允许这种" does NOT (it tokenises to a single
// 4-character CJK word, no token equals "允许"). Multi-token phrases
// are matched as a sequence so "@bot 允许 所有" still hits
// "允许 所有" without falling back to per-token "允许" — this is what
// keeps `/approve all` distinct from `/allow`.
func matchPermissionKeyword(s string, phrases []string, keywords []string) bool {
	tokens := splitPermissionTokens(s)
	if len(tokens) == 0 {
		return false
	}
	if len(phrases) > 0 {
		joined := strings.Join(tokens, " ")
		for _, ph := range phrases {
			if joined == ph {
				return true
			}
			// Sliding window over tokens to allow extra surrounding
			// tokens like "@bot allow all please".
			pTokens := strings.Fields(ph)
			if len(pTokens) > 1 && len(pTokens) <= len(tokens) {
				for i := 0; i+len(pTokens) <= len(tokens); i++ {
					match := true
					for j, pt := range pTokens {
						if tokens[i+j] != pt {
							match = false
							break
						}
					}
					if match {
						return true
					}
				}
			}
		}
	}
	for _, tok := range tokens {
		for _, w := range keywords {
			if tok == w {
				return true
			}
		}
	}
	return false
}

// approveAllPhrases / approveAllSingleTokens / allowKeywords / denyKeywords
// are the recognised vocabularies for permission responses. Kept as
// package-level vars so the test suite can assert the exact lists.
var (
	approveAllPhrases = []string{
		"allow all", "approve all", "yes all",
	}
	approveAllSingleTokens = []string{
		"allowall",
		"允许所有", "允许全部", "全部允许", "所有允许", "都允许", "全部同意",
	}
	allowKeywords = []string{
		"allow", "yes", "y", "ok", "approve",
		"允许", "同意", "可以", "好", "好的", "是", "确认",
	}
	denyKeywords = []string{
		"deny", "no", "n", "reject", "cancel",
		"拒绝", "不允许", "不行", "不", "否", "取消",
	}
)

// isApproveAllResponse reports whether s expresses "allow all" intent.
// Multi-token phrases (e.g. "allow all") are matched first; single-token
// CJK forms (e.g. "允许所有") are matched per-token so a leading or
// trailing @mention does not break recognition.
func isApproveAllResponse(s string) bool {
	return matchPermissionKeyword(s, approveAllPhrases, approveAllSingleTokens)
}

// isAllowResponse reports whether s expresses an "allow" intent.
// Tokenised so that group-chat replies like "@产品经理 允许" still match
// — see internal task t-20260614-ayc85z.
func isAllowResponse(s string) bool {
	return matchPermissionKeyword(s, nil, allowKeywords)
}

// isDenyResponse reports whether s expresses a "deny" intent.
// Tokenised so that group-chat replies like "@产品经理 拒绝" still match.
func isDenyResponse(s string) bool {
	return matchPermissionKeyword(s, nil, denyKeywords)
}

// ──────────────────────────────────────────────────────────────
// Interactive agent processing
// ──────────────────────────────────────────────────────────────

func (e *Engine) processInteractiveMessage(p Platform, msg *Message, session *Session, lockGen uint64) {
	laneKey := e.messageLaneKey(msg)
	e.processInteractiveMessageWith(p, msg, session, e.agent, e.sessions, e.interactiveKeyForMessage(msg), "", msg.SessionKey, laneKey, lockGen)
}

// processInteractiveMessageWith is the core interactive processing loop.
// It accepts an explicit agent, interactiveKey (for the interactiveStates map),
// and workspaceDir so that multi-workspace mode can route to per-workspace agents.
// ccSessionKey, when non-empty, is used for CC_SESSION_KEY in the agent env; otherwise interactiveKey is used.
// lockGen is the generation returned by the TryLock that acquired this turn's
// busy lock; it must be passed to every session.Unlock of this turn (custom 2026-09-12).
func (e *Engine) processInteractiveMessageWith(p Platform, msg *Message, session *Session, agent Agent, sessions *SessionManager, interactiveKey string, workspaceDir string, ccSessionKey string, sessionOwnerKey string, lockGen uint64) {
	if msg.committedVoiceReceipt != nil {
		defer e.admissions.abandonVoice(msg.committedVoiceReceipt)
	}
	if msg.committedInboundReceipt != nil {
		defer e.admissions.abandonInbound(msg.committedInboundReceipt)
	}
	// session.Unlock() is NOT deferred here — it is called explicitly in
	// the drain loop below while holding state.mu to close the race window
	// between "queue is empty" and "session unlocked". A deferred fallback
	// ensures the lock is released on early-return paths.
	unlocked := false

	// Register before touching any state. Stop closes admission under turnMu
	// and then waits for this group; a turn rejected here only releases the
	// busy lock and returns.
	if !e.beginTurn() {
		if msg != nil && msg.MessageID != "" {
			e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		}
		session.Unlock(lockGen)
		return
	}
	defer e.endTurn()
	defer func() {
		if !unlocked {
			session.Unlock(lockGen)
		}
	}()

	if e.ctx.Err() != nil {
		return
	}

	turnStart := time.Now()

	e.i18n.DetectAndSet(msg.Content)

	if !sessionIsHeldBy(session, lockGen) {
		return
	}
	// Use the agent override when available (multi-workspace mode)
	var agentOverride Agent
	if agent != e.agent {
		agentOverride = agent
	}
	state := e.getOrCreateInteractiveStateForLockGen(interactiveKey, p, msg.ReplyCtx, session, sessions, agentOverride, ccSessionKey, sessionOwnerKey, lockGen)
	if state == nil {
		e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		if sessionIsHeldBy(session, lockGen) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMessageDiscardedBySessionReset))
		}
		return // /new, /cancel, or lost session lock retired this turn before its process could start.
	}

	// Stamp the /bg lane context. Side runs (#cron:/#timer:) are not lanes even
	// when the chat uses /bg, so they must never be muted as "background",
	// marked interrupted, or attributed to a lane on cleanup.
	sideRun := strings.HasSuffix(interactiveKey, "#cron:"+session.ID) || strings.HasSuffix(interactiveKey, "#timer:"+session.ID) ||
		strings.HasSuffix(interactiveKey, webSideRunMarker+session.ID)
	laneBackground := false
	laneID := 0
	if !sideRun {
		if lane := sessions.LaneByKey(sessionOwnerKey); lane != nil {
			laneID = lane.ID
			laneBackground = !sessions.LaneIsForeground(sessionOwnerKey)
		}
	}
	state.mu.Lock()
	if sideRun {
		state.laneKey = ""
	} else {
		state.laneKey = sessionOwnerKey
	}
	state.laneID = laneID
	state.baseSessionKey = msg.SessionKey
	state.currentQuestion = truncateLaneQuestion(msg.Content)
	state.completionDelivered = false
	state.stoppedByUser = false
	state.mu.Unlock()
	state.background.Store(laneBackground)

	if !sideRun && state.startErr != nil && session.GetAgentSessionID() != "" && supportsResumeChoices(p) && msg.UserID != "" {
		e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		e.notifyDroppedQueuedMessages(state, state.startErr)
		session.Unlock(lockGen)
		unlocked = true
		e.offerResumeChoice(p, msg, state, session)
		return
	}
	// Persist only accepted messages. A turn retired during startup must not
	// leave an unanswered user entry in the old transcript. Save asynchronously
	// so disk I/O (fsync) does not block the critical path from user input to
	// agent.Send; SaveAsync serializes the snapshot-and-rename under the
	// manager's save lock, so a background write can never land after (and
	// revert) a newer snapshot.
	session.AddHistoryWithMsgID("user", msg.Content, msg.MessageID)
	sessions.SaveAsync()

	// Set workspaceDir on the state for idle reaper identification
	if workspaceDir != "" {
		state.mu.Lock()
		state.workspaceDir = workspaceDir
		state.mu.Unlock()
	}

	// Update reply context for this turn
	state.mu.Lock()
	if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
		state.mu.Unlock()
		return
	}
	if state.currentMessageID != msg.MessageID {
		state.lastRecallProbeMessageID = ""
		state.lastRecallProbeAt = time.Time{}
		state.recallProbeInFlight = false
	}
	state.platform = p
	state.replyCtx = msg.ReplyCtx
	state.currentMessageID = msg.MessageID
	state.setTurnActorLocked(msg.UserID)
	state.currentTaskSessionKey = msg.SessionKey
	state.currentTurnUserMessageTimeMs = msg.UserMessageTimeMs
	state.goalContinuations = 0
	state.deliveryLabel = msg.DeliveryLabel
	state.mu.Unlock()
	stopRecallMonitor := e.startMessageRecallMonitor(interactiveKey)
	defer stopRecallMonitor()

	if state.agentSession == nil {
		// This turn is in local history but never reached the agent.
		session.ClearAgentPrompt()
		e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		message := e.i18n.T(MsgFailedToStartAgentSession)
		var userErr UserFacingError
		if errors.As(state.startErr, &userErr) {
			if guidance := userErr.UserMessage(); guidance != "" {
				message = guidance
			}
		}
		if state.backgroundState() {
			e.finishBackgroundError(state, sessions, session, message)
		} else {
			sessions.SetLaneStatus(state.laneKeySnapshot(), LaneStatusFailed, "")
			e.reply(p, msg.ReplyCtx, message)
		}
		e.notifyDroppedQueuedMessages(state, fmt.Errorf("failed to start agent session"))
		return
	}
	e.cancelAgentSessionIdleClose(state)
	e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskRunning)
	startedEvents := false
	defer func() {
		if !startedEvents {
			e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		}
	}()

	if workspaceDir != "" && e.workspacePool != nil {
		ws := e.workspacePool.GetOrCreate(workspaceDir)
		ws.BeginTurn()
		defer ws.EndTurn()
	}

	// Stop the unsolicited reader (if running) and hand off event channel
	// ownership to this foreground turn. If the reader misses its stop bound,
	// recycle the old transport before starting the turn so two readers can
	// never share Events().
	if res := e.stopUnsolicitedReaderForLockGen(state, session, lockGen); res != unsolicitedStopOK {
		if res != unsolicitedStopTimedOut {
			return
		}
		slog.Warn("unsolicited reader did not exit before turn; recycling session", "session_key", interactiveKey)
		if !e.cleanupInteractiveStateForRestartForLockGen(interactiveKey, state, session, lockGen) {
			return
		}
		state = e.getOrCreateInteractiveStateForLockGen(interactiveKey, p, msg.ReplyCtx, session, sessions, agentOverride, ccSessionKey, sessionOwnerKey, lockGen)
		if state == nil {
			if sessionIsHeldBy(session, lockGen) {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMessageDiscardedBySessionReset))
			}
			return
		}
		state.mu.Lock()
		if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
			state.mu.Unlock()
			return
		}
		if workspaceDir != "" {
			state.workspaceDir = workspaceDir
		}
		if state.currentMessageID != msg.MessageID {
			state.lastRecallProbeMessageID = ""
			state.lastRecallProbeAt = time.Time{}
			state.recallProbeInFlight = false
		}
		state.platform = p
		state.replyCtx = msg.ReplyCtx
		state.currentMessageID = msg.MessageID
		state.setTurnActorLocked(msg.UserID)
		state.currentTaskSessionKey = msg.SessionKey
		state.currentTurnUserMessageTimeMs = msg.UserMessageTimeMs
		state.goalContinuations = 0
		state.deliveryLabel = msg.DeliveryLabel
		hasAgentSess := state.agentSession != nil
		state.mu.Unlock()
		if !hasAgentSess {
			message := e.i18n.T(MsgFailedToStartAgentSession)
			var userErr UserFacingError
			if errors.As(state.startErr, &userErr) {
				if guidance := userErr.UserMessage(); guidance != "" {
					message = guidance
				}
			}
			e.reply(p, msg.ReplyCtx, message)
			e.notifyDroppedQueuedMessages(state, fmt.Errorf("failed to start agent session"))
			return
		}
		e.cancelAgentSessionIdleClose(state)
		if e.stopUnsolicitedReaderForLockGen(state, session, lockGen) != unsolicitedStopOK {
			return
		}
	}

	// Apply per-message permission mode override (e.g. cron jobs with mode = "bypassPermissions").
	// Defer restores only when SetLiveMode succeeds for the override.
	if msg.ModeOverride != "" {
		if switcher, ok := state.agentSession.(LiveModeSwitcher); ok {
			if switcher.SetLiveMode(msg.ModeOverride) {
				defer func() {
					defaultMode := "default"
					if ma, ok := e.agent.(interface{ GetMode() string }); ok {
						if m := ma.GetMode(); m != "" {
							defaultMode = m
						}
					}
					switcher.SetLiveMode(defaultMode)
				}()
			}
		}
	}

	// Start typing indicator if platform supports it.
	// Ownership is transferred to processInteractiveEvents which manages
	// stopping/restarting it across queued message turns.
	var stopTyping func()
	if ti, ok := p.(TypingIndicator); ok && !state.backgroundState() {
		stopTyping = state.wrapTypingStop(ti.StartTyping(e.ctx, msg.ReplyCtx))
	}
	defer func() {
		// Stop typing if ownership was NOT transferred to processInteractiveEvents
		// (i.e. an early return before that call).
		if stopTyping != nil {
			stopTyping()
		}
	}()

	promptContent := e.buildSenderPrompt(msg.Content, msg.UserID, msg.UserName, msg.Platform, msg.SessionKey, msg.ChannelKey, msg.sentAtForPrompt())
	promptContent, bootstrapHistory := e.historyBootstrapPrompt(session, agent.Name(), promptContent)

	sendStart := time.Now()
	func() {
		state.mu.Lock()
		if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
			state.mu.Unlock()
			return
		}
		state.currentMessageID = msg.MessageID
		state.setTurnActorLocked(msg.UserID)
		state.currentTaskSessionKey = msg.SessionKey
		state.fromVoice = msg.FromVoice
		state.silentEmpty = msg.SilentEmpty
		state.sideText = ""
		state.turnCancelled = false
		needResync := state.eventsNeedResync
		as := state.agentSession // capture under lock to avoid race with cleanup
		state.beginMidTurnScopeLocked(e.ctx, lockGen)
		turnSendCtx := state.beginTurnSendLocked(e.ctx)
		turnBarrierCtx, turnBarrierCancel, turnBarrierDone, ownsTurnBarrier := state.acquireForegroundTurnBarrierLocked(e.ctx, session, lockGen)
		state.mu.Unlock()
		if turnBarrierDone == nil {
			return
		}
		if ownsTurnBarrier {
			defer state.releaseForegroundTurnBarrier(turnBarrierCancel, turnBarrierDone)
		}

		if needResync && as != nil {
			drainEvents(as.Events())
		}
		if turnBarrierCtx != nil && turnBarrierCtx.Err() != nil || turnSendCtx.Err() != nil || !sessionIsHeldBy(session, lockGen) {
			return
		}

		state.mu.Lock()
		state.steerStarting = true
		state.steerAdmissionClosed = true
		state.steerHandoff = true
		state.mu.Unlock()

		// Run Send concurrently with processInteractiveEvents. Some agents block inside
		// Send until the prompt turn finishes (e.g. ACP session/prompt); they may emit
		// EventPermissionRequest while blocked — the event loop must run in parallel.
		sendDone := make(chan error, 1)
		go func(agentSession AgentSession, sendCtx context.Context) {
			session.RecordAgentPrompt(promptContent, len(msg.Images) > 0 || len(msg.Files) > 0)
			err := e.sendInteractiveAgentWithContext(sendCtx, agentSession, promptContent, msg.MessageID, msg.Images, msg.Files,
				msg.committedVoiceReceipt, msg.committedInboundReceipt, p, msg.SessionKey, msg.UserID)
			if err == nil && bootstrapHistory {
				session.MarkHistoryBootstrapped(agent.Name())
				sessions.Save()
			}
			if err != nil && msg.retryResend {
				// The agent-side turn is already reverted. Drop the resend's
				// local entry too, so both sides stop before this turn, and
				// hand the text back so the user can simply send it again.
				if session.DropTrailingUserEntry(msg.Content) {
					sessions.Save()
					e.send(p, msg.ReplyCtx, e.i18n.Tf(MsgRetryResendFailed, msg.Content))
				} else {
					session.ClearAgentPrompt()
				}
			} else if err != nil {
				// The agent never got this turn, so the record must not
				// point /retry at an earlier turn with the same text.
				session.ClearAgentPrompt()
			}
			sendDone <- err
		}(as, turnSendCtx)

		startedEvents = true
		e.processInteractiveEvents(state, session, sessions, interactiveKey, msg.MessageID, turnStart, stopTyping, sendDone, msg.ReplyCtx, lockGen)
		e.settleLaneAfterTurn(state, sessions)
		if elapsed := time.Since(sendStart); elapsed >= slowAgentSend {
			slog.Warn("slow agent send", "elapsed", elapsed, "session", msg.SessionKey, "content_len", len(msg.Content))
		}
		stopTyping = nil // ownership transferred; prevent defer from double-stopping
	}()
	// A dead-process watchdog may have broken this generation and started a
	// replacement turn while the old foreground was still unwinding. Its late
	// completion must not drain or alter the replacement's queue.
	if !sessionIsHeldBy(session, lockGen) {
		return
	}
	// A dead agent's replacement inherits the session whose lock owns its
	// queue. A /new replacement has a separate turn and drains its own queue.
	e.interactiveMu.Lock()
	replacement := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if replacement != nil && replacement != state {
		replacement.mu.Lock()
		queued := replacement.busySession == session && len(replacement.pendingMessages) > 0
		replacement.mu.Unlock()
		if queued {
			e.drainOrphanedQueue(session, sessions, interactiveKey, agent, workspaceDir, lockGen, replacement)
			unlocked = true
			return
		}
	}
	if state.isStoppedOrCanceling() {
		return
	}

	// The onIdle callback arms the idle close timer under the session lock.
	// A turn that ended abnormally (error, cancel) leaves eventsNeedResync
	// set on a still-live process. That only means the next turn must resync
	// its events; the process is as idle as after a clean turn, so it gets
	// the same idle close. Otherwise every failed turn pins its process
	// forever.
	state.mu.Lock()
	live := state.agentSession != nil && state.agentSession.Alive() && !state.stopped
	alive := live && !state.eventsNeedResync
	state.mu.Unlock()
	if !alive {
		e.scheduleUnsolicitedReaderRecovery(state, session, sessions, interactiveKey, workspaceDir)
	}
	if e.drainPendingMessages(state, session, sessions, interactiveKey, lockGen, func() {
		e.startIdleUnsolicitedReaderForLockGen(state, session, sessions, interactiveKey, workspaceDir, lockGen)
		e.scheduleAgentSessionIdleClose(interactiveKey, state)
	}) {
		unlocked = true
	}
}

// getOrCreateWorkspaceAgent returns (or creates) a per-workspace agent and session manager.
// workspace must be a normalized path (from resolveWorkspace or normalizeWorkspacePath).
func (e *Engine) getOrCreateWorkspaceAgent(workspace string) (Agent, *SessionManager, error) {
	e.interactiveMu.Lock()
	if e.workspacePool == nil {
		e.workspacePool = newWorkspacePool(DefaultWorkspaceIdleTimeout)
	}
	pool := e.workspacePool
	e.interactiveMu.Unlock()

	ws := pool.GetOrCreate(workspace)
	ws.mu.Lock()
	defer ws.mu.Unlock()

	// Shutdown fence. Stop closes the workspace stores its pool sweep can see,
	// but the pool entry is inserted long before the manager underneath it is
	// built, so a caller that was paused before this point — a cron job in
	// flight but not yet admitted, for example — can resume after the sweep.
	// A store created (or reused) past this fence once admission is closed
	// would never be closed, and its first Save would recreate the persistence
	// directory Stop just tore down. Refusing here is race-free: either the
	// entry predates Stop's closing, in which case the sweep sees it and blocks
	// on ws.mu until construction finishes and closes the manager, or the
	// caller arrives after closing and is rejected.
	if e.shutdownAdmissionClosed() {
		return nil, nil, fmt.Errorf("engine %q is shutting down", e.name)
	}

	if ws.agent != nil {
		return ws.agent, ws.sessions, nil
	}

	// Create a new agent instance with this workspace's work_dir
	opts := make(map[string]any)
	// Let the agent seed its own base options (e.g. tmux session name)
	if snapshotter, ok := e.agent.(WorkspaceAgentOptionSnapshotter); ok {
		for k, v := range snapshotter.WorkspaceAgentOptions() {
			opts[k] = v
		}
	}

	// workspace-specific overrides always win
	opts["work_dir"] = workspace

	if e.projectState != nil {
		if m := e.projectState.WorkspaceModelOverride(workspace); m != "" {
			opts["model"] = m
		}
	}

	inheritedModel, inheritedProviders, inheritedActive := e.workspaceAgentSeedSnapshot()

	// Copy model from original agent if possible
	if _, ok := opts["model"]; !ok && inheritedModel != "" {
		opts["model"] = inheritedModel
	}
	// Copy permission mode
	if _, ok := opts["mode"]; !ok {
		if ma, ok := e.agent.(interface{ GetMode() string }); ok {
			if m := ma.GetMode(); m != "" {
				opts["mode"] = m
			}
		}
	}
	// Copy run_as_user (and run_as_env) for OS-level isolation. Without
	// this, per-workspace agents silently bypass the project-level
	// run_as_user config because their opts map is freshly constructed
	// above, not inherited from the project-level opts that main.go
	// already decorated. See cc-connect#496 and the cc-connect/core/runas.go
	// preamble for why run_as_user has to survive this copy.
	if _, ok := opts["run_as_user"]; !ok {
		if u := e.runAsUser(); u != "" {
			opts["run_as_user"] = u
		}
	}
	if _, ok := opts["run_as_env"]; !ok {
		if ma, ok := e.agent.(interface{ GetRunAsEnv() []string }); ok {
			if env := ma.GetRunAsEnv(); len(env) > 0 {
				opts["run_as_env"] = env
			}
		}
	}

	agent, err := CreateAgent(e.agent.Name(), opts)
	if err != nil {
		return nil, nil, fmt.Errorf("create workspace agent for %s: %w", workspace, err)
	}

	// Wire providers if original agent has them
	if len(inheritedProviders) > 0 || inheritedActive != "" {
		if ps2, ok2 := agent.(ProviderSwitcher); ok2 {
			ps2.SetProviders(inheritedProviders)
			if inheritedActive != "" {
				ps2.SetActiveProvider(inheritedActive)
			}
		}
	}

	// Create per-workspace session manager. An empty store path means "no
	// persistence" everywhere else in the session manager, so it has to mean
	// the same here: filepath.Dir("") is ".", which would otherwise drop
	// "<engine>_ws_<hash>.json" into the process working directory — that is
	// what littered core/ with test_ws_*.json during `go test ./core/`.
	h := sha256.Sum256([]byte(workspace))
	sessionFile := ""
	if storePath := e.sessions.StorePath(); storePath != "" {
		sessionFile = filepath.Join(filepath.Dir(storePath),
			fmt.Sprintf("%s_ws_%s.json", e.name, hex.EncodeToString(h[:4])))
	}
	sessions := NewSessionManager(sessionFile)
	sessions.InvalidateForAgent(agent.Name())

	ws.agent = agent
	ws.sessions = sessions
	return agent, sessions, nil
}

func (e *Engine) resolveChannelWorkDir(workspace, interactiveKey string) string {
	if e.projectState == nil {
		return workspace
	}
	override := e.projectState.WorkspaceDirOverride(interactiveKey)
	if override == "" {
		return workspace
	}
	if info, err := os.Stat(override); err == nil && info.IsDir() {
		return override
	}
	e.projectState.ClearWorkspaceDirOverride(interactiveKey)
	e.projectState.Save()
	return workspace
}

func (e *Engine) workspaceContext(workspace, sessionKey string) (Agent, *SessionManager, string, string, error) {
	interactiveKey := workspace + ":" + sessionKey
	effectiveDir := e.resolveChannelWorkDir(workspace, interactiveKey)
	wsAgent, wsSessions, err := e.getOrCreateWorkspaceAgent(effectiveDir)
	if err != nil {
		return nil, nil, "", "", err
	}
	return wsAgent, wsSessions, interactiveKey, effectiveDir, nil
}

// getOrCreateInteractiveStateWith accepts an optional agent override for multi-workspace mode.
// adoptPendingFromPlaceholder carries admission state from a startup or restart
// placeholder (or a live process being recycled for the same conversation) to
// newState. Losing the time watermark lets an older voice with a fresh message
// ID reach transcription before the new turn starts.
// Must be called under interactiveMu.
func adoptPendingFromPlaceholder(existing, newState *interactiveState) {
	if existing == nil || existing == newState {
		return
	}
	existing.mu.Lock()
	if existing.currentTurnUserMessageTimeMs > newState.currentTurnUserMessageTimeMs {
		newState.currentTurnUserMessageTimeMs = existing.currentTurnUserMessageTimeMs
	}
	if existing.lastCompletedUserMessageTimeMs > newState.lastCompletedUserMessageTimeMs {
		newState.lastCompletedUserMessageTimeMs = existing.lastCompletedUserMessageTimeMs
	}
	if existing.steerInputTimeMs > newState.steerInputTimeMs {
		newState.steerInputTimeMs = existing.steerInputTimeMs
	}
	// A dead process can leave uncertain input on its restart placeholder.
	// Replacing that placeholder must not reopen admission for the new process.
	newState.steerUncertain = newState.steerUncertain || existing.steerUncertain
	newState.steerAdmissionClosed = newState.steerAdmissionClosed || existing.steerAdmissionClosed
	newState.steerHandoff = newState.steerHandoff || existing.steerHandoff
	if existing.queuedDispatch != nil {
		newState.pendingMessages = append(newState.pendingMessages, *existing.queuedDispatch)
		existing.queuedDispatch = nil
	}
	if len(existing.pendingMessages) > 0 {
		newState.pendingMessages = append(newState.pendingMessages, existing.pendingMessages...)
		existing.pendingMessages = nil
	}
	if len(existing.committedVoiceSlots) > 0 {
		if newState.committedVoiceSlots == nil {
			newState.committedVoiceSlots = make(map[string]int64)
		}
		for key, ms := range existing.committedVoiceSlots {
			newState.committedVoiceSlots[key] = ms
		}
		existing.committedVoiceSlots = nil
	}
	if existing.lastCompletedUserMessageTimeMs > newState.lastCompletedUserMessageTimeMs {
		newState.lastCompletedUserMessageTimeMs = existing.lastCompletedUserMessageTimeMs
	}
	if existing.currentTurnUserMessageTimeMs > newState.currentTurnUserMessageTimeMs {
		newState.currentTurnUserMessageTimeMs = existing.currentTurnUserMessageTimeMs
	}
	existing.mu.Unlock()
}

// When agentOverride is non-nil it is used instead of e.agent to start the session.
// ccSessionKey, when non-empty, is used for CC_SESSION_KEY env injection; otherwise sessionKey is used.
// sessionOwnerKey is the SessionManager active bucket that supplied session;
// it can differ from both sessionKey and ccSessionKey in multi-workspace mode.
func (e *Engine) getOrCreateInteractiveStateWith(sessionKey string, p Platform, replyCtx any, session *Session, sessions *SessionManager, agentOverride Agent, ccSessionKey string, sessionOwnerKey string) *interactiveState {
	return e.getOrCreateInteractiveStateWithResumePolicyForLockGen(sessionKey, p, replyCtx, session, sessions, agentOverride, ccSessionKey, sessionOwnerKey, true, 0)
}

// Native goal operations must preserve the saved thread when resuming fails.
func (e *Engine) getOrCreateInteractiveStateWithResumePolicy(sessionKey string, p Platform, replyCtx any, session *Session, sessions *SessionManager, agentOverride Agent, ccSessionKey string, sessionOwnerKey string, allowFresh bool) *interactiveState {
	return e.getOrCreateInteractiveStateWithResumePolicyForLockGen(sessionKey, p, replyCtx, session, sessions, agentOverride, ccSessionKey, sessionOwnerKey, allowFresh, 0)
}

func (e *Engine) getOrCreateInteractiveStateForLockGen(sessionKey string, p Platform, replyCtx any, session *Session, sessions *SessionManager, agentOverride Agent, ccSessionKey string, sessionOwnerKey string, lockGen uint64) *interactiveState {
	return e.getOrCreateInteractiveStateWithResumePolicyForLockGen(sessionKey, p, replyCtx, session, sessions, agentOverride, ccSessionKey, sessionOwnerKey, true, lockGen)
}

func (e *Engine) getOrCreateInteractiveStateWithResumePolicyForLockGen(sessionKey string, p Platform, replyCtx any, session *Session, sessions *SessionManager, agentOverride Agent, ccSessionKey string, sessionOwnerKey string, allowFresh bool, lockGen uint64) *interactiveState {
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		return nil
	}
	// /stop removes the state from the map immediately but tears the process
	// down in the background. Wait that teardown out *before* taking the lock:
	// spawning now would start a second process on the same agent session ID
	// while the first one is still alive and writing to the same transcript.
	closeSettled := e.awaitSessionClose(sessionKey)

	// Global lock order: e.modelMu -> e.interactiveMu -> state.mu.
	// Holding e.modelMu across the reuse check and e.agent StartSession keeps
	// runtime config snapshots atomic against concurrent model, effort, and
	// provider mutations without ever acquiring e.modelMu inside interactiveMu.
	modelLocked := false
	unlockModel := func() {
		if modelLocked {
			modelLocked = false
			e.modelMu.Unlock()
		}
	}
	defer unlockModel()

	var state *interactiveState
	var ok bool
	var waitedAgentSession AgentSession
	var isSideRun bool
	for {
		e.modelMu.Lock()
		modelLocked = true
		e.interactiveMu.Lock()
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			e.interactiveMu.Unlock()
			unlockModel()
			return nil
		}
		// A reset can replace the Session while this turn waits for the old
		// process to close or for interactiveMu. The check must share the reset's
		// lock, otherwise an old turn can install a process after /new or /cancel.
		// One-off cron/timer sessions are side sessions, not the active chat.
		isSideRun = strings.HasSuffix(sessionKey, "#cron:"+session.ID) ||
			strings.HasSuffix(sessionKey, "#timer:"+session.ID) ||
			strings.HasSuffix(sessionKey, webSideRunMarker+session.ID)
		if !isSideRun {
			activeID := sessions.ActiveSessionID(sessionOwnerKey)
			if activeID != "" && activeID != session.ID {
				e.interactiveMu.Unlock()
				unlockModel()
				slog.Info("discarding message for retired session", "session_key", sessionOwnerKey, "retired_session", session.ID)
				return nil
			}
		}

		state, ok = e.interactiveStates[sessionKey]
		if ok && state != nil && state.agentSession != nil && state.agentSession.Alive() {
			state.mu.Lock()
			var fgDone chan struct{}
			var fgCancel context.CancelFunc
			var fgTurnCancel context.CancelFunc
			var fgSession *Session
			var fgLockGen uint64
			if state.fgEventsDone != nil {
				fgDone = state.fgEventsDone
				fgCancel = state.fgEventsCancel
				fgSession = state.fgEventsSession
				fgLockGen = state.fgEventsLockGen
			} else if state.fgTurnDone != nil {
				fgDone = state.fgTurnDone
				fgCancel = state.fgTurnCancel
				fgSession = state.fgTurnSession
				fgLockGen = state.fgTurnLockGen
			}
			if fgDone != nil {
				if !isForegroundLoopRetired(fgSession, fgLockGen, session, lockGen) {
					state.mu.Unlock()
					e.interactiveMu.Unlock()
					unlockModel()
					return nil
				}
				if state.fgTurnDone != nil && isForegroundLoopRetired(state.fgTurnSession, state.fgTurnLockGen, session, lockGen) {
					fgTurnCancel = state.fgTurnCancel
				}
				if fgCancel != nil {
					fgCancel()
				}
				if fgTurnCancel != nil {
					fgTurnCancel()
				}
				pendingPerm := state.pending
				state.pending = nil
				state.mu.Unlock()
				e.interactiveMu.Unlock()
				unlockModel()
				if !e.stopForegroundEventsWait(nil, fgDone, pendingPerm) {
					if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
						return nil
					}
					slog.Warn("previous foreground event loop did not exit before next turn; recycling session",
						"session_key", sessionKey)
					if !e.cleanupInteractiveStateForRestartForLockGen(sessionKey, state, session, lockGen) {
						if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
							return nil
						}
					}
				}
				continue
			}
			if state.hasUnsolicitedReaderLocked() {
				state.mu.Unlock()
				e.interactiveMu.Unlock()
				unlockModel()
				res := e.stopUnsolicitedReaderForLockGen(state, session, lockGen)
				if res == unsolicitedStopLostLock {
					return nil
				}
				if res == unsolicitedStopTimedOut {
					slog.Warn("unsolicited reader did not exit before next turn; recycling session",
						"session_key", sessionKey)
					if !e.cleanupInteractiveStateForRestartForLockGen(sessionKey, state, session, lockGen) {
						if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
							return nil
						}
					}
				}
				continue
			}
			state.mu.Unlock()
		}
		if ok && state != nil && state.agentSession != nil && state.agentSession.Alive() && state.agentSession != waitedAgentSession {
			if waiter, isWaiter := state.agentSession.(TurnSettlementWaiter); isWaiter {
				as := state.agentSession
				waitedAgentSession = as
				e.interactiveMu.Unlock()
				unlockModel()
				if err := waiter.WaitCancelledTurnSettled(e.ctx); err != nil {
					if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
						return nil
					}
					slog.Warn("cancelled turn did not settle before next turn; recycling session",
						"session_key", sessionKey, "error", err)
					if !e.cleanupInteractiveStateForRestartForLockGen(sessionKey, state, session, lockGen) {
						if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
							return nil
						}
					}
				}
				continue
			}
		}
		break
	}
	defer e.interactiveMu.Unlock()

	adoptionSource := state
	wantID := session.GetAgentSessionID()
	currentID := ""
	if state != nil && state.agentSession != nil {
		currentID = state.agentSession.CurrentSessionID()
		state.mu.Lock()
		sameSession := state.busySession == session
		state.mu.Unlock()
		// A process recycle preserves admission only for this conversation.
		// /new and /switch must not inherit the old conversation's watermark.
		if (wantID == "" || currentID != wantID) && (currentID != "" || !sameSession) {
			adoptionSource = nil
		}
	}
	if ok && state.agentSession != nil && state.agentSession.Alive() {
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return nil
		}
		// Verify the running agent session matches the current active session.
		// After /new or /switch the active session changes, but the old agent
		// process may still be alive. Reusing it would send messages to the
		// wrong conversation context.
		liveAgent := state.agent
		if liveAgent == nil {
			liveAgent = e.agent
		}
		wantModel, wantEffort, wantGen := e.runtimeConfigSnapshotLocked(liveAgent)
		modelOrEffortChanged := (e.isPrimaryAgent(liveAgent) && state.spawnedConfigGen != wantGen) ||
			(state.hasRuntimeConfig && (state.spawnedModel != wantModel || state.spawnedEffort != wantEffort))
		// Reuse only when the live process matches what the Session expects:
		// - IDs match (same Claude session), or
		// - the process has not reported an ID yet (startup; empty want is OK),
		// - and neither model, effort, nor runtime config generation changed.
		// If wantID is empty (/new, cleared session) but the process already has
		// a concrete ID, reusing would keep --resume context — recycle (#238).
		needRecycle := (currentID != "" && (wantID == "" || wantID != currentID)) || modelOrEffortChanged
		if !needRecycle && e.sessionModelScope() && state.sessionModel != strings.TrimSpace(session.GetModel()) {
			// model_scope = "session": the live process was started with a
			// different per-session model than this session wants.
			needRecycle = true
		}
		if !needRecycle && e.sessionModelScope() && state.sessionEffort != sessionReasoningEffortFor(liveAgent, session) {
			// Same for a per-session reasoning effort.
			needRecycle = true
		}
		if !needRecycle {
			state.mu.Lock()
			state.busySession = session
			state.mu.Unlock()
			return state
		}
		if agentOverride != nil && !e.isPrimaryAgent(liveAgent) {
			unlockModel()
		}
		// Tear down the stale agent so we start one that matches the Session below.
		slog.Info("interactive session mismatch, recycling",
			"session_key", sessionKey,
			"want_agent_session", wantID,
			"have_agent_session", currentID,
			"model_or_effort_changed", modelOrEffortChanged,
		)
		e.stopUnsolicitedReader(state)
		state.markStopped()
		// Close synchronously to prevent race condition where old agent
		// continues outputting while new agent starts (issue #327).
		_ = e.closeAgentSessionWithTimeout(sessionKey, state.agentSession, &state.harnessIDs, state.platform, state.replyCtx)
		delete(e.interactiveStates, sessionKey)
	}

	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		return nil
	}

	// Select the agent to use for this session
	agent := e.agent
	if agentOverride != nil {
		agent = agentOverride
	}
	if !e.isPrimaryAgent(agent) {
		unlockModel()
	}
	ccKey := ccSessionKey
	if ccKey == "" {
		ccKey = sessionKey
	}

	// Inject per-session env vars so the agent subprocess can call `cc-connect cron add` etc.
	if inj, ok := agent.(SessionEnvInjector); ok {
		envVars := []string{
			"CC_PROJECT=" + e.name,
			"CC_SESSION_KEY=" + ccKey,
		}
		if e.dataDir != "" {
			envVars = append(envVars, "CC_DATA_DIR="+e.dataDir)
		}
		if exePath, err := os.Executable(); err == nil {
			binDir := filepath.Dir(exePath)
			if curPath := os.Getenv("PATH"); curPath != "" {
				envVars = append(envVars, "PATH="+binDir+string(filepath.ListSeparator)+curPath)
			} else {
				envVars = append(envVars, "PATH="+binDir)
			}
		}
		inj.SetSessionEnv(envVars)
	}

	// Inject platform-specific formatting instructions into the agent's system prompt.
	// Clear the prompt first so instructions from a previous platform don't leak
	// into sessions for platforms that don't provide their own instructions.
	if ppi, ok := agent.(PlatformPromptInjector); ok {
		prompt := ""
		if fip, ok := p.(FormattingInstructionProvider); ok {
			prompt = fip.FormattingInstructions()
		}
		ppi.SetPlatformPrompt(prompt)
	}

	// Check if context is already canceled (e.g. during shutdown/restart)
	if e.ctx.Err() != nil {
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return nil
		}
		slog.Debug("skipping session start: context canceled", "session_key", sessionKey)
		newState := &interactiveState{platform: p, replyCtx: replyCtx, agent: agent, eventsNeedResync: true, busySession: session}
		adoptPendingFromPlaceholder(adoptionSource, newState)
		state = newState
		e.interactiveStates[sessionKey] = state
		return state
	}

	// Restore the agent's active provider from the session before starting a
	// new sub-process. The provider choice is persisted to disk by
	// `/provider switch`; without restoring it here, a cc-connect process
	// restart silently drops the user's choice while keeping the resumed
	// agent_session_id, producing "model X does not exist" errors when
	// the model name is sent to the wrong base_url
	// (cc-connect internal task t-20260614-qp7xnl).
	if restoreActiveProviderFromSession(agent, session) && e.isPrimaryAgent(agent) {
		e.runtimeConfigGen.Add(1)
	}

	// Resume only when we have a concrete saved agent session ID. If the session
	// is unbound, force a fresh start instead of attaching to whichever CLI
	// conversation happens to be "latest" in this workspace.
	startSessionID := session.GetAgentSessionID()
	// Cross-project session leakage guard (issue #599): if a session ID was
	// inherited from a different project's workspace (e.g. another
	// cc-connect project that happens to share a Session row), the agent
	// can detect the mismatch and we should clear the ID rather than
	// resume a conversation that has nothing to do with this project.
	if startSessionID != "" && allowFresh {
		if validator, ok := agent.(SessionIDValidator); ok && !validator.ValidateSessionID(e.ctx, startSessionID, session.GetAgentCwd()) {
			slog.Warn("session ID does not belong to this project, clearing it",
				"session_key", sessionKey, "invalid_session_id", startSessionID)
			session.SetAgentSessionID("", agent.Name())
			sessions.Save()
			startSessionID = ""
		}
	}
	// Refuse to resume when the previous process could not be confirmed dead
	// (close reported a kill failure, timed out, or we gave up waiting for it).
	// Starting fresh loses this conversation's history, but resuming would put
	// two live agents on one transcript — both replying, both calling tools.
	unsafe := !closeSettled
	if !unsafe && startSessionID != "" {
		if allowFresh {
			unsafe = e.consumeUnsafeResume(sessionKey, startSessionID)
		} else {
			unsafe = e.hasUnsafeResume(sessionKey, startSessionID)
		}
	}
	if startSessionID != "" && unsafe {
		if !allowFresh {
			e.send(p, replyCtx, e.i18n.T(MsgSessionResumeUnsafe))
			return &interactiveState{platform: p, replyCtx: replyCtx, agent: agent, busySession: session}
		}
		slog.Warn("previous agent process not confirmed dead, starting a fresh session instead of resuming",
			"session_key", sessionKey, "abandoned_session_id", startSessionID)
		session.SetAgentSessionID("", agent.Name())
		sessions.Save()
		startSessionID = ""
		e.send(p, replyCtx, e.i18n.T(MsgSessionResumeUnsafe))
	}

	sessionCtx := e.ctx
	if cp, ok := p.(CardPreviewPlatform); ok && cp.WantsCardPreviews() {
		sessionCtx = context.WithValue(sessionCtx, cardPreviewKey{}, true)
	}
	spawnedModel, spawnedEffort, spawnedGen := e.runtimeConfigSnapshotLocked(agent)
	// model_scope = "session": resume with the session's pinned model (if
	// any) without touching the agent default shared by other sessions.
	sessionModel := ""
	sessionEffort := ""
	if e.sessionModelScope() {
		sessionModel = strings.TrimSpace(session.GetModel())
		sessionEffort = sessionReasoningEffortFor(agent, session)
	}

	isResume := startSessionID != ""
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		return nil
	}
	startAt := time.Now()
	startedWith := startSessionID // the ID the harness that runs was started on
	agentSession, err := startAgentSessionWithModel(sessionCtx, agent, startSessionID, sessionModel, sessionEffort)
	startElapsed := time.Since(startAt)
	if err != nil {
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return nil
		}
		// If resume/continue failed, try a fresh session as fallback.
		if startSessionID != "" && allowFresh && (isSideRun || !supportsResumeChoices(p)) {
			slog.Error("session resume failed, falling back to fresh session",
				"session_key", sessionKey, "failed_session_id", startSessionID,
				"error", err, "elapsed", startElapsed)
			// Clear the stale session ID so CompareAndSetAgentSessionID can
			// write the new ID, matching the relay fallback at line 12640.
			session.SetAgentSessionID("", agent.Name())
			sessions.Save()
			startAt = time.Now()
			startedWith = ""
			agentSession, err = startAgentSessionWithModel(sessionCtx, agent, "", sessionModel, sessionEffort)
			startElapsed = time.Since(startAt)
			if err == nil {
				if sessions.LaneByKey(sessionOwnerKey) != nil {
					e.send(p, replyCtx, e.i18n.T(MsgBgResumeUnavailable))
				}
				slog.Info("fresh session started after resume failure",
					"session_key", sessionKey, "elapsed", startElapsed)
			}
		}
		unlockModel()
		if err != nil {
			if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
				return nil
			}
			slog.Error("failed to start interactive session", "error", err, "elapsed", startElapsed)
			e.hooks.Emit(HookEvent{
				Event:      HookEventError,
				SessionKey: sessionKey,
				Platform:   p.Name(),
				Error:      fmt.Sprintf("failed to start session: %v", err),
			})
			newState := &interactiveState{platform: p, replyCtx: replyCtx, agent: agent, startErr: err, eventsNeedResync: true, busySession: session}
			adoptPendingFromPlaceholder(adoptionSource, newState)
			state = newState
			e.interactiveStates[sessionKey] = state
			return state
		}
	}
	unlockModel()
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		if agentSession != nil {
			var ids harnessIDs
			if startedWith != "" {
				ids.ids = append(ids.ids, startedWith)
			}
			if currentID := agentSession.CurrentSessionID(); currentID != "" && currentID != startedWith {
				ids.ids = append(ids.ids, currentID)
			}
			_ = e.closeAgentSessionWithTimeout(sessionKey, agentSession, &ids, p, replyCtx)
		}
		return nil
	}
	if startElapsed >= slowAgentStart {
		slog.Warn("slow agent session start", "elapsed", startElapsed, "agent", agent.Name(), "session_id", startSessionID)
	}

	// Surface any startup warning (e.g. permission mode downgrade under root) to the IM user.
	if warner, ok := agentSession.(StartupWarner); ok {
		if msg := warner.StartupWarning(); msg != "" {
			e.send(p, replyCtx, msg)
		}
	}

	knownID := startedWith
	if newID := agentSession.CurrentSessionID(); newID != "" {
		knownID = newID
		// Track the latest session ID Claude reports. Each --resume forks a new
		// session_id, so the stored ID must follow the live process or a later
		// resume (after /stop or /model) would target a stale node and lose
		// context. Session naming binds only on first assignment to avoid
		// polluting sessionNames with every forked ID.
		wasEmpty := session.GetAgentSessionID() == ""
		if session.GetAgentSessionID() != newID {
			session.SetAgentSessionID(newID, agent.Name())
			if wasEmpty {
				if pendingName := session.PendingAgentSessionName(); pendingName != "" {
					sessions.SetSessionName(newID, pendingName)
				}
			}
			sessions.Save()
		}
	}

	newState := &interactiveState{
		steerStarting:        true,
		steerAdmissionClosed: true,
		steerHandoff:         true,
		agentSession:         agentSession,
		busySession:          session,
		platform:             p,
		replyCtx:             replyCtx,
		agent:                agent,
		eventsNeedResync:     true,
		hasRuntimeConfig:     true,
		spawnedModel:         spawnedModel,
		spawnedEffort:        spawnedEffort,
		spawnedConfigGen:     spawnedGen,
		sessionModel:         sessionModel,
		sessionEffort:        sessionEffort,
	}
	e.noteAgentSessionID(newState, knownID)
	adoptPendingFromPlaceholder(adoptionSource, newState)
	state = newState
	e.interactiveStates[sessionKey] = state

	slog.Info("session spawned", "session_key", sessionKey, "agent_session", session.GetAgentSessionID(), "is_resume", isResume, "elapsed", startElapsed)

	e.hooks.Emit(HookEvent{
		Event:      HookEventSessionStarted,
		SessionKey: sessionKey,
		Platform:   p.Name(),
		Extra: map[string]any{
			"agent_session_id": session.GetAgentSessionID(),
			"is_resume":        isResume,
		},
	})

	return state
}

// trackTimerRun records the interactive key of a timer turn so the scheduler
// can abort it on timeout. The returned func forgets it again.
func (e *Engine) trackTimerRun(jobID, iKey string) func() {
	e.timerRuns.Store(jobID, iKey)
	return func() { e.timerRuns.CompareAndDelete(jobID, iKey) }
}

const (
	// timerAbortRegisterGrace bounds the polling between stop attempts while a
	// tracked run has not registered its interactive state yet. It does not
	// bound the whole abort: the state is registered only after the agent
	// process has started, and each stop attempt waits on interactiveMu, which
	// is held across that start, so the abort lasts at least as long as the
	// agent start (see slowAgentStart).
	timerAbortRegisterGrace = 250 * time.Millisecond
	timerAbortRegisterPoll  = 10 * time.Millisecond
)

// errTimerRunAborted is reported to users whose messages were queued behind a
// timer turn that was stopped on timeout.
var errTimerRunAborted = errors.New("the background task timed out and was stopped; please resend your message")

// AbortTimerRun stops the agent turn of a timer run the scheduler gave up on,
// so the agent process does not outlive the job. It uses the turn-stop path
// rather than cleanupInteractiveState because in reuse mode the run borrows
// the chat's own interactive key: no "session reset" goes to that chat, and
// messages the user queued behind the turn are reported as dropped. For agents
// without AgentSessionCanceller this closes the chat's agent process; the next
// message starts a new one and resumes the saved session. It returns false,
// and keeps the run tracked, if no turn of that job could be stopped.
func (e *Engine) AbortTimerRun(jobID string) bool {
	v, ok := e.timerRuns.Load(jobID)
	if !ok {
		return false
	}
	key := v.(string)
	deadline := time.Now().Add(timerAbortRegisterGrace)
	for {
		if e.stopInteractiveSessionWithOptions(key, false, errTimerRunAborted) {
			e.timerRuns.CompareAndDelete(jobID, key)
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(timerAbortRegisterPoll)
	}
}

// startAgentSessionWithModel starts or resumes an agent session. A non-empty
// model is passed to agents implementing SessionModelStarter as a per-session
// override; otherwise the agent's own default model is used. A non-empty
// effort is passed, together with model, to agents implementing
// SessionReasoningEffortStarter.
func startAgentSessionWithModel(ctx context.Context, agent Agent, sessionID, model, effort string) (AgentSession, error) {
	if effort != "" {
		if starter, ok := agent.(SessionReasoningEffortStarter); ok {
			return starter.StartSessionWithReasoningEffort(ctx, sessionID, model, effort)
		}
	}
	if model != "" {
		if starter, ok := agent.(SessionModelStarter); ok {
			return starter.StartSessionWithModel(ctx, sessionID, model)
		}
	}
	return agent.StartSession(ctx, sessionID)
}

// cleanupInteractiveState removes the interactive state for the given session key
// and closes its agent session. When an expected state is provided, cleanup is
// skipped if the map entry has been replaced by a different state — this prevents
// a stale goroutine (still running after /new created a fresh Session object and
// a new turn started on it) from accidentally destroying the replacement state.
//
// IMPORTANT: The state is deleted from the map AFTER the agent session is closed
// to avoid race conditions where concurrent requests see an empty map while the
// agent session is still being shut down (which can take up to 130s for Stop hooks).
func (e *Engine) cleanupInteractiveState(sessionKey string, expected ...*interactiveState) {
	_, _ = e.cleanupInteractiveStateWithPolicyForLockGen(sessionKey, false, nil, 0, expected...)
}

func (e *Engine) cleanupInteractiveStateForLockGen(sessionKey string, expected *interactiveState, session *Session, lockGen uint64) bool {
	cleaned, _ := e.cleanupInteractiveStateWithPolicyForLockGen(sessionKey, false, session, lockGen, expected)
	return cleaned
}

// A nil observed state is an explicit absent-state snapshot. A replacement
// installed after that snapshot belongs to a newer turn and must survive.
// It returns the error of the close it did (nil when there was none).
func (e *Engine) cleanupInteractiveStateForNew(sessionKey string, observed *interactiveState) error {
	return e.cleanupInteractiveStateWithPolicy(sessionKey, false, observed)
}

// cleanupInteractiveStateForRestart preserves queued turns when a dead agent
// process is being replaced. Explicit resets and shutdown still drop them.
func (e *Engine) cleanupInteractiveStateForRestart(sessionKey string, expected *interactiveState) {
	e.cleanupInteractiveStateForRestartForLockGen(sessionKey, expected, nil, 0)
}

func (e *Engine) cleanupInteractiveStateForRestartForLockGen(sessionKey string, expected *interactiveState, session *Session, lockGen uint64) bool {
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		return false
	}
	// Resolve the in-flight native write before detaching its AgentSession.
	// Otherwise deliverBusyInput cannot classify its ACK against this state.
	e.sealBusySteerHandoff(expected)
	expected.mu.Lock()
	if expected.steerPending != nil {
		expected.steerUncertain = true
	}
	if expected.stopped && !expected.restartQueuedOnExit {
		expected.mu.Unlock()
		return false
	}
	expected.restartQueuedOnExit = true
	expected.mu.Unlock()
	cleaned, _ := e.cleanupInteractiveStateWithPolicyForLockGen(sessionKey, true, session, lockGen, expected)
	return cleaned
}

func (e *Engine) cleanupInteractiveStateWithPolicy(sessionKey string, preserveQueued bool, expected ...*interactiveState) error {
	_, closeErr := e.cleanupInteractiveStateWithPolicyForLockGen(sessionKey, preserveQueued, nil, 0, expected...)
	return closeErr
}

func (e *Engine) cleanupInteractiveStateWithPolicyForLockGen(sessionKey string, preserveQueued bool, session *Session, lockGen uint64, expected ...*interactiveState) (bool, error) {
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[sessionKey]
	if len(expected) > 0 && state != expected[0] {
		// Another turn has already replaced the state — skip cleanup.
		e.interactiveMu.Unlock()
		return false, nil
	}
	// Capture the agent session and nil it out atomically to prevent a
	// concurrent cleanup (without expected) from closing the same session.
	var agentSession AgentSession
	var closePlatform Platform
	var closeReplyCtx any
	if ok && state != nil {
		state.mu.Lock()
		if session != nil && lockGen != 0 && (!sessionIsHeldBy(session, lockGen) || state.cancelingTurns > 0) {
			state.mu.Unlock()
			e.interactiveMu.Unlock()
			return false, nil
		}
		if preserveQueued {
			state.restartQueuedOnExit = true
			if session != nil {
				state.busySession = session
			}
		}
		agentSession = state.agentSession
		state.agentSession = nil
		closePlatform = state.platform
		closeReplyCtx = state.replyCtx
		cancelIdle := state.detachIdleCloseLocked()
		state.mu.Unlock()
		if cancelIdle != nil {
			cancelIdle()
		}
	}
	e.interactiveMu.Unlock()

	// Notify senders of any queued messages that will never be processed.
	if ok && state != nil {
		// Stop unsolicited reader before marking stopped to avoid goroutine leak.
		e.stopUnsolicitedReaderForCleanup(state)

		state.asyncMidTurnMu.Lock()
		state.markStopped()
		state.asyncMidTurnMu.Unlock()

		// A lane-owned turn that is being torn down can no longer complete.
		// Without this, a crashed agent process that never emitted EventText
		// leaves the lane "running" forever and consumes a max_tasks slot.
		e.markLaneInterruptedForState(state, "session ended")

		// Resolve any pending permission so the reader goroutine (or event
		// loop) does not block on <-pending.Resolved forever.
		state.mu.Lock()
		pending := state.pending
		state.pending = nil
		state.mu.Unlock()
		if pending != nil {
			pending.resolve()
		}

		if !preserveQueued || e.ctx.Err() != nil {
			e.notifyDroppedQueuedMessages(state, fmt.Errorf("session reset"))
		}
	}

	// Close the agent session BEFORE deleting from the map.
	// This prevents race conditions where /stop during cleanup sees
	// an empty map and reports "No execution in progress" while
	// the agent session Close() is still blocking (up to 130s).
	var closeErr error
	if agentSession != nil {
		closeErr = e.closeAgentSessionWithTimeout(sessionKey, agentSession, &state.harnessIDs, closePlatform, closeReplyCtx)
	}

	// Now delete the state from the map after the session is closed.
	e.interactiveMu.Lock()
	// Re-check that the state hasn't been replaced during the close
	currentState, currentOk := e.interactiveStates[sessionKey]
	if len(expected) > 0 && (!currentOk || currentState != expected[0]) {
		// Another turn has replaced the state during our close — don't delete it.
		e.interactiveMu.Unlock()
		if ok && state != nil {
			e.notifyDroppedQueuedMessages(state, fmt.Errorf("session reset"))
		}
		return true, closeErr
	}
	if ok && state != nil {
		state.mu.Lock()
		hasWatermark := state.currentTurnUserMessageTimeMs > 0 || state.lastCompletedUserMessageTimeMs > 0 || state.steerInputTimeMs > 0
		if preserveQueued && e.ctx.Err() == nil && (len(state.pendingMessages) > 0 || state.queuedDispatch != nil || state.steerUncertain || len(state.committedVoiceSlots) > 0 || hasWatermark) {
			if state.queuedDispatch != nil {
				state.pendingMessages = append([]queuedMessage{*state.queuedDispatch}, state.pendingMessages...)
				state.queuedDispatch = nil
			}
			// A confirmed-started steer belongs to the dead process; it is
			// NOT a queued Send. Unknown delivery quarantines the whole queue.
			var dropped []queuedMessage
			var recoverable []queuedMessage
			for _, q := range state.pendingMessages {
				if state.steerUncertain || q.alreadySent {
					dropped = append(dropped, q)
				} else {
					q.steerWhenReady = false
					recoverable = append(recoverable, q)
				}
			}
			state.pendingMessages = nil
			uncertain := state.steerUncertain
			if uncertain || len(recoverable) > 0 || len(state.committedVoiceSlots) > 0 || hasWatermark {
				placeholder := &interactiveState{platform: state.platform, replyCtx: state.replyCtx,
					pendingMessages: recoverable, eventsNeedResync: true, busySession: state.busySession,
					steerUncertain: uncertain, steerAdmissionClosed: true, steerHandoff: true,
					steerInputTimeMs:               state.steerInputTimeMs,
					currentTurnUserMessageTimeMs:   state.currentTurnUserMessageTimeMs,
					lastCompletedUserMessageTimeMs: state.lastCompletedUserMessageTimeMs,
					committedVoiceSlots:            state.committedVoiceSlots}
				state.committedVoiceSlots = nil
				state.mu.Unlock()
				e.interactiveStates[sessionKey] = placeholder
				e.interactiveMu.Unlock()
				for _, q := range dropped {
					e.abandonQueuedReceipt(&q)
					if uncertain {
						e.replyBusyInput(q, MsgSteerQueueNotDelivered)
					} else {
						e.replyBusyInput(q, MsgSteerRunInterrupted)
					}
				}
				return true, closeErr
			}
			state.mu.Unlock()
			delete(e.interactiveStates, sessionKey)
			e.interactiveMu.Unlock()
			for _, q := range dropped {
				e.abandonQueuedReceipt(&q)
				e.replyBusyInput(q, MsgSteerRunInterrupted)
			}
			return true, closeErr
		}
		state.mu.Unlock()
	}
	delete(e.interactiveStates, sessionKey)
	e.interactiveMu.Unlock()
	return true, closeErr
}

func (e *Engine) cancelAgentSessionIdleClose(state *interactiveState) {
	if state == nil {
		return
	}
	state.mu.Lock()
	cancel := state.detachIdleCloseLocked()
	state.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) scheduleAgentSessionIdleClose(sessionKey string, state *interactiveState) {
	if state == nil {
		return
	}
	state.mu.Lock()
	cancelIdle := state.detachIdleCloseLocked()
	timeout := e.idleTimeoutLocked(state)
	if timeout <= 0 {
		state.mu.Unlock()
		if cancelIdle != nil {
			cancelIdle()
		}
		return
	}
	ctx, cancel := context.WithCancel(e.ctx)
	token := e.agentSessionIdleSeq.Add(1)
	if state.stopped || state.steerUncertain ||
		state.agentSession == nil ||
		!state.agentSession.Alive() ||
		activeSessionGoal(state.agentSession) ||
		state.pending != nil ||
		state.pendingUserInput != nil ||
		len(state.pendingMessages) > 0 {
		state.mu.Unlock()
		if cancelIdle != nil {
			cancelIdle()
		}
		cancel()
		return
	}
	state.agentSessionIdleCancel = cancel
	state.agentSessionIdleToken = token
	state.mu.Unlock()
	if cancelIdle != nil {
		cancelIdle()
	}

	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		e.cleanupInteractiveStateForIdleToken(sessionKey, state, token, timeout)
	}()
}

func (e *Engine) cleanupInteractiveStateForIdleToken(sessionKey string, expected *interactiveState, token uint64, timeout time.Duration) {
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[sessionKey]
	if !ok || state == nil || state != expected {
		e.interactiveMu.Unlock()
		return
	}

	var agentSession AgentSession
	// Turns arm the timer before unlocking; check busy at expiry so a late
	// timer cannot close a following turn.
	state.mu.Lock()
	if state.agentSessionIdleToken != token || state.steerUncertain || e.idleTimeoutLocked(state) != timeout ||
		state.agentSession == nil ||
		!state.agentSession.Alive() ||
		(state.busySession != nil && state.busySession.Busy()) ||
		activeSessionGoal(state.agentSession) ||
		state.stopped ||
		state.pending != nil ||
		state.pendingUserInput != nil ||
		len(state.pendingMessages) > 0 {
		state.mu.Unlock()
		e.interactiveMu.Unlock()
		return
	}
	agentSession = state.agentSession
	state.agentSession = nil
	cancelIdle := state.detachIdleCloseLocked()
	// Register the close before publishing the detached agent. A message
	// arriving while its reader drains must wait before resuming this ID.
	finish := e.beginSessionClose(sessionKey)
	defer finish()
	closePlatform := state.platform
	closeReplyCtx := state.replyCtx
	state.mu.Unlock()
	e.interactiveMu.Unlock()
	if cancelIdle != nil {
		cancelIdle()
	}

	slog.Info("agent session idle timeout: closing live agent session",
		"session_key", sessionKey, "timeout", timeout)
	e.stopUnsolicitedReaderForCleanup(state)
	state.asyncMidTurnMu.Lock()
	state.markStopped()
	state.asyncMidTurnMu.Unlock()

	state.mu.Lock()
	pending := state.pending
	state.pending = nil
	state.mu.Unlock()
	if pending != nil {
		pending.resolve()
	}
	e.notifyDroppedQueuedMessages(state, fmt.Errorf("session reset"))

	_ = e.closeAgentSessionWithTimeout(sessionKey, agentSession, &expected.harnessIDs, closePlatform, closeReplyCtx)

	e.interactiveMu.Lock()
	if currentState, currentOk := e.interactiveStates[sessionKey]; currentOk && currentState == expected {
		// Closing an idle process does not reset the conversation. Keep its
		// admission evidence, including an STT reservation that may still be
		// released by the original callback after this close completes.
		state.mu.Lock()
		busySession := state.busySession
		state.mu.Unlock()
		placeholder := &interactiveState{platform: closePlatform, replyCtx: closeReplyCtx,
			busySession: busySession, eventsNeedResync: true}
		adoptPendingFromPlaceholder(state, placeholder)
		if latestUserMessageWatermarkLocked(placeholder) > 0 || len(placeholder.committedVoiceSlots) > 0 {
			e.interactiveStates[sessionKey] = placeholder
		} else {
			delete(e.interactiveStates, sessionKey)
		}
	}
	e.interactiveMu.Unlock()
}

// beginSessionClose registers an in-flight teardown for sessionKey and returns
// the function that must be called once the teardown is over. Spawns for the
// same key wait on this registration (awaitSessionClose), so a new agent
// process is never started while the previous one may still be alive.
func (e *Engine) beginSessionClose(sessionKey string) func() {
	return e.registerSessionClose(sessionKey)
}

// beginSessionReset blocks new agent spawns before a /new publishes its
// replacement session. Its registration shares the barrier with any close
// nested inside the reset, so the barrier lasts until both have finished.
func (e *Engine) beginSessionReset(sessionKey string) func() {
	return e.registerSessionClose(sessionKey)
}

func (e *Engine) registerSessionClose(sessionKey string) func() {
	if sessionKey == "" {
		return func() {}
	}
	e.closingMu.Lock()
	if e.closingSessions == nil {
		e.closingSessions = make(map[string]chan struct{})
	}
	if e.closingSessionRefs == nil {
		e.closingSessionRefs = make(map[string]int)
	}
	if e.closingSessions[sessionKey] == nil {
		e.closingSessions[sessionKey] = make(chan struct{})
	}
	e.closingSessionRefs[sessionKey]++
	e.closingMu.Unlock()

	return func() {
		e.closingMu.Lock()
		e.closingSessionRefs[sessionKey]--
		if e.closingSessionRefs[sessionKey] == 0 {
			delete(e.closingSessionRefs, sessionKey)
			close(e.closingSessions[sessionKey])
			delete(e.closingSessions, sessionKey)
		}
		e.closingMu.Unlock()
	}
}

// awaitSessionClose blocks until no teardown is in flight for sessionKey.
// It reports whether the wait ended cleanly; false means the previous process
// could not be confirmed gone, in which case the caller must not resume its
// agent session ID. Must NOT be called while holding interactiveMu — the
// teardown itself can take up to closeTimeout.
func (e *Engine) awaitSessionClose(sessionKey string) bool {
	if sessionKey == "" {
		return true
	}
	// Budget slightly above the teardown's own ceiling so the close path
	// always gets to resolve (and flag the session) before we give up.
	deadline := time.After(closeTimeout + 30*time.Second)
	start := time.Now()
	waited := false
	for {
		e.closingMu.Lock()
		done := e.closingSessions[sessionKey]
		e.closingMu.Unlock()
		if done == nil {
			if waited {
				slog.Info("previous session teardown finished, starting new session",
					"session_key", sessionKey, "waited", time.Since(start))
			}
			return true
		}
		if !waited {
			waited = true
			slog.Info("waiting for previous session teardown before spawning",
				"session_key", sessionKey)
		}
		select {
		case <-done:
			// Loop again: an overlapping teardown may have been registered.
		case <-deadline:
			slog.Error("timed out waiting for previous session teardown; refusing to resume its agent session",
				"session_key", sessionKey, "waited", time.Since(start))
			return false
		case <-e.ctx.Done():
			return false
		}
	}
}

// harnessIDs holds the agent session IDs the engine saved for one harness.
// Saving an ID (noteAgentSessionID) and marking the harness's close
// unconfirmed (markUnsafeResume) meet under mu: an ID saved before the mark
// is in ids and is marked with them; one saved after it finds unsafeKey set
// and is marked right away, before it is written to the Session where a
// spawn could pick it up.
type harnessIDs struct {
	mu        sync.Mutex
	ids       []string
	unsafeKey string // set once the harness's close was not confirmed
}

// noteAgentSessionID records id as an agent session ID the engine saved for
// state's harness. Callers note an ID before writing it to the Session. Close
// paths take the IDs from here instead of calling CurrentSessionID, which a
// wedged backend may block.
func (e *Engine) noteAgentSessionID(state *interactiveState, id string) {
	if state == nil || id == "" {
		return
	}
	h := &state.harnessIDs
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Contains(h.ids, id) {
		h.ids = append(h.ids, id)
	}
	if h.unsafeKey != "" {
		e.markUnsafeResumeID(h.unsafeKey, id)
	}
}

// markUnsafeResume records that the harness whose agent session IDs are h,
// closed for sessionKey, could not be confirmed dead, so none of them may
// be resumed. Resuming one would attach a second live process to the same
// conversation — both would read and write the same transcript and act on
// it independently. The mark is bound to those IDs: another conversation
// the key switches to (/new, /switch) keeps its own saved ID and resumes
// normally. An ID saved for the harness after this call is marked as it is
// saved (see harnessIDs). A harness the engine never learned an ID for left
// nothing to resume.
func (e *Engine) markUnsafeResume(sessionKey string, h *harnessIDs) {
	if sessionKey == "" || h == nil {
		return
	}
	h.mu.Lock()
	h.unsafeKey = sessionKey
	ids := append([]string(nil), h.ids...)
	h.mu.Unlock()
	for _, id := range ids {
		e.markUnsafeResumeID(sessionKey, id)
	}
}

// markUnsafeResumeID refuses the next resume of agentSessionID for sessionKey.
func (e *Engine) markUnsafeResumeID(sessionKey, agentSessionID string) {
	if sessionKey == "" || agentSessionID == "" {
		return
	}
	e.closingMu.Lock()
	defer e.closingMu.Unlock()
	if e.unsafeResume == nil {
		e.unsafeResume = make(map[string]map[string]struct{})
	}
	ids := e.unsafeResume[sessionKey]
	if ids == nil {
		ids = make(map[string]struct{})
		e.unsafeResume[sessionKey] = ids
	}
	ids[agentSessionID] = struct{}{}
}

// consumeUnsafeResume reports (and clears) whether a spawn for sessionKey
// that would resume agentSessionID must start a fresh agent session instead.
// Only the agent session whose close was unconfirmed is concerned.
func (e *Engine) consumeUnsafeResume(sessionKey, agentSessionID string) bool {
	if sessionKey == "" || agentSessionID == "" {
		return false
	}
	e.closingMu.Lock()
	defer e.closingMu.Unlock()
	ids := e.unsafeResume[sessionKey]
	if _, ok := ids[agentSessionID]; !ok {
		return false
	}
	delete(ids, agentSessionID)
	if len(ids) == 0 {
		delete(e.unsafeResume, sessionKey)
	}
	return true
}

// hasUnsafeResume reports whether agentSessionID for sessionKey is marked
// unsafe to resume without clearing the mark. Callers that refuse to clear
// the saved ID on fallback must leave the mark intact for the next resume.
func (e *Engine) hasUnsafeResume(sessionKey, agentSessionID string) bool {
	if sessionKey == "" || agentSessionID == "" {
		return false
	}
	e.closingMu.Lock()
	defer e.closingMu.Unlock()
	_, ok := e.unsafeResume[sessionKey][agentSessionID]
	return ok
}

func (e *Engine) closeAgentSessionAsync(sessionKey string, agentSession AgentSession, ids *harnessIDs, platform Platform, replyCtx any) {
	if agentSession == nil {
		return
	}
	// Register synchronously: a message arriving right after /stop must see
	// the teardown even if this goroutine has not been scheduled yet.
	finish := e.beginSessionClose(sessionKey)
	go func() {
		defer finish()
		_ = e.closeAgentSession(sessionKey, agentSession, ids, platform, replyCtx)
	}()
}

// closeAgentSessionWithTimeout tears down agentSession in the background and
// waits up to closeTimeout for it to finish. platform/replyCtx (the chat that
// owned the session, if known) are used to alert the user if the underlying
// OS process cannot be confirmed dead — either because Close() itself
// reports a kill failure, or because it does not return within the budget
// at all. In both cases the process may still be running with the session's
// original credentials, so silence here is worse than a noisy warning.
// ids are the agent session IDs the engine saved for the session (see
// markUnsafeResume); the error says why its exit was not confirmed.
func (e *Engine) closeAgentSessionWithTimeout(sessionKey string, agentSession AgentSession, ids *harnessIDs, platform Platform, replyCtx any) error {
	if agentSession == nil {
		return nil
	}
	finish := e.beginSessionClose(sessionKey)
	defer finish()
	return e.closeAgentSession(sessionKey, agentSession, ids, platform, replyCtx)
}

// closeAgentSession performs the teardown itself. Callers must have registered
// the in-flight close (beginSessionClose) first.
func (e *Engine) closeAgentSession(sessionKey string, agentSession AgentSession, ids *harnessIDs, platform Platform, replyCtx any) error {
	if agentSession == nil {
		return nil
	}

	slog.Debug("cleanupInteractiveState: closing agent session", "session", sessionKey)
	closeStart := time.Now()

	done := make(chan struct{})
	var closeErr error
	go func() {
		closeErr = agentSession.Close()
		close(done)
	}()

	select {
	case <-done:
		if closeErr != nil {
			slog.Error("agent session close reported failure, process may still be running",
				"session", sessionKey, "error", closeErr)
			// The old process may still hold this conversation open — the
			// next turn must not resume into it.
			e.markUnsafeResume(sessionKey, ids)
			e.notifySessionCloseFailure(sessionKey, platform, replyCtx, closeErr)
			return closeErr
		}
		if elapsed := time.Since(closeStart); elapsed >= slowAgentClose {
			slog.Warn("slow agent session close", "elapsed", elapsed, "session", sessionKey)
		}
	case <-time.After(closeTimeout):
		slog.Error("agent session close timed out, abandoning",
			"timeout", closeTimeout, "session", sessionKey)
		e.markUnsafeResume(sessionKey, ids)
		timeoutErr := fmt.Errorf("did not respond within %s", closeTimeout)
		e.notifySessionCloseFailure(sessionKey, platform, replyCtx, timeoutErr)
		return timeoutErr
	}
	return nil
}

// notifySessionCloseFailure alerts the chat that owned a session when its
// underlying process could not be confirmed killed. Without this, a stuck
// process can keep running in the background — still holding the session's
// credentials — while the user believes /stop (or /new) already ended it.
func (e *Engine) notifySessionCloseFailure(sessionKey string, platform Platform, replyCtx any, cause error) {
	if platform == nil || replyCtx == nil {
		slog.Error("agent session close failed and no chat is available to alert",
			"session", sessionKey, "cause", cause)
		return
	}
	text := e.i18n.T(MsgSessionCloseFailed) + fmt.Sprintf(" (%v)", cause)
	if err := e.waitOutgoing(platform); err != nil {
		slog.Warn("notifySessionCloseFailure: wait outgoing failed", "session", sessionKey, "error", err)
	}
	ctx, cancel := e.platformCallContext()
	defer cancel()
	if err := platform.Send(ctx, replyCtx, text); err != nil {
		logPlatformSendError("send", platform, ctx.Err(), err, len(text))
	}
}

var foregroundEventsStopTimeout = 5 * time.Second

func isForegroundLoopRetired(ownerSession *Session, ownerLockGen uint64, callerSession *Session, callerLockGen uint64) bool {
	if ownerSession == nil || ownerLockGen == 0 {
		return true
	}
	if callerSession != nil && ownerSession == callerSession && callerLockGen != 0 && ownerLockGen == callerLockGen {
		return false
	}
	return !sessionIsHeldBy(ownerSession, ownerLockGen)
}

func (e *Engine) stopForegroundEventsWait(cancel context.CancelFunc, done <-chan struct{}, pending *pendingPermission) bool {
	if cancel != nil {
		cancel()
	}
	if pending != nil {
		pending.resolve()
	}
	if done == nil {
		return true
	}
	timer := time.NewTimer(foregroundEventsStopTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-e.ctx.Done():
		return false
	case <-timer.C:
		slog.Warn("previous foreground event loop stop timed out", "timeout", foregroundEventsStopTimeout)
		return false
	}
}

func (e *Engine) stopRetiredForegroundEvents(state *interactiveState, session *Session, lockGen uint64) bool {
	if state == nil {
		return true
	}
	for {
		state.mu.Lock()
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			state.mu.Unlock()
			return false
		}
		var done chan struct{}
		var cancel context.CancelFunc
		var fgTurnCancel context.CancelFunc
		var fgSession *Session
		var fgLockGen uint64
		if state.fgEventsDone != nil {
			done = state.fgEventsDone
			cancel = state.fgEventsCancel
			fgSession = state.fgEventsSession
			fgLockGen = state.fgEventsLockGen
		} else if state.fgTurnDone != nil {
			done = state.fgTurnDone
			cancel = state.fgTurnCancel
			fgSession = state.fgTurnSession
			fgLockGen = state.fgTurnLockGen
		}
		if done == nil {
			state.mu.Unlock()
			return true
		}
		if !isForegroundLoopRetired(fgSession, fgLockGen, session, lockGen) {
			state.mu.Unlock()
			return false
		}
		if state.fgTurnDone != nil && isForegroundLoopRetired(state.fgTurnSession, state.fgTurnLockGen, session, lockGen) {
			fgTurnCancel = state.fgTurnCancel
		}
		if cancel != nil {
			cancel()
		}
		if fgTurnCancel != nil {
			fgTurnCancel()
		}
		pending := state.pending
		state.pending = nil
		state.mu.Unlock()
		if !e.stopForegroundEventsWait(nil, done, pending) {
			return false
		}
	}
}

const defaultEventIdleTimeout = 2 * time.Hour

// cardToolEntry stores a tool call record for card content rendering.
type cardToolEntry struct {
	Index int
	Name  string
	Input string
}

// renderCardToolReferences returns a copy of tools with local file references
// in each tool input rewritten by render. The input slice is left alone because
// the caller keeps appending to it across events.
func renderCardToolReferences(tools []cardToolEntry, render func(string) string) []cardToolEntry {
	if len(tools) == 0 {
		return tools
	}
	out := make([]cardToolEntry, len(tools))
	for i, t := range tools {
		t.Input = render(t.Input)
		out[i] = t
	}
	return out
}

// renderToolStepReferences returns a copy of steps with local file references
// in the summary and result rewritten by render. The input slice is left alone
// because the caller keeps the raw text for later updates.
func renderToolStepReferences(steps []ToolStep, render func(string) string) []ToolStep {
	if len(steps) == 0 {
		return steps
	}
	out := make([]ToolStep, len(steps))
	for i, s := range steps {
		s.Summary = render(s.Summary)
		s.Result = render(s.Result)
		out[i] = s
	}
	return out
}

// buildCardContent constructs the full markdown for the streaming card.
func buildCardContent(thinking string, tools []cardToolEntry, answer string) string {
	var sb strings.Builder
	if thinking != "" {
		sb.WriteString("💭 **Thinking**\n\n")
		sb.WriteString(thinking)
		sb.WriteString("\n\n---\n\n")
	}
	for _, t := range tools {
		sb.WriteString(fmt.Sprintf("🔧 **Tool #%d**: `%s`\n", t.Index, t.Name))
		if t.Input != "" {
			sb.WriteString(t.Input)
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	if answer != "" {
		if len(tools) > 0 || thinking != "" {
			sb.WriteString("---\n\n")
		}
		sb.WriteString(answer)
	}
	return sb.String()
}

// unsolicitedReaderStopTimeout bounds how long stopUnsolicitedReader waits
// for the reader goroutine to exit. The reader is structured so its iterations
// are short (blocking adapter calls like RespondPermission are offloaded), so
// this timeout should almost always be non-binding. If it does fire, callers
// force a resync of the Events channel to preserve single-reader correctness.
const unsolicitedReaderStopTimeout = 5 * time.Second

type unsolicitedStopResult int

const (
	unsolicitedStopOK unsolicitedStopResult = iota
	unsolicitedStopLostLock
	unsolicitedStopTimedOut
)

// stopUnsolicitedReader cancels any running unsolicited reader goroutine and
// waits (bounded) for it to exit and for any partial text it flushed on exit
// to finish sending, so that text is delivered before the next foreground
// turn's reply. Both waits share one unsolicitedReaderStopTimeout budget.
// Retiring reader completion handles remain recorded on state until exit so any
// concurrent turn or /stop observes and waits on the same signal, and callers
// that time out recycle the old transport before starting a new turn.
func (e *Engine) stopUnsolicitedReader(state *interactiveState) {
	e.stopUnsolicitedReaderForLockGen(state, nil, 0)
}

func (e *Engine) stopUnsolicitedReaderWithResult(state *interactiveState) unsolicitedStopResult {
	return e.stopUnsolicitedReaderForLockGen(state, nil, 0)
}

func (e *Engine) stopUnsolicitedReaderForCleanup(state *interactiveState) {
	if state == nil {
		return
	}
	state.mu.Lock()
	alreadyTimedOut := state.unsolicitedCancel == nil && state.unsolicitedTimedOutDone != nil &&
		(state.unsolicitedDone == nil || state.unsolicitedDone == state.unsolicitedTimedOutDone)
	done := state.unsolicitedDone
	if done == nil {
		done = state.unsolicitedTimedOutDone
	}
	flushDone := state.unsolicitedFlushDone
	if alreadyTimedOut {
		select {
		case <-done:
			if state.unsolicitedDone == done {
				state.unsolicitedDone = nil
				if state.unsolicitedFlushDone == flushDone {
					state.unsolicitedFlushDone = nil
				}
			}
			if state.unsolicitedTimedOutDone == done {
				state.unsolicitedTimedOutDone = nil
			}
		default:
		}
		state.mu.Unlock()
		return
	}
	state.mu.Unlock()
	e.stopUnsolicitedReader(state)
}

func (e *Engine) stopUnsolicitedReaderForLockGen(state *interactiveState, session *Session, lockGen uint64) unsolicitedStopResult {
	state.mu.Lock()
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		state.mu.Unlock()
		return unsolicitedStopLostLock
	}
	cancel := state.unsolicitedCancel
	state.unsolicitedCancel = nil
	done := state.unsolicitedDone
	flushDone := state.unsolicitedFlushDone
	if done == nil {
		done = state.unsolicitedTimedOutDone
		flushDone = nil
	}
	state.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done == nil {
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return unsolicitedStopLostLock
		}
		return unsolicitedStopOK
	}

	timeout := e.unsolicitedStopTimeout()
	exited := false
	select {
	case <-done:
		exited = true
	default:
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), timeout)
	defer stopCancel()
	if !exited {
		select {
		case <-done:
			exited = true
		case <-stopCtx.Done():
			select {
			case <-done:
				exited = true
			default:
			}
		}
	}

	if exited {
		if flushDone != nil {
			select {
			case <-flushDone:
			default:
				select {
				case <-flushDone:
				case <-stopCtx.Done():
					// The reader has exited, so the Events channel is already owned
					// solely by the caller and needs no resync. Only ordering is
					// degraded: the remaining flushed chunks are still delivered in
					// the background and may interleave with the next turn's reply.
					slog.Warn("unsolicited reader flush still sending after stop timeout; continuing",
						"timeout", timeout)
				}
			}
		}
		state.mu.Lock()
		if state.unsolicitedDone == done {
			state.unsolicitedDone = nil
			if state.unsolicitedFlushDone == flushDone {
				state.unsolicitedFlushDone = nil
			}
		}
		if state.unsolicitedTimedOutDone == done {
			state.unsolicitedTimedOutDone = nil
		}
		state.mu.Unlock()
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return unsolicitedStopLostLock
		}
		return unsolicitedStopOK
	}

	slog.Warn("unsolicited reader stop timed out; forcing resync",
		"timeout", timeout)
	state.mu.Lock()
	select {
	case <-done:
		if state.unsolicitedDone == done {
			state.unsolicitedDone = nil
			if state.unsolicitedFlushDone == flushDone {
				state.unsolicitedFlushDone = nil
			}
		}
		if state.unsolicitedTimedOutDone == done {
			state.unsolicitedTimedOutDone = nil
		}
		state.mu.Unlock()
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return unsolicitedStopLostLock
		}
		return unsolicitedStopOK
	default:
	}
	state.eventsNeedResync = true
	state.unsolicitedTimedOutDone = done
	if state.unsolicitedDone == nil {
		state.unsolicitedDone = done
	}
	state.mu.Unlock()
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		return unsolicitedStopLostLock
	}
	return unsolicitedStopTimedOut
}

// startUnsolicitedReader launches a background goroutine that consumes agent
// events produced between user-initiated turns (e.g. background task
// completions in Claude Code). Events are relayed to the platform immediately.
// The goroutine exits when its context is cancelled (by a new foreground turn
// or session cleanup) or when the Events channel is closed.
func (e *Engine) startUnsolicitedReader(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, workspaceDir string) {
	// Ensure no previous reader is still running.
	if e.stopUnsolicitedReaderWithResult(state) != unsolicitedStopOK {
		return
	}

	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	flushDone := make(chan struct{})

	// Capture the agent session under lock. cleanupInteractiveState may nil
	// state.agentSession concurrently, so reading it inside the goroutine
	// without synchronisation is a data race.
	state.mu.Lock()
	agentSession := state.agentSession
	if agentSession == nil || state.hasUnsolicitedReaderLocked() {
		state.mu.Unlock()
		cancel()
		return
	}
	state.unsolicitedTimedOutDone = nil
	state.unsolicitedRecoveryScheduled = false
	state.unsolicitedCancel = cancel
	state.unsolicitedDone = done
	state.unsolicitedFlushDone = flushDone
	state.mu.Unlock()

	go e.runUnsolicitedReader(ctx, cancel, done, flushDone, state, agentSession, session, sessions, sessionKey, workspaceDir)
}

func (e *Engine) startUnsolicitedReaderForLockGen(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, workspaceDir string, lockGen uint64) bool {
	if e.stopUnsolicitedReaderForLockGen(state, session, lockGen) != unsolicitedStopOK {
		return false
	}

	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	flushDone := make(chan struct{})

	state.mu.Lock()
	if (session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen)) ||
		state.stopped ||
		state.cancelingTurns > 0 ||
		state.eventsNeedResync ||
		state.fgEventsDone != nil ||
		state.fgTurnDone != nil ||
		state.hasUnsolicitedReaderLocked() ||
		state.agentSession == nil ||
		!state.agentSession.Alive() ||
		len(state.pendingMessages) > 0 {
		state.mu.Unlock()
		cancel()
		return false
	}
	agentSession := state.agentSession
	state.unsolicitedTimedOutDone = nil
	state.unsolicitedRecoveryScheduled = false
	state.unsolicitedCancel = cancel
	state.unsolicitedDone = done
	state.unsolicitedFlushDone = flushDone
	state.mu.Unlock()

	go e.runUnsolicitedReader(ctx, cancel, done, flushDone, state, agentSession, session, sessions, sessionKey, workspaceDir)
	return true
}

// startIdleUnsolicitedReader hands Events back to the background reader only
// after the foreground queue is empty. The caller still owns the session lock.
func (e *Engine) startIdleUnsolicitedReader(state *interactiveState, session *Session, sessions *SessionManager, sessionKey, workspaceDir string) {
	// The idle close was armed before the drain (upstream semantics); do not
	// re-arm here while the busy lock is still held — the Goal exit test
	// requires scheduling to be interceptable only after the unlock.
	e.startIdleUnsolicitedReaderForLockGen(state, session, sessions, sessionKey, workspaceDir, 0)
}

func (e *Engine) startIdleUnsolicitedReaderForLockGen(state *interactiveState, session *Session, sessions *SessionManager, sessionKey, workspaceDir string, lockGen uint64) {
	state.mu.Lock()
	if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
		state.mu.Unlock()
		return
	}
	stoppedOrCanceling := state.stopped || state.cancelingTurns > 0
	alive := state.agentSession != nil && state.agentSession.Alive() && !stoppedOrCanceling && !state.eventsNeedResync
	state.mu.Unlock()
	if stoppedOrCanceling {
		return
	}
	if alive {
		e.startUnsolicitedReaderForLockGen(state, session, sessions, sessionKey, workspaceDir, lockGen)
	} else {
		e.scheduleUnsolicitedReaderRecovery(state, session, sessions, sessionKey, workspaceDir)
	}
}

// scheduleUnsolicitedReaderRecovery waits for a reader that missed the stop
// deadline to actually exit. It then takes the session lock, discards stale
// buffered events, and resumes background delivery. A still-busy foreground
// turn keeps ownership of Events until it releases the lock.
func (e *Engine) scheduleUnsolicitedReaderRecovery(state *interactiveState, session *Session, sessions *SessionManager, sessionKey, workspaceDir string) {
	state.mu.Lock()
	done := state.unsolicitedTimedOutDone
	if done == nil || state.unsolicitedRecoveryScheduled {
		state.mu.Unlock()
		return
	}
	state.unsolicitedRecoveryScheduled = true
	state.mu.Unlock()
	go func() {
		select {
		case <-done:
		case <-e.ctx.Done():
			return
		}
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			if gen, ok := session.TryLock(); ok {
				e.interactiveMu.Lock()
				current := e.interactiveStates[sessionKey]
				e.interactiveMu.Unlock()
				state.mu.Lock()
				as := state.agentSession
				valid := current == state && state.unsolicitedTimedOutDone == done &&
					sessionIsHeldBy(session, gen) &&
					as != nil && as.Alive() && !state.stopped && state.cancelingTurns == 0 &&
					state.eventsNeedResync && state.fgEventsDone == nil && state.fgTurnDone == nil &&
					state.unsolicitedCancel == nil && (state.unsolicitedDone == nil || state.unsolicitedDone == done) &&
					len(state.pendingMessages) == 0
				if valid {
					// The old reader has exited and this goroutine owns the
					// session lock, so no foreground consumer can race with resync.
					drainEvents(as.Events())
					state.eventsNeedResync = false
					state.unsolicitedTimedOutDone = nil
					if state.unsolicitedDone == done {
						state.unsolicitedDone = nil
						state.unsolicitedFlushDone = nil
					}
				}
				state.unsolicitedRecoveryScheduled = false
				state.mu.Unlock()
				if valid && e.startUnsolicitedReaderForLockGen(state, session, sessions, sessionKey, workspaceDir, gen) {
					e.scheduleAgentSessionIdleClose(sessionKey, state)
				}
				session.Unlock(gen)
				return
			}
			select {
			case <-ticker.C:
			case <-e.ctx.Done():
				return
			}
		}
	}()
}

// runUnsolicitedReader is the goroutine body for the unsolicited event reader.
// agentSession is captured by the caller so we don't race with
// cleanupInteractiveState nilling state.agentSession.
//
// flushDone is closed exactly once: by the flush sender goroutine if a partial
// turn was flushed on exit, otherwise when this goroutine returns.
func (e *Engine) runUnsolicitedReader(ctx context.Context, cancel context.CancelFunc, done chan struct{}, flushDone chan struct{}, state *interactiveState, agentSession AgentSession, session *Session, sessions *SessionManager, sessionKey string, workspaceDir string) {
	defer func() {
		close(done)
		state.mu.Lock()
		if state.unsolicitedDone == done {
			state.unsolicitedCancel = nil
			state.unsolicitedDone = nil
			if state.unsolicitedFlushDone == flushDone {
				state.unsolicitedFlushDone = nil
			}
		}
		state.mu.Unlock()
	}()
	defer cancel()

	flushHandedOff := false
	defer func() {
		if !flushHandedOff {
			close(flushDone)
		}
	}()

	events := agentSession.Events()

	var turnActive bool // true after first event, cleared on EventResult
	// completionDelivered tracks a background failure notice already sent for
	// this turn. EventError can follow partial EventText; without this, the
	// reader would send a second "task failed" message for the same turn.
	completionDelivered := false
	defer func() {
		if turnActive {
			state.mu.Lock()
			state.unsolicitedTurnActive = false
			state.mu.Unlock()
			if workspaceDir != "" && e.workspacePool != nil {
				if ws := e.workspacePool.Get(workspaceDir); ws != nil {
					ws.EndTurn()
				}
			}
		}
	}()

	var textParts []string
	var toolsUsed []string

	// flushPartial relays text already accumulated for an unsolicited turn
	// that will not reach its EventResult through this reader (a new
	// foreground turn took over the Events channel, or the agent exited).
	// Without it the text is silently discarded: e.g. the reply to a prompt
	// whose turn was finished early by a stray result is streaming here
	// when the user sends the next message, and would never be delivered.
	flushPartial := func(reason string) {
		if len(textParts) == 0 {
			return
		}
		partial := strings.Join(textParts, "")
		textParts = nil
		if strings.TrimSpace(partial) == "" {
			return
		}
		// Same NO_REPLY semantics as a completed background turn.
		outbound, _ := resolveUnsolicitedReply(partial)
		state.mu.Lock()
		p := state.platform
		replyCtx := state.replyCtx
		state.mu.Unlock()
		if state.backgroundState() {
			// A background lane must stay silent; the next EventResult or
			// channel-close path emits one labeled completion instead.
			session.AddHistory("assistant", partial)
			sessions.Save()
			return
		}
		if p != nil && outbound != "" {
			// Send off the reader goroutine and signal flushDone when finished.
			// stopUnsolicitedReader waits for flushDone within its bounded
			// timeout, which keeps the flushed text ahead of the next
			// foreground turn's reply in the common case while a slow
			// platform call can never extend that wait (some callers hold
			// interactiveMu) beyond the bound.
			chunks := SplitMessageCodeFenceAware(outbound, maxPlatformMessageLen)
			flushHandedOff = true
			go func() {
				defer close(flushDone)
				for _, chunk := range chunks {
					e.send(p, replyCtx, chunk)
				}
			}()
		}
		session.AddHistory("assistant", partial)
		sessions.Save()
		slog.Info("unsolicited reader: flushed partial turn",
			"session", sessionKey, "reason", reason, "response_len", len(partial))
	}

	for {
		select {
		case <-ctx.Done():
			// Context cancelled (new foreground turn or cleanup). Don't set
			// eventsNeedResync — the caller (stopUnsolicitedReader) knows the
			// channel state is clean because it just took ownership.
			flushPartial("cancelled")
			return

		case event, ok := <-events:
			if !ok {
				// Channel closed — agent process exited. Log any buffered
				// tool/text context so it isn't lost silently.
				if len(toolsUsed) > 0 || len(textParts) > 0 {
					slog.Warn("unsolicited reader: agent channel closed mid-turn",
						"session", sessionKey,
						"tools_used", toolsUsed,
						"text_fragments", len(textParts))
				}
				flushPartial("channel closed")
				state.mu.Lock()
				state.eventsNeedResync = true
				state.mu.Unlock()
				return
			}

			// Go's select is non-deterministic when multiple cases are
			// ready, so even after ctx is cancelled we may still read one
			// last event from the channel. If ownership has been handed
			// off, drop the event rather than processing it — otherwise we
			// could relay (or worse, respond to) an event that belongs to
			// the incoming foreground turn. The caller has already set
			// eventsNeedResync on timeout, so any buffered events will be
			// drained before the foreground turn reads them.
			select {
			case <-ctx.Done():
				slog.Warn("unsolicited reader: event received after cancellation, dropping",
					"session", sessionKey, "event_type", event.Type)
				state.mu.Lock()
				state.eventsNeedResync = true
				state.mu.Unlock()
				flushPartial("cancelled")
				return
			default:
			}

			if event.Type == EventGoal {
				e.relayGoalEvent(state, session, sessions, event)
				continue
			}
			// Mark workspace active on first event.
			if !turnActive {
				turnActive = true
				state.mu.Lock()
				state.unsolicitedTurnActive = true
				state.mu.Unlock()
				if event.Type != EventResult && event.Type != EventError {
					// A new unsolicited turn started with visible work; the
					// previous turn's dedupe marker (if any) is stale. A bare
					// terminal event is treated as the tail of the previous
					// failed turn, not as a new turn.
					state.mu.Lock()
					state.completionDelivered = false
					state.mu.Unlock()
				}
				if workspaceDir != "" && e.workspacePool != nil {
					if ws := e.workspacePool.Get(workspaceDir); ws != nil {
						ws.BeginTurn()
					}
				}
				slog.Info("unsolicited events detected, relaying to platform",
					"session", sessionKey)
			}

			state.mu.Lock()
			p := state.platform
			replyCtx := state.replyCtx
			state.mu.Unlock()

			switch event.Type {
			case EventText:
				if event.Content != "" {
					textParts = append(textParts, event.Content)
				}

			case EventToolUse:
				// Record tool name so we can log or surface context if the
				// channel closes before a clean EventResult. Output is
				// delivered via EventResult; we intentionally do not relay
				// per-tool progress here (no active user turn to observe it).
				if event.ToolName != "" {
					toolsUsed = append(toolsUsed, event.ToolName)
				}
				slog.Debug("unsolicited tool use",
					"session", sessionKey,
					"tool", event.ToolName)

			case EventToolResult:
				slog.Debug("unsolicited tool result",
					"session", sessionKey,
					"status", event.ToolStatus)

			case EventModelSwitch:
				// Background lanes stay quiet between turns; the model switch
				// applies silently and the next completion is still labeled.
				if !state.backgroundState() {
					e.relayModelSwitch(p, replyCtx, sessionKey, event.ModelSwitch)
				}

			case EventResult:
				// Prefer the full accumulated text over event.Content, which only
				// contains the last assistant segment. Unlike the foreground reader
				// this path never streams mid-turn text, so preferring textParts
				// cannot double-deliver. Without this, text the agent wrote earlier
				// in the turn is silently dropped on unsolicited turns whenever the
				// turn ends with any final text (e.g. a NO_REPLY marker), because
				// event.Content is just that last segment.
				//
				// Drop segments that are exactly the bare NO_REPLY marker before
				// joining: a marker-only final segment would otherwise fuse with
				// the preceding text (Join adds no separator) and defeat
				// silentReplyTrailingRe's boundary match, relaying the literal
				// marker to the platform.
				deliverParts := make([]string, 0, len(textParts))
				for _, part := range textParts {
					if isSilentReply(part) {
						continue
					}
					deliverParts = append(deliverParts, part)
				}
				fullResponse := event.Content
				if len(deliverParts) > 0 {
					fullResponse = strings.Join(deliverParts, "")
				}

				// Background turns must honor NO_REPLY too: a bare marker
				// means nothing is delivered, a trailing marker is stripped.
				outbound, silent := resolveUnsolicitedReply(fullResponse)
				if state.backgroundState() {
					e.deliverBackgroundCompletion(state, sessions, session, outbound, silent, LaneStatusCompleted, "")
				} else if outbound != "" {
					for _, chunk := range SplitMessageCodeFenceAware(outbound, maxPlatformMessageLen) {
						e.send(p, replyCtx, chunk)
					}
				}

				// Safety note: concurrent writes to session.History by the
				// unsolicited reader and a foreground turn cannot overlap.
				// Session.AddHistory takes session.mu internally, and
				// stopUnsolicitedReader (called before any foreground turn
				// takes event-channel ownership) blocks until this goroutine
				// exits — so a foreground AddHistory is always ordered after
				// any unsolicited AddHistory.
				//
				// Platform message ordering is guaranteed here because the
				// sends above are synchronous. Partial text flushed on exit
				// (flushPartial) is sent from a separate goroutine;
				// stopUnsolicitedReader also waits for it via flushDone, but
				// only within unsolicitedReaderStopTimeout. If that bound
				// fires, flushed chunks may arrive after or interleave with
				// the next foreground turn's reply (delivery is still
				// guaranteed; only ordering degrades).
				session.AddHistory("assistant", fullResponse)
				sessions.Save()

				// Reset for potential subsequent unsolicited turn.
				textParts = nil
				toolsUsed = nil
				turnActive = false
				completionDelivered = false
				state.mu.Lock()
				state.completionDelivered = false
				state.unsolicitedTurnActive = false
				state.mu.Unlock()
				if workspaceDir != "" && e.workspacePool != nil {
					if ws := e.workspacePool.Get(workspaceDir); ws != nil {
						ws.EndTurn()
					}
				}

				// Mark clean exit so next foreground turn preserves events.
				state.mu.Lock()
				state.eventsNeedResync = false
				state.mu.Unlock()

				// Reset the per-session idle close timer so a series of
				// background task completions does not get cut short by the
				// idle timeout armed at the end of the last foreground turn.
				// Without this, a long-running background turn (e.g. cron task
				// that reports progress every minute) can be killed mid-flight
				// when the original idle timer fires. See #1686 P1-C P1-1.
				e.scheduleAgentSessionIdleClose(sessionKey, state)

				slog.Info("unsolicited turn complete",
					"session", sessionKey,
					"response_len", len(fullResponse),
					"silent", silent)

			case EventUserInputRequest:
				e.showAsyncUserInput(state, p, replyCtx, event)

			case EventPermissionRequest:
				// Grant only when approveAll is set and no review is required.
				// Otherwise deny since there is no active user turn, and notify
				// the user on the platform so a silently blocked background
				// task is not invisible. RespondPermission may make a slow
				// adapter call, so we run it in a detached goroutine to keep
				// reader iterations fast (stopUnsolicitedReader relies on a
				// bounded wait for the reader to exit).
				state.mu.Lock()
				autoApprove := state.approveAll && e.permissionReview.Load() == nil && !event.PermissionRequiresReview
				state.mu.Unlock()

				result := PermissionResult{Behavior: "deny", Message: "denied: no active user turn"}
				if autoApprove {
					result = PermissionResult{Behavior: "allow", UpdatedInput: event.ToolInputRaw}
				}
				reqID := event.RequestID
				respondCtx := ctx // capture current unsolicited reader context
				go func() {
					// Run in a goroutine to keep reader iterations fast, but honour
					// the reader's context so we don't call into a dead session after
					// stopUnsolicitedReader cancels the context.
					select {
					case <-respondCtx.Done():
						return
					default:
					}
					if err := agentSession.RespondPermission(reqID, result); err != nil {
						if respondCtx.Err() == nil {
							slog.Error("unsolicited: failed to respond permission", "error", err)
						}
					}
				}()
				if !autoApprove {
					toolName := event.ToolName
					if toolName == "" {
						toolName = "(unknown)"
					}
					notice := fmt.Sprintf(e.i18n.T(MsgBackgroundAutoDenied), toolName)
					if state.backgroundState() {
						notice = fmt.Sprintf("#%d · %s", state.laneIDSnapshot(), notice)
					}
					e.send(p, replyCtx, notice)
				}

			case EventError:
				// A turn can fail while the persistent session and its background
				// tasks keep running. Deliver buffered text before the error and
				// keep consuming the live stream instead of abandoning its events.
				errText := "agent reported an error"
				userMsg := ""
				if event.Error != nil {
					var class string
					userMsg, class = e.agentErrorReply(event.Error)
					slog.Error("unsolicited agent error", "error", event.Error, "error_class", class, "session", sessionKey)
					e.hooks.Emit(HookEvent{
						Event:      HookEventError,
						SessionKey: sessionKey,
						Platform:   p.Name(),
						Error:      event.Error.Error(),
					})
					errText = userMsg
				}
				if partial := strings.Join(textParts, ""); strings.TrimSpace(partial) != "" {
					if state.backgroundState() {
						e.deliverBackgroundCompletion(state, sessions, session, partial, false, LaneStatusFailed, errText)
						completionDelivered = true
					} else {
						for _, chunk := range SplitMessageCodeFenceAware(partial, maxPlatformMessageLen) {
							e.send(p, replyCtx, chunk)
						}
					}
					session.AddHistory("assistant", partial)
					sessions.Save()
				}
				textParts = nil
				toolsUsed = nil
				turnActive = false
				if workspaceDir != "" && e.workspacePool != nil {
					if ws := e.workspacePool.Get(workspaceDir); ws != nil {
						ws.EndTurn()
					}
				}
				if state.backgroundState() {
					// Exactly one failure notice per turn: the partial-text
					// branch above already carried the error.
					if !completionDelivered {
						e.finishBackgroundError(state, sessions, session, errText)
					}
				} else if userMsg != "" {
					e.send(p, replyCtx, userMsg)
				}
				state.mu.Lock()
				alive := agentSession.Alive() && !state.stopped
				state.unsolicitedTurnActive = false
				state.eventsNeedResync = !alive
				state.mu.Unlock()
				if !alive {
					return
				}
				completionDelivered = false
				e.scheduleAgentSessionIdleClose(sessionKey, state)
			}
		}
	}
}

// modelSwitchNotice renders the user-facing notice for an EventModelSwitch, or
// "" when the event names no actual change of model.
func (e *Engine) modelSwitchNotice(ms *ModelSwitch) string {
	if ms == nil || ms.From == "" || ms.To == "" || ms.From == ms.To {
		return ""
	}
	category := ""
	if ms.Category != "" {
		category = " [" + ms.Category + "]"
	}
	key := MsgModelSwitchResponse
	if ms.SessionWide {
		key = MsgModelSwitchSession
	}
	return e.i18n.Tf(key, ms.From, category, ms.To)
}

// relayModelSwitch tells the user that the agent moved to another model on its
// own. Without it the reply footer is the only place the new model shows up,
// and a session that quietly continues on a weaker model looks like a quality
// regression rather than a deliberate fallback.
func (e *Engine) relayModelSwitch(p Platform, replyCtx any, sessionKey string, ms *ModelSwitch) {
	notice := e.modelSwitchNotice(ms)
	if notice == "" {
		return
	}
	slog.Warn("agent switched model on its own",
		"session", sessionKey,
		"from", ms.From,
		"to", ms.To,
		"reason", ms.Reason,
		"category", ms.Category,
		"session_wide", ms.SessionWide)
	e.send(p, replyCtx, notice)
}

type agentErrorHandler struct {
	contains string
	msgKey   MsgKey
}

var agentErrorHandlers = []agentErrorHandler{
	{"Session not found", MsgSessionNotFound},
}

func (e *Engine) agentErrorReply(err error) (string, string) {
	if errors.Is(err, ErrAgentTurnReleaseReset) {
		return e.i18n.T(MsgAgentTurnReleaseReset), "agent_turn_release_reset"
	}
	errMsg := err.Error()
	lower := strings.ToLower(errMsg)
	if strings.Contains(lower, "thread-store conflict") || strings.Contains(lower, "already has an active writer") {
		return e.i18n.T(MsgThreadWriterConflict), "thread_writer_conflict"
	}
	for _, h := range agentErrorHandlers {
		if strings.Contains(errMsg, h.contains) {
			return e.i18n.T(h.msgKey), "known_agent_error"
		}
	}
	return fmt.Sprintf(e.i18n.T(MsgError), errMsg), "agent_error"
}

func (e *Engine) processInteractiveEvents(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, msgID string, turnStart time.Time, stopTypingFn func(), sendDone <-chan error, replyCtx any, lockGen uint64) {
	state.mu.Lock()
	if state.stopped || state.cancelingTurns > 0 || (session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen)) {
		state.mu.Unlock()
		if stopTypingFn != nil {
			stopTypingFn()
		}
		return
	}
	fgCtx, fgCancel := context.WithCancel(e.ctx)
	fgDone := make(chan struct{})
	state.fgEventsCancel = fgCancel
	state.fgEventsDone = fgDone
	state.fgEventsLockGen = lockGen
	state.fgEventsSession = session
	deliveryLabel := state.deliveryLabel
	taskSessionKey := state.currentTaskSessionKey
	state.mu.Unlock()
	defer func() {
		fgCancel()
		state.mu.Lock()
		if state.fgEventsDone == fgDone {
			state.fgEventsCancel = nil
			state.fgEventsDone = nil
			state.fgEventsLockGen = 0
			state.fgEventsSession = nil
		}
		state.mu.Unlock()
		close(fgDone)
	}()
	if msgID != "" {
		state.mu.Lock()
		state.currentMessageID = msgID
		state.mu.Unlock()
	}

	var textParts []string
	var segmentStart int            // index into textParts: text before this has been sent/displayed
	var silentBoundary int          // index into textParts marking latest hidden tool/thinking boundary
	var pendingSilentSegment string // hold a possible final marker until the next event
	silentHold := false             // true while accumulated segment text could still resolve to a bare NO_REPLY marker
	toolCount := 0
	waitStart := time.Now()
	firstEventLogged := false
	var toolSteps []ToolStep
	var lastRichCardUpdate time.Time
	var lastRichCardLen int
	var cardMessageID any
	var partialText string
	var richSegmentStart int
	richCardText := func() string { return partialText[richSegmentStart:] }
	triggerAutoCompress := false
	commentaryFlushActive := false  // true once a commentary part took the flush path this turn
	commentaryTextSurfaced := false // true once any commentary chunk was delivered this turn
	pendingSend := sendDone

	// stopTyping tracks the current turn's typing indicator so it can be
	// stopped when a queued message starts a new turn.
	stopTyping := stopTypingFn
	// doneReaction stores a function to add a "done" emoji after stopTyping.
	// Set during EventResult handling for multi-round quiet turns.
	var doneReaction func()
	defer func() {
		state.mu.Lock()
		state.cancelMidTurnScopeIfLockGenLocked(lockGen)
		state.mu.Unlock()
		if stopTyping != nil {
			stopTyping() // idempotent; the initial handle
		}
		// /fg may have started a fresh indicator after the local handle was
		// replaced; stop whatever the state currently owns.
		state.stopTypingIndicator()
		if doneReaction != nil && !state.backgroundState() {
			doneReaction()
		}
	}()
	// A turn can leave this loop without an EventResult or EventError (for
	// example, Send failure, idle timeout, stop, or a closed engine). The
	// terminal transitions are idempotent, so this closes only the current
	// unfinished task. msgID and taskSessionKey follow queued turns below.
	// Register after the UI cleanup defer so persistence runs first on exit.
	defer func() {
		e.taskStatuses.Transition(taskSessionKey, msgID, TaskFailed)
	}()

	state.mu.Lock()
	as := state.agentSession
	initPlatform := state.platform
	initReplyCtx := state.replyCtx
	workspaceDir := state.workspaceDir
	agentSession := state.agentSession
	replyAgent := state.agent
	if replyAgent == nil {
		replyAgent = e.agent
	}
	workspaceRenderer := func(content string) string {
		return e.renderOutgoingContentForWorkspace(state.platform, content, workspaceDir)
	}
	// sendWorkspace delivers intermediate turn output. Background lanes stay
	// silent; final results go through sendWorkspaceWithError below, which is
	// called only from the EventResult delivery block (skipped for background
	// turns in favor of deliverBackgroundCompletion).
	sendWorkspace := func(p Platform, replyCtx any, content string) {
		if state.backgroundState() {
			return
		}
		e.sendForWorkspace(p, replyCtx, content, workspaceDir)
	}
	sendWorkspaceWithError := func(p Platform, replyCtx any, content string) error {
		return e.sendWithErrorForWorkspace(p, replyCtx, content, workspaceDir)
	}
	sendUnsurfacedCommentaryText := func(p Platform, replyCtx any) {
		if !commentaryFlushActive || segmentStart >= len(textParts) {
			return
		}
		unsent := strings.Join(textParts[segmentStart:], "")
		if strings.TrimSpace(unsent) == "" {
			return
		}
		for _, chunk := range SplitMessageCodeFenceAware(unsent, maxPlatformMessageLen) {
			if err := sendWorkspaceWithError(p, replyCtx, chunk); err != nil {
				slog.Warn("failed to send unsurfaced commentary text", "platform", p.Name(), "content_len", len(unsent), "error", err)
				return
			}
		}
		segmentStart = len(textParts)
		commentaryTextSurfaced = true
	}

	// Streaming card: aggregate entire turn into a single updatable card.
	var streamCard StreamingCard
	var cardToolCalls []cardToolEntry  // track tool calls for card content
	var cardThinkingText string        // latest thinking text
	var cardAnswerText strings.Builder // accumulated answer text

	if scp, ok := initPlatform.(StreamingCardPlatform); ok && !state.backgroundState() {
		if sc, err := scp.CreateStreamingCard(e.ctx, initReplyCtx); err != nil {
			slog.Warn("streaming card creation failed, falling back to normal messages", "error", err)
		} else {
			streamCard = sc
			slog.Info("streaming card created for turn", "session", sessionKey)
		}
	}
	buildStreamCardContent := func(thinking string, tools []cardToolEntry, answer string) string {
		return buildCardContent(workspaceRenderer(thinking), renderCardToolReferences(tools, workspaceRenderer), workspaceRenderer(answer))
	}
	// Narration "progress" (see narration.go): segments go into the progress
	// card, nothing is previewed, and lastNarration is the last segment that
	// went there, which answers a turn that ends on a tool call.
	var narrationMode bool
	var lastNarration string
	var previewCfg StreamPreviewCfg
	// resetNarration reads the narration setting for a turn: /display can
	// switch the mode between the turns of one loop.
	resetNarration := func() {
		narrationMode = e.narrationInProgress()
		lastNarration = ""
		previewCfg = e.streamPreview
		if narrationMode {
			previewCfg.Enabled = false
		}
	}
	resetNarration()
	sp := newStreamPreview(previewCfg, initPlatform, initReplyCtx, e.ctx, workspaceRenderer)
	cp := newCompactProgressWriter(e.ctx, initPlatform, initReplyCtx, e.agent.Name(), e.i18n.CurrentLang(), workspaceRenderer)
	// sendSegment surfaces a text segment that a tool call, thinking block
	// or permission prompt ended: as messages of its own, or with narration
	// "progress" as an update in the progress card.
	sendSegment := func(p Platform, replyCtx any, segment string) {
		if segment == "" {
			return
		}
		if narrationMode {
			switch narrate(cp, segment) {
			case narrationCarded:
				// Only narration kept in the card can answer the turn later;
				// one already sent as a message must not be sent again.
				lastNarration = segment
				return
			case narrationHeld:
				return
			}
			lastNarration = ""
		}
		for _, chunk := range SplitMessageCodeFenceAware(segment, maxPlatformMessageLen) {
			sendWorkspace(p, replyCtx, chunk)
		}
	}
	state.mu.Unlock()
	if agentSession == nil {
		return
	}

	// Send instant confirmation reply if enabled and no streaming card is active.
	// Streaming cards provide their own "processing" indicator, so instant reply
	// is only needed when the platform doesn't support cards or card creation failed.
	if e.instantReply.Enabled && streamCard == nil && !state.backgroundState() && fgCtx.Err() == nil {
		replyContent := e.instantReply.Content
		if replyContent == "" {
			replyContent = e.i18n.T(MsgStarting)
		}
		e.send(initPlatform, initReplyCtx, replyContent)
	}

	// Idle timeout: resets on every received event (0 = disabled)
	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	if e.eventIdleTimeout > 0 {
		idleTimer = time.NewTimer(e.eventIdleTimeout)
		defer idleTimer.Stop()
		idleCh = idleTimer.C
	}

	// Max turn time: absolute wall-clock cap that does NOT reset on events.
	// Prevents long-running tool calls from blocking the session forever (#1091).
	var turnDeadlineCh <-chan time.Time
	var turnDeadlineTimer *time.Timer
	var turnDeadlineAt time.Time
	if e.maxTurnTime > 0 {
		turnDeadlineAt = time.Now().Add(e.maxTurnTime)
		turnDeadlineTimer = time.NewTimer(time.Until(turnDeadlineAt))
		defer turnDeadlineTimer.Stop()
		turnDeadlineCh = turnDeadlineTimer.C
	}
	expireTurn := func() {
		// Invalidate buttons before the platform send, which can block.
		state.markStopped()
		state.mu.Lock()
		p := state.platform
		pending := state.pending
		state.pending = nil
		state.pendingUserInput = nil
		state.mu.Unlock()
		if pending != nil {
			pending.resolve()
		}
		slog.Warn("agent turn exceeded max_turn_time", "session_key", sessionKey,
			"max_turn_time", e.maxTurnTime, "elapsed", time.Since(turnStart))
		cp.Finalize(ProgressCardStateFailed)
		sp.discard()
		sendUnsurfacedCommentaryText(p, replyCtx)
		notice := e.i18n.Tf(MsgTurnDeadlineExceeded, e.maxTurnTime)
		if state.backgroundState() {
			e.finishBackgroundError(state, sessions, session, notice)
		} else {
			e.send(p, replyCtx, notice)
		}
	}

	if as == nil {
		return
	}
	events := as.Events()
	stopCh := state.stopSignal()
	finalizeOpenRichCardSilent := func(p Platform) {
		if e.display.CardMode != "rich" || cardMessageID == nil || p == nil {
			return
		}
		richCardSupporter, hasRichCard := p.(RichCardSupporter)
		if !hasRichCard {
			return
		}
		state.mu.Lock()
		agentSess := state.agentSession
		wsDir := state.workspaceDir
		state.mu.Unlock()
		renderForPlatform := func(content string) string {
			return e.renderOutgoingContentForWorkspace(p, content, wsDir)
		}
		richMarkdownResolver, hasRichMarkdownResolver := p.(RichCardMarkdownResolver)
		resolveMarkdown := func(markdown string) string {
			markdown = renderForPlatform(markdown)
			if !hasRichMarkdownResolver || markdown == "" {
				return markdown
			}
			return richMarkdownResolver.ResolveRichCardMarkdown(e.ctx, markdown, true)
		}
		statusFooter := e.composeRichStatusFooter(false, turnStart, e.agent, agentSess, wsDir)
		silentBody := richCardText()
		if stripped, ok := stripTrailingSilent(silentBody); ok {
			silentBody = strings.TrimRight(stripped, " \t\r\n")
		}
		if silentBody != "" || len(toolSteps) > 0 {
			card := richCardSupporter.BuildRichCard(CardStatusDone, "", renderToolStepReferences(toolSteps, renderForPlatform), resolveMarkdown(silentBody), false, statusFooter)
			if updater, ok := p.(MessageUpdater); ok {
				if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err != nil {
					slog.Debug("rich card: failed to finalize card on silent reply", "platform", p.Name(), "error", err)
				}
			}
		} else if updater, ok := p.(MessageUpdater); ok {
			card := richCardSupporter.BuildRichCard(CardStatusDone, "", nil, "", false, statusFooter)
			if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err != nil {
				slog.Debug("rich card: failed to finalize empty card on silent reply", "platform", p.Name(), "error", err)
			}
		} else if cleaner, ok := p.(PreviewCleaner); ok {
			if err := cleaner.DeletePreviewMessage(e.ctx, cardMessageID); err != nil {
				slog.Debug("rich card: failed to delete card on silent reply", "platform", p.Name(), "error", err)
			}
		}
		cardMessageID = nil
	}
	cleanupPreviewOnExit := func() {
		if e.streamPreview.StopBehavior == StopBehaviorFreeze {
			sp.freeze()
			sp.detachPreview()
		} else {
			sp.discard()
		}
		if e.ctx.Err() == nil {
			state.mu.Lock()
			p := state.platform
			state.mu.Unlock()
			finalizeOpenRichCardSilent(p)
		}
	}
	for {
		if fgCtx.Err() != nil {
			cleanupPreviewOnExit()
			return
		}
		var event Event
		var ok bool

		// A progress edit the platform's update interval held back is sent
		// once the interval passes, not only with the next agent event.
		var heldEditCh <-chan time.Time
		if delay, held := cp.heldEditDelay(); held {
			heldEditCh = time.After(delay)
		}

		select {
		case <-heldEditCh:
			cp.flushHeldEdit()
			continue
		case <-stopCh:
			cleanupPreviewOnExit()
			return
		case <-fgCtx.Done():
			cleanupPreviewOnExit()
			return
		case event, ok = <-events:
			if !ok {
				goto channelClosed
			}
			if fgCtx.Err() != nil {
				state.mu.Lock()
				state.eventsNeedResync = true
				state.mu.Unlock()
				cleanupPreviewOnExit()
				return
			}
		case err := <-pendingSend:
			pendingSend = nil
			state.mu.Lock()
			state.steerStarting = false
			if err == nil {
				if !state.stopped && !state.steerUncertain {
					state.steerAdmissionClosed = false
					state.steerHandoff = false
				}
			}
			state.mu.Unlock()
			if err == nil {
				e.kickBusySteerDispatcher(state, session, sessions)
			}
			if err != nil {
				slog.Error("failed to send prompt", "error", err, "session_key", sessionKey)
				sp.discard()
				if stopTyping != nil {
					stopTyping()
					stopTyping = nil
				}
				userMsg, _ := e.agentErrorReply(err)
				// A correlated RPC Send reports an unacknowledged primary's EOF
				// here, not as EventError. Read the session under state.mu so a
				// concurrent restart cannot flip the decision mid-check, and settle
				// any native ACK reservation before recovering the queue.
				e.sealBusySteerHandoff(state)
				state.mu.Lock()
				dead := !agentSession.Alive()
				state.mu.Unlock()
				if dead {
					// Recover only the unsent queue: the restart keeps the turns
					// it can still run instead of dropping them as failed.
					e.cleanupInteractiveStateForRestart(sessionKey, state)
				} else {
					// The transport survived the rejection, so no restart will
					// replay these inputs: report the failed primary to each one.
					e.notifyDroppedQueuedMessagesWithText(state, userMsg)
				}
				state.mu.Lock()
				p := state.platform
				state.mu.Unlock()
				if state.backgroundState() {
					e.finishBackgroundError(state, sessions, session, userMsg)
				} else if err := e.taskStatuses.MarkDelivery(taskSessionKey, msgID, deliveryOutcomeForSend(e.sendWithError(p, replyCtx, userMsg))); err != nil {
					slog.Warn("task error delivery outcome could not be persisted", "session", taskSessionKey, "msg_id", msgID, "error", err)
				}
				return
			}
			continue
		case <-idleCh:
			slog.Error("agent session idle timeout: no events for too long, killing session",
				"session_key", sessionKey, "timeout", e.eventIdleTimeout, "elapsed", time.Since(turnStart))
			cp.Finalize(ProgressCardStateFailed)
			sp.discard()
			state.mu.Lock()
			state.eventsNeedResync = true
			p := state.platform
			state.mu.Unlock()
			sendUnsurfacedCommentaryText(p, replyCtx)
			timeoutMsg := fmt.Sprintf(e.i18n.T(MsgAgentIdleTimeout), e.eventIdleTimeout)
			if state.backgroundState() {
				e.finishBackgroundError(state, sessions, session, timeoutMsg)
			} else {
				e.send(p, replyCtx, timeoutMsg)
			}
			e.notifyDroppedQueuedMessagesWithText(state, e.i18n.T(MsgQueuedMessageTimedOut))
			e.cleanupInteractiveState(sessionKey, state)
			return
		case <-turnDeadlineCh:
			expireTurn()

			// Two-phase shutdown: first try a graceful stop so the agent can
			// write its final state before dying (preserves --resume ability).
			// If it doesn't exit within a short grace window, force-kill.
			state.asyncMidTurnMu.Lock()
			state.markStopped()
			state.asyncMidTurnMu.Unlock()
			gracePeriod := 10 * time.Second
			graceTimer := time.NewTimer(gracePeriod)
		graceLoop:
			for {
				select {
				case evt, ok := <-events:
					if !ok || (ok && evt.Done) {
						// Agent exited cleanly; state is intact, resume will work.
						slog.Info("agent exited gracefully after max_turn_time stop signal",
							"session_key", sessionKey, "elapsed", time.Since(turnStart))
						graceTimer.Stop()
						state.mu.Lock()
						state.eventsNeedResync = false
						state.mu.Unlock()
						break graceLoop
					}
				case <-graceTimer.C:
					// Agent did not stop within grace period — force-kill.
					slog.Error("agent did not stop within grace period after max_turn_time; force-killing",
						"session_key", sessionKey, "grace_period", gracePeriod)
					graceTimer.Stop()
					state.mu.Lock()
					state.eventsNeedResync = true
					state.mu.Unlock()
					e.cleanupInteractiveState(sessionKey, state)
					return
				}
			}
			// Graceful exit path: cleanupInteractiveState closes the session,
			// but eventsNeedResync=false so the next --resume works correctly.
			e.cleanupInteractiveState(sessionKey, state)
			return
		case <-e.ctx.Done():
			state.mu.Lock()
			state.eventsNeedResync = true
			state.mu.Unlock()
			return
		}

		if state.isStopped() {
			sp.discard()
			state.mu.Lock()
			p := state.platform
			state.eventsNeedResync = true
			state.mu.Unlock()
			if e.ctx.Err() == nil {
				finalizeOpenRichCardSilent(p)
			}
			return
		}

		if event.Type == EventGoal {
			e.relayGoalEvent(state, session, sessions, event)
			continue
		}

		// Reset idle timer after receiving an event
		if idleTimer != nil {
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(e.eventIdleTimeout)
		}

		firstEvent := !firstEventLogged
		if firstEvent {
			firstEventLogged = true
			if elapsed := time.Since(waitStart); elapsed >= slowAgentFirstEvent {
				slog.Warn("slow agent first event", "elapsed", elapsed, "session", sessionKey, "event_type", event.Type)
			}
		}

		state.mu.Lock()
		p := state.platform
		state.mu.Unlock()

		// main codebase has no per-session quiet flag; pr309 referenced
		// sessionQuiet which we drop. e.display.ThinkingMessages /
		// ToolMessages handle user-level quiet in the fallback branches.
		richCardSupporter, hasRichCard := p.(RichCardSupporter)
		// Card 2.0 rich-card path is opt-in via [display] mode = "rich".
		// Default "legacy" keeps upstream behavior for all platforms.
		if e.display.CardMode != "rich" {
			hasRichCard = false
		}
		richMarkdownResolver, hasRichMarkdownResolver := p.(RichCardMarkdownResolver)
		resolveRichCardMarkdown := func(markdown string, final bool) string {
			markdown = workspaceRenderer(markdown)
			if !hasRichMarkdownResolver || markdown == "" {
				return markdown
			}
			return richMarkdownResolver.ResolveRichCardMarkdown(e.ctx, markdown, final)
		}
		renderRichSteps := func(steps []ToolStep) []ToolStep {
			return renderToolStepReferences(steps, workspaceRenderer)
		}
		buildResolvedRichCard := func(status CardStatus, title string, steps []ToolStep, markdown string, streaming bool, statusFooter string) string {
			return richCardSupporter.BuildRichCard(status, title, renderRichSteps(steps), resolveRichCardMarkdown(markdown, !streaming), streaming, statusFooter)
		}

		switch event.Type {
		case EventModelSwitch:
			if state.backgroundState() {
				break
			}
			e.relayModelSwitch(p, replyCtx, sessionKey, event.ModelSwitch)

		case EventHookRejected:
			// Claude Code emits this between a Stop-hook-rejected draft and its
			// rewritten answer. Discard only per-segment assistant text state so
			// final aggregation cannot concatenate the invalid draft.
			textParts = nil
			segmentStart = 0
			silentBoundary = 0
			lastNarration = ""
			silentHold = false
			commentaryFlushActive = false
			commentaryTextSurfaced = false
			partialText = ""
			richSegmentStart = 0
			cardAnswerText.Reset()
			lastRichCardUpdate = time.Time{}
			lastRichCardLen = 0

		case EventThinking:
			if state.backgroundState() || isEllipsisOnly(event.Content) {
				break
			}
			if hasRichCard {
				// When thinking messages are suppressed, skip card creation.
				if !e.display.ThinkingMessages {
					silentBoundary = len(textParts)
					break
				}
				if thinking := strings.TrimSpace(truncateIf(event.Content, e.display.ThinkingMaxLen)); thinking != "" {
					toolSteps = append(toolSteps, ToolStep{
						Kind:    ToolStepKindThinking,
						Name:    "Thinking",
						Summary: thinking,
						Done:    true,
					})
				}
				if cardMessageID == nil {
					card := buildResolvedRichCard(CardStatusThinking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
					if starter, ok := p.(PreviewStarter); ok {
						handle, err := starter.SendPreviewStart(e.ctx, replyCtx, card)
						if err != nil {
							slog.Debug("rich card: failed to create initial thinking card", "platform", p.Name(), "error", err)
						} else {
							cardMessageID = handle
						}
					}
				} else if updater, ok := p.(MessageUpdater); ok {
					card := buildResolvedRichCard(CardStatusThinking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
					if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err != nil {
						slog.Debug("rich card: failed to update thinking card", "platform", p.Name(), "error", err)
					}
				}
				break
			}
			// When thinking messages are hidden, behavior depends on display mode:
			//   quiet:   append separator to keep all text in one card
			//   compact: freeze+detach to split text into separate cards
			if !e.display.ThinkingMessages && len(textParts) > segmentStart {
				silentBoundary = len(textParts)
				if e.display.Mode == "quiet" {
					if sp.canPreview() && sp.appendSeparator("\n\n") {
						textParts = append(textParts, "\n\n")
					}
				} else {
					if sp.canPreview() {
						sp.freeze()
						sp.detachPreview()
					} else {
						segment := strings.Join(textParts[segmentStart:], "")
						sendSegment(p, replyCtx, segment)
					}
					segmentStart = len(textParts)
				}
				silentHold = false
			}
			if e.display.ThinkingMessages && event.Content != "" {
				// --- StreamingCard path ---
				if streamCard != nil && !streamCard.Failed() {
					cardThinkingText = truncateIf(event.Content, e.display.ThinkingMaxLen)
					if !state.backgroundState() {
						_ = streamCard.Update(e.ctx, buildStreamCardContent(cardThinkingText, cardToolCalls, cardAnswerText.String()))
					}
					continue // skip original independent message sending
				}
				// --- Original path (fallback) ---
				// Flush accumulated text segment before thinking display
				previewActive := sp.canPreview()
				if len(textParts) > segmentStart {
					if !previewActive {
						segment := strings.Join(textParts[segmentStart:], "")
						sendSegment(p, replyCtx, segment)
					}
					segmentStart = len(textParts)
					silentHold = false
				}
				sp.freeze()
				if previewActive {
					sp.detachPreview() // keep frozen preview visible as permanent message
				}
				preview := truncateIf(event.Content, e.display.ThinkingMaxLen)
				thinkingMsg := fmt.Sprintf(e.i18n.T(MsgThinking), preview)
				if !cp.AppendEvent(ProgressEntryThinking, preview, "", thinkingMsg) {
					if progressStyleForTarget(p, replyCtx) == progressStyleLegacy {
						sendWorkspace(p, replyCtx, thinkingMsg)
					}
				}
			}

		case EventToolUse:
			toolCount++
			if state.backgroundState() {
				break
			}
			if hasRichCard {
				// When tool messages are suppressed, skip card updates on tool events.
				if !e.display.ToolMessages {
					silentBoundary = len(textParts)
					break
				}
				toolSteps = appendToolStep(toolSteps, event.ToolName, truncateIf(formatToolInput(event.ToolName, event.ToolInput), e.display.ToolMaxLen))
				if cardMessageID == nil {
					card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
					if starter, ok := p.(PreviewStarter); ok {
						handle, err := starter.SendPreviewStart(e.ctx, replyCtx, card)
						if err != nil {
							slog.Debug("rich card: failed to create initial tool card", "platform", p.Name(), "error", err)
						} else {
							cardMessageID = handle
						}
					}
				} else if updater, ok := p.(MessageUpdater); ok {
					card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
					if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err != nil {
						slog.Debug("rich card: failed to update tool card", "platform", p.Name(), "error", err)
					}
				}
				break
			}
			// When tool messages are hidden, behavior depends on display mode:
			//   quiet:   append separator to keep all text in one card
			//   compact: freeze+detach to split text into separate cards
			if !e.display.ToolMessages && len(textParts) > segmentStart {
				silentBoundary = len(textParts)
				if e.display.Mode == "quiet" {
					if sp.canPreview() && sp.appendSeparator("\n\n") {
						textParts = append(textParts, "\n\n")
					}
				} else {
					if sp.canPreview() {
						sp.freeze()
						sp.detachPreview()
					} else {
						segment := strings.Join(textParts[segmentStart:], "")
						sendSegment(p, replyCtx, segment)
					}
					segmentStart = len(textParts)
				}
				silentHold = false
			}
			if e.display.ToolMessages {
				// --- StreamingCard path ---
				if streamCard != nil && !streamCard.Failed() {
					toolInput := formatToolInput(event.ToolName, event.ToolInput)
					if toolInput != event.ToolInput {
						toolInput = truncateIf(toolInput, e.display.ToolMaxLen)
					}
					var formattedInput string
					if toolInput == "" {
						formattedInput = ""
					} else if strings.EqualFold(event.ToolName, "TodoWrite") && toolInput != event.ToolInput {
						formattedInput = toolInput
					} else if strings.Contains(toolInput, "```") {
						formattedInput = toolInput
					} else if strings.Contains(toolInput, "\n") || utf8.RuneCountInString(toolInput) > 200 {
						lang := toolCodeLang(event.ToolName, toolInput)
						formattedInput = fmt.Sprintf("```%s\n%s\n```", lang, toolInput)
					} else {
						switch event.ToolName {
						case "shell", "run_shell_command", "Bash":
							formattedInput = fmt.Sprintf("```bash\n%s\n```", toolInput)
						default:
							formattedInput = fmt.Sprintf("`%s`", toolInput)
						}
					}
					cardToolCalls = append(cardToolCalls, cardToolEntry{
						Index: toolCount,
						Name:  event.ToolName,
						Input: formattedInput,
					})
					if !state.backgroundState() {
						_ = streamCard.Update(e.ctx, buildStreamCardContent(cardThinkingText, cardToolCalls, cardAnswerText.String()))
					}
					continue // skip original independent message sending
				}
				// --- Original path (fallback) ---
				// Flush accumulated text segment before tool display
				previewActive := sp.canPreview()
				if len(textParts) > segmentStart {
					if !previewActive {
						segment := strings.Join(textParts[segmentStart:], "")
						sendSegment(p, replyCtx, segment)
					}
					segmentStart = len(textParts)
					silentHold = false
				}
				sp.freeze()
				if previewActive {
					sp.detachPreview() // keep frozen preview visible as permanent message
				}
				toolInput := formatToolInput(event.ToolName, event.ToolInput)
				if toolInput != event.ToolInput {
					toolInput = truncateIf(toolInput, e.display.ToolMaxLen)
				}
				var formattedInput string
				if toolInput == "" {
					formattedInput = ""
				} else if strings.EqualFold(event.ToolName, "TodoWrite") && toolInput != event.ToolInput {
					formattedInput = toolInput
				} else if strings.Contains(toolInput, "```") {
					formattedInput = toolInput
				} else if strings.Contains(toolInput, "\n") || utf8.RuneCountInString(toolInput) > 200 {
					lang := toolCodeLang(event.ToolName, toolInput)
					formattedInput = fmt.Sprintf("```%s\n%s\n```", lang, toolInput)
				} else {
					switch event.ToolName {
					case "shell", "run_shell_command", "Bash":
						formattedInput = fmt.Sprintf("```bash\n%s\n```", toolInput)
					default:
						formattedInput = fmt.Sprintf("`%s`", toolInput)
					}
				}
				toolMsg := fmt.Sprintf(e.i18n.T(MsgTool), toolCount, event.ToolName, formattedInput)
				// Truncate the tool input that goes into the progress card payload so
				// tool_max_len applies uniformly to progress_style=card, matching
				// the rich-card path. event.ToolInput itself is left untouched.
				cardToolInput := truncateIf(toolInput, e.display.ToolMaxLen)
				if !cp.AppendEvent(ProgressEntryToolUse, cardToolInput, event.ToolName, toolMsg) {
					// Compact/card progress is best-effort. If its editable card
					// fails, do not turn every subsequent tool event into a new
					// chat message; the final answer remains authoritative.
					if progressStyleForTarget(p, replyCtx) == progressStyleLegacy {
						for _, chunk := range SplitMessageCodeFenceAware(toolMsg, maxPlatformMessageLen) {
							sendWorkspace(p, replyCtx, chunk)
						}
					}
				}
			}

		case EventToolResult:
			if state.backgroundState() {
				break
			}
			if e.display.ToolMessages {
				result := strings.TrimSpace(event.ToolResult)
				if result == "" {
					result = strings.TrimSpace(event.Content)
				}
				if result != "" {
					result = truncateIf(result, e.display.ToolMaxLen)
				}
				if result != "" || event.ToolStatus != "" || event.ToolExitCode != nil || event.ToolSuccess != nil {
					if hasRichCard {
						toolSteps = mergeRichToolResult(toolSteps, event, result, e.display.ToolMaxLen)
						if cardMessageID == nil {
							card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
							if starter, ok := p.(PreviewStarter); ok {
								handle, err := starter.SendPreviewStart(e.ctx, replyCtx, card)
								if err != nil {
									slog.Debug("rich card: failed to create tool-result card", "platform", p.Name(), "error", err)
								} else {
									cardMessageID = handle
								}
							}
						} else if updater, ok := p.(MessageUpdater); ok {
							card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
							if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err != nil {
								slog.Debug("rich card: failed to update tool-result card", "platform", p.Name(), "error", err)
							}
						}
						break
					}
					resultMsg := e.formatToolResultEventFallback(event.ToolName, result, event.ToolStatus, event.ToolExitCode, event.ToolSuccess)
					entry := ProgressCardEntry{
						Kind:     ProgressEntryToolResult,
						Tool:     event.ToolName,
						Text:     result,
						Status:   event.ToolStatus,
						ExitCode: event.ToolExitCode,
						Success:  event.ToolSuccess,
					}
					if !cp.AppendStructured(entry, resultMsg) {
						if progressStyleForTarget(p, replyCtx) == progressStyleLegacy && !SuppressStandaloneToolResultEvent(p) {
							if !state.backgroundState() {
								e.sendRaw(p, replyCtx, resultMsg)
							}
						}
					}
				}
			}

		case EventCardPreview:
			if streamCard == nil || streamCard.Failed() {
				continue
			}
			// A snapshot replaces the draft only. EventText remains the sole
			// source of answer segments for history and final delivery.
			preview := event.Content
			if e.display.HideAgentFooter {
				preview = stripAgentFooterLines(preview)
			}
			preview, _ = stripTrailingSilent(preview)
			if couldBeSilentPrefix(preview) || isEllipsisOnly(preview) || isSilentReply(preview) {
				continue
			}
			if err := streamCard.Update(e.ctx, buildStreamCardContent(cardThinkingText, cardToolCalls, preview)); err != nil {
				slog.Warn("streaming card preview failed", "error", err)
			}

		case EventText:
			content := event.Content
			if e.display.HideAgentFooter {
				content = stripAgentFooterLines(content)
			}
			if state.backgroundState() {
				// Keep accumulating for history/final text, but make no platform
				// calls (preview, rich card, streaming card or chat chunks).
				if content != "" && !isEllipsisOnly(content) {
					textParts = append(textParts, content)
					partialText += content
				}
				break
			}
			if pendingSilentSegment != "" {
				// A following text chunk proves the marker was part of
				// ordinary content, so restore it before rendering.
				content = pendingSilentSegment + content
				pendingSilentSegment = ""
			}
			// Some agents emit a final, standalone NO_REPLY text segment after
			// visible narration. Do not append it directly to the previous
			// segment or render it in a preview; the concatenation would turn
			// "narration" + "NO_REPLY" into a visible literal marker.
			if isSilentReply(content) && strings.TrimSpace(strings.Join(textParts, "")) != "" {
				pendingSilentSegment = content
				continue
			}
			if content != "" && !isEllipsisOnly(content) {
				// Commentary flush (e.g. OpenCode "commentary" phase on Telegram):
				// a completed commentary part is delivered immediately as its own
				// message instead of being aggregated into the final reply. Only
				// taken when nothing from the current segment is pending, so
				// ordering with previously buffered text is preserved.
				commentaryHandled := false
				if commentaryPlatform, ok := p.(CommentaryFlushPlatform); ok && commentaryPlatform.SupportsCommentaryFlush() &&
					event.TextPhase == TextPhaseCommentary && streamCard == nil && !hasRichCard &&
					segmentStart == len(textParts) && !couldBeSilentPrefix(content) {
					partialText += content
					commentaryHandled = true
					flushAsMessage := !narrationMode
					if narrationMode {
						switch narrate(cp, content) {
						case narrationCarded:
							lastNarration = content
							textParts = append(textParts, content)
							segmentStart = len(textParts)
						case narrationHeld:
							textParts = append(textParts, content)
							segmentStart = len(textParts)
						case narrationAsMessage:
							lastNarration = ""
							flushAsMessage = true
						}
					}
					if flushAsMessage {
						commentaryFlushActive = true
						chunks := SplitMessageCodeFenceAware(content, maxPlatformMessageLen)
						partStart := len(textParts)
						textParts = append(textParts, chunks...)
						for _, chunk := range chunks {
							if err := sendWorkspaceWithError(p, replyCtx, chunk); err != nil {
								slog.Warn("commentary flush failed; keeping unsent suffix for final fallback",
									"platform", p.Name(), "part_id", event.PartID, "content_len", len(content), "error", err)
								break
							}
							segmentStart++
							commentaryTextSurfaced = true
						}
						if commentaryTextSurfaced {
							sp.discard()
							silentHold = false
							slog.Debug("commentary flushed", "platform", p.Name(), "part_id", event.PartID,
								"delivered_chunks", segmentStart-partStart, "total_chunks", len(chunks), "content_len", len(content))
						}
					}
				}

				// Pre-compute silentHold transition including this chunk so the
				// rich-card path doesn't leak a preview that gets recalled at
				// end-of-stream when the text resolves to bare NO_REPLY (Lark
				// renders the recall as "撤回了一条消息"). Both rich and legacy
				// paths share this single transition; couldBeSilentPrefix is
				// monotonically decreasing as segments grow, so the transition
				// is held → released at most once per segment.
				var peekSegment string
				var releasedNow bool
				if !commentaryHandled {
					peekSegment = strings.Join(textParts[segmentStart:], "") + content
					prevHold := silentHold
					silentHold = couldBeSilentPrefix(peekSegment)
					releasedNow = prevHold && !silentHold
				}

				// handledByStreamCard also covers the commentary path above: the
				// completed part was either delivered or retained for the terminal
				// fallback after a send failure.
				handledByStreamCard := commentaryHandled
				if !handledByStreamCard && streamCard != nil && !streamCard.Failed() {
					textParts = append(textParts, content) // always accumulate for history
					if !silentHold {
						if releasedNow {
							cardAnswerText.WriteString(peekSegment)
						} else {
							cardAnswerText.WriteString(content)
						}
						if !state.backgroundState() {
							_ = streamCard.Update(e.ctx, buildStreamCardContent(cardThinkingText, cardToolCalls, cardAnswerText.String()))
						}
					}
					handledByStreamCard = true
				}
				if !handledByStreamCard {
					if len(textParts) == 0 {
						if hasRichCard {
							if cardMessageID == nil && !silentHold {
								card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
								if starter, ok := p.(PreviewStarter); ok {
									handle, err := starter.SendPreviewStart(e.ctx, replyCtx, card)
									if err != nil {
										slog.Debug("rich card: failed to create initial text card", "platform", p.Name(), "error", err)
									} else {
										cardMessageID = handle
									}
								}
							}
						} else if !silentHold {
							sp.setStatus(CardStatusWorking)
						}
					}
					textParts = append(textParts, content)
					partialText += content
					if hasRichCard {
						if !silentHold {
							// Lazy creation: if we held during the first text events and
							// only released this chunk, the initial-create branch above
							// won't fire (textParts is non-empty by now). Build the card
							// here using the accumulated partialText so the card emerges
							// with the post-prefix content already in body.
							if cardMessageID == nil {
								card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
								if starter, ok := p.(PreviewStarter); ok {
									handle, err := starter.SendPreviewStart(e.ctx, replyCtx, card)
									if err != nil {
										slog.Debug("rich card: failed to create deferred text card", "platform", p.Name(), "error", err)
									} else {
										cardMessageID = handle
									}
								}
							}
							// Throttle: cardkit-v1 streaming text path uses tighter limits (200ms / 20 chars)
							// for smoother typewriter UX; full-card Patch fallback keeps the original 1500ms / 30 chars.
							streamer, hasStreamer := p.(RichCardTextStreamer)
							throttleDur := 1500 * time.Millisecond
							throttleChars := 30
							if hasStreamer && cardMessageID != nil {
								throttleDur = 200 * time.Millisecond
								throttleChars = 20
							}
							if cardMessageID != nil && (time.Since(lastRichCardUpdate) > throttleDur || len(partialText)-lastRichCardLen > throttleChars) {
								// Prefer per-element streaming text update (cardkit-v1) when available;
								// it engages Lark's native typewriter rendering. Falls back to
								// full-card Patch on ErrNotSupported (handle without cardID) or any error.
								streamed := false
								if hasStreamer {
									streamBody := resolveRichCardMarkdown(richCardText(), false)
									if err := streamer.StreamRichCardText(e.ctx, cardMessageID, streamBody); err == nil {
										lastRichCardUpdate = time.Now()
										lastRichCardLen = len(partialText)
										streamed = true
									} else if !errors.Is(err, ErrNotSupported) {
										slog.Debug("rich card: streaming text update failed, falling back to full Patch", "platform", p.Name(), "error", err)
									}
								}
								if !streamed {
									card := buildResolvedRichCard(CardStatusWorking, "", toolSteps, richCardText(), true, e.composeRichStatusFooter(true, turnStart, e.agent, agentSession, state.workspaceDir))
									if updater, ok := p.(MessageUpdater); ok {
										if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err == nil {
											lastRichCardUpdate = time.Now()
											lastRichCardLen = len(partialText)
										} else {
											slog.Debug("rich card: failed to update text card", "platform", p.Name(), "error", err)
										}
									}
								}
							}
						}
					} else {
						if !silentHold && sp.canPreview() {
							if releasedNow {
								sp.appendText(peekSegment) // flush all held chunks at once
							} else {
								sp.appendText(content)
							}
						}
					}
				}
			}
			if event.SessionID != "" {
				e.noteAgentSessionID(state, event.SessionID)
				wasEmpty := session.GetAgentSessionID() == ""
				if session.GetAgentSessionID() != event.SessionID {
					session.SetAgentSessionID(event.SessionID, e.agent.Name())
					if wasEmpty {
						if pendingName := session.PendingAgentSessionName(); pendingName != "" {
							sessions.SetSessionName(event.SessionID, pendingName)
						}
					}
					sessions.Save()
				}
			}

		case EventUserInputRequest:
			e.showAsyncUserInput(state, p, replyCtx, event)

		case EventPermissionRequest:
			// extension_select is a Pi extension UI request routed via the
			// AskUserQuestion rich-card path. The pi session adapter populates
			// event.Questions so it renders as a button card (same UX as Claude
			// Code's AskUserQuestion).
			//
			// extension_confirm is intentionally NOT in this list: extensions
			// use ctx.ui.confirm() to ask the user for permission on a tool
			// call (e.g. permission-gate on Bash), and the engine must render
			// it as a regular permission request (Allow/Deny) so the UX
			// matches other agents. See forwardConfirm in agent/pi/session.go.
			isAskQuestion := (event.ToolName == "AskUserQuestion" ||
				event.ToolName == "extension_select") && len(event.Questions) > 0

			policy := e.permissionReview.Load()
			state.mu.Lock()
			autoApprove := state.approveAll && policy == nil && !event.PermissionRequiresReview
			state.mu.Unlock()

			if autoApprove && !isAskQuestion {
				slog.Debug("auto-approving (approve-all)", "request_id", event.RequestID, "tool", event.ToolName)
				_ = agentSession.RespondPermission(event.RequestID, PermissionResult{
					Behavior:     "allow",
					UpdatedInput: event.ToolInputRaw,
				})
				continue
			}

			// Flush accumulated text segment before permission prompt
			previewActive := sp.canPreview()
			if len(textParts) > segmentStart {
				if !previewActive {
					segment := strings.Join(textParts[segmentStart:], "")
					sendSegment(p, replyCtx, segment)
				}
				segmentStart = len(textParts)
				silentHold = false
			}
			// A permission prompt is a visible break in the rich-card stream.
			// Finish the current card before waiting, then let the continuation
			// open a new card while retaining partialText for turn history.
			if hasRichCard {
				if cardMessageID != nil {
					card := buildResolvedRichCard(CardStatusDone, "", toolSteps, richCardText(), false, e.composeRichStatusFooter(false, turnStart, e.agent, agentSession, state.workspaceDir))
					if updater, ok := p.(MessageUpdater); ok {
						if err := updater.UpdateMessage(e.ctx, cardMessageID, card); err != nil {
							slog.Debug("rich card: failed to freeze before permission", "platform", p.Name(), "error", err)
						}
					}
				}
				cardMessageID = nil
				richSegmentStart = len(partialText)
				toolSteps = nil
				lastRichCardUpdate = time.Time{}
				lastRichCardLen = 0
			}
			sp.freeze()
			if previewActive {
				sp.detachPreview() // keep frozen preview visible as permanent message
			}

			slog.Info("permission request",
				"request_id", event.RequestID,
				"tool", event.ToolName,
			)

			pending := &pendingPermission{
				RequestID:       event.RequestID,
				CallbackID:      rand.Text(),
				ToolName:        event.ToolName,
				ToolInput:       event.ToolInputRaw,
				InputPreview:    event.ToolInput,
				Questions:       event.Questions,
				QuestionQuoteID: questionQuoteID(p, replyCtx),
				Resolved:        make(chan struct{}),
			}
			if policy != nil && !isAskQuestion {
				deadline := time.Now().Add(policy.timeout)
				if !turnDeadlineAt.IsZero() && turnDeadlineAt.Before(deadline) {
					deadline = turnDeadlineAt
				}
				pending.review = &permissionReview{
					policy: policy, platform: p, deadline: deadline,
					decision: make(chan string, 1),
				}
			}
			state.mu.Lock()
			if fgCtx.Err() != nil || state.stopped || state.cancelingTurns > 0 {
				state.mu.Unlock()
				sp.discard()
				return
			}
			pending.ActorID = state.currentActorID
			state.pending = pending
			state.mu.Unlock()
			e.taskStatuses.Transition(taskSessionKey, msgID, TaskWaitingApproval)

			if isAskQuestion {
				e.sendLaneQuestion(state, p, replyCtx, event.Questions, 0, syncQuestionID(pending), pending.QuestionQuoteID)
			} else if pending.review == nil {
				permLimit := e.display.ToolMaxLen
				if permLimit > 0 {
					permLimit = permLimit * 8 / 5
				}
				toolInput := truncateIf(event.ToolInput, permLimit)
				if state.backgroundState() {
					laneID := state.laneIDSnapshot()
					prefix := e.i18n.Tf(MsgBgPermissionPrefix, laneID, laneID)
					prompt := prefix + "\n\n" + e.i18n.Tf(MsgPermCardBody, event.ToolName, toolInput)
					e.sendPermissionPrompt(p, replyCtx, prompt, event.ToolName, toolInput, pending.CallbackID, prefix)
				} else {
					prompt := e.i18n.Tf(MsgPermissionPrompt, event.ToolName, toolInput)
					e.sendPermissionPrompt(p, replyCtx, prompt, event.ToolName, toolInput, pending.CallbackID)
				}
			}
			if state.backgroundState() {
				sessions.SetLaneStatus(state.laneKeySnapshot(), LaneStatusWaitingPermission, "")
			}

			// Stop idle timer while waiting for user permission response;
			// the user may take a long time to decide, and we don't want
			// the idle timeout to kill the session during that wait.
			if idleTimer != nil {
				idleTimer.Stop()
			}

			if pending.review != nil {
				turnExpired, stopped := e.waitForPermissionReview(state, agentSession, p, replyCtx, pending, event.ToolInput, turnDeadlineCh, stopCh)
				if turnExpired {
					expireTurn()
				}
				if turnExpired || stopped {
					e.cleanupInteractiveState(sessionKey, state)
					return
				}
			} else {
				select {
				case <-turnDeadlineCh:
					// A blocked approval cannot finish during the usual grace
					// period. Close the session without issuing a tool decision.
					expireTurn()
					e.cleanupInteractiveState(sessionKey, state)
					return
				case <-fgCtx.Done():
					pending.resolve()
					state.mu.Lock()
					if state.pending == pending {
						state.pending = nil
					}
					state.eventsNeedResync = true
					state.mu.Unlock()
					sp.discard()
					return
				case <-stopCh:
					pending.resolve()
					state.mu.Lock()
					if state.pending == pending {
						state.pending = nil
					}
					state.mu.Unlock()
					sp.discard()
					return
				case <-e.ctx.Done():
					pending.resolve()
					return
				case <-pending.Resolved:
					if state.isStopped() || state.userStopped() || e.ctx.Err() != nil {
						return
					}
				}
			}
			e.taskStatuses.Transition(taskSessionKey, msgID, TaskRunning)
			slog.Info("permission resolved", "request_id", event.RequestID)
			if state.backgroundState() && !state.userStopped() {
				sessions.SetLaneStatus(state.laneKeySnapshot(), LaneStatusRunning, "")
			}

			// The stream preview was frozen+detached when this permission
			// request was emitted, so any subsequent EventText in this turn
			// would otherwise be buffered until EventResult and sent as a
			// single bulk message (regression fixed by
			// fix/stream-preview-after-permission). unfreeze() restores the
			// preview so the post-resolution output opens a fresh streaming
			// card and continues to update incrementally.
			sp.unfreeze()

			// Restart idle timer after permission is resolved
			if idleTimer != nil {
				idleTimer.Reset(e.eventIdleTimeout)
			}

		case EventResult:
			// Non-terminal result events (e.g. mid-turn compaction: Claude
			// Code's auto-context-compact emits type:"result" with
			// subtype:"compact"/"compaction" and Done=false) must not trigger
			// turn-completion side effects. Skip them so the outer loop
			// continues to read subsequent tool calls and assistant messages
			// for the same turn. See PR #1272 / issue #481.
			if !event.Done {
				slog.Debug("EventResult: non-terminal result event, continuing event loop",
					"session", session.ID,
					"input_tokens", event.InputTokens,
					"output_tokens", event.OutputTokens,
					"metadata", event.Metadata,
				)
				continue
			}
			phase := TaskCompleted
			if event.Error != nil {
				phase = TaskFailed
			}
			e.taskStatuses.Transition(taskSessionKey, msgID, phase)
			deliveryOutcome := DeliveryDelivered
			recordDelivery := func(outcome TaskDelivery) {
				if deliveryOutcome == DeliveryUnknown {
					outcome = DeliveryUnknown
				}
				if err := e.taskStatuses.MarkDelivery(taskSessionKey, msgID, outcome); err != nil {
					slog.Warn("task delivery outcome could not be persisted", "session", taskSessionKey, "msg_id", msgID, "error", err)
				}
			}
			standaloneSilentSegment := pendingSilentSegment != "" &&
				(event.Content == "" || isSilentReply(event.Content))
			if pendingSilentSegment != "" && !standaloneSilentSegment {
				textParts = append(textParts, pendingSilentSegment)
			}
			pendingSilentSegment = ""
			e.finishBusySteerAdmission(state)
			cp.Finalize(ProgressCardStateCompleted)
			// Use agentSession.CurrentSessionID() instead of event.SessionID.
			// event.SessionID may be empty in some cases, causing the agent_session_id
			// to not be persisted to disk, breaking session resume on next startup.
			if state != nil && agentSession != nil {
				if currentID := agentSession.CurrentSessionID(); currentID != "" {
					e.noteAgentSessionID(state, currentID)
					wasEmpty := session.GetAgentSessionID() == ""
					if session.GetAgentSessionID() != currentID {
						session.SetAgentSessionID(currentID, e.agent.Name())
						if wasEmpty {
							if pendingName := session.PendingAgentSessionName(); pendingName != "" {
								sessions.SetSessionName(currentID, pendingName)
							}
						}
					}
					// Persist the agent's real cwd every turn, not only when the session
					// id changes: the id is often set earlier (event path / initial
					// create) while the cwd is known only after the CLI init event, so
					// gating cwd capture on an id change would miss it. SetAgentCwd
					// ignores empty and is idempotent, so running it each turn is safe.
					// Resume validation reads it back (issue #599 + restart resume).
					if c, ok := agentSession.(interface{ CurrentCwd() string }); ok {
						session.SetAgentCwd(c.CurrentCwd())
					}
					sessions.Save()
				}
			}

			// Mark clean exit so unsolicited reader preserves buffered events.
			state.mu.Lock()
			if fgCtx.Err() == nil && !state.turnCancelled && state.cancelingTurns == 0 &&
				(session == nil || lockGen == 0 || sessionIsHeldBy(session, lockGen)) {
				state.eventsNeedResync = false
			}
			state.cancelMidTurnScopeIfLockGenLocked(lockGen)
			state.mu.Unlock()

			fullResponse := event.Content
			if e.display.HideAgentFooter {
				fullResponse = stripAgentFooterLines(fullResponse)
			}
			// Rich cards stream every text segment into one body. Some agents put
			// only the final segment in EventResult after a tool call; finalizing
			// from that result would erase text already visible in the card and
			// store an incomplete assistant turn in history.
			if hasRichCard && partialText != "" {
				streamedText := partialText
				if e.display.HideAgentFooter {
					streamedText = stripAgentFooterLines(streamedText)
				}
				if !isSilentReply(fullResponse) && len(streamedText) > len(fullResponse) &&
					strings.HasSuffix(strings.TrimSpace(streamedText), strings.TrimSpace(fullResponse)) {
					fullResponse = streamedText
				}
			}
			// When tool progress is hidden, segmentStart stays 0 and textParts
			// contains ALL text across tool boundaries. Prefer the full accumulated
			// text over event.Content which only contains the last assistant segment.
			if len(textParts) > 0 && segmentStart == 0 && !e.display.ToolMessages {
				fullResponse = strings.Join(textParts, "")
			} else if fullResponse == "" && narrationMode && len(textParts) > 0 {
				// The narration is in the progress card: the answer is what
				// came after it, else the last narration. Skip that fallback
				// when the turn was aborted so /stop and CancelTurn stay silent
				// (the stop ack already told the user).
				if fullResponse = strings.Join(textParts[min(segmentStart, len(textParts)):], ""); strings.TrimSpace(fullResponse) == "" {
					state.mu.Lock()
					aborted := state.turnCancelled || state.stopped
					state.mu.Unlock()
					if !aborted {
						fullResponse = lastNarration
					}
				}
			} else if fullResponse == "" && len(textParts) > 0 {
				fullResponse = strings.Join(textParts, "")
			}
			if standaloneSilentSegment && isSilentReply(fullResponse) {
				if narrationMode {
					if post := strings.Join(textParts[min(segmentStart, len(textParts)):], ""); strings.TrimSpace(post) != "" {
						fullResponse = post
					} else if lastNarration != "" {
						state.mu.Lock()
						aborted := state.turnCancelled || state.stopped
						state.mu.Unlock()
						if !aborted {
							fullResponse = lastNarration
						}
					} else {
						fullResponse = strings.Join(textParts, "")
					}
				} else {
					fullResponse = strings.Join(textParts, "")
				}
			}
			if fullResponse == "" {
				state.mu.Lock()
				cancelled := state.turnCancelled
				state.turnCancelled = false // read-and-clear
				stopped := state.stopped
				silentEmpty := state.silentEmpty
				state.mu.Unlock()
				if cancelled || stopped || silentEmpty {
					// User-aborted/cancelled mid-turn with no agent output: stay silent —
					// the /stop ack already told the user. Reuses the NO_REPLY
					// silent-delivery path so no "(empty response)" noise is sent.
					fullResponse = "NO_REPLY"
				} else {
					fullResponse = e.i18n.T(MsgEmptyResponse)
				}
			}

			// Strip any agent-self-reported "[ctx: ~XX%]" marker so it does not
			// leak into the delivered text. The on-screen ctx indicator is now
			// rendered exclusively in the reply footer.
			sdkPlausible := event.InputTokens >= 100
			selfPct := parseSelfReportedCtx(fullResponse)
			cleanResponse := ctxSelfReportRe.ReplaceAllString(fullResponse, "")
			cleanResponse = strings.TrimRight(cleanResponse, "\n ")
			baseResponse := cleanResponse

			contextEstimate := estimateTokensWithPendingAssistant(session.GetHistory(0), baseResponse)

			// Evaluate auto-compress trigger.
			//
			// Prefer the agent's actual API-reported input tokens when the session
			// implements ContextUsageReporter — the text-only heuristic misses
			// tool_use/tool_result blocks (~70-85% of context) and only approximates
			// system prompt + tools + skills via a configured allowance (issue #1115). The real number is the
			// size of the last assistant event's prompt: input + cache_creation +
			// cache_read (the three are disjoint subsets that sum to the full prompt,
			// per Anthropic's usage semantics), which already includes everything
			// the model will see on the next inference call.
			if e.autoCompressEnabled && e.autoCompressMaxTokens > 0 {
				// Resolve the exact prompt size, and record WHY it was
				// unavailable when it was. "The agent reported a small prompt"
				// and "the agent reported nothing and we guessed from text"
				// used to look identical here, which is what kept the original
				// bug invisible.
				usage, hasReporter := replyFooterContextUsage(agentSession)
				usageSource := ""
				if src, ok := agentSession.(UsageSourceReporter); ok {
					usageSource = src.GetUsageSource()
				}
				estimate := contextEstimate + e.autoCompressOverheadTokens
				// Every branch below assigns; declared (not initialised) so the
				// switch is the single place that decides the source.
				var estimateSource string
				switch {
				case !hasReporter:
					estimateSource = "heuristic: agent has no ContextUsageReporter"
				case usage == nil:
					estimateSource = "none: agent has not reported usage yet"
				case usage.UsedTokens <= 0:
					estimateSource = "none: agent reported zero"
				default:
					estimate = usage.UsedTokens
					estimateSource = "exact"
				}
				now := time.Now()
				state.mu.Lock()
				last := state.lastAutoCompressAt
				state.mu.Unlock()

				// A decision needs a number worth acting on. Two cases qualify:
				//
				//   - the agent reported exact usage; or
				//   - the agent has no ContextUsageReporter at all. For those the
				//     heuristic has always been the only mechanism available, and
				//     refusing to use it would silently disable auto-compress for
				//     that agent — a main-path behavior change this fix has no
				//     business making. Most agents live here.
				//
				// The third case is the one this change is about: an agent that
				// CAN report exact usage but has none for this turn yet. Wait for
				// it rather than guess — a wrong guess either compacts early,
				// dropping context still in use, or never compacts at all.
				decidable := estimateSource == "exact" || !hasReporter || e.autoCompressAllowHeuristic
				if decidable {
					triggered := estimate >= e.autoCompressMaxTokens &&
						(last.IsZero() || now.Sub(last) >= e.autoCompressMinGap)
					slog.Info("auto-compress: decision",
						"estimate", estimate,
						"estimate_source", estimateSource,
						"usage_source", usageSource,
						"heuristic_estimate", contextEstimate,
						"overhead_tokens", e.autoCompressOverheadTokens,
						"max_tokens", e.autoCompressMaxTokens,
						"triggered", triggered,
					)
					if triggered {
						triggerAutoCompress = true
						state.mu.Lock()
						state.lastAutoCompressTokens = estimate
						state.mu.Unlock()
					}
				} else {
					// Leave lastAutoCompressAt untouched so the next turn —
					// which does carry exact usage — decides on real data.
					slog.Debug("auto-compress: skipped, waiting for exact usage",
						"reason", estimateSource,
						"heuristic_estimate", contextEstimate,
						"overhead_tokens", e.autoCompressOverheadTokens,
						"max_tokens", e.autoCompressMaxTokens,
						"session_key", sessionKey,
					)
				}
			}

			// Detect NO_REPLY marker on the base response (before indicators/footer are appended).
			// Three cases:
			//   1. bare marker (isSilentReply)               → fully silent
			//   2. trailing marker with non-empty reasoning  → strip marker, deliver reasoning
			//   3. trailing marker with empty strip result   → fully silent
			// History records the ORIGINAL baseResponse so the agent retains context of its own
			// decision; only the outbound platform text gets rewritten/suppressed.
			session.AddHistoryWithMsgID("assistant", baseResponse, msgID)
			sessions.Save()

			isSilent := isSilentReply(baseResponse)
			if !isSilent {
				if stripped, ok := stripTrailingSilentWithBoundary(baseResponse, textParts, silentBoundary, e.display.HideAgentFooter); ok {
					if strings.TrimSpace(stripped) == "" {
						isSilent = true
					} else {
						baseResponse = stripped
						cleanResponse = stripped
					}
				}
			}

			if !isSilent && deliveryLabel != "" {
				baseResponse = deliveryLabel + "\n" + baseResponse
				cleanResponse = deliveryLabel + "\n" + cleanResponse
			}

			// statusFooter holds the structured CCD-style footer separately so
			// platforms implementing StatusFooterSender / StatusFooterUpdater
			// can render it with smaller/dim styling. Other paths inline-append
			// it via appendReplyFooter as a fallback. The default
			// (non-CCD) reply footer keeps its existing inline behavior since
			// it's a single short line that does not benefit from a separate
			// card element. In rich mode, the inline-append fallback is
			// suppressed — the rich card renders an equivalent statusFooter
			// through BuildRichCard, so re-appending the legacy footer here
			// would double-print model/ctx/workdir into the card body.
			var statusFooter string
			var legacyStatusFooter string
			if !isSilent {
				contextUsage := replyFooterSessionContextUsage(agentSession)
				footerContext := replyFooterContextText(contextUsage, e.i18n)
				if e.showContextIndicator {
					if sdkPlausible {
						contextTokens, contextWindow := event.InputTokens, modelContextWindow
						if contextUsage != nil && contextUsage.ContextWindow > 0 {
							contextWindow = contextUsage.ContextWindow
							if contextUsage.UsedTokens > 0 {
								contextTokens = contextUsage.UsedTokens
							}
						}
						if text := contextIndicatorText(contextTokens, contextWindow); text != "" {
							footerContext = text
						}
					} else if selfPct > 0 {
						footerContext = fmt.Sprintf("[ctx: ~%d%%]", selfPct)
					}
				}
				if status := e.buildClaudeStatusLineFooter(replyAgent, agentSession, workspaceDir); status != "" {
					statusFooter = status
				} else if footer := e.buildReplyFooter(replyAgent, agentSession, workspaceDir, footerContext); footer != "" {
					statusFooter = footer
					legacyStatusFooter = footer
				}
				footerReason := "built"
				switch {
				case !e.replyFooterEnabled:
					footerReason = "disabled"
				case statusFooter == "":
					footerReason = "no_status_segments"
				case contextUsage == nil:
					footerReason = "no_usage"
				}
				slog.Debug("reply footer status", "built", statusFooter != "", "reason", footerReason,
					"usage_available", contextUsage != nil, "platform", p.Name())
			}
			fullResponse = cleanResponse
			ttsResponse := fullResponse

			turnDuration := time.Since(turnStart)
			slog.Info("turn complete",
				"session", session.ID,
				"agent_session", session.GetAgentSessionID(),
				"msg_id", msgID,
				"tools", toolCount,
				"response_len", len(fullResponse),
				"turn_duration", turnDuration,
				"input_tokens", event.InputTokens,
				"output_tokens", event.OutputTokens,
				"silent", isSilent,
			)
			// DEBUG: full assistant response for in-depth debugging.
			if slog.Default().Enabled(e.ctx, slog.LevelDebug) {
				slog.Debug("turn response",
					"session", session.ID,
					"agent_session", session.GetAgentSessionID(),
					"history_len", session.HistoryLen(),
					"response", previewText(fullResponse, 500),
				)
			}

			e.noteUserTurnCompleted(state)

			normalizedBaseResponse := strings.TrimSpace(baseResponse)
			state.mu.Lock()
			suppressDuplicate := normalizedBaseResponse != "" && normalizedBaseResponse == state.sideText
			state.sideText = ""
			state.mu.Unlock()

			if state.backgroundState() {
				// Background lane: deliver exactly one labeled result (question
				// + answer) and skip streaming cards, rich cards, previews,
				// footers and TTS. Queue draining continues below.
				// Close any card created before /bg muted the lane so it does not
				// remain stuck in a "working" state forever.
				sp.discard()
				if streamCard != nil && !streamCard.Failed() {
					_ = streamCard.Finalize(e.ctx, "")
				}
				if hasRichCard && cardMessageID != nil {
					if updater, ok := p.(MessageUpdater); ok {
						_ = updater.UpdateMessage(e.ctx, cardMessageID, buildResolvedRichCard(CardStatusDone, "", nil, "", false, ""))
					}
				}
				// Some adapters (e.g. Gemini) report a failed turn as
				// EventResult{Done:true, Error:...} instead of EventError.
				// Do not label such a turn as a successful completion.
				status := LaneStatusCompleted
				errText := ""
				if event.Error != nil {
					status = LaneStatusFailed
					errText, _ = e.agentErrorReply(event.Error)
				}
				e.deliverBackgroundCompletion(state, sessions, session, baseResponse, isSilent, status, errText)
			} else {
				replyStart := time.Now()

				// --- StreamingCard path ---
				if streamCard != nil && !streamCard.Failed() {
					sp.finish("", "") // cleanup preview (should be no-op if card was active)
					// Silent reply: never render the NO_REPLY marker into the card.
					// cardAnswerText holds only the text streamed BEFORE the marker
					// (empty for a bare NO_REPLY, since silentHold suppresses card
					// writes while the segment is still a NO_REPLY prefix). Finalize
					// with that instead of fullResponse so the card resolves to Done
					// without leaking the marker, and skip the fallback send that
					// would otherwise post the suppressed marker verbatim.
					cardBody := fullResponse
					if isSilent {
						cardBody = strings.TrimRight(cardAnswerText.String(), " \t\r\n")
					}
					finalContent := buildStreamCardContent(cardThinkingText, cardToolCalls, cardBody)
					if err := streamCard.Finalize(e.ctx, finalContent); err != nil {
						if errors.Is(err, ErrMaybeDelivered) {
							recordDelivery(DeliveryUnknown)
							return
						}
						slog.Error("streaming card finalize failed, sending fallback", "error", err)
						deliveryOutcome = DeliveryUnknown
						// Fallback: send the response as a normal message — but never
						// for a silent reply, which has no deliverable content.
						if !isSilent {
							for i, chunk := range SplitMessageCodeFenceAware(fullResponse, maxPlatformMessageLen) {
								if err := sendWorkspaceWithError(p, replyCtx, chunk); err != nil {
									if i > 0 {
										recordDelivery(DeliveryUnknown)
									} else {
										recordDelivery(deliveryOutcomeForSend(err))
									}
									return
								}
							}
						} else {
							deliveryOutcome = DeliveryUnknown
						}
					}
					if isSilent {
						slog.Info("silent reply suppressed", "session", session.ID)
					}
				} else if isSilent {
					deliveryOutcome = DeliveryNotApplicable
					// Silent reply: drop any in-flight preview and skip all send paths.
					// sp.discard() clears previewMsgID so sp.needsDoneReaction() also returns false,
					// preventing a stray done_emoji push.
					sp.discard()
					// Rich mode: cardMessageID is tracked independently of sp.previewMsgID,
					// so sp.discard() doesn't reach it. Without explicit handling the rich
					// card would stay frozen in "Working" / "Thinking" header state forever
					// (no Done flip, no Patch).
					//
					// Determine the visible body to finalize the card with. partialText
					// accumulates every EventText chunk this turn, so it captures any
					// pre-NO_REPLY content the user already saw streaming (e.g. when the
					// agent wrote "Hello\nNO_REPLY"). Strip the trailing NO_REPLY marker
					// before rendering. Even an empty card is finalized in place when
					// updates are supported: deleting it leaves a "撤回了一条消息" gray bar
					// in Lark. Platforms without updates keep the old delete fallback.
					finalizeOpenRichCardSilent(p)
					slog.Info("silent reply suppressed", "session", session.ID)
				} else if hasRichCard && richSegmentStart > 0 && cardMessageID == nil && len(toolSteps) == 0 && strings.TrimPrefix(fullResponse, partialText[:richSegmentStart]) == "" {
					// The prompt ended the turn. Its pre-permission card was already
					// finalized, so there is no continuation card to send.
					deliveryOutcome = DeliveryUnknown
				} else if hasRichCard {
					// fullResponse stays complete for history and hooks. A card opened
					// after a permission prompt renders only its own segment.
					cardResponse := fullResponse
					if richSegmentStart > 0 {
						cardResponse = strings.TrimPrefix(cardResponse, partialText[:richSegmentStart])
					}
					parts := []string{cardResponse}
					if splitter, ok := p.(MarkdownTableSplitter); ok {
						parts = splitter.SplitMarkdownByTables(cardResponse)
					}
					richStatusFooter := e.composeRichStatusFooter(false, turnStart, e.agent, agentSession, state.workspaceDir)
					if legacyStatusFooter != "" {
						richStatusFooter = formatElapsed(time.Since(turnStart), false, e.i18n.currentLang()) + "\n" + legacyStatusFooter
					}
					finalBody := resolveRichCardMarkdown(parts[0], true)
					finalCard := richCardSupporter.BuildRichCard(CardStatusDone, "", renderRichSteps(toolSteps), finalBody, false, richStatusFooter)
					if cardMessageID != nil {
						// Forced final flush via cardkit-v1 streaming text update before
						// flipping status to Done via full-card Patch. The throttle in the
						// EventText path may have skipped the last <200ms / <20 chars; this
						// catch-up keeps the typewriter rendering smooth all the way to the
						// end. ErrNotSupported (no cardID) and any error are silent — the
						// subsequent UpdateMessage will rewrite the body anyway.
						if streamer, ok := p.(RichCardTextStreamer); ok {
							if err := streamer.StreamRichCardText(e.ctx, cardMessageID, finalBody); err != nil && !errors.Is(err, ErrNotSupported) {
								slog.Debug("rich card: final streaming flush failed (proceeding to full Patch)", "platform", p.Name(), "error", err)
							}
						}
						if updater, ok := p.(MessageUpdater); ok {
							if err := updater.UpdateMessage(e.ctx, cardMessageID, finalCard); err != nil {
								if errors.Is(err, ErrMaybeDelivered) {
									recordDelivery(DeliveryUnknown)
									return
								}
								slog.Debug("rich card: final update failed, falling back to send", "platform", p.Name(), "error", err)
								deliveryOutcome = DeliveryUnknown
								if err := e.sendAlreadyRenderedWithError(p, replyCtx, finalCard); err != nil {
									slog.Error("failed to send rich card reply", "error", err)
									recordDelivery(deliveryOutcomeForSend(err))
									return
								}
							}
						}
					} else {
						if err := e.sendAlreadyRenderedWithError(p, replyCtx, finalCard); err != nil {
							slog.Error("failed to send rich card reply", "error", err)
							recordDelivery(deliveryOutcomeForSend(err))
							return
						}
					}
					for _, overflow := range parts[1:] {
						overflowBody := resolveRichCardMarkdown(overflow, true)
						overflowCard := richCardSupporter.BuildRichCard(CardStatusDone, "", nil, overflowBody, false, richStatusFooter)
						if err := e.sendAlreadyRenderedWithError(p, replyCtx, overflowCard); err != nil {
							slog.Error("failed to send overflow rich card", "error", err)
							recordDelivery(DeliveryUnknown) // earlier card parts were already accepted
							return
						}
					}
				} else if (toolCount > 0 && segmentStart > 0) || commentaryTextSurfaced || (narrationMode && segmentStart > 0) {
					// Earlier tool segments or flushed commentary may already have been
					// sent separately; this final send alone cannot prove the whole
					// answer was delivered.
					deliveryOutcome = DeliveryUnknown
					// Prior text was already surfaced by a tool boundary or explicit
					// commentary flush, so only send the unsent remainder. When tool
					// progress is hidden, tool events don't surface side-channel messages
					// and segmentStart stays 0, so keep normal finalize flow.
					sp.discard()
					unsent := ""
					if segmentStart < len(textParts) {
						// The remainder bypasses the baseResponse NO_REPLY handling
						// above, so strip a trailing silent marker here too or a
						// "Done.\nNO_REPLY" tail would leak to the chat and TTS.
						unsent = stripSilentRemainder(textParts[segmentStart:], silentBoundary-segmentStart, e.display.HideAgentFooter)
					}
					if commentaryTextSurfaced {
						// Flushed commentary was already delivered: voice only the
						// remainder, and still deliver the status footer even when
						// the turn produced no further text.
						ttsResponse = unsent
						if strings.TrimSpace(unsent) == "" {
							unsent = ""
						}
					} else if unsent == "" && narrationMode {
						// The answer went into the progress card before the last
						// tool call; it is still the one message of the turn.
						unsent = lastNarration
					}
					if unsent != "" || (commentaryTextSurfaced && statusFooter != "") {
						if err := sendChunksWithStatusFooterErr(e.ctx, p, replyCtx, unsent, statusFooter, sendWorkspaceWithError); err != nil {
							recordDelivery(deliveryOutcomeForSend(err))
							return
						}
					}
				} else if suppressDuplicate {
					deliveryOutcome = DeliveryUnknown
					sp.discard()
					metaOnly := strings.TrimSpace(strings.TrimPrefix(fullResponse, baseResponse))
					if metaOnly != "" || statusFooter != "" {
						if err := sendChunksWithStatusFooterErr(e.ctx, p, replyCtx, metaOnly, statusFooter, sendWorkspaceWithError); err != nil {
							recordDelivery(deliveryOutcomeForSend(err))
							return
						}
					}
					slog.Debug("EventResult: suppressed duplicate side-channel text", "response_len", len(fullResponse))
				} else if sp.finish(fullResponse, statusFooter) {
					slog.Debug("EventResult: finalized via stream preview", "response_len", len(fullResponse), "footer_len", len(statusFooter))
				} else {
					slog.Debug("EventResult: sending via p.Send (preview inactive or failed)", "response_len", len(fullResponse), "footer_len", len(statusFooter))
					if err := sendChunksWithStatusFooterErr(e.ctx, p, replyCtx, fullResponse, statusFooter, sendWorkspaceWithError); err != nil {
						recordDelivery(deliveryOutcomeForSend(err))
						return
					}
				}
				if isSilent && deliveryOutcome != DeliveryUnknown {
					deliveryOutcome = DeliveryNotApplicable
				}
				recordDelivery(deliveryOutcome)

				if elapsed := time.Since(replyStart); elapsed >= slowPlatformSend {
					slog.Warn("slow final reply send", "platform", p.Name(), "elapsed", elapsed, "response_len", len(fullResponse))
				}

				if !isSilent {
					e.hooks.Emit(HookEvent{
						Event:      HookEventMessageSent,
						SessionKey: sessionKey,
						Platform:   p.Name(),
						Content:    baseResponse,
					})
				}

				// TTS: async voice reply if enabled (skipped for silent replies)
				if !isSilent && e.tts != nil && e.tts.Enabled && e.tts.TTS != nil {
					state.mu.Lock()
					fromVoice := state.fromVoice
					state.mu.Unlock()
					mode := e.tts.GetTTSMode()
					slog.Debug("tts: checking conditions", "mode", mode, "fromVoice", fromVoice, "will_send", mode == "always" || (mode == "voice_only" && fromVoice))
					if strings.TrimSpace(ttsResponse) != "" && (mode == "always" || (mode == "voice_only" && fromVoice)) {
						go e.sendTTSReply(p, replyCtx, ttsResponse)
					}
				} else {
					slog.Debug("tts: not enabled", "tts_nil", e.tts == nil, "enabled", e.tts != nil && e.tts.Enabled, "tts_obj_nil", e.tts == nil || e.tts.TTS == nil)
				}
			} // end foreground delivery; background lanes already sent their completion

			// Auto-compress after finishing a turn, before sending any queued messages.
			e.sealBusySteerHandoff(state)
			state.mu.Lock()
			canCompress := !state.steerUncertain && (len(state.pendingMessages) == 0 || !state.pendingMessages[0].alreadySent)
			state.mu.Unlock()
			if triggerAutoCompress && canCompress && fgCtx.Err() == nil && sessionIsHeldBy(session, lockGen) {
				compressor, ok := e.agent.(ContextCompressor)
				if ok && compressor.CompressCommand() != "" {
					if pendingSend != nil {
						select {
						case err := <-pendingSend:
							if err != nil {
								slog.Debug("async send error before compress", "error", err)
							}
						case <-e.ctx.Done():
							return
						}
					}
					state.mu.Lock()
					state.lastAutoCompressAt = time.Now()
					tokenEst := state.lastAutoCompressTokens
					state.mu.Unlock()
					slog.Info("auto-compress: triggering", "session", sessionKey)

					// Notify user before compressing so they know the context is about to change.
					compressNotice := e.i18n.T(MsgCompressing)
					if tokenEst > 0 {
						compressNotice = fmt.Sprintf("%s (~%dk tokens)", compressNotice, tokenEst/1000)
					}
					if !state.backgroundState() {
						e.send(state.platform, state.replyCtx, compressNotice)
					}

					// Run compress inline while the session is still locked.
					e.runCompress(state, session, sessions, sessionKey, state.platform, state.replyCtx, true, lockGen, nil, "", "")
					return
				}
			}

			if e.dropQueueForUncertainSteer(state) {
				return
			}

			// Check for queued messages — if present, continue the event loop
			// for the next turn instead of returning.
			state.mu.Lock()
			droppedStale := 0
			for len(state.pendingMessages) > 0 && !state.pendingMessages[0].committedVoice && state.pendingMessages[0].committedInboundReceipt == nil && !state.pendingMessages[0].alreadySent && e.isQueuedUserMessageStaleForDrainLocked(state, state.pendingMessages[0].userMessageTimeMs) {
				stale := state.pendingMessages[0]
				e.taskStatuses.Transition(stale.msgSessionKey, stale.messageID, TaskFailed)
				state.pendingMessages = state.pendingMessages[1:]
				droppedStale++
			}
			if droppedStale > 0 {
				slog.Info("dropped stale queued user messages after completed turn",
					"session", sessionKey,
					"dropped", droppedStale,
				)
			}
			if len(state.pendingMessages) > 0 && !agentSession.Alive() {
				state.mu.Unlock()
				// Let the outer drain classify and restart unsent work.
				return
			}
			var queued queuedMessage
			var synthetic, hasNext bool
			if !state.stopped && state.cancelingTurns == 0 && fgCtx.Err() == nil {
				queued, synthetic, hasNext = nextInteractiveTurnLocked(state)
			}
			if hasNext {
				remainingQueue := len(state.pendingMessages)
				state.platform = queued.platform
				state.replyCtx = queued.replyCtx
				state.currentMessageID = queued.messageID
				if !synthetic {
					state.setTurnActorLocked(queued.userID)
				}
				state.currentTaskSessionKey = queued.msgSessionKey
				state.fromVoice = queued.fromVoice
				state.silentEmpty = queued.silentEmpty
				state.turnCancelled = false
				state.currentTurnUserMessageTimeMs = queued.userMessageTimeMs
				state.currentQuestion = truncateLaneQuestion(queued.content)
				state.completionDelivered = false
				state.stoppedByUser = false
				contLaneKey := state.laneKey
				if !synthetic {
					state.goalContinuations = 0
				}
				state.mu.Unlock()
				if contLaneKey != "" {
					sessions.beginLaneTurn(contLaneKey, queued.content, -1)
				}
				taskSessionKey = queued.msgSessionKey
				e.taskStatuses.Transition(taskSessionKey, queued.messageID, TaskRunning)

				if !e.waitBusyInputAccepted(state, queued) {
					return
				}

				// Stop the previous turn's typing indicator
				if stopTyping != nil {
					stopTyping()
					stopTyping = nil
				}
				// Start a new typing indicator for the queued message's context
				if ti, ok := queued.platform.(TypingIndicator); ok && !state.backgroundState() {
					stopTyping = state.wrapTypingStop(ti.StartTyping(e.ctx, queued.replyCtx))
				}
				// Agent continues working — don't add done reaction for this turn.
				doneReaction = nil

				// Drain stale events before starting the next turn. Between
				// EventResult and Send(), the only buffered events would be
				// stale leftovers (e.g. a deferred EventError from cmd.Wait()).
				if !queued.alreadySent {
					drainEvents(agentSession.Events())
				}

				if pendingSend != nil {
					select {
					case err := <-pendingSend:
						if err != nil {
							slog.Debug("async send error before queued turn", "error", err)
						}
					case <-e.ctx.Done():
						return
					}
				}

				queuedPrompt := queued.content
				if !synthetic {
					queuedPrompt = e.buildSenderPrompt(queued.content, queued.userID, queued.userName, queued.msgPlatform, queued.msgSessionKey, queued.channelKey, queued.sentAtMs)
				}

				state.mu.Lock()
				as := state.agentSession // capture under lock to avoid race with cleanup
				state.beginMidTurnScopeLocked(e.ctx, lockGen)
				turnSendCtx := state.beginTurnSendLocked(e.ctx)
				state.mu.Unlock()

				state.mu.Lock()
				state.steerStarting = true
				state.steerAdmissionClosed = true
				state.steerHandoff = true
				state.mu.Unlock()
				nextSend := make(chan error, 1)
				if queued.alreadySent {
					nextSend <- nil
				} else {
					go func(agentSession AgentSession, sendCtx context.Context) {
						if synthetic {
							// Synthetic turns have no local user entry, so
							// /retry must not roll them back.
							session.ClearAgentPrompt()
						} else {
							session.RecordAgentPrompt(queuedPrompt, len(queued.images) > 0 || len(queued.files) > 0)
						}
						err := e.sendInteractiveAgentWithContext(sendCtx, agentSession, queuedPrompt, queued.messageID, queued.images, queued.files,
							queued.committedVoiceReceipt, queued.committedInboundReceipt, queued.platform, queued.msgSessionKey, queued.userID)
						if err != nil {
							session.ClearAgentPrompt()
						}
						nextSend <- err
					}(as, turnSendCtx)
				}
				pendingSend = nextSend

				// Detect language now (deferred from queue time to avoid
				// flipping locale while the previous turn is still running).
				if !synthetic {
					e.i18n.DetectAndSet(queued.content)
				}

				// Reset per-turn state for the next turn
				msgID = queued.messageID
				textParts = nil
				segmentStart = 0
				commentaryFlushActive = false
				commentaryTextSurfaced = false
				toolCount = 0
				turnStart = time.Now()
				if turnDeadlineTimer != nil {
					turnDeadlineTimer.Reset(e.maxTurnTime)
				}
				firstEventLogged = false
				waitStart = time.Now()
				// Reassign the local replyCtx parameter to the queued message's
				// trigger context. state.replyCtx was updated above, but the
				// function-scope replyCtx is what gets passed to p.Send / p.Reply
				// further down — and platforms derive the parent message_id from
				// it for the reply quote. Without this reassignment, msg2's
				// reply would quote msg1's bubble.
				replyCtx = queued.replyCtx
				// Rich-mode per-turn state must reset too — otherwise EventText for
				// the queued message would StreamRichCardText against the previous
				// turn's cardID, overwriting that card's body with the new turn's
				// content. Same risk for partialText/toolSteps leaking across turns.
				cardMessageID = nil
				toolSteps = nil
				partialText = ""
				richSegmentStart = 0
				lastRichCardUpdate = time.Time{}
				lastRichCardLen = 0
				queuedRenderer := func(content string) string {
					return e.renderOutgoingContentForWorkspace(queued.platform, content, workspaceDir)
				}
				resetNarration()
				sp = newStreamPreview(previewCfg, queued.platform, queued.replyCtx, e.ctx, queuedRenderer)
				sp.setSuppressed(&state.background)
				cp = newCompactProgressWriter(e.ctx, queued.platform, queued.replyCtx, e.agent.Name(), e.i18n.CurrentLang(), queuedRenderer)
				cp.setSuppressed(&state.background)

				// Reset streaming card state for the next turn
				streamCard = nil
				cardToolCalls = nil
				cardThinkingText = ""
				cardAnswerText.Reset()

				// Try to create a new streaming card for the queued turn
				if scp, ok := queued.platform.(StreamingCardPlatform); ok && !state.backgroundState() {
					if sc, err := scp.CreateStreamingCard(e.ctx, queued.replyCtx); err != nil {
						slog.Warn("streaming card creation failed for queued turn", "error", err)
					} else {
						streamCard = sc
					}
				}

				// Send instant reply for queued turn if no streaming card is active.
				if !synthetic && e.instantReply.Enabled && streamCard == nil && !state.backgroundState() && fgCtx.Err() == nil {
					replyContent := e.instantReply.Content
					if replyContent == "" {
						replyContent = e.i18n.T(MsgStarting)
					}
					e.send(queued.platform, queued.replyCtx, replyContent)
				}

				if !synthetic && !queued.alreadySent {
					session.AddHistoryWithMsgID("user", queued.content, queued.messageID)
				}
				// Persist queued user message immediately (mirror of the
				// initial AddHistory("user",...) save above).
				sessions.Save()

				if idleTimer != nil {
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					idleTimer.Reset(e.eventIdleTimeout)
				}

				slog.Info("processing queued message",
					"session", sessionKey,
					"remaining_queue", remainingQueue,
				)
				continue
			}

			state.mu.Unlock()

			if pendingSend != nil {
				select {
				case err := <-pendingSend:
					if err != nil {
						slog.Debug("async send error after EventResult", "error", err)
					}
				case <-e.ctx.Done():
					return
				}
			}

			// Add a "done" reaction after the final answer when supported. Skip
			// silent turns, rich card mode, and background lanes (they must stay
			// quiet; the completion message is their only visible output).
			if !isSilent && !hasRichCard && !state.backgroundState() {
				if doneTI, ok := p.(TypingIndicatorDone); ok {
					doneReaction = func() { doneTI.AddDoneReaction(replyCtx) }
				}
			}

			return

		case EventError:
			// Only the adapter can certify that the prompt never ran.
			// Keep the same queue, stop target and delivery state.
			if firstEvent && event.ResumeFailure != nil && e.ctx.Err() == nil &&
				session.clearFailedResume(event.ResumeFailure, lockGen) {
				sessions.Save()
				e.send(p, replyCtx, e.i18n.T(MsgSessionResumeReset))
				// Saving or sending the notice can race with /stop.
				if state.isStopped() || e.ctx.Err() != nil || !session.ownsBusyLock(lockGen) {
					sp.discard()
					return
				}
				event.Error = event.ResumeFailure.RetryFresh()
				if event.Error == nil {
					continue
				}
			}
			e.taskStatuses.Transition(taskSessionKey, msgID, TaskFailed)
			e.finishBusySteerAdmission(state)
			cp.Finalize(ProgressCardStateFailed)
			sp.discard()
			// A backend can create its resumable session before a turn fails
			// (for example Codex emits thread.started, then turn.failed). Persist
			// that ID here as well as from event.SessionID so the retry reuses the
			// conversation that already contains the user's original prompt.
			// Never restore the rejected ID from a stale resume event.
			if event.ResumeFailure == nil && agentSession != nil {
				if currentID := agentSession.CurrentSessionID(); currentID != "" && session.GetAgentSessionID() != currentID {
					e.noteAgentSessionID(state, currentID)
					session.SetAgentSessionID(currentID, e.agent.Name())
					sessions.Save()
				}
			}
			state.mu.Lock()
			// A per-turn error does not invalidate a live session's event
			// stream. Hand it to the unsolicited reader so background output
			// is delivered rather than drained on the next user message.
			// Never clear eventsNeedResync if this turn was cancelled or lost
			// its lock so stale trailing events (e.g. ACP EventResult) are drained.
			if fgCtx.Err() != nil || state.turnCancelled || state.cancelingTurns > 0 ||
				(session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen)) {
				state.eventsNeedResync = true
			} else {
				state.eventsNeedResync = state.agentSession == nil || !state.agentSession.Alive() || state.stopped
			}
			state.mu.Unlock()
			sendUnsurfacedCommentaryText(p, replyCtx)
			if hasRichCard && cardMessageID != nil && !state.backgroundState() {
				errCard := buildResolvedRichCard(CardStatusError, "", toolSteps, richCardText(), false, e.composeRichStatusFooter(false, turnStart, e.agent, agentSession, state.workspaceDir))
				if updater, ok := p.(MessageUpdater); ok {
					if err := updater.UpdateMessage(e.ctx, cardMessageID, errCard); err != nil {
						slog.Debug("rich card: failed to update error card", "platform", p.Name(), "error", err)
					}
				}
			}
			if event.Error != nil {
				userMsg, class := e.agentErrorReply(event.Error)
				slog.Error("agent error", "error", event.Error, "error_class", class)
				e.hooks.Emit(HookEvent{
					Event:      HookEventError,
					SessionKey: sessionKey,
					Platform:   p.Name(),
					Error:      event.Error.Error(),
				})
				if state.backgroundState() {
					e.finishBackgroundError(state, sessions, session, userMsg)
				} else if err := e.taskStatuses.MarkDelivery(taskSessionKey, msgID, deliveryOutcomeForSend(e.sendWithError(p, replyCtx, userMsg))); err != nil {
					slog.Warn("task error delivery outcome could not be persisted", "session", taskSessionKey, "msg_id", msgID, "error", err)
				}
			}
			// Only drop queued messages if the agent session is dead.
			// Some agents (e.g. Codex) emit EventError for per-turn failures
			// while keeping the session alive for subsequent turns.
			if agentSession == nil || !agentSession.Alive() {
				e.cleanupInteractiveStateForRestart(sessionKey, state)
			}
			return
		}
	}

channelClosed:
	e.taskStatuses.Transition(taskSessionKey, msgID, TaskFailed)
	// Channel closed - process exited unexpectedly
	slog.Warn("agent process exited", "session_key", sessionKey)
	state.mu.Lock()
	state.eventsNeedResync = true
	state.mu.Unlock()
	e.cleanupInteractiveStateForRestart(sessionKey, state)

	if len(textParts) > 0 {
		state.mu.Lock()
		p := state.platform
		state.mu.Unlock()

		fullResponse := strings.Join(textParts, "")
		session.AddHistoryWithMsgID("assistant", fullResponse, msgID)
		// Persist immediately — this path runs on abnormal channel close,
		// so deferring the save until the next foreground turn risks losing
		// the partial assistant response if the process exits next.
		sessions.Save()

		if state.backgroundState() {
			// One labeled failure message, including any partial answer.
			e.deliverBackgroundCompletion(state, sessions, session, fullResponse, isSilentReply(fullResponse), LaneStatusInterrupted, "")
			sp.discard()
			return
		}

		// Respect NO_REPLY even on abnormal exit so silent turns stay silent.
		if isSilentReply(fullResponse) {
			sp.discard()
			slog.Info("silent reply suppressed (channel closed)", "session", session.ID)
			return
		}
		if stripped, ok := stripTrailingSilentWithBoundary(fullResponse, textParts, silentBoundary, e.display.HideAgentFooter); ok {
			if strings.TrimSpace(stripped) == "" {
				sp.discard()
				return
			}
			fullResponse = stripped
		}

		if (toolCount > 0 && segmentStart > 0) || commentaryTextSurfaced || (narrationMode && segmentStart > 0) {
			sp.discard()
			if segmentStart < len(textParts) {
				unsent := stripSilentRemainder(textParts[segmentStart:], silentBoundary-segmentStart, e.display.HideAgentFooter)
				if unsent != "" {
					for _, chunk := range SplitMessageCodeFenceAware(unsent, maxPlatformMessageLen) {
						if err := sendWorkspaceWithError(p, replyCtx, chunk); err != nil {
							return
						}
					}
				}
			}
		} else if sp.finish(fullResponse, "") {
			slog.Debug("stream preview: finalized in-place (process exited)")
		} else {
			for _, chunk := range SplitMessageCodeFenceAware(fullResponse, maxPlatformMessageLen) {
				if err := sendWorkspaceWithError(p, replyCtx, chunk); err != nil {
					return
				}
			}
		}
		e.hooks.Emit(HookEvent{
			Event:      HookEventMessageSent,
			SessionKey: sessionKey,
			Platform:   p.Name(),
			Content:    fullResponse,
		})
	} else if state.backgroundState() {
		// The one-message /bg contract also covers a process that dies before
		// emitting any text; otherwise the failure is invisible until /bg list.
		e.deliverBackgroundCompletion(state, sessions, session, "", false, LaneStatusInterrupted, "")
		sp.discard()
		return
	}
}

func mergeRichToolResult(steps []ToolStep, event Event, result string, maxLen int) []ToolStep {
	toolName := strings.TrimSpace(event.ToolName)
	if toolName == "" {
		toolName = "Tool"
	}

	idx := -1
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Kind == ToolStepKindThinking {
			continue
		}
		if strings.TrimSpace(steps[i].Name) == "" || strings.TrimSpace(steps[i].Name) == toolName {
			idx = i
			break
		}
	}
	if idx == -1 {
		summary := strings.TrimSpace(formatToolInput(toolName, event.ToolInput))
		if summary != "" {
			summary = truncateIf(summary, maxLen)
		}
		steps = append(steps, ToolStep{
			Kind:    ToolStepKindTool,
			Name:    toolName,
			Summary: summary,
		})
		idx = len(steps) - 1
	}

	if strings.TrimSpace(steps[idx].Name) == "" {
		steps[idx].Name = toolName
	}
	if steps[idx].Kind == "" {
		steps[idx].Kind = ToolStepKindTool
	}
	if strings.TrimSpace(steps[idx].Summary) == "" && strings.TrimSpace(event.ToolInput) != "" {
		steps[idx].Summary = truncateIf(strings.TrimSpace(formatToolInput(toolName, event.ToolInput)), maxLen)
	}
	steps[idx].Result = result
	steps[idx].Status = strings.TrimSpace(event.ToolStatus)
	steps[idx].ExitCode = event.ToolExitCode
	steps[idx].Success = event.ToolSuccess
	steps[idx].Done = true
	return steps
}

// notifyDroppedQueuedMessages drains pendingMessages from the state and
// sends an error notification to each queued message's sender. Called when
// the event loop exits abnormally (EventError, channel closed) and queued
// messages can no longer be delivered to the agent.
func (e *Engine) notifyDroppedQueuedMessages(state *interactiveState, reason error) {
	e.notifyDroppedQueuedMessagesWithText(state, fmt.Sprintf(e.i18n.T(MsgError), reason))
}

func (e *Engine) notifyDroppedQueuedMessagesWithText(state *interactiveState, text string) {
	state.mu.Lock()
	remaining := state.pendingMessages
	if state.queuedDispatch != nil {
		remaining = append([]queuedMessage{*state.queuedDispatch}, remaining...)
		state.queuedDispatch = nil
	}
	state.pendingMessages = nil
	state.mu.Unlock()
	background := state.backgroundState()
	for _, q := range remaining {
		if q.committedVoiceReceipt != nil {
			e.admissions.abandonVoice(q.committedVoiceReceipt)
		}
		if q.committedInboundReceipt != nil {
			e.admissions.abandonInbound(q.committedInboundReceipt)
		}
		// Accounting must settle even for a background lane; only the visible
		// intermediate notice is suppressed (its completion is the one message
		// the lane is allowed to send).
		e.taskStatuses.Transition(q.msgSessionKey, q.messageID, TaskFailed)
		if !background {
			e.send(q.platform, q.replyCtx, text)
		}
	}
}

// returnQueuedDispatch gives a popped, unsent message back to the state that
// currently owns this interactive key. Holding interactiveMu across the lookup
// and prepend makes this atomic with restart cleanup's queue migration.
func (e *Engine) returnQueuedDispatch(state *interactiveState, sessionKey string) {
	e.interactiveMu.Lock()
	state.mu.Lock()
	queued := state.queuedDispatch
	state.queuedDispatch = nil
	state.mu.Unlock()
	current := e.interactiveStates[sessionKey]
	retained := false
	if queued != nil && current != nil {
		current.mu.Lock()
		if current.busySession == state.busySession && (!current.stopped || current.restartQueuedOnExit) {
			current.pendingMessages = append([]queuedMessage{*queued}, current.pendingMessages...)
			retained = true
		}
		current.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	if queued != nil && !retained {
		if queued.committedVoiceReceipt != nil {
			e.admissions.abandonVoice(queued.committedVoiceReceipt)
		}
		if queued.committedInboundReceipt != nil {
			e.admissions.abandonInbound(queued.committedInboundReceipt)
		}
		e.send(queued.platform, queued.replyCtx, fmt.Sprintf(e.i18n.T(MsgError), fmt.Errorf("session reset")))
	}
}

// drainPendingMessages processes all queued messages in the state's pendingMessages
// queue. It atomically unlocks the session when the queue is empty (while holding
// state.mu) to close the race window between "queue empty" and "session unlocked".
// Returns true if the session was unlocked by this call.
func (e *Engine) drainPendingMessages(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, lockGen uint64, onIdle ...func()) bool {
	for {
		if !session.ownsBusyLock(lockGen) {
			return false
		}
		// Engine.Stop cancels the context and waits for registered turns. Do
		// not start another queued turn during shutdown; release the lock so
		// the final drain is complete from the session's perspective.
		if e.ctx.Err() != nil {
			session.Unlock(lockGen)
			return true
		}
		e.sealBusySteerHandoff(state)
		e.dropQueueForUncertainSteer(state)
		state.mu.Lock()
		if !sessionIsHeldBy(session, lockGen) || state.cancelingTurns > 0 {
			state.mu.Unlock()
			return false
		}
		if len(state.pendingMessages) == 0 && state.restartAfterTurn && !state.steerUncertain {
			// A /model switch was deferred while the turn ran. Its reply has
			// been delivered, so restart the agent session now, while the
			// session lock still keeps new turns off the old process.
			state.restartAfterTurn = false
			state.mu.Unlock()
			slog.Info("applying model switch deferred until turn completion", "session", sessionKey)
			e.cleanupInteractiveStateForLockGen(sessionKey, state, session, lockGen)
			continue
		}
		if len(state.pendingMessages) == 0 {
			// Start the background reader while this turn still owns the
			// session lock. Recheck the queue afterward: a concurrent message
			// may have arrived while the reader was starting.
			state.mu.Unlock()
			if len(onIdle) > 0 && onIdle[0] != nil {
				onIdle[0]()
			}
			state.mu.Lock()
			if !sessionIsHeldBy(session, lockGen) || state.cancelingTurns > 0 {
				state.mu.Unlock()
				return false
			}
			if len(state.pendingMessages) > 0 {
				state.mu.Unlock()
				e.cancelAgentSessionIdleClose(state)
				res := e.stopUnsolicitedReaderForLockGen(state, session, lockGen)
				if res == unsolicitedStopLostLock {
					return false
				}
				if res == unsolicitedStopTimedOut {
					state.mu.Lock()
					if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
						state.mu.Unlock()
						return false
					}
					agent := state.agent
					workspaceDir := state.workspaceDir
					state.mu.Unlock()
					if agent == nil {
						agent = e.agent
					}
					if !e.cleanupInteractiveStateForRestartForLockGen(sessionKey, state, session, lockGen) {
						return false
					}
					if !sessionIsHeldBy(session, lockGen) {
						return false
					}
					e.drainOrphanedQueue(session, sessions, sessionKey, agent, workspaceDir, lockGen)
					return true
				}
				continue
			}
			session.Unlock(lockGen)
			state.mu.Unlock()
			return true
		}
		droppedStale := 0
		for len(state.pendingMessages) > 0 && !state.pendingMessages[0].committedVoice && state.pendingMessages[0].committedInboundReceipt == nil && !state.pendingMessages[0].alreadySent && e.isQueuedUserMessageStaleForDrainLocked(state, state.pendingMessages[0].userMessageTimeMs) {
			stale := state.pendingMessages[0]
			e.taskStatuses.Transition(stale.msgSessionKey, stale.messageID, TaskFailed)
			state.pendingMessages = state.pendingMessages[1:]
			droppedStale++
		}
		if droppedStale > 0 {
			slog.Info("dropped stale queued user messages while draining",
				"session", sessionKey,
				"dropped", droppedStale,
			)
		}
		if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
			state.mu.Unlock()
			return false
		}
		if len(state.pendingMessages) == 0 {
			// Re-check from the top so a deferred restart is not skipped.
			state.mu.Unlock()
			continue
		}
		queued := state.pendingMessages[0]
		state.pendingMessages = state.pendingMessages[1:]
		state.queuedDispatch = &queued
		state.platform = queued.platform
		state.replyCtx = queued.replyCtx
		state.currentMessageID = queued.messageID
		state.setTurnActorLocked(queued.userID)
		state.currentTaskSessionKey = queued.msgSessionKey
		state.fromVoice = queued.fromVoice
		state.silentEmpty = queued.silentEmpty
		state.sideText = ""
		state.turnCancelled = false
		state.currentTurnUserMessageTimeMs = queued.userMessageTimeMs
		state.mu.Unlock()
		if !session.ownsBusyLock(lockGen) {
			e.returnQueuedDispatch(state, sessionKey)
			return false
		}

		if !e.waitBusyInputAccepted(state, queued) {
			e.returnQueuedDispatch(state, sessionKey)
			return false
		}
		e.i18n.DetectAndSet(queued.content)
		prompt := e.buildSenderPrompt(queued.content, queued.userID, queued.userName, queued.msgPlatform, queued.msgSessionKey, queued.channelKey, queued.sentAtMs)

		state.mu.Lock()
		if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 {
			state.mu.Unlock()
			e.returnQueuedDispatch(state, sessionKey)
			return false
		}
		as := state.agentSession // capture under lock to avoid race with cleanup (mirrors #1436)
		state.mu.Unlock()
		if as == nil || !as.Alive() {
			e.returnQueuedDispatch(state, sessionKey)
			state.mu.Lock()
			agent := state.agent
			workspaceDir := state.workspaceDir
			state.mu.Unlock()
			if agent == nil {
				agent = e.agent
			}
			e.cleanupInteractiveStateForRestartForLockGen(sessionKey, state, session, lockGen)
			if !sessionIsHeldBy(session, lockGen) {
				return false
			}
			e.drainOrphanedQueue(session, sessions, sessionKey, agent, workspaceDir, lockGen)
			return true
		}
		if !session.ownsBusyLock(lockGen) {
			e.returnQueuedDispatch(state, sessionKey)
			return false
		}
		e.cancelAgentSessionIdleClose(state)
		state.mu.Lock()
		if !sessionIsHeldBy(session, lockGen) || state.stopped || state.cancelingTurns > 0 || state.agentSession != as {
			state.mu.Unlock()
			e.returnQueuedDispatch(state, sessionKey)
			return false
		}
		turnBarrierCtx, turnBarrierCancel, turnBarrierDone, ownsTurnBarrier := state.acquireForegroundTurnBarrierLocked(e.ctx, session, lockGen)
		if turnBarrierDone == nil {
			state.mu.Unlock()
			e.returnQueuedDispatch(state, sessionKey)
			return false
		}
		state.beginMidTurnScopeLocked(e.ctx, lockGen)
		turnSendCtx := state.beginTurnSendLocked(e.ctx)
		state.mu.Unlock()

		keepLooping := func() bool {
			if ownsTurnBarrier {
				defer state.releaseForegroundTurnBarrier(turnBarrierCancel, turnBarrierDone)
			}
			if (turnBarrierCtx != nil && turnBarrierCtx.Err() != nil) || turnSendCtx.Err() != nil || !sessionIsHeldBy(session, lockGen) {
				e.returnQueuedDispatch(state, sessionKey)
				return false
			}

			if !queued.alreadySent {
				drainEvents(as.Events())
			}

			sendDone := make(chan error, 1)
			// Commit the dequeue and launch Send while restart cleanup cannot
			// migrate the queue. If ownership changed, the reserved item is
			// returned to the current state instead.
			e.interactiveMu.Lock()
			state.mu.Lock()
			if current := e.interactiveStates[sessionKey]; (current != nil && current != state) ||
				state.stopped ||
				state.cancelingTurns > 0 ||
				(turnBarrierCtx != nil && turnBarrierCtx.Err() != nil) ||
				turnSendCtx.Err() != nil ||
				!sessionIsHeldBy(session, lockGen) {
				state.mu.Unlock()
				e.interactiveMu.Unlock()
				e.returnQueuedDispatch(state, sessionKey)
				return false
			}
			state.queuedDispatch = nil
			state.steerStarting = true
			state.steerAdmissionClosed = true
			state.steerHandoff = true
			e.taskStatuses.Transition(queued.msgSessionKey, queued.messageID, TaskRunning)
			if queued.alreadySent {
				sendDone <- nil
			} else {
				session.AddHistoryWithMsgID("user", queued.content, queued.messageID)
				go func(agentSession AgentSession, sendCtx context.Context) {
					session.RecordAgentPrompt(prompt, len(queued.images) > 0 || len(queued.files) > 0)
					err := e.sendInteractiveAgentWithContext(sendCtx, agentSession, prompt, queued.messageID, queued.images, queued.files,
						queued.committedVoiceReceipt, queued.committedInboundReceipt, queued.platform, queued.msgSessionKey, queued.userID)
					if err != nil {
						session.ClearAgentPrompt()
					}
					sendDone <- err
				}(as, turnSendCtx)
			}
			state.deliveryLabel = ""
			state.currentQuestion = truncateLaneQuestion(queued.content)
			state.completionDelivered = false
			state.stoppedByUser = false
			drainLaneKey := state.laneKey
			state.mu.Unlock()
			e.interactiveMu.Unlock()

			var stopTyping func()
			if ti, ok := queued.platform.(TypingIndicator); ok && !state.backgroundState() {
				stopTyping = state.wrapTypingStop(ti.StartTyping(e.ctx, queued.replyCtx))
			}

			slog.Info("processing queued message", "session", sessionKey)
			if drainLaneKey != "" {
				sessions.beginLaneTurn(drainLaneKey, queued.content, -1)
			}
			e.processInteractiveEvents(state, session, sessions, sessionKey, queued.messageID, time.Now(), stopTyping, sendDone, queued.replyCtx, lockGen)
			e.interactiveMu.Lock()
			replacement := e.interactiveStates[sessionKey]
			e.interactiveMu.Unlock()
			if replacement != nil && replacement != state {
				state.mu.Lock()
				agent, workspaceDir := state.agent, state.workspaceDir
				state.mu.Unlock()
				e.drainOrphanedQueue(session, sessions, sessionKey, agent, workspaceDir, lockGen)
				return false
			}
			return true
		}()
		if !keepLooping {
			return false
		}
	}
}

// ──────────────────────────────────────────────────────────────
// Command handling
// ──────────────────────────────────────────────────────────────

// builtinCommands maps canonical command names to their aliases/full names.
// The first entry is the canonical name used for prefix matching.
var builtinCommands = []struct {
	names []string
	id    string
}{
	{[]string{"new"}, "new"},
	{[]string{"list", "sessions"}, "list"},
	{[]string{"switch"}, "switch"},
	{[]string{"name", "rename"}, "name"},
	{[]string{"current"}, "current"},
	{[]string{"status"}, "status"},
	{[]string{"usage", "quota"}, "usage"},
	{[]string{"history"}, "history"},
	{[]string{"allow"}, "allow"},
	{[]string{"model"}, "model"},
	{[]string{"reasoning", "effort"}, "reasoning"},
	{[]string{"mode"}, "mode"},
	{[]string{"lang"}, "lang"},
	{[]string{"quiet"}, "quiet"},
	{[]string{"provider"}, "provider"},
	{[]string{"memory"}, "memory"},
	{[]string{"cron"}, "cron"},
	{[]string{"timer", "at", "remind"}, "timer"},
	{[]string{"heartbeat", "hb"}, "heartbeat"},
	{[]string{"compress", "compact"}, "compress"},
	{[]string{"goal"}, "goal"},
	{[]string{"retry", "redo"}, "retry"},
	{[]string{"stop"}, "stop"},
	{[]string{"cancel"}, "cancel"},
	{[]string{"help"}, "help"},
	{[]string{"start"}, "start"},
	{[]string{"version"}, "version"},
	{[]string{"commands", "command", "cmd"}, "commands"},
	{[]string{"skills", "skill"}, "skills"},
	{[]string{"config"}, "config"},
	{[]string{"doctor"}, "doctor"},
	{[]string{"upgrade", "update"}, "upgrade"},
	{[]string{"restart"}, "restart"},
	{[]string{"alias"}, "alias"},
	{[]string{"delete", "del", "rm"}, "delete"},
	{[]string{"bind"}, "bind"},
	{[]string{"search", "find"}, "search"},
	{[]string{"shell", "sh", "exec", "run"}, "shell"},
	{[]string{"show"}, "show"},
	{[]string{"dir", "cd", "chdir", "workdir"}, "dir"},
	{[]string{"tts"}, "tts"},
	{[]string{"workspace", "ws"}, "workspace"},
	{[]string{"whoami", "myid"}, "whoami"},
	{[]string{"web"}, "web"},
	{[]string{"diff"}, "diff"},
	{[]string{"ps", "btw"}, "ps"},
	// The first name in each list is the canonical, reserved command name. The
	// rest are convenience aliases. Canonical names always win; for these two
	// commands only, an exact custom command or agent skill named like the
	// short alias ("bg"/"fg") takes precedence over that alias (see
	// resolveBuiltinCommandID), while /background and /foreground remain
	// unconditional escape hatches.
	{[]string{"background", "bg"}, "bg"},
	{[]string{"foreground", "fg"}, "fg"},
}

// isCanonicalBuiltinCommand reports whether name is the canonical (first)
// name of a builtin command. Canonical names are reserved unconditionally;
// aliases yield to exact custom commands and agent skills.
func isCanonicalBuiltinCommand(name string) bool {
	for _, c := range builtinCommands {
		if len(c.names) > 0 && c.names[0] == name {
			return true
		}
	}
	return false
}

// exactOnlyBuiltinNames are commands that only respond to their full spelling.
// They are excluded from prefix matching so adding them cannot change existing
// shortcuts (notably /f → /find, /b → bind/btw). /bg and /fg are deliberately
// short, common words, and an exact custom command or agent skill with the
// same name must remain reachable via the canonical full name.
var exactOnlyBuiltinNames = map[string]struct{}{
	"background": {},
	"bg":         {},
	"foreground": {},
	"fg":         {},
}

// matchBuiltinCommand is matchPrefix for the builtin table with exact-only
// names excluded from the prefix pass.
func matchBuiltinCommand(input string) string {
	for _, c := range builtinCommands {
		for _, n := range c.names {
			if input == n {
				return c.id
			}
		}
	}
	var matched string
	for _, c := range builtinCommands {
		for _, n := range c.names {
			if _, exactOnly := exactOnlyBuiltinNames[n]; exactOnly {
				continue
			}
			if strings.HasPrefix(n, input) {
				if matched != "" && matched != c.id {
					return ""
				}
				matched = c.id
				break
			}
		}
	}
	return matched
}

// resolveBuiltinCommandID maps a typed command token to a builtin id.
//
// Canonical builtin names always win. The short bg/fg aliases yield to an exact
// custom command or agent skill with the same name, so a future agent's native
// /bg or /fg stays reachable; /background and /foreground remain unconditional
// escape hatches. Other aliases keep the historical behavior (builtin wins).
//
// Disabled deployments release all four names in chats without prior lanes.
// Existing conversations retain their management and recovery commands.
func (e *Engine) resolveBuiltinCommandID(p Platform, msg *Message, cmd string) string {
	if !e.backgroundCommandsAvailableForChat(msg) {
		switch cmd {
		case "bg", "background", "fg", "foreground":
			return ""
		}
	}
	cmdID := matchBuiltinCommand(cmd)
	if cmdID == "" || isCanonicalBuiltinCommand(cmd) {
		return cmdID
	}
	if cmd != "bg" && cmd != "fg" {
		return cmdID
	}
	if e.hasExactUserCommand(p, msg, cmd) {
		return ""
	}
	return cmdID
}

// hasExactUserCommand reports whether a custom command or agent skill is
// defined with exactly this name.
func (e *Engine) hasExactUserCommand(p Platform, msg *Message, name string) bool {
	if _, ok := e.commands.Resolve(name); ok {
		return true
	}
	registry, err := e.skillsForMessage(p, msg)
	if err != nil {
		return false
	}
	return registry.Resolve(name) != nil
}

// backgroundCommandsAvailable reports whether /bg and /fg reserve their names.
func (e *Engine) backgroundCommandsAvailable() bool {
	enabled, _ := e.backgroundSettings()
	return enabled
}

// backgroundCommandsAvailableForChat keeps list/stop/allow reachable for a chat
// that still owns lanes after an operator disables the feature on reload;
// without this, a running lane could no longer be stopped or listed.
func (e *Engine) backgroundCommandsAvailableForChat(msg *Message) bool {
	if e.backgroundCommandsAvailable() {
		return true
	}
	if msg == nil || msg.SessionKey == "" {
		return false
	}
	baseKey := BaseKeyForLaneKey(msg.SessionKey)
	_, sessions := e.sessionContextForKey(baseKey)
	return sessions != nil && sessions.LaneCount(baseKey) > 0
}

func (e *Engine) isAsyncMidTurnStateAborted(iKey string, state *interactiveState, startCancelGen uint64) bool {
	e.interactiveMu.Lock()
	cur, has := e.interactiveStates[iKey]
	aborted := e.ctx.Err() != nil || !has || cur != state
	if !aborted {
		state.mu.Lock()
		aborted = state.stopped || state.cancelingTurns > 0 || state.cancelGen != startCancelGen
		state.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	return aborted
}

func (e *Engine) cmdPs(p Platform, msg *Message, args []string) {
	text := strings.TrimSpace(strings.Join(args, " "))
	if text == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsEmpty))
		return
	}
	iKey := e.interactiveKeyForMessage(msg)
	if e.rejectUncertainSteer(p, msg, iKey) {
		return
	}
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[iKey]
	e.interactiveMu.Unlock()
	if !ok || state == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
		return
	}
	// /ps is only meaningful as a supplement to a turn already in flight.
	// When the session is idle, injecting via agentSession.Send bypasses the
	// session lock and races with concurrent normal messages on the CLI's
	// stdin, so reject instead.
	agent, sessions := e.sessionContextForMessage(msg)
	session := sessions.GetOrCreateActive(e.messageLaneKey(msg))

	e.interactiveMu.Lock()
	curState, curOK := e.interactiveStates[iKey]
	if !curOK || curState != state {
		e.interactiveMu.Unlock()
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
		return
	}
	state.mu.Lock()
	e.interactiveMu.Unlock()
	agentSession := state.agentSession
	workspaceDir := state.workspaceDir
	startCancelGen := state.cancelGen
	stopped := state.stopped || state.cancelingTurns > 0 || state.steerUncertain
	busy := session != nil && session.Busy()
	if !stopped && agentSession != nil && agentSession.Alive() && busy {
		if sender, native := nativeBusySender(agentSession); native {
			if state.steerHandoff || state.steerAdmissionClosed || state.steerPending != nil || len(state.pendingMessages) > 0 {
				agent, workspaceDir := state.agent, state.workspaceDir
				state.mu.Unlock()
				followup := *msg
				followup.Content = text
				if !e.queueMessageForBusySessionWithNotice(p, &followup, iKey, MsgSteerFallbackQueue) {
					e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
					return
				}
				if gen, ok := session.TryLock(); ok {
					go e.drainOrphanedQueue(session, sessions, iKey, agent, workspaceDir, gen)
				}
				return
			}
			// The native steer path owns the committed receipt; deliverBusyInput
			// hands it off before writing or restores it for the queued fallback.
			if msg.committedInboundReceipt != nil {
				msg.committedInboundReceipt.inboundTransferred = true
			}
			q := queuedBusyInput(p, msg)
			q.content = text
			done := make(chan struct{})
			state.steerPending = done
			state.steerInputTimeMs = q.userMessageTimeMs
			if state.stopCh == nil {
				state.stopCh = make(chan struct{})
			}
			stop := state.stopCh
			state.mu.Unlock()
			runMessageAccepted(msg)
			e.deliverBusyInput(state, session, sessions, agentSession, sender, q, done, stop, MsgPsSent)
			e.kickBusySteerDispatcher(state, session, sessions)
			return
		}
	}
	var midTurnCtx context.Context
	var startTurnSeq, startLockGen uint64
	if !stopped && agentSession != nil && agentSession.Alive() && busy {
		if _, isAsync := agentSession.(AsyncMidTurnInputSender); isAsync {
			midTurnCtx, startTurnSeq, startLockGen = state.captureMidTurnScopeLocked(e.ctx, session)
		}
	}
	state.mu.Unlock()
	if stopped || agentSession == nil || !agentSession.Alive() || !busy {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
		return
	}
	if perTurn, ok := agentSession.(PerTurnProcessSession); ok && perTurn.SpawnsProcessPerTurn() {
		// Send would start a second agent process on the same conversation
		// (see PerTurnProcessSession): run the P.S. as the next turn instead.
		e.queuePsAsNextTurn(p, msg, text, iKey, workspaceDir, session, sessions, agent)
		return
	}
	if asyncSender, ok := agentSession.(AsyncMidTurnInputSender); ok {
		state.asyncMidTurnMu.Lock()
		e.interactiveMu.Lock()
		current, hasState := e.interactiveStates[iKey]
		valid := e.ctx.Err() == nil && hasState && current == state
		if valid {
			preEnqueueLockGen := sessionBusyLockGen(session)
			state.mu.Lock()
			valid = !state.stopped && state.cancelingTurns == 0 && state.cancelGen == startCancelGen &&
				state.agentSession == agentSession && agentSession.Alive() &&
				state.midTurnSeq == startTurnSeq && midTurnCtx != nil && midTurnCtx.Err() == nil &&
				(startLockGen == 0 || preEnqueueLockGen == startLockGen)
			if valid && session.Busy() {
				inboundReceipt := msg.committedInboundReceipt
				if inboundReceipt != nil {
					inboundReceipt.inboundTransferred = true
				}
				state.enqueueAsyncMidTurnDispatchLocked(func() {
					if inboundReceipt != nil {
						defer e.admissions.abandonInbound(inboundReceipt)
					}
					curLockGen := sessionBusyLockGen(session)
					state.mu.Lock()
					stillValid := e.ctx.Err() == nil && !state.stopped && state.cancelingTurns == 0 && state.cancelGen == startCancelGen && state.agentSession == agentSession && agentSession.Alive() && state.midTurnSeq == startTurnSeq && midTurnCtx.Err() == nil && (startLockGen == 0 || curLockGen == startLockGen)
					state.mu.Unlock()
					if !stillValid || !session.Busy() {
						state.asyncMidTurnMu.Lock()
						aborted := e.isAsyncMidTurnStateAborted(iKey, state, startCancelGen)
						state.asyncMidTurnMu.Unlock()
						if !aborted {
							e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
						}
						return
					}
					if inboundReceipt != nil {
						if err := e.admissions.handoffInbound(inboundReceipt, p, msg.SessionKey, msg.UserID); err != nil {
							state.asyncMidTurnMu.Lock()
							aborted := e.isAsyncMidTurnStateAborted(iKey, state, startCancelGen)
							state.asyncMidTurnMu.Unlock()
							if !aborted {
								e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMessageAdmissionUnavailable))
							}
							return
						}
					}
					done, startErr := asyncSender.StartMidTurn(midTurnCtx, text, "", nil, nil)
					if startErr != nil {
						state.asyncMidTurnMu.Lock()
						aborted := e.isAsyncMidTurnStateAborted(iKey, state, startCancelGen)
						state.asyncMidTurnMu.Unlock()
						if !aborted {
							if midTurnCtx.Err() != nil {
								e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
							} else {
								slog.Error("ps: send failed", "error", startErr)
								e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsSendFailed))
							}
						}
						return
					}
					go func() {
						var sendErr error
						select {
						case sendErr = <-done:
						case <-e.ctx.Done():
							return
						}
						state.asyncMidTurnMu.Lock()
						aborted := e.isAsyncMidTurnStateAborted(iKey, state, startCancelGen)
						state.asyncMidTurnMu.Unlock()

						if aborted {
							return
						}
						if sendErr != nil {
							slog.Error("ps: send failed", "error", sendErr)
							e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsSendFailed))
							return
						}
						e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsSent))
					}()
				})
				state.mu.Unlock()
				e.interactiveMu.Unlock()
				state.asyncMidTurnMu.Unlock()
				return
			}
			state.mu.Unlock()
		}
		e.interactiveMu.Unlock()
		state.asyncMidTurnMu.Unlock()
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsNoSession))
		return
	}
	if msg.committedInboundReceipt != nil {
		if err := e.admissions.handoffInbound(msg.committedInboundReceipt, p, msg.SessionKey, msg.UserID); err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMessageAdmissionUnavailable))
			return
		}
	}
	// Preserve legacy explicit supplements for non-native adapters.
	if err := agentSession.Send(text, "", nil, nil); err != nil {
		slog.Error("ps: send failed", "error", err)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsSendFailed))
		return
	}
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsSent))
}

// queuePsAsNextTurn queues a /ps text like a message sent while the session
// is busy, telling the user it runs after the current turn rather than in it.
// workspaceDir is the running turn's workspace (interactiveState.workspaceDir).
func (e *Engine) queuePsAsNextTurn(p Platform, msg *Message, text, interactiveKey, workspaceDir string, session *Session, sessions *SessionManager, agent Agent) {
	queued := *msg
	queued.Content = text
	queued.Images, queued.Files = nil, nil
	if !e.queueBusySessionMessage(p, &queued, interactiveKey, MsgPsQueued) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPsSendFailed))
		return
	}
	// As for a queued message: the turn may have ended between the Busy
	// check and the append, leaving no event loop to drain the queue.
	if g, ok := session.TryLock(); ok {
		go e.drainOrphanedQueue(session, sessions, interactiveKey, agent, workspaceDir, g)
	}
}

// ──────────────────────────────────────────────────────────────
// Background lanes (/bg, /fg)
// ──────────────────────────────────────────────────────────────

func (e *Engine) lookupInteractiveState(key string) *interactiveState {
	if key == "" {
		return nil
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	return e.interactiveStates[key]
}

// markLaneInterruptedForState converges a lane's persisted status when its
// live turn is torn down without a normal EventResult (process crash, channel
// close, session reset). It only transitions Active lanes, so Completed,
// Stopped and Failed lanes keep their more precise status.
func (e *Engine) markLaneInterruptedForState(state *interactiveState, reason string) {
	if state == nil {
		return
	}
	state.mu.Lock()
	laneKey := state.laneKey
	state.mu.Unlock()
	if laneKey == "" {
		return
	}
	_, sessions := e.sessionContextForKey(laneKey)
	if sessions == nil {
		return
	}
	lane := sessions.LaneByKey(laneKey)
	if lane == nil || !lane.Status.Active() {
		return
	}
	sessions.SetLaneStatus(laneKey, LaneStatusInterrupted, reason)
	slog.Info("lane: marked interrupted", "lane", lane.ID, "session", lane.BaseKey, "reason", reason)
}

// liveInteractiveKeyForLane returns the exact interactive-state key of a
// running lane. It matches both the raw lane key and the
// "<workspace>:<laneKey>" form, so /dir overrides and symlinked workspaces
// cannot hide the live state from /bg, /bg stop, /bg allow and /fg.
func (e *Engine) liveInteractiveKeyForLane(laneKey string) string {
	if laneKey == "" {
		return ""
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	if _, ok := e.interactiveStates[laneKey]; ok {
		return laneKey
	}
	suffix := ":" + laneKey
	for key := range e.interactiveStates {
		if strings.HasSuffix(key, suffix) {
			return key
		}
	}
	return ""
}

// laneInteractiveKey returns the interactive-state key for a persisted lane.
func (e *Engine) laneInteractiveKey(lane *Lane) string {
	if lane == nil {
		return ""
	}
	if key := e.liveInteractiveKeyForLane(lane.Key); key != "" {
		return key
	}
	if lane.Workspace != "" {
		return normalizeWorkspacePath(lane.Workspace) + ":" + lane.Key
	}
	return e.interactiveKeyForSessionKey(lane.Key)
}

func (e *Engine) laneStatusLabel(status LaneStatus) string {
	switch status {
	case LaneStatusRunning:
		return e.i18n.T(MsgBgStatusRunning)
	case LaneStatusWaitingPermission:
		return e.i18n.T(MsgBgStatusWaitingPermission)
	case LaneStatusCompleted:
		return e.i18n.T(MsgBgStatusCompleted)
	case LaneStatusFailed:
		return e.i18n.T(MsgBgStatusFailed)
	case LaneStatusStopped:
		return e.i18n.T(MsgBgStatusStopped)
	case LaneStatusInterrupted:
		return e.i18n.T(MsgBgStatusInterrupted)
	default:
		return e.i18n.T(MsgBgStatusIdle)
	}
}

func lastUserQuestionFromSession(session *Session) string {
	if session == nil {
		return ""
	}
	history := session.GetHistory(0)
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" && strings.TrimSpace(history[i].Content) != "" {
			return history[i].Content
		}
	}
	return ""
}

// finishBackgroundError reports a failed background turn. It is used by the
// send-failure / idle-timeout / max-turn branches, which bypass EventResult.
func (e *Engine) finishBackgroundError(state *interactiveState, sessions *SessionManager, session *Session, errText string) {
	e.deliverBackgroundCompletion(state, sessions, session, "", false, LaneStatusFailed, errText)
}

// settleLaneAfterTurn clears an Active foreground lane once its turn is over.
// Background lanes are settled by deliverBackgroundCompletion instead. This
// keeps a normal foreground completion from leaving a phantom "running" lane
// that would count against max_tasks and make /bg list lie.
func (e *Engine) settleLaneAfterTurn(state *interactiveState, sessions *SessionManager) {
	if state == nil || sessions == nil || state.backgroundState() {
		return
	}
	state.mu.Lock()
	laneKey := state.laneKey
	stopped := state.stoppedByUser
	state.mu.Unlock()
	if laneKey == "" || stopped {
		return
	}
	if lane := sessions.LaneByKey(laneKey); lane != nil && lane.Status.Active() {
		sessions.SetLaneStatus(laneKey, LaneStatusIdle, "")
	}
}

func (e *Engine) cmdBg(p Platform, msg *Message, args []string) {
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "list", "ls", "status":
			e.cmdBgList(p, msg, args[1:]...)
		case "history":
			e.cmdBgHistory(p, msg, args[1:])
		case "show":
			e.cmdBgShow(p, msg, args[1:])
		case "stop":
			e.cmdBgStop(p, msg, args[1:])
		case "allow", "deny":
			e.cmdBgPermission(p, msg, strings.ToLower(strings.TrimSpace(args[0])), args[1:])
		default:
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgUsage))
		}
		return
	}

	enabled, limit := e.backgroundSettings()
	if !enabled {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgDisabled))
		return
	}

	// Always operate on the platform base chat, even if an external caller
	// synthesized a Message with a lane key in SessionKey.
	baseKey := BaseKeyForLaneKey(msg.SessionKey)
	agent, sessions, _, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	if sessions == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgNoRunningTask))
		return
	}
	if capable, ok := agent.(ConcurrentSessionAgent); ok && !capable.SupportsConcurrentSessions() {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgAgentNoConcurrency))
		return
	}

	laneKey := e.messageLaneKey(msg)
	session := sessions.ActiveSession(laneKey)
	state := e.lookupInteractiveState(e.liveInteractiveKeyForLane(laneKey))
	var agentAlive, waitingPermission bool
	var queued int
	if state != nil {
		state.mu.Lock()
		agentAlive = state.agentSession != nil && state.agentSession.Alive()
		waitingPermission = state.pending != nil
		queued = len(state.pendingMessages)
		state.mu.Unlock()
	}
	running := session != nil && session.Busy() && agentAlive
	if !running {
		if len(sessions.LaneHistory(baseKey)) > 0 {
			e.cmdBgList(p, msg)
			return
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgNoRunningTask))
		return
	}

	question := state.currentQuestionSnapshot()
	if question == "" {
		question = lastUserQuestionFromSession(session)
	}
	status := LaneStatusRunning
	if waitingPermission {
		status = LaneStatusWaitingPermission
	}

	oldLane, newLane, err := sessions.RotateForeground(baseKey, laneKey, "default", status, question, workspaceDir, limit)
	if err == ErrBackgroundLimit {
		e.reply(p, msg.ReplyCtx, e.backgroundLimitMessage())
		return
	}
	if err == ErrForegroundChanged {
		// A concurrent /bg already moved this lane; do not background an empty
		// foreground lane or overwrite the winner's question/status.
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgNoRunningTask))
		return
	}
	if err != nil {
		slog.Error("bg: rotate foreground failed", "session", baseKey, "error", err)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgNoRunningTask))
		return
	}

	// Mute the running lane and make sure a pre-created foreground state (if
	// any) is not muted. Stopping typing here prevents Telegram/Discord/Feishu
	// activity indicators from continuing for the whole background task.
	state.setBackgroundState(true, oldLane.ID)
	state.stopTypingIndicator()
	if st := e.lookupInteractiveState(e.laneInteractiveKey(newLane)); st != nil {
		st.setBackgroundState(false, newLane.ID)
	}
	e.logBackgroundUsage()
	if question == "" {
		question = e.i18n.T(MsgBgUnknownQuestion)
	}
	reply := e.i18n.Tf(MsgBgTransferred, oldLane.ID, truncateRunes(truncateLaneQuestion(question), 60))
	reply += " · " + e.backgroundCapacity(sessions.activeBackground(baseKey))
	reply += "\n\n" + e.i18n.Tf(MsgBgStartHint, newLane.ID, oldLane.ID)
	if newLane.ID == 2 {
		reply += "\n" + e.i18n.T(MsgBgWorkspaceHint)
	}
	if queued > 0 {
		reply += "\n" + e.i18n.Tf(MsgBgQueuedRetained, queued, oldLane.ID)
	}
	e.reply(p, msg.ReplyCtx, reply)
	slog.Info("bg: task moved to background",
		"session", baseKey, "lane", oldLane.ID, "new_foreground_lane", newLane.ID,
		"question_len", len(question), "queued", queued)
}

func parseLaneIDArg(args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	id, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (e *Engine) cmdBgStop(p Platform, msg *Message, args []string) {
	id, ok := parseLaneIDArg(args)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgStopUsage))
		return
	}
	baseKey := BaseKeyForLaneKey(msg.SessionKey)
	_, sessions, _, _, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	lane := sessions.LaneByID(baseKey, id)
	if lane == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNotFound, id))
		return
	}
	if sessions.LaneIsForeground(lane.Key) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgStopForeground))
		return
	}
	if !lane.Status.Active() {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNoLiveTask, id))
		return
	}
	iKey := e.laneInteractiveKey(lane)
	st := e.lookupInteractiveState(iKey)
	if st != nil {
		shared := sharedSessionCommand(p, baseKey, "bg")
		st.mu.Lock()
		if shared && !promptActorAllowed(p, st.currentActorID, msg.UserID) {
			st.mu.Unlock()
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCardRequesterOnly))
			return
		}
		st.stoppedByUser = true
		st.mu.Unlock()
	}
	if !e.stopInteractiveSession(iKey, p, msg.ReplyCtx) {
		if st != nil {
			st.mu.Lock()
			st.stoppedByUser = false
			st.mu.Unlock()
		}
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNoLiveTask, id))
		return
	}
	sessions.SetLaneStatus(lane.Key, LaneStatusStopped, "")
	if st != nil {
		st.setBackgroundState(true, lane.ID)
	}
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgStopped, id, id))
}

func (e *Engine) cmdBgPermission(p Platform, msg *Message, action string, args []string) {
	id, ok := parseLaneIDArg(args)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgAllowUsage))
		return
	}
	baseKey := BaseKeyForLaneKey(msg.SessionKey)
	_, sessions, _, _, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	lane := sessions.LaneByID(baseKey, id)
	if lane == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNotFound, id))
		return
	}
	state := e.lookupInteractiveState(e.laneInteractiveKey(lane))
	var live bool
	var pending *pendingPermission
	if state != nil {
		state.mu.Lock()
		live = state.agentSession != nil && state.agentSession.Alive()
		pending = state.pending
		state.mu.Unlock()
	}
	if !live {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNoLiveTask, id))
		return
	}
	if pending == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgNoPendingPermission))
		return
	}
	// A background approval is still a permission decision for the turn's
	// requester: in a shared conversation another member must not approve or
	// abort someone else's tool call.
	if pending.review != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPermissionReviewCardOnly))
		return
	}
	if !promptActorAllowed(p, pending.ActorID, msg.UserID) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCardRequesterOnly))
		return
	}
	pending.respondMu.Lock()
	defer pending.respondMu.Unlock()
	state.mu.Lock()
	current := state.pending == pending && !state.stopped
	as := state.agentSession
	state.mu.Unlock()
	if !current || as == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgNoPendingPermission))
		return
	}
	if len(pending.Questions) > 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgQuestionNeedsFg, id, id))
		return
	}
	result := PermissionResult{Behavior: "allow", UpdatedInput: pending.ToolInput}
	if action == "deny" {
		result = PermissionResult{Behavior: "deny", Message: "User denied this tool use."}
	}
	if err := as.RespondPermission(pending.RequestID, result); err != nil {
		slog.Error("bg: respond permission failed", "lane", id, "error", err)
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgError), err))
		return
	}
	state.mu.Lock()
	if state.pending == pending {
		state.pending = nil
	}
	state.mu.Unlock()
	pending.resolve()
	// The resumed event loop owns the status transition. A late write here
	// could overwrite a terminal result from a fast agent.
	if action == "deny" {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgDenied, id))
	} else {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgAllowed, id))
	}
}

func (e *Engine) cmdFg(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.cmdBgList(p, msg)
		return
	}
	id, ok := parseLaneIDArg(args)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgFgUsage))
		return
	}
	baseKey := BaseKeyForLaneKey(msg.SessionKey)
	_, sessions, currentInteractiveKey, _, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	leaving := sessions.ForegroundLane(baseKey)
	oldStateKey := e.liveInteractiveKeyForLane(leaving.Key)
	if oldStateKey == "" {
		oldStateKey = currentInteractiveKey
	}
	oldState := e.lookupInteractiveState(oldStateKey)
	leaving.Status = LaneStatusIdle
	if oldSession := sessions.ActiveSession(leaving.Key); oldSession != nil && oldSession.Busy() {
		leaving.Status = LaneStatusRunning
	}
	if oldState != nil {
		oldState.mu.Lock()
		leaving.WaitingInput = oldState.pendingUserInput != nil
		if leaving.Status.Active() {
			if oldState.pending != nil {
				leaving.Status = LaneStatusWaitingPermission
			}
			if oldState.currentQuestion != "" {
				leaving.Question = oldState.currentQuestion
			}
		}
		oldState.mu.Unlock()
	}
	_, limit := e.backgroundSettings()
	oldLane, target, err := sessions.SwapForeground(baseKey, id, leaving, limit)
	if err == ErrBackgroundLimit {
		e.reply(p, msg.ReplyCtx, e.backgroundLimitMessage())
		return
	}
	if err == ErrForegroundChanged {
		e.cmdBgList(p, msg)
		return
	}
	if err == ErrLaneAlreadyCurrent {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgAlreadyForeground, id))
		return
	}
	if err == ErrLaneNotFound {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNotFound, id))
		return
	}
	if err != nil {
		slog.Error("fg: swap foreground failed", "session", baseKey, "lane", id, "error", err)
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNotFound, id))
		return
	}

	if oldState != nil {
		oldState.setBackgroundState(true, oldLane.ID)
		oldState.stopTypingIndicator()
		e.refreshLaneIdleClose(oldStateKey, oldState)
	}

	// Resume the target lane. An idle/completed lane resumes on the next
	// message via its saved AgentSessionID; a still-running lane immediately
	// resumes streaming and its activity indicator.
	targetStateKey := e.laneInteractiveKey(target)
	if st := e.lookupInteractiveState(targetStateKey); st != nil {
		st.setBackgroundState(false, target.ID)
		e.refreshLaneIdleClose(targetStateKey, st)
		st.mu.Lock()
		agentSession := st.agentSession
		platform := st.platform
		replyCtx := st.replyCtx
		stopped := st.stopped
		st.mu.Unlock()
		targetBusy := false
		if s := sessions.ActiveSession(target.Key); s != nil {
			targetBusy = s.Busy()
		}
		// Persistent agents stay Alive() between turns. Only a lane with an
		// in-flight turn has an event loop that will stop a new indicator;
		// starting one on a completed lane leaks a ticker/reaction.
		if targetBusy && agentSession != nil && !stopped && agentSession.Alive() && platform != nil {
			if ti, ok := platform.(TypingIndicator); ok {
				st.wrapTypingStop(ti.StartTyping(e.ctx, replyCtx))
			}
		}
	}
	e.logBackgroundUsage()
	reply := e.i18n.Tf(MsgFgSwitched, target.ID)
	if target.Question != "" {
		reply += "\n" + e.i18n.Tf(MsgFgQuestion, target.Question)
	}
	if !target.Status.Active() && (target.Status != LaneStatusIdle || target.Question != "") {
		reply += "\n" + e.i18n.T(MsgFgResumeHint)
	}
	reply += "\n" + e.i18n.Tf(MsgFgPrevious, oldLane.ID)
	e.reply(p, msg.ReplyCtx, reply)
	slog.Info("fg: lane switched", "session", baseKey, "foreground", target.Key,
		"previous_foreground", oldLane.Key, "lane", target.ID)
}

// matchPrefix finds a unique command matching the given prefix.
// Returns the command id or "" if no match / ambiguous.
func matchPrefix(prefix string, candidates []struct {
	names []string
	id    string
}) string {
	// Exact match first
	for _, c := range candidates {
		for _, n := range c.names {
			if prefix == n {
				return c.id
			}
		}
	}
	// Prefix match
	var matched string
	for _, c := range candidates {
		for _, n := range c.names {
			if strings.HasPrefix(n, prefix) {
				if matched != "" && matched != c.id {
					return "" // ambiguous
				}
				matched = c.id
				break
			}
		}
	}
	return matched
}

// IsBuiltinCommand reports whether text invokes a built-in slash command,
// resolved the way the engine does (exact leading "/", name, alias or
// unambiguous prefix). Platforms use it to tell messages the engine consumes
// from slash messages (skills, custom or unknown commands) that still reach
// the agent.
func IsBuiltinCommand(text string) bool {
	if !strings.HasPrefix(text, "/") {
		return false
	}
	parts := splitCommandArgs(text)
	if len(parts) == 0 {
		return false
	}
	return matchPrefix(strings.ToLower(strings.TrimPrefix(parts[0], "/")), builtinCommands) != ""
}

// matchSubCommand does prefix matching against a flat list of subcommand names.
func matchSubCommand(input string, candidates []string) string {
	for _, c := range candidates {
		if input == c {
			return c
		}
	}
	var matched string
	for _, c := range candidates {
		if strings.HasPrefix(c, input) {
			if matched != "" {
				return input // ambiguous → return raw input (will hit default)
			}
			matched = c
		}
	}
	if matched != "" {
		return matched
	}
	return input
}

// splitCommandArgs splits a command string into tokens, respecting single- and
// double-quoted groups so paths like "/workspace bind '/my path/foo'" work
// correctly (#1211). Quotes are stripped from the resulting tokens.
func splitCommandArgs(s string) []string {
	var tokens []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case (c == ' ' || c == '\t') && !inSingle && !inDouble:
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// disabledCmdsFor resolves the disabled commands for userID: role-based if
// available, else project-level.
func (e *Engine) disabledCmdsFor(userID string) map[string]bool {
	e.userRolesMu.RLock()
	disabledCmds := e.disabledCmds
	urm := e.userRoles
	e.userRolesMu.RUnlock()
	if urm != nil {
		if role := urm.ResolveRole(userID); role != nil {
			disabledCmds = role.DisabledCmds
		}
	}
	return disabledCmds
}

// cardActionCommandID maps the command of a card action ("/provider/add",
// "/delete-mode") to the built-in command it belongs to, or "" if none.
func cardActionCommandID(cmd string) string {
	name := strings.ToLower(strings.TrimPrefix(cmd, "/"))
	if i := strings.IndexByte(name, '/'); i >= 0 {
		name = name[:i]
	}
	if name == "delete-mode" {
		return "delete"
	}
	for _, c := range builtinCommands {
		for _, n := range c.names {
			if n == name {
				return c.id
			}
		}
	}
	return ""
}

// cardActionNeedsActor reports whether a card action needs the clicker's
// identity when user roles are configured. Only read-only views that show
// nothing beyond the card's own session may render for legacy adapters that
// cannot identify the clicker; everything else fails closed there.
func cardActionNeedsActor(prefix, cmdID string) bool {
	if prefix != "nav" {
		return true
	}
	switch cmdID {
	case "help", "status", "list", "current", "whoami", "version":
		return false
	}
	return true
}

func (e *Engine) handleCommand(p Platform, msg *Message, raw string) bool {
	parts := splitCommandArgs(raw)
	cmd := strings.ToLower(strings.TrimPrefix(parts[0], "/"))
	args := parts[1:]

	cmdID := e.resolveBuiltinCommandID(p, msg, cmd)

	// An existing shared task must still be stoppable and its owner must
	// still be able to decide a pending request after policy changes.
	manageOnly := cmdID == "bg" && len(args) > 0 && (strings.EqualFold(args[0], "stop") ||
		strings.EqualFold(args[0], "allow") || strings.EqualFold(args[0], "deny"))
	if !manageOnly && sharedSessionCommand(p, msg.SessionKey, cmdID) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionCommandsShared))
		return true
	}
	disabledCmds := e.disabledCmdsFor(msg.UserID)

	if cmdID != "" && disabledCmds[cmdID] {
		slog.Info("audit: command_blocked",
			"user_id", msg.UserID, "platform", msg.Platform,
			"project", e.name, "command", cmdID, "reason", "disabled")
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandDisabled), "/"+cmdID))
		return true
	}

	if cmdID != "" && isPrivilegedCommandInvocation(cmdID, args) && !e.isAdmin(msg.UserID) {
		slog.Info("audit: command_blocked",
			"user_id", msg.UserID, "platform", msg.Platform,
			"project", e.name, "command", cmdID, "reason", "unauthorized")
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/"+cmdID))
		return true
	}

	if cmdID != "" {
		slog.Info("audit: command_executed",
			"user_id", msg.UserID, "platform", msg.Platform,
			"project", e.name, "command", cmdID)
	}

	switch cmdID {
	case "goal":
		go e.cmdGoal(p, msg, args)
	case "new":
		e.cmdNew(p, msg, args)
	case "list":
		e.cmdList(p, msg, args)
	case "switch":
		e.cmdSwitch(p, msg, args)
	case "name":
		e.cmdName(p, msg, args)
	case "current":
		e.cmdCurrent(p, msg)
	case "status":
		e.cmdStatus(p, msg)
	case "usage":
		e.cmdUsage(p, msg)
	case "history":
		e.cmdHistory(p, msg, args)
	case "allow":
		e.cmdAllow(p, msg, args)
	case "model":
		e.cmdModel(p, msg, args)
	case "reasoning":
		e.cmdReasoning(p, msg, args)
	case "mode":
		e.cmdMode(p, msg, args)
	case "lang":
		e.cmdLang(p, msg, args)
	case "quiet":
		e.cmdQuiet(p, msg, args)
	case "provider":
		e.cmdProvider(p, msg, args)
	case "memory":
		e.cmdMemory(p, msg, args)
	case "cron":
		e.cmdCron(p, msg, args)
	case "timer":
		e.cmdTimer(p, msg, args)
	case "heartbeat":
		e.cmdHeartbeat(p, msg, args)
	case "compress":
		e.cmdCompress(p, msg)
	case "retry":
		e.cmdRetry(p, msg, raw)
	case "stop":
		e.cmdStop(p, msg)
	case "cancel":
		e.cmdCancel(p, msg)
	case "help":
		e.cmdHelp(p, msg)
	case "start":
		e.cmdStart(p, msg)
	case "version":
		e.reply(p, msg.ReplyCtx, VersionInfo)
	case "commands":
		e.cmdCommands(p, msg, args)
	case "skills":
		e.cmdSkills(p, msg)
	case "config":
		e.cmdConfig(p, msg, args)
	case "doctor":
		e.cmdDoctor(p, msg)
	case "upgrade":
		e.cmdUpgrade(p, msg, args)
	case "restart":
		e.cmdRestart(p, msg)
	case "alias":
		e.cmdAlias(p, msg, args)
	case "delete":
		e.cmdDelete(p, msg, args)
	case "bind":
		e.cmdBind(p, msg, args)
	case "search":
		e.cmdSearch(p, msg, args)
	case "shell":
		e.cmdShell(p, msg, raw)
	case "diff":
		e.cmdDiff(p, msg, raw)
	case "show":
		e.cmdShow(p, msg, args)
	case "dir":
		e.cmdDir(p, msg, args)
	case "tts":
		e.cmdTTS(p, msg, args)
	case "workspace":
		if !e.multiWorkspace {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsNotEnabled))
			return true
		}
		e.handleWorkspaceCommand(p, msg, args)
		return true
	case "whoami":
		e.cmdWhoami(p, msg)
	case "web":
		e.cmdWeb(p, msg, args)
	case "ps":
		e.cmdPs(p, msg, args)
	case "bg":
		e.cmdBg(p, msg, args)
	case "fg":
		e.cmdFg(p, msg, args)
	default:
		if custom, ok := e.commands.Resolve(cmd); ok {
			if disabledCmds[strings.ToLower(custom.Name)] {
				slog.Info("audit: command_blocked",
					"user_id", msg.UserID, "platform", msg.Platform,
					"project", e.name, "command", custom.Name, "reason", "disabled")
				e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandDisabled), "/"+custom.Name))
				return true
			}
			slog.Info("audit: command_executed",
				"user_id", msg.UserID, "platform", msg.Platform,
				"project", e.name, "command", custom.Name, "type", "custom")
			e.executeCustomCommand(p, msg, custom, args)
			return true
		}
		registry, err := e.skillsForMessage(p, msg)
		if err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
			return true
		}
		if skill := registry.Resolve(cmd); skill != nil {
			if disabledCmds[strings.ToLower(skill.Name)] {
				slog.Info("audit: command_blocked",
					"user_id", msg.UserID, "platform", msg.Platform,
					"project", e.name, "command", skill.Name, "reason", "disabled")
				e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandDisabled), "/"+skill.Name))
				return true
			}
			slog.Info("audit: command_executed",
				"user_id", msg.UserID, "platform", msg.Platform,
				"project", e.name, "command", skill.Name, "type", "skill")
			e.executeSkill(p, msg, skill, args)
			return true
		}
		// Not a cc-connect command — notify user, then fall through to agent.
		// Skip the notice when attachments are present so image/file captions
		// starting with "/" fall through silently.
		if len(msg.Images) == 0 && len(msg.Files) == 0 {
			e.send(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgUnknownCommand), "/"+cmd))
		}
		return false
	}
	return true
}

// retryReplacement returns the text after the command word, if any.
func retryReplacement(raw string) string {
	raw = strings.TrimSpace(raw)
	if idx := strings.IndexAny(raw, " \t\r\n"); idx >= 0 {
		return strings.TrimSpace(raw[idx:])
	}
	return ""
}

// cmdRetry handles /retry [new text]: it asks the agent session to revert its
// latest user turn, drops that turn from the local history and submits the
// latest user message again (or the replacement text) as a normal turn.
func (e *Engine) cmdRetry(p Platform, msg *Message, raw string) {
	if len(msg.Images) > 0 || len(msg.Files) > 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryHasAttachments))
		return
	}
	agent, sessions, interactiveKey, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	laneKey := e.messageLaneKey(msg)
	session := sessions.GetOrCreateActive(laneKey)
	lockGen, locked := session.TryLock()
	if !locked {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}
	transferred := false
	defer func() {
		if !transferred {
			session.UnlockWithoutUpdate(lockGen)
		}
	}()

	latest, ok := session.LatestUserContent()
	if !ok || strings.TrimSpace(latest) == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryNoMessage))
		return
	}
	replacement := retryReplacement(raw)
	if replacement == "" {
		replacement = latest
	}
	if session.GetAgentSessionID() == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryNoSession))
		return
	}

	var agentOverride Agent
	if agent != e.agent {
		agentOverride = agent
	}
	state := e.getOrCreateInteractiveStateWith(interactiveKey, p, msg.ReplyCtx, session, sessions, agentOverride, msg.SessionKey, laneKey)
	if state == nil || state.agentSession == nil || !state.agentSession.Alive() {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryNoSession))
		return
	}
	reverter, ok := state.agentSession.(SessionLatestTurnReverter)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryNotSupported))
		return
	}
	lastPrompt, hadAttachments := session.LastAgentPromptInfo()
	if hadAttachments {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryHasAttachments))
		return
	}
	if strings.TrimSpace(lastPrompt) == "" {
		// No exact record of what the agent received (e.g. a session saved
		// by an older version): refuse rather than guess which turn to revert.
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryTurnMismatch))
		return
	}
	if err := reverter.RevertLatestUserMessage(lastPrompt); err != nil {
		switch {
		case errors.Is(err, ErrNoRetryableMessage):
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryNoMessage))
		case errors.Is(err, ErrRetryTurnHasTools):
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryToolBlocked))
		case errors.Is(err, ErrRetryTurnMismatch):
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryTurnMismatch))
		case errors.Is(err, ErrRetryTurnTooLong):
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryTurnTooLong))
		case errors.Is(err, ErrRetryTurnHasAttachments):
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRetryHasAttachments))
		default:
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgRetryFailed, err))
		}
		return
	}

	session.RevertLatestTurn()
	sessions.Save()
	retryMsg := *msg
	retryMsg.Content = replacement
	retryMsg.Images = nil
	retryMsg.Files = nil
	retryMsg.Audio = nil
	retryMsg.Location = nil
	retryMsg.ExtraContent = ""
	retryMsg.retryResend = true
	transferred = true
	go e.processInteractiveMessageWith(p, &retryMsg, session, agent, sessions, interactiveKey, workspaceDir, msg.SessionKey, laneKey, lockGen)
}

func (e *Engine) handleWorkspaceCommand(p Platform, msg *Message, args []string) {
	channelID := effectiveChannelID(msg)
	channelKey := e.effectiveWorkspaceChannelKey(msg)
	projectKey := "project:" + e.name
	resolveChannelName := func() func() string {
		resolved := false
		channelName := ""
		return func() string {
			if resolved {
				return channelName
			}
			resolved = true
			if resolver, ok := p.(ChannelNameResolver); ok {
				channelName, _ = resolver.ResolveChannelName(channelID)
			}
			return channelName
		}
	}()
	replyWorkspaceInfo := func(b *WorkspaceBinding, bindingKey string) {
		if bindingKey == sharedWorkspaceBindingsKey {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsInfoShared, b.Workspace, b.BoundAt.Format(time.RFC3339)))
			return
		}
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsInfo, b.Workspace, b.BoundAt.Format(time.RFC3339)))
	}
	routeWorkspace := func(bindingKey string, pathParts []string, usageKey, successKey MsgKey) bool {
		routePath := strings.TrimSpace(strings.Join(pathParts, " "))
		if routePath == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(usageKey))
			return false
		}
		if !filepath.IsAbs(routePath) {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsRouteAbsoluteRequired, routePath))
			return false
		}

		info, err := os.Stat(routePath)
		if err != nil {
			if os.IsNotExist(err) {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsRouteNotFound, routePath))
			} else {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
			}
			return false
		}
		if !info.IsDir() {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsRouteNotDirectory, routePath))
			return false
		}

		normalizedPath := normalizeWorkspacePath(routePath)
		e.workspaceBindings.Bind(bindingKey, channelKey, resolveChannelName(), normalizedPath)
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(successKey, normalizedPath))
		return true
	}
	bindWorkspace := func(bindingKey, wsName string, successKey MsgKey) bool {
		wsPath := filepath.Join(e.baseDir, wsName)

		// Check if workspace directory exists
		if _, err := os.Stat(wsPath); os.IsNotExist(err) {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsBindNotFound, wsName))
			return false
		}

		e.workspaceBindings.Bind(bindingKey, channelKey, resolveChannelName(), normalizeWorkspacePath(wsPath))
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(successKey, wsName))
		return true
	}
	initWorkspace := func(bindingKey, target string, successKey MsgKey) bool {
		// Support local directory paths (absolute or relative to baseDir).
		if e.workspaceInitAllowLocalPaths && looksLikeLocalDir(target) {
			dirPath, err := resolveLocalDirPath(target, e.baseDir)
			if err != nil {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsInitDirNotFound, target))
				return false
			}
			info, statErr := os.Stat(dirPath)
			if statErr != nil || !info.IsDir() {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsInitDirNotFound, target))
				return false
			}
			e.workspaceBindings.Bind(bindingKey, channelKey, resolveChannelName(), normalizeWorkspacePath(dirPath))
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsBindSuccess, dirPath))
			return true
		}
		if !e.workspaceInitAllowLocalPaths && looksLikeLocalDir(target) && !looksLikeGitURL(target) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsInitLocalPathsDisabled))
			return false
		}

		if !looksLikeGitURL(target) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsInitInvalidTarget))
			return false
		}

		repoName := extractRepoName(target)
		cloneTo := filepath.Join(e.baseDir, repoName)

		if _, err := os.Stat(cloneTo); err == nil {
			e.workspaceBindings.Bind(bindingKey, channelKey, resolveChannelName(), normalizeWorkspacePath(cloneTo))
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(successKey, cloneTo))
			return true
		}

		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsCloneProgress, target))

		if err := gitClone(target, cloneTo); err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsCloneFailed, err))
			return false
		}

		e.workspaceBindings.Bind(bindingKey, channelKey, resolveChannelName(), normalizeWorkspacePath(cloneTo))
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(successKey, cloneTo))
		return true
	}
	listBindings := func(bindingKey string, emptyKey, titleKey MsgKey) {
		bindings := e.workspaceBindings.ListByProject(bindingKey)
		if len(bindings) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(emptyKey))
			return
		}
		var sb strings.Builder
		sb.WriteString(e.i18n.T(titleKey) + "\n")
		for chID, b := range bindings {
			name := b.ChannelName
			if name == "" {
				name = chID
			}
			sb.WriteString(fmt.Sprintf("• #%s → `%s`\n", name, b.Workspace))
			for _, path := range b.PreviousWorkspaces {
				fmt.Fprintf(&sb, "  ↳ `%s`\n", path)
			}
		}
		e.reply(p, msg.ReplyCtx, sb.String())
	}

	subCmd := ""
	if len(args) > 0 {
		subCmd = matchSubCommand(args[0], []string{"init", "bind", "route", "unbind", "list", "recent", "switch", "shared"})
	}

	switch subCmd {
	case "":
		b, bindingKey, usable := e.lookupEffectiveWorkspaceBinding(channelKey)
		if !usable {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsNoBinding))
		} else {
			replyWorkspaceInfo(b, bindingKey)
		}

	case "recent":
		e.replyRecentWorkspaces(p, msg)

	case "switch":
		if len(args) != 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsRecentHint))
			return
		}
		target := ""
		for _, path := range e.recentWorkspaces(msg) {
			if workspaceChoiceID(path) == args[1] {
				target = path
				break
			}
		}
		if target == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsRecentExpired))
			return
		}
		// Reuse route's directory validation and bind only this conversation.
		// A stable ID resolves only against its own effective binding history.
		if routeWorkspace(projectKey, []string{target}, MsgWsRouteUsage, MsgWsRouteSuccess) && !e.disabledCmdsFor(msg.UserID)["list"] {
			e.handleCommand(p, msg, "/list")
		}

	case "bind":
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsBindUsage))
			return
		}
		bindWorkspace(projectKey, args[1], MsgWsBindSuccess)

	case "route":
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsRouteUsage))
			return
		}
		routeWorkspace(projectKey, args[1:], MsgWsRouteUsage, MsgWsRouteSuccess)

	case "init":
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsInitUsage))
			return
		}
		initWorkspace(projectKey, args[1], MsgWsCloneSuccess)

	case "shared":
		sharedSubCmd := ""
		if len(args) > 1 {
			sharedSubCmd = matchSubCommand(args[1], []string{"init", "bind", "route", "unbind", "list"})
		}
		switch sharedSubCmd {
		case "":
			b := e.workspaceBindings.Lookup(sharedWorkspaceBindingsKey, channelKey)
			if b == nil {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedNoBinding))
			} else {
				replyWorkspaceInfo(b, sharedWorkspaceBindingsKey)
			}
			return
		case "bind":
			if len(args) < 3 {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedUsage))
				return
			}
			bindWorkspace(sharedWorkspaceBindingsKey, args[2], MsgWsSharedBindSuccess)
			return
		case "route":
			if len(args) < 3 {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedUsage))
				return
			}
			routeWorkspace(sharedWorkspaceBindingsKey, args[2:], MsgWsSharedUsage, MsgWsSharedRouteSuccess)
			return
		case "init":
			if len(args) < 3 {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedUsage))
				return
			}
			initWorkspace(sharedWorkspaceBindingsKey, args[2], MsgWsSharedBindSuccess)
			return
		case "unbind":
			if e.workspaceBindings.Lookup(sharedWorkspaceBindingsKey, channelKey) == nil {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedNoBinding))
				return
			}
			e.workspaceBindings.Unbind(sharedWorkspaceBindingsKey, channelKey)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedUnbindSuccess))
			return
		case "list":
			listBindings(sharedWorkspaceBindingsKey, MsgWsSharedListEmpty, MsgWsSharedListTitle)
			return
		default:
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedUsage))
			return
		}

	case "unbind":
		if e.workspaceBindings.Lookup(projectKey, channelKey) == nil {
			if e.workspaceBindings.Lookup(sharedWorkspaceBindingsKey, channelKey) != nil {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsSharedOnlyHint))
			} else {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsNoBinding))
			}
			return
		}
		e.workspaceBindings.Unbind(projectKey, channelKey)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsUnbindSuccess))

	case "list":
		listBindings(projectKey, MsgWsListEmpty, MsgWsListTitle)

	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsUsage))
	}
}

func (e *Engine) cmdNew(p Platform, msg *Message, args []string) {
	_, sessions, interactiveKey, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	// The command dispatcher has already applied its canonical command, actor,
	// role and shared-session gates. A committed reset invalidates earlier
	// qualifications and clears Feishu stage in the same admission gate.
	if (msg.committedInboundReceipt != nil || msg.strictLegacyClaimed) && e.admissions != nil {
		var clearStage func()
		if resetter, ok := p.(StrictInboundStageResetter); ok {
			clearStage = func() { resetter.ClearStrictInboundStage(msg.SessionKey, msg.UserID) }
		}
		e.admissions.resetGenerationWith(msg.SessionKey, clearStage)
	}

	name := strings.Join(args, " ")
	// Capture the state and publish the replacement while agent installation
	// is locked. A later /new must never be overwritten when this reset's
	// old process eventually finishes closing.
	e.interactiveMu.Lock()
	expected := e.interactiveStates[interactiveKey]
	var previousBusy bool
	var queuedDropped int
	if expected != nil {
		expected.mu.Lock()
		busySession := expected.busySession
		queuedDropped = len(expected.pendingMessages)
		expected.mu.Unlock()
		previousBusy = busySession != nil && busySession.Busy()
	}
	// Register the close barrier before making the new session visible; the
	// cleanup path may block before it reaches the actual agent Close call.
	finishReset := e.beginSessionReset(interactiveKey)

	// Archive the old conversation intact. The new Session has no agent ID
	// or history, so its next turn starts fresh; clearing the old object would
	// make /search and /switch unable to recover the task the user left.
	old := sessions.GetOrCreateActive(e.messageLaneKey(msg))
	sessions.NewSession(e.messageLaneKey(msg), name)
	e.interactiveMu.Unlock()

	slog.Info("cmdNew: cleaning up old session", "session_key", msg.SessionKey)
	// Only the close this /new just did counts, not a mark left earlier by
	// another conversation of the key.
	closeUnconfirmed := e.cleanupInteractiveStateForNew(interactiveKey, expected) != nil
	finishReset()
	slog.Info("cmdNew: cleanup done", "session_key", msg.SessionKey)
	reply := e.i18n.T(MsgNewSessionCreated)
	if name != "" {
		reply = e.i18n.Tf(MsgNewSessionCreatedName, name)
	}
	if previousBusy {
		if closeUnconfirmed {
			reply += "\n" + e.i18n.T(MsgPreviousTaskUnconfirmed)
		} else {
			reply += "\n" + e.i18n.T(MsgPreviousTaskStopped)
		}
	}
	if queuedDropped > 0 {
		reply += "\n" + e.i18n.Tf(MsgQueuedMessagesDropped, queuedDropped)
	}
	if previousBusy || queuedDropped > 0 {
		slog.Info("cmdNew: previous work reset", "session", old.ID, "was_busy", previousBusy,
			"close_unconfirmed", closeUnconfirmed, "queued_dropped", queuedDropped)
	}
	e.reply(p, msg.ReplyCtx, reply)
}

// applySessionFilter is the fail-closed boundary for provider session lists.
// Only IDs uniquely tracked under this conversation may reach commands/cards.
// filter_external_sessions never grants access to unknown or foreign IDs.
func (e *Engine) applySessionFilter(sessions []AgentSessionInfo, sm *SessionManager, sessionKey string) []AgentSessionInfo {
	owned := sm.OwnedAgentSessionIDs(sessionKey)
	filtered := make([]AgentSessionInfo, 0, len(sessions))
	for _, session := range sessions {
		if _, ok := owned[session.ID]; ok {
			filtered = append(filtered, session)
		}
	}
	return filtered
}

// filterOwnedSessions removes agent sessions that are not tracked by cc-connect's
// session manager. This prevents external CLI sessions in the same work_dir from
// appearing in /list, /switch, /delete, etc. If the session manager has no tracked
// agent sessions at all (e.g. first run), all sessions are returned unfiltered.
func filterOwnedSessions(sessions []AgentSessionInfo, known map[string]struct{}) []AgentSessionInfo {
	if len(known) == 0 {
		return sessions
	}
	filtered := make([]AgentSessionInfo, 0, len(sessions))
	for _, s := range sessions {
		if _, ok := known[s.ID]; ok {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

const listPageSize = 20

const localSessionPrefix = "local-session:"

// listCommandSessions includes named sessions created by /new before the agent
// has produced a transcript. The agent cannot list those sessions yet.
func (e *Engine) listCommandSessions(agent Agent, sessions *SessionManager, sessionKey string) ([]AgentSessionInfo, error) {
	agentSessions, err := agent.ListSessions(e.ctx)
	if err != nil {
		return nil, err
	}
	agentSessions = e.applySessionFilter(agentSessions, sessions, sessionKey)
	hidden := sessions.HiddenAgentSessionIDs()
	visible := agentSessions[:0]
	for _, s := range agentSessions {
		if _, ok := hidden[s.ID]; !ok {
			visible = append(visible, s)
		}
	}
	agentSessions = visible
	for _, local := range sessions.ListSessions(sessionKey) {
		local.mu.Lock()
		id, name, agentID := local.ID, local.Name, local.AgentSessionID
		hide := local.HiddenFromList
		placeholder := local.isPlaceholderLocked()
		hadTranscript := len(local.PastAgentSessionIDs) > 0
		count, modified := len(local.History), local.UpdatedAt
		local.mu.Unlock()
		if hide || agentID != "" || hadTranscript || (placeholder && count == 0) {
			continue
		}
		agentSessions = append(agentSessions, AgentSessionInfo{
			ID: localSessionPrefix + id, Summary: name,
			MessageCount: count, ModifiedAt: modified,
		})
	}
	return agentSessions, nil
}

// dirCardPageSize is the max directory history rows per card page (Feishu / other card UIs).
const dirCardPageSize = 20

func (e *Engine) cmdList(p Platform, msg *Message, args []string) {
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	if !supportsCards(p) {
		agentSessions, err := e.listCommandSessions(agent, sessions, e.messageLaneKey(msg))
		if err != nil {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgListError), err))
			return
		}
		if len(agentSessions) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgListEmpty))
			return
		}

		total := len(agentSessions)
		totalPages := (total + listPageSize - 1) / listPageSize

		page := 1
		if len(args) > 0 {
			if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
				page = n
			}
		}
		if page > totalPages {
			page = totalPages
		}

		start := (page - 1) * listPageSize
		end := start + listPageSize
		if end > total {
			end = total
		}

		agentName := agent.Name()
		activeSession := sessions.GetOrCreateActive(e.messageLaneKey(msg))
		activeAgentID := activeSession.GetAgentSessionID()

		var sb strings.Builder
		if totalPages > 1 {
			sb.WriteString(fmt.Sprintf(e.i18n.T(MsgListTitlePaged), agentName, total, page, totalPages))
		} else {
			sb.WriteString(fmt.Sprintf(e.i18n.T(MsgListTitle), agentName, total))
		}
		for i := start; i < end; i++ {
			s := agentSessions[i]
			marker := "◻"
			if s.ID == activeAgentID && activeAgentID != "" || s.ID == localSessionPrefix+activeSession.ID {
				marker = "▶"
			}
			displayName := sessions.GetSessionName(s.ID)
			if displayName != "" {
				displayName = "📌 " + displayName
			} else {
				displayName = strings.ReplaceAll(s.Summary, "\n", " ")
				displayName = strings.Join(strings.Fields(displayName), " ")
				if displayName == "" {
					displayName = "(empty)"
				}
				if len([]rune(displayName)) > 40 {
					displayName = string([]rune(displayName)[:40]) + "…"
				}
			}
			sb.WriteString(fmt.Sprintf("%s **%d.** %s · **%d** msgs · %s\n",
				marker, i+1, displayName, s.MessageCount, s.ModifiedAt.Format("01-02 15:04")))
		}
		if totalPages > 1 {
			sb.WriteString(fmt.Sprintf(e.i18n.T(MsgListPageHint), page, totalPages))
		}
		sb.WriteString(e.i18n.T(MsgListSwitchHint))
		e.reply(p, msg.ReplyCtx, sb.String())
		return
	}

	page := 1
	if len(args) > 0 {
		if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
			page = n
		}
	}
	card, err := e.renderListCard(e.messageLaneKey(msg), page)
	if err != nil {
		e.reply(p, msg.ReplyCtx, err.Error())
		return
	}
	e.replyWithCard(p, msg.ReplyCtx, card)
}

func (e *Engine) cmdSwitch(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, "Usage: /switch <number | id_prefix | name>")
		return
	}
	query := strings.TrimSpace(strings.Join(args, " "))

	slog.Info("cmdSwitch: listing agent sessions", "session_key", msg.SessionKey)
	agent, sessions, interactiveKey, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	agentSessions, err := e.listCommandSessions(agent, sessions, e.messageLaneKey(msg))
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	matched := e.matchSession(agentSessions, sessions, query)
	if matched == nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgSwitchNoMatch), query))
		return
	}
	// Defense in depth: even if the list filter missed it, never attach the
	// foreground lane to an agent transcript owned by another /bg lane.
	laneKey := e.messageLaneKey(msg)
	if owners := sessions.AgentSessionOwners(); owners != nil {
		if owner := owners[matched.ID]; owner != "" && owner != laneKey &&
			BaseKeyForLaneKey(owner) == BaseKeyForLaneKey(laneKey) {
			if lane := sessions.LaneByKey(owner); lane != nil && lane.ID > 0 {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgSwitchOwnedByTask, lane.ID, lane.ID))
				return
			}
		}
	}
	if localID, local := strings.CutPrefix(matched.ID, localSessionPrefix); local {
		if _, err := sessions.SwitchSession(e.messageLaneKey(msg), localID); err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
			return
		}
		// Same ordering as the agent-session path below: a failed switch must
		// not tear down the interaction that is still running in this chat.
		e.cleanupInteractiveStateAfterSwitch(interactiveKey)
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSwitchSuccess, matched.Summary, localID, matched.MessageCount))
		return
	}

	// NOTE: Do NOT call session.ClearHistory() on the returned Session.
	// When switching back to a known agent_session_id, SwitchToAgentSession
	// returns the *existing* Session object whose History reflects the
	// original conversation; wiping it makes /history return empty after a
	// /switch round-trip. When SwitchToAgentSession creates a fresh Session
	// (no prior match), History is already nil, so preserving is a no-op.
	switched := sessions.SwitchToAgentSession(e.messageLaneKey(msg), matched.ID, agent.Name(), matched.Summary)
	if switched == nil {
		e.reply(p, msg.ReplyCtx, e.switchFailureText(sessions, matched.ID, query))
		return
	}
	// Resolve the live interaction after the switch commits, not before a
	// potentially blocking deletion wait. Preserve replacements during Close.
	e.cleanupInteractiveStateAfterSwitch(interactiveKey)
	if switched.HistoryLen() == 0 && matched.MessageCount > 0 {
		if hp, ok := agent.(HistoryProvider); ok {
			entries, err := hp.GetSessionHistory(e.ctx, matched.ID, 0)
			if err != nil {
				slog.Warn("switch: agent transcript read failed", "session_id", matched.ID, "error", err)
			} else if switched.SeedHistoryIfEmpty(entries) {
				sessions.Save()
			}
		}
	}

	shortID := matched.ID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	displayName := sessions.GetSessionName(matched.ID)
	if displayName == "" {
		displayName = matched.Summary
	}
	e.reply(p, msg.ReplyCtx,
		e.i18n.Tf(MsgSwitchSuccess, displayName, shortID, matched.MessageCount))
}

// matchSession resolves a user query to an agent session. Priority:
//  1. Numeric index (1-based, matching /list output)
//  2. Exact custom name match (case-insensitive)
//  3. Session ID prefix match
//  4. Custom name prefix match (case-insensitive)
//  5. Summary substring match (case-insensitive)
func (e *Engine) matchSession(sessions []AgentSessionInfo, manager *SessionManager, query string) *AgentSessionInfo {
	if len(sessions) == 0 {
		return nil
	}

	if selected, explicit := matchSessionPicker(sessions, manager, query); explicit {
		return selected
	}

	// 1. Numeric index
	if idx, err := strconv.Atoi(query); err == nil && idx >= 1 && idx <= len(sessions) {
		return &sessions[idx-1]
	}

	queryLower := strings.ToLower(query)

	// 2. Exact custom name match
	for i := range sessions {
		name := manager.GetSessionName(sessions[i].ID)
		if name != "" && strings.ToLower(name) == queryLower {
			return &sessions[i]
		}
	}
	for i := range sessions {
		if strings.HasPrefix(sessions[i].ID, localSessionPrefix) && strings.EqualFold(sessions[i].Summary, query) {
			return &sessions[i]
		}
	}

	// 3. Session ID prefix match
	for i := range sessions {
		id := sessions[i].ID
		if localID, local := strings.CutPrefix(id, localSessionPrefix); local {
			id = localID
		}
		if strings.HasPrefix(id, query) {
			return &sessions[i]
		}
	}

	// 4. Custom name prefix match
	for i := range sessions {
		name := manager.GetSessionName(sessions[i].ID)
		if name != "" && strings.HasPrefix(strings.ToLower(name), queryLower) {
			return &sessions[i]
		}
	}

	// 5. Summary substring match
	for i := range sessions {
		if sessions[i].Summary != "" && strings.Contains(strings.ToLower(sessions[i].Summary), queryLower) {
			return &sessions[i]
		}
	}

	return nil
}

func (e *Engine) commandWorkDir(agent Agent, msg *Message) string {
	if switcher, ok := agent.(WorkDirSwitcher); ok {
		if wd := strings.TrimSpace(switcher.GetWorkDir()); wd != "" {
			return normalizeWorkspacePath(wd)
		}
	}
	if e.multiWorkspace {
		channelKey := e.effectiveWorkspaceChannelKey(msg)
		if b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey); usable {
			return normalizeWorkspacePath(b.Workspace)
		}
	}
	if wd, ok := agent.(interface{ GetWorkDir() string }); ok {
		if dir := strings.TrimSpace(wd.GetWorkDir()); dir != "" {
			return normalizeWorkspacePath(dir)
		}
	}
	if wd, ok := e.agent.(interface{ GetWorkDir() string }); ok {
		if dir := strings.TrimSpace(wd.GetWorkDir()); dir != "" {
			return normalizeWorkspacePath(dir)
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		return normalizeWorkspacePath(cwd)
	}
	return ""
}

func (e *Engine) buildReplyFooter(agent Agent, session AgentSession, workspaceDir string, contextLeft string) string {
	if !e.replyFooterEnabled || agent == nil {
		return ""
	}

	var parts []string
	hasStatus := false
	if e.showContextIndicator {
		contextLeft = strings.TrimSpace(contextLeft)
		contextFirst := strings.HasPrefix(contextLeft, "[ctx:")
		if contextFirst {
			parts = append(parts, contextLeft)
			hasStatus = true
		}
		if model := replyFooterModel(session, agent); model != "" {
			parts = append(parts, model)
			hasStatus = true
		}
		if effort := replyFooterReasoningEffort(session, agent); effort != "" {
			parts = append(parts, effort)
			hasStatus = true
		}
		if contextFirst {
			// Already added before model so "[ctx]" stays on the same footer line.
		} else if contextLeft != "" {
			parts = append(parts, contextLeft)
			hasStatus = true
		} else if usage := e.replyFooterUsageText(session, agent); usage != "" {
			parts = append(parts, usage)
			hasStatus = true
		} else if hasStatus {
			parts = append(parts, "ctx: ?")
		}
	}
	if e.showWorkdirIndicator {
		if dir := replyFooterWorkDir(session, agent, workspaceDir); dir != "" {
			parts = append(parts, dir)
		}
	}
	// A workdir alone is not a useful status signal (see #701), so suppress
	// the entire footer unless at least one status segment from line 1 is
	// present.
	if !hasStatus {
		return ""
	}
	return strings.Join(parts, " · ")
}

// composeRichStatusFooter assembles the multi-line statusFooter passed to
// RichCardSupporter.BuildRichCard. Layout (skipping any empty line):
//
//	line 1: ⏱ <i18n elapsed>                                  (subject to e.replyFooterEnabled)
//	line 2: model · out N · in N cw N cr N · ctx N%           (subject to e.showContextIndicator)
//	line 3: <workdir>                                         (subject to e.showWorkdirIndicator)
//
// Returns "" when the master replyFooterEnabled toggle is off, or while the
// turn is still streaming (footer represents finalized turn metadata —
// token counts aren't yet settled and a live-updating elapsed line creates
// visual noise during streaming. Header status badge already signals "Working").
func (e *Engine) composeRichStatusFooter(streaming bool, turnStart time.Time, agent Agent, session AgentSession, workspaceDir string) string {
	if !e.replyFooterEnabled {
		return ""
	}
	if streaming {
		return ""
	}
	var lines []string

	// Line 1: elapsed timer (now always the "done" form since streaming branch returned above)
	lines = append(lines, formatElapsed(time.Since(turnStart), streaming, e.i18n.currentLang()))

	// Line 2: model + effort + token usage detail + ctx %
	if e.showContextIndicator {
		usage := replyFooterSessionContextUsage(session)
		model := replyFooterModel(session, agent)
		effort := replyFooterReasoningEffort(session, agent)
		if line := buildClaudeStatusLineFooter(model, effort, usage); line != "" {
			lines = append(lines, line)
		} else if fallback := e.replyFooterUsageText(session, agent); fallback != "" {
			// fallback for non-claudecode agents that still expose UsageReporter
			parts := []string{}
			if model != "" {
				parts = append(parts, model)
			}
			if effort != "" {
				parts = append(parts, effort)
			}
			parts = append(parts, fallback)
			lines = append(lines, strings.Join(parts, " · "))
		}
	}

	// Line 3: workdir
	if e.showWorkdirIndicator {
		if dir := replyFooterWorkDir(session, agent, workspaceDir); dir != "" {
			lines = append(lines, dir)
		}
	}

	return strings.Join(lines, "\n")
}

// buildClaudeStatusLineFooter renders the rich-card line-2 token-usage detail:
//
//	claude-opus-4-7[1m] · xhigh · out 168 · in 1 cw 971 cr 40.8k · ctx 4%
//
// Sections (each skipped when its data is missing):
//   - model: from session GetModel() / agent.Name()
//   - effort: reasoning_effort (Codex / Claude high/medium/low/xhigh/max)
//   - token counts: out (output) · in (new input) · cw (cache create) · cr (cache read)
//   - ctx %: UsedTokens / ContextWindow, capped at 100%
//
// Returns "" when usage is nil and no model is known.
func buildClaudeStatusLineFooter(model, effort string, usage *ContextUsage) string {
	var parts []string
	if model != "" {
		parts = append(parts, model)
	}
	if effort != "" {
		parts = append(parts, effort)
	}
	hasContext := false
	if usage != nil {
		var counts []string
		if usage.OutputTokens > 0 {
			counts = append(counts, fmt.Sprintf("out %s", formatStatusTokenCount(usage.OutputTokens)))
		}
		if usage.InputTokens > 0 {
			counts = append(counts, fmt.Sprintf("in %s", formatStatusTokenCount(usage.InputTokens)))
		}
		if usage.CacheCreationInputTokens > 0 {
			counts = append(counts, fmt.Sprintf("cw %s", formatStatusTokenCount(usage.CacheCreationInputTokens)))
		}
		if usage.CachedInputTokens > 0 {
			counts = append(counts, fmt.Sprintf("cr %s", formatStatusTokenCount(usage.CachedInputTokens)))
		}
		if len(counts) > 0 {
			parts = append(parts, strings.Join(counts, " "))
		}
		if usage.ContextWindow > 0 {
			used := usage.UsedTokens
			if used <= 0 && usage.TotalTokens > 0 {
				used = usage.TotalTokens
			}
			if used > 0 {
				pct := used * 100 / usage.ContextWindow
				if pct > 100 {
					pct = 100
				}
				parts = append(parts, fmt.Sprintf("ctx %d%%", pct))
				hasContext = true
			}
		}
	}
	if len(parts) > 0 && !hasContext {
		parts = append(parts, "ctx: ?")
	}
	return strings.Join(parts, " · ")
}

// formatStatusTokenCount renders an integer token count compactly.
//
//	< 1000      -> "168"
//	< 1_000_000 -> "40.8k"
//	else        -> "1.2M"
//
// Negative inputs clamp to zero (defensive against bad token deltas).
func formatStatusTokenCount(n int) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 1_000_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	default:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
	}
}

// formatElapsed renders a turn elapsed duration with i18n, in the format used
// at the top of the rich card status footer.
//
// Streaming = true → "⏱ 运行中 12.3 秒..." / "⏱ Running for 12.3s..."
// Streaming = false → "⏱ 用时 1 分 23 秒"  / "⏱ Elapsed 1m 23s"
//
// Currently supports ZH-family (zh / zh-tw) and EN-default. Other languages
// (ja / es) fall back to EN format. Could be promoted to full MsgKey i18n
// later if needed.
func formatElapsed(d time.Duration, streaming bool, lang Language) string {
	if d < 0 {
		d = 0
	}
	zh := lang == LangChinese || lang == LangTraditionalChinese
	totalSec := int64(d / time.Second)
	var dur string
	switch {
	case d < time.Minute:
		if zh {
			dur = fmt.Sprintf("%.1f 秒", d.Seconds())
		} else {
			dur = fmt.Sprintf("%.1fs", d.Seconds())
		}
	case d < time.Hour:
		m := totalSec / 60
		s := totalSec % 60
		if zh {
			dur = fmt.Sprintf("%d 分 %02d 秒", m, s)
		} else {
			dur = fmt.Sprintf("%dm %02ds", m, s)
		}
	default:
		h := totalSec / 3600
		m := (totalSec % 3600) / 60
		if zh {
			dur = fmt.Sprintf("%d 小时 %02d 分", h, m)
		} else {
			dur = fmt.Sprintf("%dh %02dm", h, m)
		}
	}
	if streaming {
		if zh {
			return fmt.Sprintf("⏱ 运行中 %s...", dur)
		}
		return fmt.Sprintf("⏱ Running for %s...", dur)
	}
	if zh {
		return fmt.Sprintf("⏱ 用时 %s", dur)
	}
	return fmt.Sprintf("⏱ Elapsed %s", dur)
}

func replyFooterModel(session AgentSession, agent Agent) string {
	if session != nil {
		if getter, ok := session.(interface{ GetModel() string }); ok {
			if model := strings.TrimSpace(getter.GetModel()); model != "" {
				return model
			}
		}
	}
	if getter, ok := agent.(interface{ GetModel() string }); ok {
		return strings.TrimSpace(getter.GetModel())
	}
	return ""
}

func replyFooterReasoningEffort(session AgentSession, agent Agent) string {
	if session != nil {
		if getter, ok := session.(interface{ GetReasoningEffort() string }); ok {
			if effort := strings.TrimSpace(getter.GetReasoningEffort()); effort != "" {
				return effort
			}
		}
	}
	if getter, ok := agent.(interface{ GetReasoningEffort() string }); ok {
		return strings.TrimSpace(getter.GetReasoningEffort())
	}
	return ""
}

func (e *Engine) replyFooterUsageText(session AgentSession, agent Agent) string {
	ctx, cancel := context.WithTimeout(e.ctx, replyFooterUsageTimeout)
	defer cancel()

	if session != nil {
		if reporter, ok := session.(UsageReporter); ok {
			if report, err := reporter.GetUsage(ctx); err == nil {
				return formatReplyFooterUsage(report, e.i18n)
			}
		}
	}

	if optOut, ok := agent.(ReplyFooterUsageOptOut); ok && optOut.SkipReplyFooterUsage() {
		return ""
	}
	reporter, ok := agent.(UsageReporter)
	if !ok {
		return ""
	}

	e.replyFooterMu.Lock()
	cached := e.replyFooterUsage
	e.replyFooterMu.Unlock()
	if !cached.fetchedAt.IsZero() && time.Since(cached.fetchedAt) < replyFooterUsageCacheTTL {
		return cached.text
	}

	text := ""
	if report, err := reporter.GetUsage(ctx); err == nil {
		text = formatReplyFooterUsage(report, e.i18n)
	} else if !cached.fetchedAt.IsZero() {
		text = cached.text
	}

	e.replyFooterMu.Lock()
	e.replyFooterUsage = replyFooterUsageCache{text: text, fetchedAt: time.Now()}
	e.replyFooterMu.Unlock()
	return text
}

func formatReplyFooterUsage(report *UsageReport, i18n *I18n) string {
	if report == nil || i18n == nil {
		return ""
	}
	window, _ := selectUsageWindows(report)
	if window == nil {
		return ""
	}
	remaining := 100 - window.UsedPercent
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 100 {
		remaining = 100
	}
	return i18n.Tf(MsgReplyFooterRemaining, remaining)
}

func replyFooterSessionContextUsage(session AgentSession) *ContextUsage {
	u, _ := replyFooterContextUsage(session)
	return u
}

// replyFooterContextUsage is replyFooterSessionContextUsage plus the "was
// there a reporter at all?" bit, which auto-compress needs to tell a session
// that cannot report usage apart from one that simply has not reported yet.
func replyFooterContextUsage(session AgentSession) (*ContextUsage, bool) {
	if session == nil {
		return nil, false
	}
	reporter, ok := session.(ContextUsageReporter)
	if !ok {
		return nil, false
	}
	return reporter.GetContextUsage(), true
}

func replyFooterContextText(usage *ContextUsage, i18n *I18n) string {
	if usage == nil || i18n == nil {
		return ""
	}
	if usage.ContextWindow <= 0 {
		return ""
	}

	usedTokens := usage.UsedTokens
	if usedTokens <= 0 {
		switch {
		case usage.TotalTokens > 0:
			usedTokens = usage.TotalTokens
		case usage.InputTokens > 0 || usage.OutputTokens > 0:
			usedTokens = usage.InputTokens + usage.OutputTokens
		default:
			return ""
		}
	}

	baseline := usage.BaselineTokens
	if baseline < 0 {
		baseline = 0
	}
	if usage.ContextWindow <= baseline {
		return i18n.Tf(MsgReplyFooterRemaining, 0)
	}

	effectiveWindow := usage.ContextWindow - baseline
	effectiveUsed := usedTokens - baseline
	if effectiveUsed < 0 {
		effectiveUsed = 0
	}
	remaining := effectiveWindow - effectiveUsed
	if remaining < 0 {
		remaining = 0
	}

	left := int(math.Round(float64(remaining) / float64(effectiveWindow) * 100))
	if left < 0 {
		left = 0
	}
	if left > 100 {
		left = 100
	}
	return i18n.Tf(MsgReplyFooterRemaining, left)
}

func replyFooterWorkDir(session AgentSession, agent Agent, workspaceDir string) string {
	dir := strings.TrimSpace(workspaceDir)
	if dir == "" {
		if session != nil {
			if wd, ok := session.(interface{ GetWorkDir() string }); ok {
				dir = strings.TrimSpace(wd.GetWorkDir())
			}
		}
	}
	if dir == "" {
		if switcher, ok := agent.(WorkDirSwitcher); ok {
			dir = strings.TrimSpace(switcher.GetWorkDir())
		}
	}
	if dir == "" {
		if wd, ok := agent.(interface{ GetWorkDir() string }); ok {
			dir = strings.TrimSpace(wd.GetWorkDir())
		}
	}
	if dir == "" {
		return ""
	}
	return compactReplyFooterPath(dir)
}

func compactReplyFooterPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	cleaned := filepath.Clean(path)
	normalized := normalizeWorkspacePath(cleaned)
	if home, err := os.UserHomeDir(); err == nil {
		homeCleaned := filepath.Clean(home)
		homeNormalized := normalizeWorkspacePath(homeCleaned)
		for _, candidate := range []struct {
			path string
			home string
		}{
			{cleaned, homeCleaned},
			{normalized, homeNormalized},
			{cleaned, homeNormalized},
			{normalized, homeCleaned},
		} {
			if display, ok := replyFooterHomeRelativePath(candidate.path, candidate.home); ok {
				return display
			}
		}
	}
	return filepath.ToSlash(normalized)
}

func replyFooterHomeRelativePath(path, home string) (string, bool) {
	if path == "" || home == "" {
		return "", false
	}
	if path == home {
		return "~", true
	}
	prefix := home + string(os.PathSeparator)
	if strings.HasPrefix(path, prefix) {
		return "~" + filepath.ToSlash(strings.TrimPrefix(path, home)), true
	}
	return "", false
}

// buildClaudeStatusLineFooter renders a CCD-statusline-style footer for the
// reply, composed of two lines:
//
//	line 1 (controlled by show_context_indicator): <model id> · [effort:X ·] out N · in N cw N cr N · ctx N%
//	line 2 (controlled by show_workdir_indicator): <workspace dir>
//
// Returns "" if reply_footer is disabled, or if the active session does not
// expose per-turn cache-token data (i.e. this is not claudecode or no result
// event has arrived yet) so callers fall back to the default footer.
func (e *Engine) buildClaudeStatusLineFooter(agent Agent, session AgentSession, workspaceDir string) string {
	if !e.replyFooterEnabled {
		return ""
	}
	usage := replyFooterSessionContextUsage(session)
	if usage == nil || usage.ContextWindow <= 0 {
		return ""
	}
	// Only emit the CCD-style footer when we have the cache-token signals
	// that CCD's statusline consumes. Other agents (codex, gemini) fall
	// through to the default footer.
	if usage.CachedInputTokens == 0 && usage.CacheCreationInputTokens == 0 {
		return ""
	}

	var line1 string
	if e.showContextIndicator {
		used := usage.UsedTokens
		if used <= 0 {
			used = usage.InputTokens + usage.CachedInputTokens + usage.CacheCreationInputTokens
		}
		pct := int(math.Round(float64(used) * 100 / float64(usage.ContextWindow)))
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}

		// Compose:
		//   <model id> · [effort:X ·] out N · in N cw N cr N · ctx N%
		// `·` separates major segments; tokens-in tier (in/cw/cr) groups under
		// one segment because cw/cr are just cache-tiered variants of input.
		// Raw model id is preserved (e.g. "claude-opus-4-7[1m]") for diagnostic
		// clarity over a prettified display name.
		var line1Parts []string
		if model := strings.TrimSpace(replyFooterModel(session, agent)); model != "" {
			line1Parts = append(line1Parts, model)
		}
		if effort := strings.TrimSpace(replyFooterReasoningEffort(session, agent)); effort != "" {
			line1Parts = append(line1Parts, "effort:"+effort)
		}
		line1Parts = append(line1Parts, fmt.Sprintf("out %s", formatStatusTokenCount(usage.OutputTokens)))
		line1Parts = append(line1Parts, fmt.Sprintf("in %s cw %s cr %s",
			formatStatusTokenCount(usage.InputTokens),
			formatStatusTokenCount(usage.CacheCreationInputTokens),
			formatStatusTokenCount(usage.CachedInputTokens)))
		line1Parts = append(line1Parts, fmt.Sprintf("ctx %d%%", pct))
		line1 = strings.Join(line1Parts, " · ")
	}

	var line2 string
	if e.showWorkdirIndicator {
		line2 = replyFooterWorkDir(session, agent, workspaceDir)
	}

	switch {
	case line1 != "" && line2 != "":
		return line1 + "\n" + line2
	case line1 != "":
		return line1
	case line2 != "":
		return line2
	default:
		return ""
	}
}

// sendChunksWithStatusFooter splits body across maxPlatformMessageLen and sends
// each chunk via the supplied sendFn. The final chunk carries the structured
// statusFooter: platforms implementing StatusFooterSender render it as a
// small/dim block; otherwise the footer is appended inline via
// appendReplyFooter. Returns true on success, false if any send failed (in
// which case caller should bail). sendFn is the workspace-aware send closure
// (so the helper picks up workspace transforms like path remapping).
func deliveryOutcomeForSend(err error) TaskDelivery {
	if err == nil {
		return DeliveryDelivered
	}
	if errors.Is(err, ErrMaybeDelivered) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return DeliveryUnknown
	}
	return DeliveryFailed
}

func sendChunksWithStatusFooter(ctx context.Context, p Platform, replyCtx any, body, statusFooter string, sendFn func(Platform, any, string) error) bool {
	return sendChunksWithStatusFooterErr(ctx, p, replyCtx, body, statusFooter, sendFn) == nil
}

func sendChunksWithStatusFooterErr(ctx context.Context, p Platform, replyCtx any, body, statusFooter string, sendFn func(Platform, any, string) error) error {
	chunks := SplitMessageCodeFenceAware(body, maxPlatformMessageLen)
	for i, chunk := range chunks {
		isLast := i == len(chunks)-1
		if isLast && statusFooter != "" {
			if sfs, ok := p.(StatusFooterSender); ok {
				footerCtx, cancel := context.WithTimeout(ctx, platformSendTimeout)
				err := sfs.SendWithStatusFooter(footerCtx, replyCtx, chunk, statusFooter)
				ctxErr := footerCtx.Err()
				cancel()
				if err == nil {
					continue
				} else if errors.Is(err, ErrMaybeDelivered) {
					// The footer send reported a failure but the message may
					// already have reached the chat (e.g. Feishu code=2200).
					// Re-sending the same chunk inline would duplicate it, so
					// report the failure and let the caller bail.
					slog.Error("platform send failed (may have been delivered)",
						"platform", p.Name(), "error", err, "content_len", len(chunk))
					return err
				}
				if ctxErr != nil {
					// The footer call may have been delivered before its
					// deadline expired; resending the same chunk inline would
					// duplicate the message. Report and let the caller bail.
					logPlatformSendError("send", p, ctxErr, err, len(chunk))
					return err
				}
				slog.Warn("SendWithStatusFooter failed, falling back to inline footer", "error", err)
			}
			chunk = appendReplyFooter(chunk, statusFooter)
		}
		if err := sendFn(p, replyCtx, chunk); err != nil {
			if i > 0 {
				return fmt.Errorf("reply partially delivered: %w; send error: %v", ErrMaybeDelivered, err)
			}
			return err
		}
	}
	return nil
}

func appendReplyFooter(content, footer string) string {
	if footer == "" {
		return content
	}
	content = strings.TrimRight(content, "\n")
	last30 := content
	if len(last30) > 30 {
		last30 = last30[len(last30)-30:]
	}
	slog.Debug("appendReplyFooter", "content_len", len(content), "footer", footer, "content_last30", last30)
	if content == "" {
		return "*" + footer + "*"
	}
	return content + "\n\n*" + footer + "*"
}

func appendFinalMetadataToSegment(segment, fullResponse string) string {
	segment = strings.TrimRight(segment, "\n ")
	if segment == "" {
		return fullResponse
	}
	fullResponse = strings.TrimSpace(fullResponse)
	if fullResponse == "" || strings.TrimSpace(segment) == fullResponse {
		return segment
	}

	metadata := ""
	if idx := strings.LastIndex(fullResponse, "\n\n*"); idx >= 0 && strings.HasSuffix(fullResponse, "*") {
		metadata = fullResponse[idx:]
	} else if match := ctxSelfReportRe.FindString(fullResponse); match != "" {
		metadata = "\n" + strings.TrimSpace(match)
	}
	if metadata == "" || strings.Contains(segment, strings.TrimSpace(metadata)) {
		return segment
	}
	return segment + metadata
}

func (e *Engine) cmdShow(p Platform, msg *Message, args []string) {
	rawRef := strings.TrimSpace(strings.Join(args, " "))
	if rawRef == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgShowUsage))
		return
	}

	agent, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	workDir := e.commandWorkDir(agent, msg)
	req, err := buildReferenceViewRequest(rawRef, workDir)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgShowParseError, rawRef))
		return
	}
	content, err := renderReferenceView(req)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "path does not exist"):
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgShowNotFound, rawRef))
		case strings.Contains(err.Error(), "directory reference cannot carry a location"):
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgShowDirWithLocation, rawRef))
		default:
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgShowReadFailed, err))
		}
		return
	}
	e.reply(p, msg.ReplyCtx, content)
}

// quickFinishTimeout is how long to wait before assuming the command is long-running.
const quickFinishTimeout = 500 * time.Millisecond

// shellExecCommand builds an exec.Cmd for running command via the given shell.
// For PowerShell/pwsh, extra flags (-NoProfile, -ExecutionPolicy Bypass) are
// added automatically. If shellProfile is non-empty, it is prepended to the command
// with a newline separator (useful for sourcing shell profiles).
func shellExecCommand(ctx context.Context, shell, flag, shellProfile, command string) *exec.Cmd {
	if shellProfile != "" {
		command = shellProfile + "\n" + command
	}
	base := strings.ToLower(filepath.Base(shell))
	if strings.HasPrefix(base, "powershell") || strings.HasPrefix(base, "pwsh") {
		return exec.CommandContext(ctx, shell, "-NoProfile", "-ExecutionPolicy", "Bypass", flag, command)
	}
	return exec.CommandContext(ctx, shell, flag, command)
}

func defaultShell() string {
	if runtime.GOOS == "windows" {
		return "powershell.exe"
	}
	return "sh"
}

func defaultShellFlag() string {
	if runtime.GOOS == "windows" {
		return "-Command"
	}
	return "-c"
}

// runShellWithProgress executes a shell command with live progress feedback.
// Strategy: start the command, wait 500ms. If it finishes within that window,
// just send the result directly (no intermediate messages). If it's still running,
// send a progress message and keep updating until completion.
func (e *Engine) runShellWithProgress(p Platform, replyCtx any, command string, workDir string, timeout time.Duration, maxOutput int) error {
	cmdLabel := truncateStr(command, 60)

	ctx, cancel := context.WithTimeout(e.ctx, timeout)
	defer cancel()

	cmd := shellExecCommand(ctx, e.shell, e.shellFlag, e.shellProfile, command)
	cmd.Dir = workDir

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		errMsg := fmt.Sprintf("failed to start command: %v", err)
		e.reply(p, replyCtx, fmt.Sprintf("❌ `%s`\n```\n%s\n```", cmdLabel, errMsg))
		return err
	}

	// Read stdout and stderr concurrently
	var mu sync.Mutex
	var buf bytes.Buffer
	doneCh := make(chan struct{})
	var cmdWaitErr error

	readPipe := func(r io.Reader) {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 64*1024), 64*1024)
		for scanner.Scan() {
			mu.Lock()
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(scanner.Text())
			mu.Unlock()
		}
	}

	go func() {
		// Pipes must be fully drained before cmd.Wait() per Go API contract.
		var pipeWg sync.WaitGroup
		pipeWg.Add(2)
		go func() { defer pipeWg.Done(); readPipe(stdout) }()
		go func() { defer pipeWg.Done(); readPipe(stderr) }()
		pipeWg.Wait()
		cmdWaitErr = cmd.Wait()
		close(doneCh)
	}()

	// Wait a bit to see if the command finishes quickly
	select {
	case <-doneCh:
		// Command finished within the quick window — send result directly
		return e.finishShellCmd(p, replyCtx, cmd, &mu, &buf, cmdLabel, maxOutput, false, cmdWaitErr)
	case <-ctx.Done():
		// Timeout before even the quick window elapsed (very short timeout)
		killAndWait(cmd, doneCh)
		mu.Lock()
		output := buf.String()
		mu.Unlock()
		e.send(p, replyCtx, e.formatShellTimeout(cmdLabel, output, maxOutput))
		return fmt.Errorf("command timed out after %s", timeout)
	case <-time.After(quickFinishTimeout):
		// Still running — fall through to progress mode
	}

	// Command is long-running. Try to send a progress message.
	var previewHandle any
	var useUpdate bool
	if _, ok := p.(MessageUpdater); ok {
		if starter, ok := p.(PreviewStarter); ok {
			mu.Lock()
			output := buf.String()
			mu.Unlock()
			progressMsg := e.formatShellProgress(cmdLabel, output, maxOutput)
			handle, err := starter.SendPreviewStart(e.ctx, replyCtx, progressMsg)
			if err == nil && handle != nil {
				previewHandle = handle
				useUpdate = true
			}
		}
	}

	if !useUpdate {
		// Platform doesn't support in-place updates — send a status message
		e.send(p, replyCtx, fmt.Sprintf("⏳ `%s`", cmdLabel))
	}

	// Periodic updates (only for platforms that support UpdateMessage)
	updateDone := make(chan struct{})
	if useUpdate {
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					mu.Lock()
					output := buf.String()
					mu.Unlock()
					msg := e.formatShellProgress(cmdLabel, output, maxOutput)
					_ = updaterFor(p).UpdateMessage(e.ctx, previewHandle, msg)
				case <-updateDone:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	// Wait for completion or timeout
	select {
	case <-doneCh:
		close(updateDone)
		return e.finishShellCmd(p, replyCtx, cmd, &mu, &buf, cmdLabel, maxOutput, useUpdate, previewHandle, cmdWaitErr)
	case <-ctx.Done():
		close(updateDone)
		killAndWait(cmd, doneCh)
		mu.Lock()
		output := buf.String()
		mu.Unlock()
		timeoutMsg := e.formatShellTimeout(cmdLabel, output, maxOutput)
		if useUpdate {
			_ = updaterFor(p).UpdateMessage(e.ctx, previewHandle, timeoutMsg)
		} else {
			e.send(p, replyCtx, timeoutMsg)
		}
		return fmt.Errorf("command timed out after %s", timeout)
	}
}

func truncateRunes(s string, max int) string {
	if max < 4 {
		max = 4
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max-3]) + "..."
}

func (e *Engine) finishShellCmd(p Platform, replyCtx any, cmd *exec.Cmd, mu *sync.Mutex, buf *bytes.Buffer, cmdLabel string, maxOutput int, opts ...any) error {
	var waitErr error
	// Extract waitErr from opts if provided as the last error argument.
	for _, o := range opts {
		if err, ok := o.(error); ok {
			waitErr = err
		}
	}

	mu.Lock()
	output := buf.String()
	mu.Unlock()

	exitCode := cmd.ProcessState.ExitCode()
	exitOK := exitCode == 0

	display := strings.TrimSpace(output)
	if display == "" && exitOK {
		display = "(no output)"
	}
	display = truncateRunes(display, maxOutput)

	var finalMsg string
	if exitOK {
		finalMsg = fmt.Sprintf("✅ `%s`\n```\n%s\n```", cmdLabel, display)
	} else {
		// Prefer the wait error message when we have no captured output,
		// since it often contains the actual failure reason.
		if display == "" && waitErr != nil {
			display = truncateRunes(waitErr.Error(), maxOutput)
		}
		finalMsg = fmt.Sprintf("❌ `%s` (exit code %d)\n```\n%s\n```", cmdLabel, exitCode, display)
	}

	// opts: [useUpdate bool, previewHandle any]
	if len(opts) >= 2 {
		if useUpdate, ok := opts[0].(bool); ok && useUpdate {
			if handle := opts[1]; handle != nil {
				_ = updaterFor(p).UpdateMessage(e.ctx, handle, finalMsg)
				if !exitOK {
					return fmt.Errorf("exit code %d", exitCode)
				}
				return nil
			}
		}
	}

	// No in-place update available, or command finished quickly — send final reply
	e.reply(p, replyCtx, finalMsg)
	if !exitOK {
		return fmt.Errorf("exit code %d", exitCode)
	}
	return nil
}

func (e *Engine) formatShellProgress(cmdLabel, output string, maxOutput int) string {
	display := truncateRunes(output, maxOutput)
	return fmt.Sprintf("⏳ `%s`\n```\n%s\n```", cmdLabel, display)
}

func (e *Engine) formatShellTimeout(cmdLabel, output string, maxOutput int) string {
	display := truncateRunes(output, maxOutput)
	return fmt.Sprintf("⚠️ `%s` (timeout)\n```\n%s\n```", cmdLabel, display)
}

func killAndWait(cmd *exec.Cmd, doneCh <-chan struct{}) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	<-doneCh
}

func updaterFor(p Platform) MessageUpdater {
	return p.(MessageUpdater)
}

func (e *Engine) cmdShell(p Platform, msg *Message, raw string) {
	// Strip the command prefix ("/shell ", "/sh ", "/exec ", "/run ")
	shellCmd := raw
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{"/shell ", "/sh ", "/exec ", "/run "} {
		if strings.HasPrefix(lower, prefix) {
			shellCmd = raw[len(prefix):]
			break
		}
	}
	shellCmd = strings.TrimSpace(shellCmd)

	// Handle bare command with no arguments (e.g. "/shell" without trailing space).
	if lower == "/shell" || lower == "/sh" || lower == "/exec" || lower == "/run" {
		shellCmd = ""
	}

	if shellCmd == "" {
		e.reply(p, msg.ReplyCtx, "Usage: /shell [--timeout <seconds>] <command>\nExample: /shell ls -la\nExample: /shell --timeout 300 npm install")
		return
	}

	// Parse optional --timeout at the beginning of the command.
	// Placed before the actual command so no CLI tool's own --timeout can conflict.
	// Supported: /shell --timeout 300 npm install, ! --timeout 300 npm install
	timeout := 60 * time.Second
	if strings.HasPrefix(shellCmd, "--timeout ") {
		rest := shellCmd[len("--timeout "):]
		if idx := strings.IndexByte(rest, ' '); idx > 0 {
			if secs, err := strconv.Atoi(rest[:idx]); err == nil && secs > 0 {
				timeout = time.Duration(secs) * time.Second
				shellCmd = strings.TrimSpace(rest[idx:])
			}
		}
	}

	agent, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	workDir := e.commandWorkDir(agent, msg)
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	go func() { _ = e.runShellWithProgress(p, msg.ReplyCtx, shellCmd, workDir, timeout, 4000) }()
}

func (e *Engine) cmdDiff(p Platform, msg *Message, raw string) {
	// Parse optional target: /diff [target]
	diffTarget := ""
	if strings.HasPrefix(strings.ToLower(raw), "/diff ") {
		diffTarget = strings.TrimSpace(raw[6:])
	}

	if strings.HasPrefix(diffTarget, "-") {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgError), "diff target must not start with '-'"))
		return
	}

	// Resolve working directory (same pattern as cmdShell)
	var workDir string
	if e.multiWorkspace {
		channelKey := e.effectiveWorkspaceChannelKey(msg)
		if b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey); usable {
			workDir = normalizeWorkspacePath(b.Workspace)
		}
	}
	if workDir == "" {
		if wd, ok := e.agent.(interface{ GetWorkDir() string }); ok {
			workDir = wd.GetWorkDir()
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, 60*time.Second)
		defer cancel()

		// Get current branch name and short commit ID
		branchCmd := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD")
		branchCmd.Dir = workDir
		branchOut, _ := branchCmd.Output()
		currentBranch := strings.TrimSpace(string(branchOut))
		if currentBranch == "" {
			currentBranch = "unknown"
		}

		commitCmd := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD")
		commitCmd.Dir = workDir
		commitOut, _ := commitCmd.Output()
		commitID := strings.TrimSpace(string(commitOut))
		if commitID == "" {
			commitID = "0000000"
		}

		gitArgs := []string{"diff"}
		if diffTarget != "" {
			gitArgs = append(gitArgs, "--", diffTarget)
		}
		gitCmd := exec.CommandContext(ctx, "git", gitArgs...)
		gitCmd.Dir = workDir
		diffOutput, err := gitCmd.Output()

		if ctx.Err() == context.DeadlineExceeded {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandTimeout), "git diff"))
			return
		}
		if err != nil && len(diffOutput) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
			return
		}

		target := diffTarget
		if target == "" {
			target = "HEAD"
		}
		if len(strings.TrimSpace(string(diffOutput))) == 0 {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgDiffEmpty), target))
			return
		}

		// Try diff2html + FileSender
		if fileSender, ok := p.(FileSender); ok {
			title := fmt.Sprintf("%s vs %s", currentBranch, target)
			htmlData, err := e.diff2html(ctx, diffOutput, workDir, title)
			if err == nil {
				fileName := fmt.Sprintf("%s-%s.html", currentBranch, commitID)
				if err := e.waitOutgoing(p); err != nil {
					slog.Warn("outgoing rate limit", "platform", p.Name(), "error", err)
				}
				if err := fileSender.SendFile(e.ctx, msg.ReplyCtx, FileAttachment{
					MimeType: "text/html", Data: htmlData, FileName: fileName,
				}); err == nil {
					return
				}
			}
			if errors.Is(err, exec.ErrNotFound) {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDiffNoDiff2HTML))
			}
		}

		// Fallback: plain text diff
		result := strings.TrimSpace(string(diffOutput))
		if runes := []rune(result); len(runes) > 4000 {
			result = string(runes[:3997]) + "..."
		}
		e.reply(p, msg.ReplyCtx, "```diff\n"+result+"\n```")
	}()
}

func (e *Engine) diff2html(ctx context.Context, diff []byte, workDir, title string) ([]byte, error) {
	if _, err := exec.LookPath("diff2html"); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "diff2html", "-i", "stdin", "-o", "stdout", "--title", title)
	cmd.Dir = workDir
	cmd.Stdin = bytes.NewReader(diff)
	return cmd.Output()
}

// dirApply applies /dir mutations (same semantics as cmdDir). sessionKey is used for GetOrCreateActive.
// On failure returns a non-empty errMsg; on success returns ("", successMsg) for plain-text replies.
func (e *Engine) dirApply(agent Agent, sessions *SessionManager, interactiveKey, sessionKey string, args []string) (errMsg, successMsg string) {
	switcher, ok := agent.(WorkDirSwitcher)
	if !ok {
		return e.i18n.T(MsgDirNotSupported), ""
	}
	currentDir := switcher.GetWorkDir()

	if len(args) == 1 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "reset":
			baseDir := strings.TrimSpace(e.baseWorkDir)
			if baseDir == "" {
				baseDir = currentDir
			}
			if baseDir == "" {
				baseDir, _ = os.Getwd()
			}
			if absDir, err := filepath.Abs(baseDir); err == nil {
				baseDir = absDir
			}

			if !e.multiWorkspace {
				switcher.SetWorkDir(baseDir)
			}
			e.cleanupInteractiveState(interactiveKey)
			sessions.invalidatePickerScope()

			s := sessions.GetOrCreateActive(sessionKey)
			s.SetAgentSessionID("", "")
			s.ClearHistory()
			sessions.Save()

			if e.projectState != nil {
				if e.multiWorkspace {
					e.projectState.ClearWorkspaceDirOverride(interactiveKey)
				} else {
					e.projectState.ClearWorkDirOverride()
				}
				e.projectState.Save()
			}
			if e.dirHistory != nil {
				e.dirHistory.Add(e.name, baseDir)
			}

			return "", e.i18n.Tf(MsgDirReset, baseDir)
		}
	}

	arg := strings.Join(args, " ")
	var newDir string

	if idx, err := strconv.Atoi(strings.TrimSpace(arg)); err == nil && idx > 0 {
		if e.dirHistory != nil {
			newDir = e.dirHistory.Get(e.name, idx)
			if newDir == "" {
				return e.i18n.Tf(MsgDirInvalidIndex, idx), ""
			}
		} else {
			return e.i18n.T(MsgDirNoHistory), ""
		}
	} else if arg == "-" {
		if e.dirHistory != nil {
			newDir = e.dirHistory.Previous(e.name)
			if newDir == "" {
				return e.i18n.T(MsgDirNoPrevious), ""
			}
		} else {
			return e.i18n.T(MsgDirNoHistory), ""
		}
	} else {
		newDir = filepath.Clean(arg)
		if strings.HasPrefix(newDir, "~") {
			if homeDir, err := os.UserHomeDir(); err == nil {
				newDir = filepath.Join(homeDir, strings.TrimPrefix(newDir, "~"))
			}
		} else if !filepath.IsAbs(newDir) {
			baseDir := currentDir
			if baseDir == "" {
				baseDir, _ = os.Getwd()
			}
			newDir = filepath.Join(baseDir, newDir)
		}
	}
	if absDir, err := filepath.Abs(newDir); err == nil {
		newDir = absDir
	}

	info, err := os.Stat(newDir)
	if err != nil || !info.IsDir() {
		return e.i18n.Tf(MsgDirInvalidPath, newDir), ""
	}

	if !e.multiWorkspace {
		switcher.SetWorkDir(newDir)
	}
	e.cleanupInteractiveState(interactiveKey)
	sessions.invalidatePickerScope()

	s := sessions.GetOrCreateActive(sessionKey)
	s.SetAgentSessionID("", "")
	s.ClearHistory()
	sessions.Save()

	if e.dirHistory != nil {
		e.dirHistory.Add(e.name, newDir)
	}
	if e.projectState != nil {
		if e.multiWorkspace {
			e.projectState.SetWorkspaceDirOverride(interactiveKey, newDir)
		} else {
			e.projectState.SetWorkDirOverride(newDir)
		}
		e.projectState.Save()
	}

	return "", e.i18n.Tf(MsgDirChanged, newDir)
}

func (e *Engine) cmdDir(p Platform, msg *Message, args []string) {
	agent, sessions, interactiveKey, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	switcher, ok := agent.(WorkDirSwitcher)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDirNotSupported))
		return
	}

	currentDir := switcher.GetWorkDir()

	if len(args) == 0 {
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderDirCardSafe(e.messageLaneKey(msg), 1))
			return
		}
		var sb strings.Builder
		sb.WriteString(e.i18n.Tf(MsgDirCurrent, currentDir))

		if e.dirHistory != nil {
			history := e.dirHistory.List(e.name)
			if len(history) > 0 {
				sb.WriteString("\n\n")
				sb.WriteString(e.i18n.T(MsgDirHistoryTitle))
				for i, dir := range history {
					marker := "◻"
					if dir == currentDir {
						marker = "▶"
					}
					sb.WriteString(fmt.Sprintf("\n  %s %d. %s", marker, i+1, dir))
				}
				sb.WriteString("\n\n")
				sb.WriteString(e.i18n.T(MsgDirHistoryHint))
			}
		}
		e.reply(p, msg.ReplyCtx, sb.String())
		return
	}

	if len(args) == 1 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "help", "-h", "--help":
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDirUsage))
			return
		}
	}

	errMsg, successMsg := e.dirApply(agent, sessions, interactiveKey, e.messageLaneKey(msg), args)
	if errMsg != "" {
		e.reply(p, msg.ReplyCtx, errMsg)
		return
	}
	if supportsCards(p) {
		e.replyWithCard(p, msg.ReplyCtx, e.renderDirCardSafe(e.messageLaneKey(msg), 1))
		return
	}
	e.reply(p, msg.ReplyCtx, successMsg)
}

func (e *Engine) cmdName(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameUsage))
		return
	}

	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	// Check if first arg is a number → naming a specific session by list index
	var targetID string
	var name string

	if idx, err := strconv.Atoi(args[0]); err == nil && idx >= 1 {
		// /name <number> <name...>
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameUsage))
			return
		}
		agentSessions, err := agent.ListSessions(e.ctx)
		if err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
			return
		}
		agentSessions = e.applySessionFilter(agentSessions, sessions, e.messageLaneKey(msg))
		if idx > len(agentSessions) {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgSwitchNoSession), idx))
			return
		}
		targetID = agentSessions[idx-1].ID
		name = strings.Join(args[1:], " ")
	} else {
		// /name <name...> → current session
		laneKey := e.messageLaneKey(msg)
		if !e.activeSessionOwned(sessions, laneKey) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
			return
		}
		session := sessions.GetOrCreateActive(laneKey)
		targetID = session.GetAgentSessionID()
		if targetID == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameNoSession))
			return
		}
		name = strings.Join(args, " ")
	}

	name = strings.TrimSpace(name)
	if name == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameUsage))
		return
	}

	sessions.SetSessionName(targetID, name)

	shortID := targetID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgNameSet), name, shortID))
}

func (e *Engine) cmdCurrent(p Platform, msg *Message) {
	if !supportsCards(p) {
		agent, sessions, _, err := e.commandContext(p, msg)
		if err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
			return
		}
		laneKey := e.messageLaneKey(msg)
		if !e.activeSessionOwned(sessions, laneKey) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
			return
		}
		s := sessions.GetOrCreateActive(laneKey)
		text := e.currentSessionContent(agent, sessions, s)
		if hint := e.recoveryHint(msg.UserID); hint != "" {
			text += "\n\n" + hint
		}
		e.reply(p, msg.ReplyCtx, text)
		return
	}

	e.replyWithCard(p, msg.ReplyCtx, e.renderCurrentCard(e.messageLaneKey(msg), msg.UserID))
}

func (e *Engine) cmdStatus(p Platform, msg *Message) {
	if !supportsCards(p) {
		agent, sessions, _, err := e.commandContext(p, msg)
		if err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
			return
		}
		if !e.activeSessionOwned(sessions, e.messageLaneKey(msg)) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
			return
		}
		platforms := e.platformSnapshot()
		platNames := make([]string, len(platforms))
		for i, pl := range platforms {
			platNames[i] = pl.Name()
		}
		platformStr := strings.Join(platNames, ", ")
		if len(platNames) == 0 {
			platformStr = "-"
		}

		workDirStr := e.commandWorkDir(agent, msg)

		uptimeStr := formatDurationI18n(time.Since(e.startedAt), e.i18n.CurrentLang())

		cur := e.i18n.CurrentLang()
		langStr := fmt.Sprintf("%s (%s)", string(cur), langDisplayName(cur))

		var modeStr string
		if ms, ok := agent.(ModeSwitcher); ok {
			mode := ms.GetMode()
			if mode != "" {
				modeStr = e.i18n.Tf(MsgStatusMode, mode)
			}
		}
		thinkingStr := e.i18n.T(MsgDisabledShort)
		if e.display.ThinkingMessages {
			thinkingStr = e.i18n.T(MsgEnabledShort)
		}
		toolStr := e.i18n.T(MsgDisabledShort)
		if e.display.ToolMessages {
			toolStr = e.i18n.T(MsgEnabledShort)
		}
		modeStr += e.i18n.Tf(MsgStatusThinkingMessages, thinkingStr)
		modeStr += e.i18n.Tf(MsgStatusToolMessages, toolStr)

		s := sessions.GetOrCreateActive(e.messageLaneKey(msg))
		sessionDisplayName := sessions.GetSessionName(s.GetAgentSessionID())
		if sessionDisplayName == "" {
			sessionDisplayName = s.Name
		}
		sessionStr := e.i18n.Tf(MsgStatusSession, sessionDisplayName, len(s.History))

		var cronStr string
		if e.cronScheduler != nil {
			if jobs := e.cronScheduler.Store().ListBySessionKey(msg.SessionKey); len(jobs) > 0 {
				enabledCount := 0
				for _, j := range jobs {
					if j.Enabled {
						enabledCount++
					}
				}
				cronStr = e.i18n.Tf(MsgStatusCron, len(jobs), enabledCount)
			}
		}

		sessionKeyStr := e.i18n.Tf(MsgStatusSessionKey, msg.SessionKey)

		agentSIDStr := ""
		if agentSID := s.GetAgentSessionID(); agentSID != "" {
			agentSIDStr = e.i18n.Tf(MsgStatusAgentSID, agentSID)
		}

		userIDStr := ""
		if msg.UserID != "" {
			userIDStr = e.i18n.Tf(MsgStatusUserID, msg.UserID)
		}

		statusText := e.i18n.Tf(MsgStatusTitle,
			e.name,
			agent.Name(),
			workDirStr,
			platformStr,
			uptimeStr,
			langStr,
			modeStr,
			sessionStr,
			cronStr,
			sessionKeyStr,
			agentSIDStr,
			userIDStr,
		)
		if runtimeLine := e.turnRuntimeStatus(msg.SessionKey, s); runtimeLine != "" {
			statusText += "\n" + runtimeLine
		}
		if taskLine := e.latestTaskStatusLine(msg.SessionKey, msg.UserID); taskLine != "" {
			statusText += "\n" + taskLine
		}
		if hint := e.recoveryHint(msg.UserID); hint != "" {
			statusText += "\n\n" + hint
		}
		e.reply(p, msg.ReplyCtx, statusText)
		return
	}

	e.replyWithCard(p, msg.ReplyCtx, e.renderStatusCard(e.messageLaneKey(msg), msg.UserID))
}

func (e *Engine) cmdUsage(p Platform, msg *Message) {
	agent, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	reporter, ok := agent.(UsageReporter)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgUsageNotSupported))
		return
	}

	fetchCtx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	report, err := reporter.GetUsage(fetchCtx)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgUsageFetchFailed, err))
		return
	}

	if supportsCards(p) {
		e.replyWithCard(p, msg.ReplyCtx, e.renderUsageCard(report))
		return
	}

	e.reply(p, msg.ReplyCtx, formatUsageReport(report, e.i18n.CurrentLang()))
}

func formatUsageReport(report *UsageReport, lang Language) string {
	if report == nil {
		return usageUnavailableText(lang)
	}

	var sb strings.Builder
	sb.WriteString(usageAccountLabel(lang))
	sb.WriteString(accountDisplay(report))
	sb.WriteString(formatUsageBlocks(report, lang))

	return strings.TrimSpace(sb.String())
}

func formatUsageBlocks(report *UsageReport, lang Language) string {
	if report.ShowAllBuckets {
		var sections []string
		for _, bucket := range report.Buckets {
			if len(bucket.Windows) == 0 {
				continue
			}
			if bucket.Name != "" {
				sections = append(sections, bucket.Name)
			}
			for i := range bucket.Windows {
				sections = append(sections, formatUsageBlock(lang, &bucket.Windows[i]))
			}
		}
		if len(sections) > 0 {
			return "\n\n" + strings.Join(sections, "\n\n")
		}
		return ""
	}

	primary, secondary := selectUsageWindows(report)
	var sections []string
	if primary != nil {
		sections = append(sections, formatUsageBlock(lang, primary))
	}
	if secondary != nil {
		sections = append(sections, formatUsageBlock(lang, secondary))
	}
	if len(sections) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(sections, "\n\n")
}

func accountDisplay(report *UsageReport) string {
	var base string
	if report.Email != "" {
		base = report.Email
	} else if report.AccountID != "" {
		base = report.AccountID
	} else if report.UserID != "" {
		base = report.UserID
	} else {
		base = "-"
	}
	if report.Plan != "" {
		return fmt.Sprintf("%s (%s)", base, report.Plan)
	}
	return base
}

func selectUsageWindows(report *UsageReport) (*UsageWindow, *UsageWindow) {
	for _, bucket := range report.Buckets {
		if len(bucket.Windows) == 0 {
			continue
		}
		var primary, secondary *UsageWindow
		for i := range bucket.Windows {
			window := &bucket.Windows[i]
			switch window.WindowSeconds {
			case 18000:
				primary = window
			case 604800:
				if secondary == nil {
					secondary = window
				}
			}
		}
		if primary == nil && len(bucket.Windows) > 0 {
			// Fall back to the first window when no 5-hour quota is reported
			// (e.g. Codex accounts whose first bucket only exposes a 7-day
			// window). Skip it if the slot is already occupied by the 7-day
			// window so the same block is not rendered twice.
			if secondary != &bucket.Windows[0] {
				primary = &bucket.Windows[0]
			}
		}
		if secondary == nil && len(bucket.Windows) > 1 && &bucket.Windows[1] != primary {
			secondary = &bucket.Windows[1]
		}
		if primary != nil || secondary != nil {
			return primary, secondary
		}
	}
	return nil, nil
}

func formatUsageBlock(lang Language, window *UsageWindow) string {
	remaining := 100 - window.UsedPercent
	if remaining < 0 {
		remaining = 0
	}
	var sb strings.Builder
	label := usageWindowLabel(lang, window.WindowSeconds)
	if window.WindowSeconds <= 0 && window.Name != "" {
		label = window.Name
	}
	sb.WriteString(label)
	sb.WriteString("\n")
	sb.WriteString(usageRemainingLabel(lang))
	sb.WriteString(usageColon(lang))
	sb.WriteString(fmt.Sprintf("%d%%", remaining))
	sb.WriteString("\n")
	sb.WriteString(usageResetLabel(lang))
	sb.WriteString(usageColon(lang))
	sb.WriteString(formatUsageResetTime(lang, window.ResetAfterSeconds))
	return sb.String()
}

func (e *Engine) renderUsageCard(report *UsageReport) *Card {
	lang := e.i18n.CurrentLang()
	return NewCard().
		Title(usageCardTitle(lang), "indigo").
		Markdown(strings.TrimSpace(formatUsageReport(report, lang))).
		Buttons(e.cardBackButton()).
		Build()
}

func formatUsageResetTime(lang Language, resetAfterSeconds int) string {
	if resetAfterSeconds <= 0 {
		switch lang {
		case LangChinese, LangTraditionalChinese:
			return "-"
		case LangJapanese:
			return "-"
		case LangSpanish:
			return "-"
		default:
			return "-"
		}
	}
	return formatDurationI18n(time.Duration(resetAfterSeconds)*time.Second, lang)
}

func usageAccountLabel(lang Language) string {
	switch lang {
	case LangChinese:
		return "账号："
	case LangTraditionalChinese:
		return "帳號："
	case LangJapanese:
		return "アカウント: "
	case LangSpanish:
		return "Cuenta: "
	default:
		return "Account: "
	}
}

func usageWindowLabel(lang Language, seconds int) string {
	switch seconds {
	case 18000:
		switch lang {
		case LangChinese:
			return "5小时限额"
		case LangTraditionalChinese:
			return "5小時限額"
		case LangJapanese:
			return "5時間枠"
		case LangSpanish:
			return "Límite 5h"
		default:
			return "5h limit"
		}
	case 604800:
		switch lang {
		case LangChinese:
			return "7日限额"
		case LangTraditionalChinese:
			return "7日限額"
		case LangJapanese:
			return "7日枠"
		case LangSpanish:
			return "Límite 7d"
		default:
			return "7d limit"
		}
	default:
		switch lang {
		case LangChinese, LangTraditionalChinese:
			return formatDurationI18n(time.Duration(seconds)*time.Second, lang) + "限额"
		case LangJapanese:
			return formatDurationI18n(time.Duration(seconds)*time.Second, lang) + "枠"
		case LangSpanish:
			return "Límite " + formatDurationI18n(time.Duration(seconds)*time.Second, lang)
		default:
			return formatDurationI18n(time.Duration(seconds)*time.Second, lang) + " limit"
		}
	}
}

func usageRemainingLabel(lang Language) string {
	switch lang {
	case LangChinese:
		return "剩余"
	case LangTraditionalChinese:
		return "剩餘"
	case LangJapanese:
		return "残り"
	case LangSpanish:
		return "restante"
	default:
		return "Remaining"
	}
}

func usageResetLabel(lang Language) string {
	switch lang {
	case LangChinese:
		return "重置"
	case LangTraditionalChinese:
		return "重置"
	case LangJapanese:
		return "リセット"
	case LangSpanish:
		return "Reinicio"
	default:
		return "Resets"
	}
}

func usageColon(lang Language) string {
	switch lang {
	case LangChinese, LangTraditionalChinese:
		return "："
	default:
		return ": "
	}
}

func usageCardTitle(lang Language) string {
	switch lang {
	case LangChinese:
		return "Usage"
	case LangTraditionalChinese:
		return "Usage"
	case LangJapanese:
		return "Usage"
	case LangSpanish:
		return "Usage"
	default:
		return "Usage"
	}
}

func usageUnavailableText(lang Language) string {
	switch lang {
	case LangChinese:
		return "暂无 usage 信息。"
	case LangTraditionalChinese:
		return "暫無 usage 資訊。"
	case LangJapanese:
		return "usage 情報はありません。"
	case LangSpanish:
		return "No hay datos de usage."
	default:
		return "Usage unavailable."
	}
}

func splitCardTitleBody(content string) (string, string) {
	content = strings.TrimSpace(content)
	parts := strings.SplitN(content, "\n\n", 2)
	title := strings.TrimSpace(parts[0])
	if len(parts) == 1 {
		return title, ""
	}
	return title, strings.TrimSpace(parts[1])
}

func (e *Engine) cardBackButton() CardButton {
	return DefaultBtn(e.i18n.T(MsgCardBack), "nav:/help")
}

func (e *Engine) modelCardBackButton() CardButton {
	return DefaultBtn(e.i18n.T(MsgCardBack), "nav:/model")
}

func (e *Engine) cardPrevButton(action string) CardButton {
	return DefaultBtn(e.i18n.T(MsgCardPrev), action)
}

func (e *Engine) cardNextButton(action string) CardButton {
	return DefaultBtn(e.i18n.T(MsgCardNext), action)
}

// simpleCard builds a card with a title, markdown body and a single Back button.
// Used to reduce repetition across render functions that share this pattern.
func (e *Engine) simpleCard(title, color, content string) *Card {
	return NewCard().Title(title, color).Markdown(content).Buttons(e.cardBackButton()).Build()
}

// renderListCardSafe wraps renderListCard and returns an error card on failure.
func (e *Engine) renderListCardSafe(sessionKey string, page int) *Card {
	card, err := e.renderListCard(sessionKey, page)
	if err != nil {
		agent, _ := e.sessionContextForKey(sessionKey)
		return e.simpleCard(e.i18n.Tf(MsgCardTitleSessions, agent.Name(), 0), "red", err.Error())
	}
	return card
}

// renderDirCardSafe wraps renderDirCard and returns an error card on failure.
func (e *Engine) renderDirCardSafe(sessionKey string, page int) *Card {
	card, err := e.renderDirCard(sessionKey, page)
	if err != nil {
		return e.simpleCard(e.i18n.T(MsgDirCardTitle), "red", err.Error())
	}
	return card
}

func (e *Engine) renderStatusCard(sessionKey string, userID string) *Card {
	return e.renderStatusCardForActor(sessionKey, userID, userID)
}

// Display identity may come from a legacy session key; recovery actions must
// use the authenticated clicker independently of those read-only fields.
func (e *Engine) renderStatusCardForActor(sessionKey, displayUserID, actorID string) *Card {
	agent, sessions := e.sessionContextForKey(sessionKey)
	// Cron jobs and task records are stored under the platform chat key, not
	// the lane bucket; only Session/AgentSession lookups use the lane key.
	chatKey := BaseKeyForLaneKey(sessionKey)
	if !e.activeSessionOwned(sessions, sessionKey) {
		return e.simpleCard(e.i18n.T(MsgCardTitleCurrentSession), "red", e.i18n.T(MsgSessionOwnershipUnknown))
	}
	platforms := e.platformSnapshot()
	platNames := make([]string, len(platforms))
	var degraded []string
	for i, pl := range platforms {
		name := pl.Name()
		// Issue #1618: surface per-platform degraded state (e.g. Lark
		// bot open_id unresolved) inline in the platform list and as
		// a separate warnings block below.
		if ph, ok := pl.(PlatformHealth); ok {
			info := ph.PlatformHealth()
			if info.Degraded {
				name = fmt.Sprintf("%s ⚠️", name)
				degraded = append(degraded, fmt.Sprintf("• %s: %s", info.Name, info.DegradedReason))
			}
		}
		platNames[i] = name
	}
	platformStr := strings.Join(platNames, ", ")
	if len(platNames) == 0 {
		platformStr = "-"
	}

	workDirStr := ""
	if wd, ok := agent.(interface{ GetWorkDir() string }); ok {
		workDirStr = strings.TrimSpace(wd.GetWorkDir())
	}
	if workDirStr == "" {
		workDirStr, _ = os.Getwd()
	}

	uptimeStr := formatDurationI18n(time.Since(e.startedAt), e.i18n.CurrentLang())

	cur := e.i18n.CurrentLang()
	langStr := fmt.Sprintf("%s (%s)", string(cur), langDisplayName(cur))

	var modeStr string
	if ms, ok := agent.(ModeSwitcher); ok {
		mode := ms.GetMode()
		if mode != "" {
			modeStr = e.i18n.Tf(MsgStatusMode, mode)
		}
	}
	thinkingStr := e.i18n.T(MsgDisabledShort)
	if e.display.ThinkingMessages {
		thinkingStr = e.i18n.T(MsgEnabledShort)
	}
	toolStr := e.i18n.T(MsgDisabledShort)
	if e.display.ToolMessages {
		toolStr = e.i18n.T(MsgEnabledShort)
	}
	modeStr += e.i18n.Tf(MsgStatusThinkingMessages, thinkingStr)
	modeStr += e.i18n.Tf(MsgStatusToolMessages, toolStr)

	s := sessions.GetOrCreateActive(sessionKey)
	sessionDisplayName := sessions.GetSessionName(s.GetAgentSessionID())
	if sessionDisplayName == "" {
		sessionDisplayName = s.GetName()
	}
	sessionStr := e.i18n.Tf(MsgStatusSession, sessionDisplayName, len(s.History))

	var cronStr string
	if e.cronScheduler != nil {
		if jobs := e.cronScheduler.Store().ListBySessionKey(chatKey); len(jobs) > 0 {
			enabledCount := 0
			for _, j := range jobs {
				if j.Enabled {
					enabledCount++
				}
			}
			cronStr = e.i18n.Tf(MsgStatusCron, len(jobs), enabledCount)
		}
	}

	sessionKeyStr := e.i18n.Tf(MsgStatusSessionKey, chatKey)

	agentSIDStr := ""
	if agentSID := s.GetAgentSessionID(); agentSID != "" {
		agentSIDStr = e.i18n.Tf(MsgStatusAgentSID, agentSID)
	}

	userIDStr := ""
	if displayUserID != "" {
		userIDStr = e.i18n.Tf(MsgStatusUserID, displayUserID)
	}

	statusText := e.i18n.Tf(MsgStatusTitle,
		e.name,
		agent.Name(),
		workDirStr,
		platformStr,
		uptimeStr,
		langStr,
		modeStr,
		sessionStr,
		cronStr,
		sessionKeyStr,
		agentSIDStr,
		userIDStr,
	)
	title, body := splitCardTitleBody(statusText)
	if runtimeLine := e.turnRuntimeStatus(sessionKey, s); runtimeLine != "" {
		body += "\n\n" + runtimeLine
	}
	if taskLine := e.latestTaskStatusLine(chatKey, actorID); taskLine != "" {
		body += "\n\n" + taskLine
	}

	if len(degraded) > 0 {
		// Issue #1618: surface per-platform degraded reasons so operators
		// see them in /status (previously hidden behind a silent fail-open).
		body += "\n\n**⚠️ Degraded**\n" + strings.Join(degraded, "\n")
	}

	return e.addRecoveryButtons(NewCard().
		Title(title, "green").
		Markdown(body), actorID).
		Buttons(e.cardBackButton()).
		Build()
}

// turnRuntimeStatus reports the lock holder without guessing that a live
// process is healthy. The session lock snapshot and interactive-state snapshot
// are taken separately to preserve the engine's lock order.
func (e *Engine) turnRuntimeStatus(sessionKey string, session *Session) string {
	if session == nil {
		return ""
	}
	_, since := session.busyLockSnapshot()
	if since.IsZero() {
		return ""
	}
	held := time.Since(since)
	if held < 0 {
		held = 0
	}
	process := "unknown"
	queued := 0
	var agentSession AgentSession
	e.interactiveMu.Lock()
	for key, state := range e.interactiveStates {
		if state == nil || (key != sessionKey && !strings.HasSuffix(key, ":"+sessionKey)) {
			continue
		}
		state.mu.Lock()
		if state.busySession == session {
			queued = len(state.pendingMessages)
			agentSession = state.agentSession
			process = "starting"
			state.mu.Unlock()
			break
		}
		state.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	if agentSession != nil {
		if agentSession.Alive() {
			process = "alive"
		} else {
			process = "exited"
		}
	}
	lang := e.i18n.CurrentLang()
	heldText := formatRuntimeLockAge(held, lang)
	processKey := map[string]MsgKey{
		"unknown":  MsgTurnProcessUnknown,
		"starting": MsgTurnProcessStarting,
		"alive":    MsgTurnProcessAlive,
		"exited":   MsgTurnProcessExited,
	}[process]
	return e.i18n.Tf(MsgTurnRuntimeStatus, heldText, e.i18n.T(processKey), queued)
}

func formatRuntimeLockAge(held time.Duration, lang Language) string {
	if held < time.Minute {
		return fmt.Sprintf("%ds", int(held/time.Second))
	}
	return formatDurationI18n(held, lang)
}

func cronTimeFormat(t, now time.Time) string {
	if t.Year() != now.Year() {
		return "2006-01-02 15:04"
	}
	return "01-02 15:04"
}

func (e *Engine) cmdHistory(p Platform, msg *Message, args []string) {
	if len(args) == 0 && supportsCards(p) {
		e.replyWithCard(p, msg.ReplyCtx, e.renderHistoryCard(e.messageLaneKey(msg)))
		return
	}
	if len(args) == 0 {
		args = []string{"10"}
	}

	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	laneKey := e.messageLaneKey(msg)
	if !e.activeSessionOwned(sessions, laneKey) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
		return
	}
	s := sessions.GetOrCreateActive(laneKey)
	n := 10
	if v, err := strconv.Atoi(args[0]); err == nil && v > 0 {
		n = v
	}

	entries := s.GetHistory(n)
	agentSID := s.GetAgentSessionID()
	if len(entries) == 0 && agentSID != "" {
		if hp, ok := agent.(HistoryProvider); ok {
			agentEntries, err := hp.GetSessionHistory(e.ctx, agentSID, n)
			if err != nil {
				slog.Warn("history: agent transcript read failed", "session_id", agentSID, "error", err)
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHistoryReadFailed))
				return
			}
			entries = agentEntries
		}
	}

	if len(entries) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHistoryEmpty))
		return
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("📜 History (last %d):\n\n", len(entries)))
	maxLen := e.historyEntryMaxLen()
	for _, h := range entries {
		icon := "👤"
		if h.Role == "assistant" {
			icon = "🤖"
		}
		content := truncateHistoryEntry(h.Content, maxLen)
		sb.WriteString(fmt.Sprintf("%s [%s]\n%s\n\n", icon, h.Timestamp.Format("15:04:05"), content))
	}
	e.reply(p, msg.ReplyCtx, sb.String())
}

func (e *Engine) historyEntryMaxLen() int {
	if e.display.HistoryMaxLen != nil {
		return *e.display.HistoryMaxLen
	}
	return defaultHistoryMaxLen
}

func truncateHistoryEntry(content string, maxLen int) string {
	if maxLen <= 0 || utf8.RuneCountInString(content) <= maxLen {
		return content
	}
	runes := []rune(content)
	return string(runes[:maxLen]) + "..."
}

func (e *Engine) cmdLang(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		cur := e.i18n.CurrentLang()
		name := langDisplayName(cur)
		text := e.i18n.Tf(MsgLangCurrent, name)
		buttons := [][]ButtonOption{
			{
				{Text: "English", Data: "cmd:/lang en"},
				{Text: "中文", Data: "cmd:/lang zh"},
				{Text: "繁體中文", Data: "cmd:/lang zh-TW"},
			},
			{
				{Text: "日本語", Data: "cmd:/lang ja"},
				{Text: "Español", Data: "cmd:/lang es"},
				{Text: "Auto", Data: "cmd:/lang auto"},
			},
		}
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderLangCard())
			return
		}
		if _, ok := p.(InlineButtonSender); ok {
			e.replyWithButtons(p, msg.ReplyCtx, text, buttons)
			return
		}
		var sb strings.Builder
		sb.WriteString(text)
		sb.WriteString("\n\n")
		sb.WriteString("- English: `/lang en`\n")
		sb.WriteString("- 中文: `/lang zh`\n")
		sb.WriteString("- 繁體中文: `/lang zh-TW`\n")
		sb.WriteString("- 日本語: `/lang ja`\n")
		sb.WriteString("- Español: `/lang es`\n")
		sb.WriteString("- Auto: `/lang auto`")
		e.reply(p, msg.ReplyCtx, sb.String())
		return
	}

	target := strings.ToLower(strings.TrimSpace(args[0]))
	var lang Language
	switch target {
	case "en", "english":
		lang = LangEnglish
	case "zh", "cn", "chinese", "中文":
		lang = LangChinese
	case "zh-tw", "zh_tw", "zhtw", "繁體", "繁体":
		lang = LangTraditionalChinese
	case "ja", "jp", "japanese", "日本語":
		lang = LangJapanese
	case "es", "spanish", "español":
		lang = LangSpanish
	case "auto":
		lang = LangAuto
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgLangInvalid))
		return
	}

	e.i18n.SetLang(lang)
	name := langDisplayName(lang)
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgLangChanged, name))
}

func langDisplayName(lang Language) string {
	switch lang {
	case LangEnglish:
		return "English"
	case LangChinese:
		return "中文"
	case LangTraditionalChinese:
		return "繁體中文"
	case LangJapanese:
		return "日本語"
	case LangSpanish:
		return "Español"
	default:
		return "Auto"
	}
}

func (e *Engine) cmdHelp(p Platform, msg *Message) {
	if !supportsCards(p) {
		text := e.i18n.T(MsgHelp)
		if e.backgroundCommandsAvailable() {
			text += "\n\n/bg [list|show <n>|history [page]|stop <n>|allow|deny <n>]\n  " + e.i18n.T(MsgBuiltinCmdBg) +
				"\n\n/fg [n]\n  " + e.i18n.T(MsgBuiltinCmdFg)
		}
		e.reply(p, msg.ReplyCtx, text)
		return
	}
	e.replyWithCard(p, msg.ReplyCtx, e.renderHelpGroupCardFor(defaultHelpGroup, e.disabledCmdsFor(msg.UserID)))
}

// cmdStart handles the `/start` slash command.
//
// On Telegram, `/start` is a protocol convention sent by the client when a
// user first opens a bot (or taps the Start button). Without a native
// handler, the message previously fell through to the default branch and
// got forwarded verbatim to the agent — and Claude Code's CLI interprets a
// leading "/" as a slash-command request, replying "Unknown command:
// /start. Did you mean /stats?" instead of greeting the user.
//
// Replying with a localized welcome that names the project keeps the
// behavior consistent with every other Telegram bot framework, and is a
// no-op improvement on platforms where /start has no special meaning.
func (e *Engine) cmdStart(p Platform, msg *Message) {
	name := e.name
	if name == "" {
		name = e.agent.Name()
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgWelcome), name))
}

const defaultHelpGroup = "session"

type helpCardItem struct {
	command string
	action  string
}

type helpCardGroup struct {
	key      string
	titleKey MsgKey
	items    []helpCardItem
}

func helpCardGroups() []helpCardGroup {
	return []helpCardGroup{
		{
			key:      "session",
			titleKey: MsgHelpSessionSection,
			items: []helpCardItem{
				{command: "/new", action: "act:/new"},
				{command: "/bg", action: "cmd:/bg"},
				{command: "/fg", action: "cmd:/fg"},
				{command: "/cancel", action: "cmd:/cancel"},
				{command: "/list", action: "nav:/list"},
				{command: "/current", action: "nav:/current"},
				{command: "/switch", action: "nav:/list"},
				{command: "/search", action: "cmd:/search"},
				{command: "/history", action: "nav:/history"},
				{command: "/delete", action: "cmd:/delete"},
				{command: "/name", action: "cmd:/name"},
			},
		},
		{
			key:      "agent",
			titleKey: MsgHelpAgentSection,
			items: []helpCardItem{
				{command: "/model", action: "nav:/model"},
				{command: "/reasoning", action: "nav:/reasoning"},
				{command: "/mode", action: "nav:/mode"},
				{command: "/lang", action: "nav:/lang"},
				{command: "/provider", action: "nav:/provider"},
				{command: "/memory", action: "cmd:/memory"},
				{command: "/allow", action: "cmd:/allow"},
				{command: "/quiet", action: "cmd:/quiet"},
				{command: "/tts", action: "cmd:/tts"},
			},
		},
		{
			key:      "tools",
			titleKey: MsgHelpToolsSection,
			items: []helpCardItem{
				{command: "/shell", action: "cmd:/shell"},
				{command: "/show", action: "cmd:/show"},
				{command: "/cron", action: "nav:/cron"},
				{command: "/timer", action: "nav:/timer"},
				{command: "/heartbeat", action: "nav:/heartbeat"},
				{command: "/commands", action: "nav:/commands"},
				{command: "/alias", action: "nav:/alias"},
				{command: "/skills", action: "nav:/skills"},
				{command: "/compress", action: "cmd:/compress"},
				{command: "/goal", action: "cmd:/goal"},
				{command: "/retry", action: "cmd:/retry"},
				{command: "/stop", action: "act:/stop"},
				{command: "/ps", action: "cmd:/ps"},
			},
		},
		{
			key:      "system",
			titleKey: MsgHelpSystemSection,
			items: []helpCardItem{
				{command: "/status", action: "nav:/status"},
				{command: "/doctor", action: "nav:/doctor"},
				{command: "/usage", action: "cmd:/usage"},
				{command: "/config", action: "nav:/config"},
				{command: "/bind", action: "cmd:/bind"},
				{command: "/workspace", action: "cmd:/workspace"},
				{command: "/dir", action: "nav:/dir"},
				{command: "/version", action: "nav:/version"},
				{command: "/upgrade", action: "nav:/upgrade"},
				{command: "/restart", action: "cmd:/restart"},
			},
		},
	}
}

// splitHelpTabRows splits tab buttons into rows. Card-based platforms
// get 2 buttons per row for better layout; others get all in one row.
func splitHelpTabRows(useMultiRow bool, tabs []CardButton) [][]CardButton {
	if useMultiRow {
		rows := make([][]CardButton, 0, (len(tabs)+1)/2)
		for i := 0; i < len(tabs); i += 2 {
			end := i + 2
			if end > len(tabs) {
				end = len(tabs)
			}
			rows = append(rows, tabs[i:end])
		}
		return rows
	}
	return [][]CardButton{tabs}
}

// renderHelpGroupCardFor renders the help card without the commands in
// disabled, so it offers no button that would only be refused.
func (e *Engine) renderHelpGroupCardFor(groupKey string, disabled map[string]bool) *Card {
	sectionTitle := func(key MsgKey) string {
		section := e.i18n.T(key)
		if idx := strings.IndexByte(section, '\n'); idx >= 0 {
			return section[:idx]
		}
		return section
	}
	tabLabel := func(key MsgKey) string {
		return strings.Trim(sectionTitle(key), "* ")
	}
	commandText := func(command string) string {
		return "**" + command + "**  " + e.i18n.T(MsgKey(strings.TrimPrefix(command, "/")))
	}

	groups := helpCardGroups()
	current := groups[0]
	normalizedGroup := strings.ToLower(strings.TrimSpace(groupKey))
	for _, group := range groups {
		if group.key == normalizedGroup {
			current = group
			break
		}
	}

	cb := NewCard().Title(e.i18n.T(MsgHelpTitle), "blue")
	var tabs []CardButton
	for _, group := range groups {
		btnType := "default"
		if group.key == current.key {
			btnType = "primary"
		}
		tabs = append(tabs, Btn(tabLabel(group.titleKey), btnType, "nav:/help "+group.key))
	}
	for _, row := range splitHelpTabRows(true, tabs) {
		cb.ButtonsEqual(row...)
	}
	for _, item := range current.items {
		if disabled[cardActionCommandID(item.command)] {
			continue
		}
		if (item.command == "/bg" || item.command == "/fg") && !e.backgroundCommandsAvailable() {
			continue
		}
		cb.ListItem(commandText(item.command), "▶", item.action)
	}
	cb.Note(e.i18n.T(MsgHelpTip))
	return cb.Build()
}

// GetAllCommands returns all available commands for bot menu registration.
// It includes built-in commands (with localized descriptions) and custom commands.
func (e *Engine) GetAllCommands() []BotCommandInfo {
	var commands []BotCommandInfo

	e.userRolesMu.RLock()
	disabledCmds := e.disabledCmds
	e.userRolesMu.RUnlock()

	// Collect built-in commands. Advertise the canonical first name rather than
	// an alias so a custom/agent command that shadows the alias (e.g. "bg") can
	// still be listed alongside the builtin ("background").
	seenCmds := make(map[string]bool)
	for _, c := range builtinCommands {
		if len(c.names) == 0 {
			continue
		}
		canonicalName := c.names[0]
		if seenCmds[canonicalName] {
			continue
		}
		seenCmds[canonicalName] = true

		// Skip disabled commands
		if disabledCmds[c.id] {
			continue
		}
		// Do not advertise /bg and /fg when the feature is off; their names
		// are then free for the agent.
		if (c.id == "bg" || c.id == "fg") && !e.backgroundCommandsAvailable() {
			continue
		}

		commands = append(commands, BotCommandInfo{
			Command:     canonicalName,
			Description: e.i18n.T(MsgKey(c.id)),
		})
	}

	// Collect custom commands from CommandRegistry
	for _, c := range e.commands.ListAll() {
		if seenCmds[strings.ToLower(c.Name)] {
			continue
		}
		seenCmds[strings.ToLower(c.Name)] = true

		desc := c.Description
		if desc == "" {
			desc = "Custom command"
		}

		commands = append(commands, BotCommandInfo{
			Command:     c.Name,
			Description: desc,
		})
	}

	// Platform-wide menus have no workspace context. In multi-workspace
	// mode users discover skills through /skills in their bound channel.
	var menuSkills []*Skill
	if !e.multiWorkspace {
		menuSkills = e.skillsForAgent(e.agent).ListAll()
	}
	for _, s := range menuSkills {
		lowerName := strings.ToLower(s.Name)
		if seenCmds[lowerName] {
			continue
		}
		if disabledCmds[lowerName] {
			continue
		}
		seenCmds[lowerName] = true

		desc := s.Description
		if desc == "" {
			desc = "Skill"
		}

		commands = append(commands, BotCommandInfo{
			Command:     s.Name,
			Description: desc,
			IsSkill:     true,
		})
	}

	return commands
}

func (e *Engine) menuCommandsForPlatform(platformName string) ([]BotCommandInfo, bool) {
	commands := e.GetAllCommands()
	if !strings.EqualFold(platformName, "telegram") {
		return commands, false
	}
	return telegramMenuCommandsAllOrNone(commands)
}

func telegramMenuCommandsAllOrNone(commands []BotCommandInfo) ([]BotCommandInfo, bool) {
	var nonSkill []BotCommandInfo
	var skill []BotCommandInfo
	for _, command := range commands {
		if command.IsSkill {
			skill = append(skill, command)
			continue
		}
		nonSkill = append(nonSkill, command)
	}

	if len(telegramMenuEntryNames(append(append([]BotCommandInfo{}, nonSkill...), skill...))) <= telegramBotCommandLimit {
		return commands, false
	}
	return nonSkill, len(skill) > 0
}

func telegramMenuEntryNames(commands []BotCommandInfo) []string {
	var names []string
	seen := make(map[string]bool)
	for _, command := range commands {
		name := sanitizeTelegramMenuCommand(command.Command)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

func sanitizeTelegramMenuCommand(cmd string) string {
	cmd = strings.ToLower(cmd)
	var b strings.Builder
	for _, c := range cmd {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	result := b.String()
	for strings.Contains(result, "__") {
		result = strings.ReplaceAll(result, "__", "_")
	}
	result = strings.Trim(result, "_")
	if len(result) == 0 || result[0] < 'a' || result[0] > 'z' {
		return ""
	}
	if len(result) > 32 {
		result = result[:32]
	}
	return result
}

// modelPickerSelection maps a saved variant to its displayed family.
func modelPickerSelection(current string, models []ModelOption) string {
	for _, model := range models {
		if model.CurrentVariantID != "" && model.CurrentVariantID == current {
			return model.Name
		}
	}
	return current
}

func (e *Engine) cmdModel(p Platform, msg *Message, args []string) {
	agent, sessions, interactiveKey, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	switcher, ok := agent.(ModelSwitcher)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgModelNotSupported))
		return
	}

	// "/model all" lists every model the agent reports, across providers;
	// plain "/model" and "/model list" stay scoped to the active provider.
	showAll := len(args) == 1 && strings.EqualFold(strings.TrimSpace(args[0]), "all")
	listOnly := len(args) == 1 && strings.EqualFold(args[0], "list")
	if len(args) == 0 || showAll || listOnly {
		if listOnly || showAll || !supportsCards(p) {
			fetchCtx, cancel := context.WithTimeout(e.ctx, modelListTimeoutFor(agent, 10*time.Second))
			defer cancel()
			models := switcher.AvailableModels(fetchCtx)
			active, known := currentProviderModelOptions(switcher, models)
			switchCommand := "/model all switch"
			switchable, other := modelNameSet(active), map[string]bool{}
			if showAll {
				if known {
					for _, m := range models {
						if !switchable[m.Name] {
							other[m.Name] = true
						}
					}
				} else {
					// Which provider each model belongs to is unknown, so
					// /model all lists them without switch buttons.
					switchable = map[string]bool{}
				}
			} else {
				models = active
				switchCommand = "/model switch"
			}
			currentModel := e.effectiveSessionModel(agent, sessions, msg.SessionKey)
			current := modelPickerSelection(currentModel, models)
			text, buttons := e.renderModelListText(agent, current, models, switchCommand, switchable, other)
			if listOnly {
				e.reply(p, msg.ReplyCtx, text)
				return
			}
			e.replyWithButtons(p, msg.ReplyCtx, text, buttons)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderModelCard(e.messageLaneKey(msg)))
		return
	}

	allModels := false
	if len(args) >= 2 && strings.EqualFold(strings.TrimSpace(args[0]), "all") {
		allModels = true
		args = args[1:]
	}
	targetInput, ok := parseModelSwitchArgs(args)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgModelUsage))
		return
	}

	target := strings.TrimSpace(targetInput)
	if allModels || modelSwitchNeedsLookup(target) {
		fetchCtx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		models := switcher.AvailableModels(fetchCtx)
		active, known := currentProviderModelOptions(switcher, models)
		if !allModels {
			models = active
		}
		if modelSwitchNeedsLookup(target) {
			target = resolveModelSwitchTarget(target, models)
		}
		// /model all only switches to models known to belong to the active
		// provider. Anything else, including a qualified ID such as
		// "deepseek/deepseek-v4-pro" or any model when the provider filter
		// fell back to the full list, would be stored on the active provider
		// and sent to its endpoint with its credentials.
		if allModels && !known {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelProviderUnknown, target))
			return
		}
		if allModels && !modelOptionsContain(active, target) {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelOtherProvider, target))
			return
		}
	}

	if e.sessionModelScope() {
		e.switchCurrentSessionModel(p, msg, agent, sessions, interactiveKey, target)
		return
	}

	target, err = e.switchModelOnAgent(agent, target, e.isPrimaryAgent(agent))
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelChangeFailed, err))
		return
	}
	e.persistWorkspaceModelOverride(interactiveKey, e.messageLaneKey(msg), agent, target)
	deferred := e.deferRestartIfTurnInFlight(interactiveKey)
	if !deferred {
		e.cleanupInteractiveState(interactiveKey)
	}

	// Keep the existing agent session ID so the next StartSession uses
	// --resume <id> --model <new>, which lets the CLI agent restore context
	// natively without replaying history (no extra token cost).
	sessions.Save()

	if deferred {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelChangeQueued, target))
		return
	}
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelChanged, target))
}

// modelNameSet returns the names of models.
func modelNameSet(models []ModelOption) map[string]bool {
	set := make(map[string]bool, len(models))
	for _, m := range models {
		set[m.Name] = true
	}
	return set
}

func modelOptionsContain(models []ModelOption, name string) bool {
	for _, m := range models {
		if m.Name == name {
			return true
		}
	}
	return false
}

// renderModelListText renders the plain-text /model list with one button per
// switchable model. switchCommand is the command the buttons run, e.g.
// "/model switch", so the button numbers match the list they were rendered
// from. Models not in switchable are listed without a button; models in
// other (other providers' models in /model all) are also marked as such.
func (e *Engine) renderModelListText(agent Agent, current string, models []ModelOption, switchCommand string, switchable, other map[string]bool) (string, [][]ButtonOption) {
	var sb strings.Builder
	if current == "" {
		sb.WriteString(e.i18n.T(MsgModelDefault))
	} else {
		sb.WriteString(e.i18n.Tf(MsgModelCurrent, current))
		sb.WriteString("\n")
	}
	if e.sessionModelScope() {
		sb.WriteString(e.i18n.Tf(MsgModelSessionDefault, e.runtimeModel(agent)))
		sb.WriteString("\n")
	}
	sb.WriteString("\n")
	sb.WriteString(e.i18n.T(MsgModelListTitle))
	var buttons [][]ButtonOption
	var row []ButtonOption
	hasOther := false
	for i, m := range models {
		marker := "  "
		if m.Name == current {
			marker = "> "
		}
		var line string
		if m.Alias != "" {
			line = fmt.Sprintf("%s%d. %s - %s\n", marker, i+1, m.Alias, m.Name)
		} else {
			desc := m.Desc
			if desc != "" {
				desc = " — " + desc
			}
			line = fmt.Sprintf("%s%d. %s%s\n", marker, i+1, m.Name, desc)
		}
		if other[m.Name] {
			line = strings.TrimSuffix(line, "\n") + e.i18n.T(MsgModelOtherProviderMark) + "\n"
			hasOther = true
		}
		sb.WriteString(line)
		if !switchable[m.Name] {
			continue
		}

		label := m.Name
		if m.Alias != "" {
			label = m.Alias
		}
		if m.Name == current {
			label = "▶ " + label
		}
		row = append(row, ButtonOption{Text: label, Data: fmt.Sprintf("cmd:%s %d", switchCommand, i+1)})
		if len(row) >= 3 {
			buttons = append(buttons, row)
			row = nil
		}
	}
	if len(row) > 0 {
		buttons = append(buttons, row)
	}
	sb.WriteString("\n")
	if hasOther {
		sb.WriteString(e.i18n.T(MsgModelOtherProviderHint))
		sb.WriteString("\n")
	}
	sb.WriteString(e.i18n.T(MsgModelUsage))
	return sb.String(), buttons
}

// switchCurrentSessionModel implements /model switch under
// model_scope = "session": the model is pinned to the active session only and
// the agent default (used by other and new sessions) is left untouched. The
// agent session ID is kept, so the next turn resumes the same conversation
// with the new model.
func (e *Engine) switchCurrentSessionModel(p Platform, msg *Message, agent Agent, sessions *SessionManager, interactiveKey, target string) {
	if err := e.pinSessionModel(agent, sessions, msg.SessionKey, target); err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelChangeFailed, err))
		return
	}
	deferred := e.deferRestartIfTurnInFlight(interactiveKey)
	if !deferred {
		e.cleanupInteractiveState(interactiveKey)
	}
	if deferred {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelSessionChangeQueued, target))
		return
	}
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelSessionChanged, target))
}

// errNoActiveSessionForKey is returned by switchSessionModelForKey when the
// session key has no active cc-connect session to pin a model on.
var errNoActiveSessionForKey = errors.New("no active session for this session key")

// switchSessionModelForKey pins target on the active session of sessionKey
// under model_scope = "session" and restarts that session's live agent
// process, deferring the restart while a turn is running. It is the
// management API counterpart of /model switch in the chat. It returns the
// pinned model and whether the restart was deferred.
func (e *Engine) switchSessionModelForKey(ctx context.Context, sessionKey, target string) (string, bool, error) {
	agent, sessions := e.sessionContextForKey(sessionKey)
	switcher, ok := agent.(ModelSwitcher)
	if !ok {
		return "", false, errors.New(e.i18n.T(MsgModelNotSupported))
	}
	if _, ok := agent.(SessionModelStarter); !ok {
		return "", false, errors.New(e.i18n.T(MsgModelSessionScopeUnsupported))
	}
	session := sessions.FindByID(sessions.ActiveSessionID(sessionKey))
	if session == nil {
		return "", false, errNoActiveSessionForKey
	}
	target = strings.TrimSpace(target)
	if modelSwitchNeedsLookup(target) {
		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		target = resolveModelSwitchTarget(target, switcher.AvailableModels(fetchCtx))
		cancel()
	}
	if target == "" {
		return "", false, errors.New(e.i18n.T(MsgModelUsage))
	}
	// Pin the session found above rather than via GetOrCreateActive, so a
	// session deleted meanwhile is not silently recreated.
	session.SetModel(target)
	sessions.Save()
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	deferred := e.deferRestartIfTurnInFlight(interactiveKey)
	if !deferred {
		e.cleanupInteractiveState(interactiveKey)
	}
	return target, deferred, nil
}

// pinSessionModel stores target as the model of the active session for
// sessionKey (model_scope = "session"). The caller must restart the live
// agent session so the change takes effect.
func (e *Engine) pinSessionModel(agent Agent, sessions *SessionManager, sessionKey, target string) error {
	if _, ok := agent.(SessionModelStarter); !ok {
		return errors.New(e.i18n.T(MsgModelSessionScopeUnsupported))
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New(e.i18n.T(MsgModelUsage))
	}
	session := sessions.GetOrCreateActive(sessionKey)
	session.SetModel(target)
	sessions.Save()
	return nil
}

// effectiveSessionModel returns the model the active session for sessionKey
// uses: under model_scope = "session" its pinned model if any, otherwise the
// agent's current model (always the case under the default global scope).
func (e *Engine) effectiveSessionModel(agent Agent, sessions *SessionManager, sessionKey string) string {
	if e.sessionModelScope() && sessions != nil {
		if session := sessions.FindByID(sessions.ActiveSessionID(sessionKey)); session != nil {
			if model := strings.TrimSpace(session.GetModel()); model != "" {
				return model
			}
		}
	}
	return e.runtimeModel(agent)
}

// runtimeModel returns agent's current default model, read under the same
// lock that runtime model switches hold.
func (e *Engine) runtimeModel(agent Agent) string {
	model, _, _ := e.runtimeConfigSnapshot(agent)
	return model
}

// deferRestartIfTurnInFlight reports whether a turn is running on the live
// agent session for interactiveKey and, if so, marks the state so that
// drainPendingMessages restarts the session once the turn (and any queued
// messages) finish. Closing the session mid-turn would drop the reply.
// The busy check and the flag are both made under state.mu, which
// drainPendingMessages also holds when it releases the session lock, so a
// flag set here is always seen by the drain loop.
func (e *Engine) deferRestartIfTurnInFlight(interactiveKey string) bool {
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stopped || state.agentSession == nil || !state.agentSession.Alive() ||
		state.busySession == nil || !state.busySession.Busy() {
		return false
	}
	state.restartAfterTurn = true
	return true
}

// resolveModelAlias resolves a user-supplied string to a model name.
// It first checks for an exact alias match, then falls back to the original value
// (which may be a direct model name).
func resolveModelAlias(models []ModelOption, input string) string {
	for _, m := range models {
		if m.Alias != "" && strings.EqualFold(m.Alias, input) {
			return m.Name
		}
	}
	return input
}

func resolveModelSwitchTarget(input string, models []ModelOption) string {
	input = strings.TrimSpace(input)
	if idx, err := strconv.Atoi(input); err == nil && idx >= 1 && idx <= len(models) {
		return models[idx-1].Name
	}
	if resolved := resolveModelAlias(models, input); resolved != input {
		return resolved
	}
	for _, m := range models {
		if strings.EqualFold(m.Name, input) {
			return m.Name
		}
	}
	return input
}

// modelOptionsForCurrentProvider narrows the /model list to the active
// cc-connect provider. Without an active provider the agent's list is returned
// unchanged, so agents that deliberately list models across providers (e.g. pi)
// keep their full catalog.
func modelOptionsForCurrentProvider(switcher ModelSwitcher, models []ModelOption) []ModelOption {
	scoped, _ := currentProviderModelOptions(switcher, models)
	return scoped
}

// currentProviderModelOptions is modelOptionsForCurrentProvider plus whether
// the result is known to belong to the active provider. It is false only when
// there is an active provider but neither its own catalog nor a
// "<provider>/" prefix matched, so the result is the unfiltered fallback and
// says nothing about which provider a model belongs to. With no active
// provider there is nothing to cross, so the result counts as known.
func currentProviderModelOptions(switcher ModelSwitcher, models []ModelOption) ([]ModelOption, bool) {
	providerSwitcher, ok := switcher.(ProviderSwitcher)
	if !ok {
		return models, true
	}
	active := providerSwitcher.GetActiveProvider()
	if active == nil {
		return models, true
	}
	if len(active.Models) > 0 {
		return active.Models, true
	}
	if len(models) == 0 {
		return models, false
	}
	if filtered := filterModelOptionsByProvider(models, active.Name); len(filtered) > 0 {
		return filtered, true
	}
	return models, false
}

func filterModelOptionsByProvider(models []ModelOption, provider string) []ModelOption {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil
	}
	prefix := provider + "/"
	filtered := make([]ModelOption, 0, len(models))
	for _, m := range models {
		if strings.HasPrefix(m.Name, prefix) {
			filtered = append(filtered, m)
		}
	}
	return filtered
}

func modelSwitchNeedsLookup(input string) bool {
	input = strings.TrimSpace(input)
	if input == "" {
		return false
	}
	if _, err := strconv.Atoi(input); err == nil {
		return true
	}
	return !strings.Contains(input, "/")
}

func parseModelSwitchArgs(args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	if len(args) == 1 {
		if strings.EqualFold(strings.TrimSpace(args[0]), "switch") {
			return "", false
		}
		return args[0], true
	}
	if strings.EqualFold(strings.TrimSpace(args[0]), "switch") && len(args) >= 2 {
		return strings.TrimSpace(args[1]), true
	}
	return "", false
}

// switchModel applies a runtime model selection to the global engine agent and
// persists the change so reloads keep the selected default.
func (e *Engine) switchModel(target string) (string, error) {
	return e.switchModelOnAgent(e.agent, target, true)
}

// ErrInvalidModelUpdate indicates a runtime /model API call supplied an invalid
// or unsupported model or reasoning effort.
var ErrInvalidModelUpdate = errors.New("invalid model update")

func agentRuntimeModel(agent Agent) string {
	if ms, ok := agent.(ModelSwitcher); ok {
		return ms.GetModel()
	}
	return ""
}

func agentRuntimeEffort(agent Agent) string {
	if rs, ok := agent.(ReasoningEffortSwitcher); ok {
		return rs.GetReasoningEffort()
	}
	return ""
}

func (e *Engine) isPrimaryAgent(agent Agent) bool {
	return agent != nil && e.agent != nil && agent == e.agent
}

func (e *Engine) runtimeConfigSnapshotLocked(agent Agent) (string, string, uint64) {
	var gen uint64
	if e.isPrimaryAgent(agent) {
		gen = e.runtimeConfigGen.Load()
	}
	return agentRuntimeModel(agent), agentRuntimeEffort(agent), gen
}

// runtimeConfigSnapshot atomically captures (model, effort, gen) for agent.
// For e.agent it holds e.modelMu; workspace-override agents do not share e.modelMu.
func (e *Engine) runtimeConfigSnapshot(agent Agent) (string, string, uint64) {
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	return e.runtimeConfigSnapshotLocked(agent)
}

func (e *Engine) workspaceAgentSeedSnapshot() (string, []ProviderConfig, string) {
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	var model string
	if ma, ok := e.agent.(interface{ GetModel() string }); ok {
		model = ma.GetModel()
	}
	var providers []ProviderConfig
	var activeProvider string
	if ps, ok := e.agent.(ProviderSwitcher); ok {
		providers = append([]ProviderConfig(nil), ps.ListProviders()...)
		if active := ps.GetActiveProvider(); active != nil {
			activeProvider = active.Name
		}
	}
	return model, providers, activeProvider
}

// markBusySessionsRestartAfterTurnLocked flags every live busy session on
// e.agent to restart once its current turn drains. Caller must hold e.modelMu.
func (e *Engine) markBusySessionsRestartAfterTurnLocked() {
	e.interactiveMu.Lock()
	for _, state := range e.interactiveStates {
		if state == nil {
			continue
		}
		state.mu.Lock()
		if (state.agent == nil || state.agent == e.agent) &&
			!state.stopped && state.agentSession != nil && state.agentSession.Alive() &&
			state.busySession != nil && state.busySession.Busy() {
			state.restartAfterTurn = true
		}
		state.mu.Unlock()
	}
	e.interactiveMu.Unlock()
}

// SetRuntimeModelAndEffort updates the engine's active model and/or reasoning
// effort, persists the selection, and arranges for warm or busy sessions to
// apply the change on their next turn without interrupting any turn in flight.
func (e *Engine) SetRuntimeModelAndEffort(model *string, effort *string) (string, string, error) {
	if model == nil && effort == nil {
		return "", "", fmt.Errorf("%w: model or effort is required", ErrInvalidModelUpdate)
	}

	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	if model != nil {
		if strings.TrimSpace(*model) == "" {
			return "", "", fmt.Errorf("%w: model cannot be empty", ErrInvalidModelUpdate)
		}
		if _, ok := e.agent.(ModelSwitcher); !ok {
			return "", "", fmt.Errorf("%w: agent does not support model switching", ErrInvalidModelUpdate)
		}
	}

	prevModel := agentRuntimeModel(e.agent)
	prevEffort := agentRuntimeEffort(e.agent)
	var prevProvider string
	if ps, ok := e.agent.(ProviderSwitcher); ok {
		if active := ps.GetActiveProvider(); active != nil {
			prevProvider = active.Name
		}
	}

	modelChanged := false
	if model != nil {
		targetModel := strings.TrimSpace(*model)
		if targetModel != prevModel {
			if _, err := e.switchModelOnAgentLocked(e.agent, targetModel, true); err != nil {
				return "", "", err
			}
			modelChanged = true
		}
	}

	rollbackModel := func() {
		if !modelChanged {
			return
		}
		restoreEffort := func() {
			// Restoring model first is required because agents such as antigravity/pi
			// may clear effort inside SetModel when targeting a non-effort model.
			if rs, ok := e.agent.(ReasoningEffortSwitcher); ok {
				rs.SetReasoningEffort(prevEffort)
			}
		}
		if ps, ok := e.agent.(ProviderSwitcher); ok && prevProvider != "" {
			providers := ps.ListProviders()
			if updated, found := SetProviderModel(providers, prevProvider, prevModel); found {
				if e.providerModelSaveFunc != nil {
					if err := e.providerModelSaveFunc(prevProvider, prevModel); err != nil {
						slog.Warn("rollback provider model save failed", "provider", prevProvider, "err", err)
					}
				}
				ps.SetProviders(updated)
				if ms, ok := e.agent.(ModelSwitcher); ok {
					ms.SetModel(prevModel)
				}
				ps.SetActiveProvider(prevProvider)
				restoreEffort()
				return
			}
		}
		if e.modelSaveFunc != nil {
			if err := e.modelSaveFunc(prevModel); err != nil {
				slog.Warn("rollback model save failed", "model", prevModel, "err", err)
			}
		}
		if ms, ok := e.agent.(ModelSwitcher); ok {
			ms.SetModel(prevModel)
		}
		restoreEffort()
	}

	if effort != nil {
		rawEffort := strings.TrimSpace(*effort)
		rs, ok := e.agent.(ReasoningEffortSwitcher)
		if !ok {
			if rawEffort != "" {
				rollbackModel()
				return "", "", fmt.Errorf("%w: agent does not support reasoning effort switching", ErrInvalidModelUpdate)
			}
		} else {
			targetEffort := ""
			if rawEffort != "" {
				efforts := rs.AvailableReasoningEfforts()
				target := strings.ToLower(rawEffort)
				if idx, err := strconv.Atoi(target); err == nil && idx >= 1 && idx <= len(efforts) {
					target = efforts[idx-1]
				}
				valid := false
				for _, avail := range efforts {
					if avail == target {
						valid = true
						break
					}
				}
				if !valid {
					rollbackModel()
					return "", "", fmt.Errorf("%w: invalid reasoning effort %q", ErrInvalidModelUpdate, *effort)
				}
				targetEffort = target
			}
			rs.SetReasoningEffort(targetEffort)
		}
	}

	e.runtimeConfigGen.Add(1)
	e.markBusySessionsRestartAfterTurnLocked()

	return agentRuntimeModel(e.agent), agentRuntimeEffort(e.agent), nil
}

// switchModelOnAgent applies a runtime model selection to the provided agent.
// When persistConfig is true, config-backed model/provider changes are saved so
// reloads keep the new default. Workspace-scoped runtime switches pass false.
func (e *Engine) switchModelOnAgent(agent Agent, target string, persistConfig bool) (string, error) {
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	resolved, err := e.switchModelOnAgentLocked(agent, target, persistConfig)
	if err != nil {
		return "", err
	}
	if e.isPrimaryAgent(agent) {
		e.runtimeConfigGen.Add(1)
		e.markBusySessionsRestartAfterTurnLocked()
	}
	return resolved, nil
}

func (e *Engine) switchModelOnAgentLocked(agent Agent, target string, persistConfig bool) (string, error) {
	switcher, ok := agent.(ModelSwitcher)
	if !ok {
		return target, nil
	}

	providerSwitcher, ok := agent.(ProviderSwitcher)
	if !ok {
		if persistConfig && e.modelSaveFunc != nil {
			if err := e.modelSaveFunc(target); err != nil {
				return "", fmt.Errorf("save model: %w", err)
			}
		}
		switcher.SetModel(target)
		return target, nil
	}
	active := providerSwitcher.GetActiveProvider()
	if active == nil {
		if persistConfig && e.modelSaveFunc != nil {
			if err := e.modelSaveFunc(target); err != nil {
				return "", fmt.Errorf("save model: %w", err)
			}
		}
		switcher.SetModel(target)
		return target, nil
	}

	providers := providerSwitcher.ListProviders()
	updated, found := SetProviderModel(providers, active.Name, target)
	if !found {
		switcher.SetModel(target)
		return target, nil
	}
	if !persistConfig {
		switcher.SetModel(target)
		return target, nil
	}
	if persistConfig && e.providerModelSaveFunc != nil {
		if err := e.providerModelSaveFunc(active.Name, target); err != nil {
			return "", fmt.Errorf("save provider model %q: %w", active.Name, err)
		}
	}
	providerSwitcher.SetProviders(updated)
	switcher.SetModel(target)
	providerSwitcher.SetActiveProvider(active.Name)
	return target, nil
}

// sessionReasoningEffortFor returns the reasoning effort pinned to session if
// agent can start a session with it, or "" (agent default) otherwise.
func sessionReasoningEffortFor(agent Agent, session *Session) string {
	if session == nil {
		return ""
	}
	if _, ok := agent.(SessionReasoningEffortStarter); !ok {
		return ""
	}
	return session.GetReasoningEffort()
}

// sessionReasoningScope reports whether /reasoning pins the effort to the
// current session for agent: the project uses model_scope = "session" and
// agent can start a session with its own effort.
func (e *Engine) sessionReasoningScope(agent Agent) bool {
	if !e.sessionModelScope() {
		return false
	}
	_, ok := agent.(SessionReasoningEffortStarter)
	return ok
}

// sessionReasoningSnapshot is reasoningSnapshot for the active session of
// sessionKey: under the session reasoning scope, an effort pinned to that
// session is reported as the current one.
func (e *Engine) sessionReasoningSnapshot(agent Agent, sessions *SessionManager, sessionKey string) ([]string, string, bool) {
	efforts, current, ok := e.reasoningSnapshot(agent)
	if ok && sessions != nil && e.sessionReasoningScope(agent) {
		if session := sessions.FindByID(sessions.ActiveSessionID(sessionKey)); session != nil {
			if pinned := session.GetReasoningEffort(); pinned != "" {
				current = pinned
			}
		}
	}
	return efforts, current, ok
}

// resolveReasoningTarget maps rawTarget (a name or a 1-based index) to one of
// efforts; ok is false when it matches none.
func resolveReasoningTarget(efforts []string, rawTarget string) (string, bool) {
	target := strings.ToLower(strings.TrimSpace(rawTarget))
	if idx, err := strconv.Atoi(target); err == nil && idx >= 1 && idx <= len(efforts) {
		target = efforts[idx-1]
	}
	for _, effort := range efforts {
		if effort == target {
			return target, true
		}
	}
	return "", false
}

// pinSessionReasoning validates rawTarget against agent's efforts and pins it
// to the active session of sessionKey, keeping the agent default and the
// agent session ID, then restarts that session's live agent process
// (deferred while a turn is running). It returns the pinned effort, the
// valid efforts, whether the restart was deferred, and ok.
func (e *Engine) pinSessionReasoning(agent Agent, sessions *SessionManager, sessionKey, interactiveKey, rawTarget string) (string, []string, bool, bool) {
	efforts, _, ok := e.reasoningSnapshot(agent)
	if !ok || len(efforts) == 0 {
		return "", nil, false, false
	}
	target, ok := resolveReasoningTarget(efforts, rawTarget)
	if !ok {
		return "", efforts, false, false
	}
	session := sessions.GetOrCreateActive(sessionKey)
	session.SetReasoningEffort(target)
	sessions.Save()
	deferred := e.deferRestartIfTurnInFlight(interactiveKey)
	if !deferred {
		e.cleanupInteractiveState(interactiveKey)
	}
	return target, efforts, deferred, true
}

func (e *Engine) reasoningSnapshot(agent Agent) ([]string, string, bool) {
	switcher, ok := agent.(ReasoningEffortSwitcher)
	if !ok {
		return nil, "", false
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	return switcher.AvailableReasoningEfforts(), switcher.GetReasoningEffort(), true
}

func (e *Engine) switchReasoningOnAgent(agent Agent, rawTarget string) (string, []string, bool) {
	switcher, ok := agent.(ReasoningEffortSwitcher)
	if !ok {
		return "", nil, false
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	efforts := switcher.AvailableReasoningEfforts()
	if len(efforts) == 0 {
		return "", nil, false
	}
	target, valid := resolveReasoningTarget(efforts, rawTarget)
	if !valid {
		return "", efforts, false
	}
	switcher.SetReasoningEffort(target)
	if e.isPrimaryAgent(agent) {
		e.runtimeConfigGen.Add(1)
		e.markBusySessionsRestartAfterTurnLocked()
	}
	return target, efforts, true
}

func (e *Engine) cmdReasoning(p Platform, msg *Message, args []string) {
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	laneKey := e.messageLaneKey(msg)
	if len(args) == 0 {
		efforts, current, ok := e.sessionReasoningSnapshot(agent, sessions, laneKey)
		if !ok || len(efforts) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgReasoningNotSupported))
			return
		}
		if !supportsCards(p) {
			var sb strings.Builder
			if current == "" {
				sb.WriteString(e.i18n.T(MsgReasoningDefault))
			} else {
				sb.WriteString(e.i18n.Tf(MsgReasoningCurrent, current))
				sb.WriteString("\n")
			}
			sb.WriteString("\n")
			sb.WriteString(e.i18n.T(MsgReasoningListTitle))
			var buttons [][]ButtonOption
			var row []ButtonOption
			for i, effort := range efforts {
				marker := "  "
				if effort == current {
					marker = "> "
				}
				sb.WriteString(fmt.Sprintf("%s%d. %s\n", marker, i+1, effort))

				label := effort
				if effort == current {
					label = "▶ " + label
				}
				row = append(row, ButtonOption{Text: label, Data: fmt.Sprintf("cmd:/reasoning %d", i+1)})
				if len(row) >= 3 {
					buttons = append(buttons, row)
					row = nil
				}
			}
			if len(row) > 0 {
				buttons = append(buttons, row)
			}
			sb.WriteString("\n")
			sb.WriteString(e.reasoningUsage(efforts))
			e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderReasoningCardFor(agent, sessions, laneKey))
		return
	}

	if e.sessionReasoningScope(agent) {
		target, efforts, deferred, ok := e.pinSessionReasoning(agent, sessions, laneKey, e.interactiveKeyForMessage(msg), args[0])
		if !ok {
			if len(efforts) == 0 {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgReasoningNotSupported))
				return
			}
			e.reply(p, msg.ReplyCtx, e.reasoningUsage(efforts))
			return
		}
		if deferred {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgReasoningSessionChangeQueued, target))
			return
		}
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgReasoningSessionChanged, target))
		return
	}

	target, efforts, ok := e.switchReasoningOnAgent(agent, args[0])
	if !ok {
		if len(efforts) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgReasoningNotSupported))
			return
		}
		e.reply(p, msg.ReplyCtx, e.reasoningUsage(efforts))
		return
	}

	e.cleanupInteractiveState(e.interactiveKeyForMessage(msg))

	s := sessions.GetOrCreateActive(laneKey)
	s.SetAgentSessionID("", "")
	s.ClearHistory()
	sessions.Save()

	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgReasoningChanged, target))
}

func (e *Engine) reasoningUsage(efforts []string) string {
	if len(efforts) == 0 {
		return e.i18n.T(MsgReasoningNotSupported)
	}
	return e.i18n.Tf(MsgReasoningUsage, strings.Join(efforts, "|"))
}

func (e *Engine) cmdMode(p Platform, msg *Message, args []string) {
	agent, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	switcher, ok := agent.(ModeSwitcher)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgModeNotSupported))
		return
	}

	if len(args) == 0 {
		if !supportsCards(p) {
			current := switcher.GetMode()
			modes := switcher.PermissionModes()
			var sb strings.Builder
			zhLike := e.i18n.IsZhLike()
			for _, m := range modes {
				suffix := ""
				if m.Key == current {
					if zhLike {
						suffix = "（当前）"
					} else {
						suffix = " (current)"
					}
				}
				if zhLike {
					sb.WriteString(fmt.Sprintf("**%s**%s — %s\n", m.NameZh, suffix, m.DescZh))
				} else {
					sb.WriteString(fmt.Sprintf("**%s**%s — %s\n", m.Name, suffix, m.Desc))
				}
			}
			sb.WriteString(e.modeUsageText(modes))

			var buttons [][]ButtonOption
			var row []ButtonOption
			for _, m := range modes {
				label := m.Name
				if zhLike {
					label = m.NameZh
				}
				row = append(row, ButtonOption{Text: label, Data: "cmd:/mode " + m.Key})
				if len(row) >= 2 {
					buttons = append(buttons, row)
					row = nil
				}
			}
			if len(row) > 0 {
				buttons = append(buttons, row)
			}
			e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderModeCard())
		return
	}

	target := strings.ToLower(args[0])
	switcher.SetMode(target)
	newMode := switcher.GetMode()
	appliedLive := e.applyLiveModeChange(e.messageLaneKey(msg), newMode)

	if !appliedLive {
		e.cleanupInteractiveState(e.interactiveKeyForMessage(msg))
	}

	modes := switcher.PermissionModes()
	displayName := newMode
	zhLike := e.i18n.IsZhLike()
	for _, m := range modes {
		if m.Key == newMode {
			if zhLike {
				displayName = m.NameZh
			} else {
				displayName = m.Name
			}
			break
		}
	}
	reply := fmt.Sprintf(e.i18n.T(MsgModeChanged), displayName)
	if appliedLive {
		reply += "\n\n(Current session updated immediately.)"
	}
	e.reply(p, msg.ReplyCtx, reply)
}

func (e *Engine) modeUsageText(modes []PermissionModeInfo) string {
	keys := make([]string, 0, len(modes))
	for _, mode := range modes {
		keys = append(keys, "`"+mode.Key+"`")
	}
	return e.i18n.Tf(MsgModeUsage, strings.Join(keys, " / "))
}

func (e *Engine) applyLiveModeChange(sessionKey, mode string) bool {
	iKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[iKey]
	e.interactiveMu.Unlock()
	if !ok || state == nil || state.agentSession == nil || !state.agentSession.Alive() {
		return false
	}
	switcher, ok := state.agentSession.(LiveModeSwitcher)
	if !ok {
		return false
	}
	return switcher.SetLiveMode(mode)
}

func (e *Engine) cmdQuiet(p Platform, msg *Message, args []string) {
	// /quiet [full|compact|quiet]
	// Without argument: cycle full → quiet → compact → full.
	// With argument: set mode directly.
	var newMode string
	if len(args) > 0 {
		switch strings.ToLower(args[0]) {
		case "full", "compact", "quiet":
			newMode = strings.ToLower(args[0])
		default:
			e.reply(p, msg.ReplyCtx, "Usage: /quiet [full|compact|quiet]")
			return
		}
	} else {
		switch e.display.Mode {
		case "full", "":
			newMode = "quiet"
		case "quiet":
			newMode = "compact"
		default: // "compact" or unknown
			newMode = "full"
		}
	}

	e.display.Mode = newMode
	switch newMode {
	case "compact", "quiet":
		e.display.ThinkingMessages = false
		e.display.ToolMessages = false
	default:
		e.display.ThinkingMessages = true
		e.display.ToolMessages = true
	}

	if e.displaySaveFunc != nil {
		tm := e.display.ThinkingMessages
		tool := e.display.ToolMessages
		if err := e.displaySaveFunc(&newMode, &tm, nil, nil, &tool); err != nil {
			slog.Error("failed to persist display config after /quiet", "error", err)
		}
	}

	switch newMode {
	case "quiet":
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgQuietOn))
	case "compact":
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDisplayModeCompact))
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgQuietOff))
	}
}

func (e *Engine) cmdTTS(p Platform, msg *Message, args []string) {
	if e.tts == nil || !e.tts.Enabled || e.tts.TTS == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTTSNotEnabled))
		return
	}
	if len(args) == 0 {
		providerStr := e.tts.Provider
		if providerStr == "" {
			providerStr = "unknown"
		}
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTTSStatus), e.tts.GetTTSMode(), providerStr))
		return
	}
	switch args[0] {
	case "always", "voice_only":
		mode := args[0]
		e.tts.SetTTSMode(mode)
		if e.ttsSaveFunc != nil {
			if err := e.ttsSaveFunc(mode); err != nil {
				slog.Warn("tts: failed to persist mode", "error", err)
			}
		}
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTTSSwitched), mode))
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTTSUsage))
	}
}

func (e *Engine) cmdStop(p Platform, msg *Message) {
	// /stop only tears down the live agent process; it preserves the stored
	// AgentSessionID so the next message can --resume the conversation. This
	// matches the card-button stop path (see executeCardAction "/stop"). The
	// session-tracking write-back keeps AgentSessionID pointing at Claude's
	// latest forked session, so resuming after /stop is safe and no longer
	// triggers the recycling loop from issue #830.
	iKey := e.interactiveKeyForMessage(msg)
	sideStopped := false
	if _, sessions, interactiveKey, err := e.commandContext(p, msg); err == nil {
		activeID := sessions.ActiveSessionID(e.messageLaneKey(msg))
		if msg.TargetSessionID != "" && msg.TargetSessionID != activeID {
			// From the web with a non-active session picked: stop that
			// session's turn, not the chat's active one.
			if e.stopInteractiveSession(interactiveKey+webSideRunMarker+msg.TargetSessionID, p, msg.ReplyCtx) {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgExecutionStopped))
			} else {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNoExecution))
			}
			return
		}
		// A turn started from the web while this session was not active
		// keeps its side-run key after the user switches to it; /stop on
		// the now-active session must reach it too.
		if activeID != "" {
			sideStopped = e.stopInteractiveSession(interactiveKey+webSideRunMarker+activeID, p, msg.ReplyCtx)
		}
	}
	if !e.stopInteractiveSession(iKey, p, msg.ReplyCtx) {
		// Fallback: try suffix scan in case interactiveKeyForSessionKey
		// resolved a different key than the one used to store the state
		// (e.g. workspace binding lookup inconsistency).
		if found := e.findInteractiveKeyForSession(e.messageLaneKey(msg)); found != "" && found != iKey {
			if e.stopInteractiveSession(found, p, msg.ReplyCtx) {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgExecutionStopped))
				return
			}
		}
			if sideStopped {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgExecutionStopped))
				return
			}
			if platform, chatID, err := parseSessionKeyParts(msg.SessionKey); err == nil {
				if n := e.stopRelayTurns(platform, chatID); n > 0 {
					e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelayExecutionStopped))
					return
				}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNoExecution))
		return
	}
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgExecutionStopped))
}

// stopRelayTurns stops live relay turns running in the current group. Relay
// turns use "<platform>:<chatID>#relay:<source-project>" so they do not share
// the user's own interactive session key.
func (e *Engine) stopRelayTurns(platform, chatID string) int {
	if platform == "" || chatID == "" {
		return 0
	}
	tail := platform + ":" + chatID + "#relay:"
	prefixed := ":" + tail
	e.interactiveMu.Lock()
	var keys []string
	for k := range e.interactiveStates {
		if strings.HasPrefix(k, tail) || isWorkspacePrefixedKey(k, prefixed) {
			keys = append(keys, k)
		}
	}
	e.interactiveMu.Unlock()
	stopped := 0
	for _, k := range keys {
		if e.stopInteractiveSessionSilently(k) {
			e.relayStoppedMu.Lock()
			if e.relayStopped == nil {
				e.relayStopped = make(map[string]bool)
			}
			e.relayStopped[k] = true
			e.relayStoppedMu.Unlock()
			stopped++
		}
	}
	return stopped
}

func (e *Engine) clearRelayStopped(key string) {
	e.relayStoppedMu.Lock()
	delete(e.relayStopped, key)
	e.relayStoppedMu.Unlock()
}

func (e *Engine) takeRelayStopped(key string) bool {
	e.relayStoppedMu.Lock()
	stopped := e.relayStopped[key]
	delete(e.relayStopped, key)
	e.relayStoppedMu.Unlock()
	return stopped
}

// isWorkspacePrefixedKey reports whether key is prefixed by a workspace path
// for the given "<base>#cron:" tail, and workspaceDir actually looks like a path.
// Requiring a path separator keeps a chat key that merely ends with "base" (for
// example base "user1" against "feishu:ch:user1#cron:x") from matching.
func isWorkspacePrefixedKey(key, tail string) bool {
	i := strings.Index(key, tail)
	if i <= 0 {
		return false
	}
	return strings.ContainsAny(key[:i], `/\`)
}

// cmdCancel stops the current execution and starts a fresh session.
// Unlike /stop which only halts execution, /cancel also resets the session
// so the user can immediately continue with new instructions.
func (e *Engine) cmdCancel(p Platform, msg *Message) {
	_, sessions, interactiveKey, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	slog.Info("cmdCancel: stopping execution and creating new session", "session_key", msg.SessionKey)
	// Keep new spawns behind the reset while /cancel stops the old turn.
	// A turn that already passed awaitSessionClose is caught by the locked
	// active-session check in getOrCreateInteractiveStateWith below.
	e.interactiveMu.Lock()
	finishReset := e.beginSessionReset(interactiveKey)
	e.interactiveMu.Unlock()

	// Stop the current execution (like /stop)
	stopped := e.stopInteractiveSession(interactiveKey, p, msg.ReplyCtx)
	if !stopped {
		// No execution in progress, but still create a new session
		slog.Debug("cmdCancel: no execution to stop, proceeding with new session", "session_key", msg.SessionKey)
	}

	// Publish the replacement under the same lock used by agent startup.
	// Capture any process that started after stopInteractiveSession returned;
	// it also belongs to the retired Session and must be closed.
	e.interactiveMu.Lock()
	expected := e.interactiveStates[interactiveKey]
	// Clear old session's agent session ID so it cannot be resumed
	old := sessions.GetOrCreateActive(e.messageLaneKey(msg))
	old.SetAgentSessionID("", "")
	old.ClearHistory()
	sessions.Save()

	// Create a new session (like /new)
	sessions.NewSession(e.messageLaneKey(msg), "")
	e.interactiveMu.Unlock()
	go func() {
		defer finishReset()
		e.cleanupInteractiveStateForNew(interactiveKey, expected)
	}()

	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionCancelled))
}

func (e *Engine) stopInteractiveSession(sessionKey string, quietPlatform Platform, quietReplyCtx any) bool {
	return e.stopInteractiveSessionWithOptions(sessionKey, true, nil)
}

func (e *Engine) stopInteractiveSessionSilently(sessionKey string) bool {
	return e.stopInteractiveSessionWithOptions(sessionKey, false, nil)
}

// stopInteractiveSessionWithOptions stops the turn on sessionKey. Messages queued
// behind it are reported with queuedReason when it is non-nil, with the default
// reason when notifyQueued is set, and dropped silently otherwise.
func (e *Engine) stopInteractiveSessionWithOptions(sessionKey string, notifyQueued bool, queuedReason error) bool {
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[sessionKey]
	e.interactiveMu.Unlock()
	if !ok || state == nil {
		return false
	}
	state.asyncMidTurnMu.Lock()
	asyncMuLocked := true
	unlockAsyncMidTurn := func() {
		if asyncMuLocked {
			asyncMuLocked = false
			state.asyncMidTurnMu.Unlock()
		}
	}
	defer unlockAsyncMidTurn()

	e.interactiveMu.Lock()
	if current, curOK := e.interactiveStates[sessionKey]; !curOK || current != state {
		e.interactiveMu.Unlock()
		unlockAsyncMidTurn()
		return false
	}
	state.mu.Lock()
	stoppingSession := state.busySession
	state.mu.Unlock()
	if stoppingSession != nil {
		stoppingSession.mu.Lock()
		stoppingSession.goalStopGeneration++
		stoppingSession.mu.Unlock()
	}
	// A pending Goal mutation must finish before cancellation. Release the
	// engine lock while waiting, then verify this is still the same state.
	e.interactiveMu.Unlock()
	state.goalMu.Lock()
	defer state.goalMu.Unlock()
	e.interactiveMu.Lock()
	if e.interactiveStates[sessionKey] != state {
		e.interactiveMu.Unlock()
		return true
	}

	// Stop unsolicited reader before touching state to avoid races.
	//
	// This call waits for the reader goroutine, and it runs while interactiveMu
	// is held, so a stuck reader can stall other sessions for up to
	// unsolicitedReaderStopTimeout (5s). That bound is deliberate: the reader
	// must be stopped before the state below is captured, and releasing the
	// lock to do it would let another goroutine take over this session (the
	// same double-close hazard cleanupInteractiveState guards against with its
	// expected-pointer check).
	unsolicitedRes := e.stopUnsolicitedReaderWithResult(state)

	state.mu.Lock()
	pending := state.pending
	state.pending = nil
	state.pendingUserInput = nil // a cancelled turn can no longer accept answers
	agentSession := state.agentSession
	closePlatform := state.platform
	closeReplyCtx := state.replyCtx
	cancelBusySession := state.busySession
	cancelBusyLockGen := sessionBusyLockGen(cancelBusySession)
	hadBusyLock := cancelBusySession != nil && cancelBusyLockGen != 0
	canceller, canCancel := agentSession.(AgentSessionCanceller)
	gracefulCancel := canCancel && agentSession != nil && unsolicitedRes == unsolicitedStopOK
	state.cancelGen++
	state.cancelMidTurnScopeLocked()
	state.cancelTurnSendLocked()
	if gracefulCancel {
		state.cancelingTurns++
	}
	state.mu.Unlock()

	// If the agent session supports graceful turn cancellation (e.g. ACP,
	// claudecode via stream-json control_request interrupt), call CancelTurn
	// and keep the session alive for the next user message rather than
	// killing the process and destroying state.
	//
	// Release the engine lock BEFORE calling CancelTurn.
	//
	// claudecode's CancelTurn now waits for the CLI to confirm the interrupted
	// turn actually terminated (up to its confirm timeout) — it is a blocking
	// call, and holding e.interactiveMu across it would stall every other
	// session's message routing for the duration.
	//
	// The old "hold the lock across CancelTurn so the failure path can
	// fall through to normalCleanup without a double-unlock" arrangement is no
	// longer needed: the failure path re-acquires the lock before entering
	// normalCleanup, so the unlock in normalCleanup is always the matching
	// one. Delete on an already-absent key is a no-op, so the window opened
	// here is benign.
	//
	// CancelTurn implementations must NOT acquire e.interactiveMu themselves —
	// they operate on the agent subprocess's own state (stdin write, waiting
	// for its result event) and don't touch engine bookkeeping.
	if gracefulCancel {
		// Keep the state in the map so the next message reuses this session.
		// Don't markStopped — the session is still usable.
		// Don't delete from interactiveStates — keep it alive.
		e.interactiveMu.Unlock()
		unlockAsyncMidTurn()
		// Close any window where an idle callback registered an unsolicited reader
		// after the initial stopUnsolicitedReader call before cancelingTurns > 0.
		if e.stopUnsolicitedReaderWithResult(state) != unsolicitedStopOK {
			slog.Warn("unsolicited reader did not exit during turn cancel; recycling session",
				"session_key", sessionKey)
			state.asyncMidTurnMu.Lock()
			asyncMuLocked = true
			e.interactiveMu.Lock()
			state.mu.Lock()
			if state.cancelingTurns > 0 {
				state.cancelingTurns--
			}
			state.mu.Unlock()
			goto normalCleanup
		}

		if pending != nil {
			pending.resolve()
		}
		if queuedReason != nil {
			e.notifyDroppedQueuedMessages(state, queuedReason)
		} else if notifyQueued {
			e.notifyDroppedQueuedMessages(state, fmt.Errorf("session cancelled"))
		} else {
			state.mu.Lock()
			state.pendingMessages = nil
			state.mu.Unlock()
		}

		// Mark eventsNeedResync so the next turn drains stale events from
		// the cancelled turn before processing fresh input.
		state.mu.Lock()
		state.eventsNeedResync = true
		state.turnCancelled = true
		state.mu.Unlock()

		cancelErr := canceller.CancelTurn()
		state.mu.Lock()
		goalStore, goalSession := state.goalSessionStore, state.busySession
		state.mu.Unlock()
		if goalStore != nil && goalSession != nil {
			goalSession.SetResumeGoal(false)
			goalStore.Save()
		}
		if cancelErr != nil {
			slog.Warn("agent session CancelTurn failed, falling back to Close",
				"session_key", sessionKey, "error", cancelErr)
			if goalStore != nil && goalSession != nil {
				e.send(closePlatform, closeReplyCtx, e.i18n.Tf(MsgGoalError, cancelErr))
			}
			// Re-acquire asyncMidTurnMu -> interactiveMu before entering normalCleanup,
			// preserving strict lock order across fallback.
			state.asyncMidTurnMu.Lock()
			asyncMuLocked = true
			e.interactiveMu.Lock()
			state.mu.Lock()
			if state.cancelingTurns > 0 {
				state.cancelingTurns--
			}
			state.mu.Unlock()
			goto normalCleanup
		}

		// Release the busy lock: the turn is over, so the session must not stay
		// locked against the next user message. Kept from the upstream (HEAD)
		// side of the rebase.
		state.asyncMidTurnMu.Lock()
		state.mu.Lock()
		fgCancel := state.fgEventsCancel
		fgTurnCancel := state.fgTurnCancel
		pendingAfterCancel := state.pending
		state.pending = nil
		if fgCancel != nil {
			fgCancel()
		}
		if fgTurnCancel != nil {
			fgTurnCancel()
		}
		unlocked := hadBusyLock && forceUnlockSessionIfHeldBy(cancelBusySession, cancelBusyLockGen)
		if state.cancelingTurns > 0 {
			state.cancelingTurns--
		}
		state.mu.Unlock()
		state.asyncMidTurnMu.Unlock()
		if pendingAfterCancel != nil {
			pendingAfterCancel.resolve()
		}
		if unlocked {
			slog.Info("session busy lock released after turn cancel", "session_key", sessionKey)
		}
		// ForceUnlock invalidates the old turn generation, so its normal
		// drain/idle path may never run even though CancelTurn kept the process.
		e.refreshLaneIdleClose(sessionKey, state)

		slog.Info("agent session turn cancelled, session kept alive",
			"session_key", sessionKey)

		// The event name is configurable for backward compatibility: by
		// default this stays "session.ended" so existing hook rules keep
		// firing; users can opt in to the more precise "turn.cancelled".
		e.hooks.Emit(HookEvent{
			Event:      e.stopHookEventType(),
			SessionKey: sessionKey,
		})

		return true
	}

normalCleanup:
	// Only remove the entry if it is still the state this call captured.
	// normalCleanup is reachable after interactiveMu was released around a
	// blocking CancelTurn, so /new (or another /stop) may have installed a
	// fresh state for the same key in the meantime. Deleting that one would
	// orphan its live agent session and make the next message spawn a
	// duplicate CLI process.
	isCurrent := false
	if current, ok := e.interactiveStates[sessionKey]; ok && current == state {
		delete(e.interactiveStates, sessionKey)
		isCurrent = true
	}
	state.mu.Lock()
	busySession := state.busySession
	busyLockGen := cancelBusyLockGen
	if isCurrent && busySession != nil && (busySession != cancelBusySession || busyLockGen == 0) {
		busyLockGen = sessionBusyLockGen(busySession)
	} else if !isCurrent && busySession != cancelBusySession {
		busyLockGen = 0
	}
	state.mu.Unlock()
	state.markStopped()
	e.interactiveMu.Unlock()
	unlockAsyncMidTurn()
	e.stopUnsolicitedReaderForCleanup(state)

	if pending != nil {
		pending.resolve()
	}
	if queuedReason != nil {
		e.notifyDroppedQueuedMessages(state, queuedReason)
	} else if notifyQueued {
		e.notifyDroppedQueuedMessages(state, fmt.Errorf("session reset"))
	} else {
		state.mu.Lock()
		state.pendingMessages = nil
		state.mu.Unlock()
	}
	e.closeAgentSessionAsync(sessionKey, agentSession, &state.harnessIDs, closePlatform, closeReplyCtx)

	// The stopped turn can never run its own Unlock — release its busy lock
	// so the next message starts a fresh turn instead of queueing behind a
	// dead one (#1830). ForceUnlock bumps the generation, so a late Unlock
	// from the interrupted turn's goroutine (if it eventually unsticks) is
	// dropped by the gen check.
	if forceUnlockSessionIfHeldBy(busySession, busyLockGen) {
		slog.Info("session busy lock released after stop", "session_key", sessionKey)
	}

	e.hooks.Emit(HookEvent{
		Event:      HookEventSessionEnded,
		SessionKey: sessionKey,
	})

	return true
}

func (e *Engine) cmdCompress(p Platform, msg *Message) {
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	compressor, ok := agent.(ContextCompressor)
	if !ok || compressor.CompressCommand() == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCompressNotSupported))
		return
	}

	iKey := e.interactiveKeyForMessage(msg)
	if e.rejectUncertainSteer(p, msg, iKey) {
		return
	}
	e.interactiveMu.Lock()
	state, hasState := e.interactiveStates[iKey]
	e.interactiveMu.Unlock()

	if !hasState || state == nil {
		// Fallback: suffix scan for multi-workspace key mismatch
		if found := e.findInteractiveKeyForSession(e.messageLaneKey(msg)); found != "" && found != iKey {
			e.interactiveMu.Lock()
			state, hasState = e.interactiveStates[found]
			e.interactiveMu.Unlock()
		}
	}

	if !hasState || state == nil || state.agentSession == nil || !state.agentSession.Alive() {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCompressNoSession))
		return
	}

	session := sessions.GetOrCreateActive(e.messageLaneKey(msg))
	lockGen, locked := session.TryLock()
	if !locked {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}

	e.send(p, msg.ReplyCtx, e.i18n.T(MsgCompressing))

	if msg.committedInboundReceipt != nil {
		msg.committedInboundReceipt.inboundTransferred = true
	}
	go e.runCompress(state, session, sessions, iKey, p, msg.ReplyCtx, false, lockGen, msg.committedInboundReceipt, msg.SessionKey, msg.UserID)
}

// runCompress sends the agent's compress command and handles results.
// If autoTriggered is true, suppress user-visible "compressing" and completion messages.
func (e *Engine) runCompress(state *interactiveState, session *Session, sessions *SessionManager, iKey string, p Platform, replyCtx any, auto bool, lockGen uint64, inboundReceipt *InboundCommittedReceipt, receiptSessionKey, receiptActor string) {
	if inboundReceipt != nil {
		defer e.admissions.abandonInbound(inboundReceipt)
	}
	// session.Unlock() is called inside drainQueuedMessagesAfterCompress
	// while holding state.mu to close the race window. Deferred fallback
	// ensures the lock is released on early-return paths.
	compressUnlocked := false
	defer func() {
		if !compressUnlocked {
			session.Unlock(lockGen)
		}
	}()

	// Compression is a foreground operation, not a native steer window.
	e.sealBusySteerHandoff(state)
	if e.dropQueueForUncertainSteer(state) {
		return
	}
	// Stop unsolicited reader and any exiting previous foreground loop before taking event channel ownership.
	if res := e.stopUnsolicitedReaderForLockGen(state, session, lockGen); res != unsolicitedStopOK {
		if res == unsolicitedStopTimedOut {
			slog.Warn("unsolicited reader did not exit before compress; recycling session", "session", iKey)
			e.cleanupInteractiveStateForLockGen(iKey, state, session, lockGen)
		}
		return
	}
	e.cancelAgentSessionIdleClose(state)
	if !auto {
		if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
			return
		}
		if !e.stopRetiredForegroundEvents(state, session, lockGen) {
			if session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen) {
				return
			}
			slog.Warn("previous foreground event loop did not exit before compress; recycling session", "session", iKey)
			e.cleanupInteractiveStateForLockGen(iKey, state, session, lockGen)
			return
		}
	}

	shouldDrainQueued, shouldRecover := func() (bool, bool) {
		var compressBarrierCtx context.Context
		var compressBarrierCancel context.CancelFunc
		var compressBarrierDone chan struct{}
		var ownsCompressBarrier bool
		if !auto {
			state.mu.Lock()
			if !state.stopped && state.cancelingTurns == 0 && (session == nil || lockGen == 0 || sessionIsHeldBy(session, lockGen)) {
				compressBarrierCtx, compressBarrierCancel, compressBarrierDone, ownsCompressBarrier = state.acquireForegroundTurnBarrierLocked(e.ctx, session, lockGen)
			}
			state.mu.Unlock()
			if compressBarrierDone == nil {
				return false, false
			}
			if ownsCompressBarrier {
				defer state.releaseForegroundTurnBarrier(compressBarrierCancel, compressBarrierDone)
			}
		}

		state.mu.Lock()
		if !auto && (state.stopped || state.cancelingTurns > 0 || (session != nil && lockGen != 0 && !sessionIsHeldBy(session, lockGen))) {
			state.mu.Unlock()
			return false, false
		}
		state.platform = p
		state.replyCtx = replyCtx
		state.mu.Unlock()

		drainEvents(state.agentSession.Events())

		compressor, ok := e.agent.(ContextCompressor)
		if !ok || compressor.CompressCommand() == "" {
			if !auto {
				e.reply(p, replyCtx, e.i18n.T(MsgCompressNotSupported))
			}
			return false, false
		}

		cmd := compressor.CompressCommand()
		if inboundReceipt != nil {
			if err := e.admissions.handoffInbound(inboundReceipt, p, receiptSessionKey, receiptActor); err != nil {
				if !auto {
					e.reply(p, replyCtx, e.i18n.T(MsgMessageAdmissionUnavailable))
				}
				return false, false
			}
		}
		if err := state.agentSession.Send(cmd, "", nil, nil); err != nil {
			if !auto {
				e.reply(p, replyCtx, fmt.Sprintf(e.i18n.T(MsgError), err))
			}
			if !state.agentSession.Alive() {
				return false, true
			}
			return false, false
		}

		return e.runCompressEventLoop(state, session, iKey, p, replyCtx, auto, compressBarrierCtx)
	}()
	if shouldRecover {
		e.recoverAfterCompressExit(state, session, sessions, iKey, lockGen)
		compressUnlocked = true
		return
	}
	if shouldDrainQueued {
		e.drainQueuedMessagesAfterCompress(state, session, sessions, iKey, &compressUnlocked, lockGen)
	}
}

// processCompressEvents drains agent events after a compress command.
// Unlike processInteractiveEvents it does NOT record history and treats
// an empty result as success rather than "(empty response)".
func (e *Engine) processCompressEvents(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, p Platform, replyCtx any, unlocked *bool, auto bool, lockGen uint64) {
	shouldDrain, shouldRecover := e.runCompressEventLoop(state, session, sessionKey, p, replyCtx, auto, nil)
	if shouldRecover {
		e.recoverAfterCompressExit(state, session, sessions, sessionKey, lockGen)
		*unlocked = true
		return
	}
	if shouldDrain {
		e.drainQueuedMessagesAfterCompress(state, session, sessions, sessionKey, unlocked, lockGen)
	}
}

func (e *Engine) runCompressEventLoop(state *interactiveState, session *Session, sessionKey string, p Platform, replyCtx any, auto bool, barrierCtx context.Context) (bool, bool) {
	started := time.Now()
	logCompletion := func(outcome string) {
		slog.Info("turn complete",
			"session", session.ID,
			"agent_session", session.GetAgentSessionID(),
			"compress", true,
			"auto", auto,
			"outcome", outcome,
			"turn_duration", time.Since(started),
		)
	}

	var textParts []string
	events := state.agentSession.Events()
	stopCh := state.stopSignal()
	var barrierDoneCh <-chan struct{}
	if barrierCtx != nil {
		barrierDoneCh = barrierCtx.Done()
	}

	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	if e.eventIdleTimeout > 0 {
		idleTimer = time.NewTimer(e.eventIdleTimeout)
		defer idleTimer.Stop()
		idleCh = idleTimer.C
	}

	for {
		var event Event
		var ok bool

		select {
		case <-stopCh:
			logCompletion("stopped")
			return false, false
		case <-barrierDoneCh:
			logCompletion("stopped")
			return false, false
		case event, ok = <-events:
			if !ok {
				logCompletion("eof")
				if !auto {
					e.reply(p, replyCtx, fmt.Sprintf(e.i18n.T(MsgError), "agent process exited during compress"))
				}
				return false, true
			}
		case <-idleCh:
			logCompletion("idle_timeout")
			if !auto {
				e.send(p, replyCtx, fmt.Sprintf(e.i18n.T(MsgError), "compress timed out"))
			}
			e.cleanupInteractiveState(sessionKey, state)
			e.notifyDroppedQueuedMessages(state, fmt.Errorf("compress timed out"))
			return false, false
		case <-e.ctx.Done():
			logCompletion("shutdown")
			return false, false
		}

		if state.isStopped() {
			logCompletion("stopped")
			return false, false
		}

		if idleTimer != nil {
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(e.eventIdleTimeout)
		}

		switch event.Type {
		case EventText:
			if !auto && event.Content != "" {
				textParts = append(textParts, event.Content)
			}
		case EventToolResult:
			if !auto {
				out := strings.TrimSpace(event.Content)
				if out == "" {
					out = strings.TrimSpace(event.ToolResult)
				}
				if out == "" {
					break
				}
				tn := strings.TrimSpace(event.ToolName)
				if tn == "" {
					tn = "tool"
				}
				textParts = append(textParts, fmt.Sprintf(e.i18n.T(MsgToolResult), tn, out)+"\n")
			}
		case EventResult:
			// Finish compression before draining queued turns, which may run for minutes.
			logCompletion("result")
			result := event.Content
			if result == "" && len(textParts) > 0 {
				result = strings.Join(textParts, "")
			}
			if !auto {
				if result != "" {
					e.send(p, replyCtx, result)
				} else {
					e.reply(p, replyCtx, e.i18n.T(MsgCompressDone))
				}
			}

			// After compress succeeds, process any queued messages instead of dropping them.
			return true, false
		case EventError:
			logCompletion("error")
			if !auto && event.Error != nil {
				e.reply(p, replyCtx, fmt.Sprintf(e.i18n.T(MsgError), event.Error))
			}
			// Only unsent successors are eligible for recovery.
			if !state.agentSession.Alive() {
				return false, true
			}
			// Agent survived — try to process queued messages.
			return true, false
		case EventPermissionRequest:
			e.respondToInternalPermission(state.agentSession, event)
		}
	}
}

// recoverAfterCompressExit never replays the compact command. Reuse the same
// restart policy as an ordinary foreground process exit.
func (e *Engine) recoverAfterCompressExit(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, lockGen uint64) {
	state.mu.Lock()
	agent, workspaceDir := state.agent, state.workspaceDir
	state.mu.Unlock()
	e.cleanupInteractiveStateForRestart(sessionKey, state)
	e.drainOrphanedQueue(session, sessions, sessionKey, agent, workspaceDir, lockGen)
}

// drainQueuedMessagesAfterCompress processes any messages that were queued
// during a /compress operation. It sends each one to the agent and runs the
// full interactive event loop for it.
func (e *Engine) drainQueuedMessagesAfterCompress(state *interactiveState, session *Session, sessions *SessionManager, sessionKey string, unlocked *bool, lockGen uint64) {
	if e.drainPendingMessages(state, session, sessions, sessionKey, lockGen, func() {
		state.mu.Lock()
		workspaceDir := state.workspaceDir
		state.mu.Unlock()
		e.startIdleUnsolicitedReader(state, session, sessions, sessionKey, workspaceDir)
		e.scheduleAgentSessionIdleClose(sessionKey, state)
	}) {
		*unlocked = true
	}
}

func (e *Engine) cmdAllow(p Platform, msg *Message, args []string) {
	agent, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	if len(args) == 0 {
		if auth, ok := agent.(ToolAuthorizer); ok {
			tools := auth.GetAllowedTools()
			if len(tools) == 0 {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNoToolsAllowed))
			} else {
				e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCurrentTools), strings.Join(tools, ", ")))
			}
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgToolAuthNotSupported))
		}
		return
	}

	toolName := strings.TrimSpace(args[0])
	if auth, ok := agent.(ToolAuthorizer); ok {
		if err := auth.AddAllowedTools(toolName); err != nil {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgToolAllowFailed), err))
			return
		}
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgToolAllowedNew), toolName))
	} else {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgToolAuthNotSupported))
	}
}

func (e *Engine) providerSnapshot(agent Agent) ([]ProviderConfig, *ProviderConfig, bool) {
	switcher, ok := agent.(ProviderSwitcher)
	if !ok {
		return nil, nil, false
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	providers := append([]ProviderConfig(nil), switcher.ListProviders()...)
	var activeCopy *ProviderConfig
	if active := switcher.GetActiveProvider(); active != nil {
		cp := *active
		activeCopy = &cp
	}
	return providers, activeCopy, true
}

func (e *Engine) clearActiveProviderOnAgent(agent Agent, sessions *SessionManager) {
	switcher, ok := agent.(ProviderSwitcher)
	if !ok {
		return
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	switcher.SetActiveProvider("")
	if e.isPrimaryAgent(agent) {
		e.runtimeConfigGen.Add(1)
		e.markBusySessionsRestartAfterTurnLocked()
	}
	// Only persist to global config when operating on the global agent;
	// in workspace mode the provider state lives on the per-workspace agent.
	if sessions == e.sessions && e.providerSaveFunc != nil {
		if err := e.providerSaveFunc(""); err != nil {
			slog.Error("failed to save provider", "error", err)
		}
	}
}

func (e *Engine) addProviderOnAgent(agent Agent, prov ProviderConfig) (duplicate bool) {
	switcher, ok := agent.(ProviderSwitcher)
	if !ok {
		return false
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	providers := switcher.ListProviders()
	for _, existing := range providers {
		if existing.Name == prov.Name {
			return true
		}
	}
	updated := append(append([]ProviderConfig(nil), providers...), prov)
	switcher.SetProviders(updated)
	if e.providerAddSaveFunc != nil {
		if err := e.providerAddSaveFunc(prov); err != nil {
			slog.Error("failed to persist provider", "error", err)
		}
	}
	return false
}

func (e *Engine) removeProviderOnAgent(agent Agent, name string) (found bool) {
	switcher, ok := agent.(ProviderSwitcher)
	if !ok {
		return false
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	providers := switcher.ListProviders()
	var remaining []ProviderConfig
	for _, prov := range providers {
		if prov.Name == name {
			found = true
		} else {
			remaining = append(remaining, prov)
		}
	}
	if !found {
		return false
	}
	active := switcher.GetActiveProvider()
	switcher.SetProviders(remaining)
	if active != nil && active.Name == name {
		slog.Info("removed active provider, clearing selection", "name", name)
		if e.isPrimaryAgent(agent) {
			e.runtimeConfigGen.Add(1)
			e.markBusySessionsRestartAfterTurnLocked()
		}
	}
	if e.providerRemoveSaveFunc != nil {
		if err := e.providerRemoveSaveFunc(name); err != nil {
			slog.Error("failed to persist provider removal", "error", err)
		}
	}
	return true
}

func (e *Engine) switchProviderOnAgent(agent Agent, sessions *SessionManager, name string) bool {
	switcher, ok := agent.(ProviderSwitcher)
	if !ok {
		return false
	}
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	if !switcher.SetActiveProvider(name) {
		return false
	}
	// Switching provider means "run the new provider's default model". The
	// agent's own model still holds the previous provider's choice, which
	// transports fall back to when the new provider has no model of its own;
	// reset it before the next turn so the switch cannot run model X against
	// provider Y's endpoint.
	if msw, ok := agent.(ModelSwitcher); ok {
		if active := switcher.GetActiveProvider(); active != nil {
			msw.SetModel(active.Model)
		} else {
			msw.SetModel("")
		}
	}
	if e.isPrimaryAgent(agent) {
		e.runtimeConfigGen.Add(1)
		e.markBusySessionsRestartAfterTurnLocked()
	}
	// Only persist to global config when operating on the global agent;
	// in workspace mode the provider state lives on the per-workspace agent.
	if sessions == e.sessions && e.providerSaveFunc != nil {
		if err := e.providerSaveFunc(name); err != nil {
			slog.Error("failed to save provider", "error", err)
		}
	}
	return true
}

func (e *Engine) switchProviderCardAction(provName string) bool {
	switcher, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return false
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	if !switcher.SetActiveProvider(provName) {
		return false
	}
	if provName != "" {
		if msw, ok := e.agent.(ModelSwitcher); ok {
			if active := switcher.GetActiveProvider(); active != nil {
				msw.SetModel(active.Model)
			} else {
				msw.SetModel("")
			}
		}
	}
	e.runtimeConfigGen.Add(1)
	e.markBusySessionsRestartAfterTurnLocked()
	if e.providerSaveFunc != nil {
		if err := e.providerSaveFunc(provName); err != nil {
			slog.Error("failed to save provider", "error", err)
		}
	}
	return true
}

// ReloadProviders replaces the primary agent's configured providers and
// optional active provider under e.modelMu, bumping runtimeConfigGen so warm
// or busy sessions pick up reloaded provider configs on their next turn.
func (e *Engine) ReloadProviders(providers []ProviderConfig, active string) int {
	ps, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return 0
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	copied := append([]ProviderConfig(nil), providers...)
	ps.SetProviders(copied)
	if active != "" {
		ps.SetActiveProvider(active)
	}
	e.runtimeConfigGen.Add(1)
	e.markBusySessionsRestartAfterTurnLocked()
	return len(copied)
}

func (e *Engine) activateProviderFromMgmt(provName string) (found bool, err error) {
	ps, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return false, nil
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	for _, p := range ps.ListProviders() {
		if p.Name == provName {
			found = true
			break
		}
	}
	if !found {
		return false, nil
	}
	if e.providerSaveFunc != nil {
		if err := e.providerSaveFunc(provName); err != nil {
			return true, err
		}
	}
	ps.SetActiveProvider(provName)
	if msw, ok := e.agent.(ModelSwitcher); ok {
		if active := ps.GetActiveProvider(); active != nil {
			msw.SetModel(active.Model)
		} else {
			msw.SetModel("")
		}
	}
	e.runtimeConfigGen.Add(1)
	e.markBusySessionsRestartAfterTurnLocked()
	return true, nil
}

func (e *Engine) removeProviderFromMgmt(provName string) (isActive bool, found bool, err error) {
	ps, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return false, false, nil
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	if current := ps.GetActiveProvider(); current != nil && current.Name == provName {
		return true, true, nil
	}
	providers := ps.ListProviders()
	var remaining []ProviderConfig
	for _, p := range providers {
		if p.Name == provName {
			found = true
			continue
		}
		remaining = append(remaining, p)
	}
	if !found {
		return false, false, nil
	}
	if e.providerRemoveSaveFunc != nil {
		if err := e.providerRemoveSaveFunc(provName); err != nil {
			return false, true, err
		}
	}
	ps.SetProviders(remaining)
	return false, true, nil
}

func (e *Engine) addProviderFromMgmt(prov ProviderConfig) error {
	ps, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return nil
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	if e.providerAddSaveFunc != nil {
		if err := e.providerAddSaveFunc(prov); err != nil {
			return err
		}
	}
	providers := append([]ProviderConfig(nil), ps.ListProviders()...)
	providers = append(providers, prov)
	ps.SetProviders(providers)
	return nil
}

func (e *Engine) addProviderFromRefsMgmt(refs []string, globalMap map[string]GlobalProviderInfo) {
	ps, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	existing := ps.ListProviders()
	existingNames := make(map[string]bool, len(existing))
	for _, p := range existing {
		existingNames[p.Name] = true
	}
	agentType := e.agent.Name()
	updated := append([]ProviderConfig(nil), existing...)
	changed := false
	for _, ref := range refs {
		if existingNames[ref] {
			continue
		}
		if g, ok := globalMap[ref]; ok {
			updated = append(updated, resolveGlobalProviderForAgent(g, agentType))
			existingNames[ref] = true
			changed = true
		}
	}
	if changed {
		ps.SetProviders(updated)
	}
}

func (e *Engine) purgeProvider(name string) {
	ps, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	active := ps.GetActiveProvider()
	providers := ps.ListProviders()
	for i, p := range providers {
		if p.Name == name {
			remaining := make([]ProviderConfig, 0, len(providers)-1)
			remaining = append(remaining, providers[:i]...)
			remaining = append(remaining, providers[i+1:]...)
			ps.SetProviders(remaining)
			if active != nil && active.Name == name {
				e.runtimeConfigGen.Add(1)
				e.markBusySessionsRestartAfterTurnLocked()
			}
			break
		}
	}
}

func (e *Engine) cmdProvider(p Platform, msg *Message, args []string) {
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	switcher, ok := agent.(ProviderSwitcher)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderNotSupported))
		return
	}

	if len(args) == 0 {
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderProviderCard())
			return
		}

		providers, current, _ := e.providerSnapshot(agent)
		if current == nil && len(providers) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderNone))
			return
		}

		var sb strings.Builder
		if current != nil {
			sb.WriteString(fmt.Sprintf(e.i18n.T(MsgProviderCurrent), current.Name))
			sb.WriteString("\n\n")
		}
		sb.WriteString(e.i18n.T(MsgProviderListTitle))
		for _, prov := range providers {
			marker := "  "
			if current != nil && prov.Name == current.Name {
				marker = "▶ "
			}
			detail := prov.Name
			if prov.BaseURL != "" {
				detail += " (" + prov.BaseURL + ")"
			}
			if prov.Model != "" {
				detail += " [" + prov.Model + "]"
			}
			sb.WriteString(fmt.Sprintf("%s%s\n", marker, detail))
		}
		sb.WriteString("\n" + e.i18n.T(MsgProviderSwitchHint))
		e.reply(p, msg.ReplyCtx, sb.String())
		return
	}

	sub := matchSubCommand(strings.ToLower(args[0]), []string{
		"list", "add", "remove", "switch", "current", "clear", "reset", "none",
	})
	switch sub {
	case "list":
		providers, current, _ := e.providerSnapshot(agent)
		if len(providers) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderListEmpty))
			return
		}
		var sb strings.Builder
		sb.WriteString(e.i18n.T(MsgProviderListTitle))
		for _, prov := range providers {
			marker := "  "
			if current != nil && prov.Name == current.Name {
				marker = "▶ "
			}
			detail := prov.Name
			if prov.BaseURL != "" {
				detail += " (" + prov.BaseURL + ")"
			}
			if prov.Model != "" {
				detail += " [" + prov.Model + "]"
			}
			sb.WriteString(fmt.Sprintf("%s%s\n", marker, detail))
		}
		sb.WriteString("\n" + e.i18n.T(MsgProviderSwitchHint))
		e.reply(p, msg.ReplyCtx, sb.String())

	case "add":
		e.cmdProviderAdd(p, msg, switcher, args[1:])

	case "remove", "rm", "delete":
		e.cmdProviderRemove(p, msg, switcher, args[1:])

	case "switch":
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, "Usage: /provider switch <name>")
			return
		}
		e.switchProvider(p, msg, sessions, switcher, args[1])

	case "current":
		_, current, _ := e.providerSnapshot(agent)
		if current == nil {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderNone))
			return
		}
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderCurrent), current.Name))

	case "clear", "reset", "none":
		e.clearActiveProviderOnAgent(agent, sessions)
		e.cleanupInteractiveState(e.interactiveKeyForMessage(msg))
		{
			s := sessions.GetOrCreateActive(e.messageLaneKey(msg))
			s.SetAgentSessionID("", "")
			s.ClearHistory()
			s.SetActiveProvider("")
			sessions.Save()
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderCleared))

	default:
		e.switchProvider(p, msg, sessions, switcher, args[0])
	}
}

func (e *Engine) cmdProviderAdd(p Platform, msg *Message, switcher ProviderSwitcher, args []string) {
	if len(args) == 0 {
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderProviderAddCard(e.messageLaneKey(msg)))
			return
		}
		if _, ok := p.(InlineButtonSender); ok {
			if btns := e.providerAddPresetButtons(); len(btns) > 0 {
				e.replyWithButtons(p, msg.ReplyCtx,
					e.i18n.T(MsgProviderAddPickHint), btns)
				return
			}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderAddUsage))
		return
	}

	// "/provider add <preset_name>" (1 arg) — check if it matches a preset
	if len(args) == 1 {
		if e.tryProviderAddPreset(p, msg, switcher, args[0]) {
			return
		}
	}

	var prov ProviderConfig

	// Join args back; detect JSON (starts with '{') vs positional
	raw := strings.Join(args, " ")
	raw = strings.TrimSpace(raw)

	if strings.HasPrefix(raw, "{") {
		// JSON format: /provider add {"name":"relay","api_key":"sk-xxx",...}
		var jp struct {
			Name    string            `json:"name"`
			APIKey  string            `json:"api_key"`
			BaseURL string            `json:"base_url"`
			Model   string            `json:"model"`
			Env     map[string]string `json:"env"`
		}
		if err := json.Unmarshal([]byte(raw), &jp); err != nil {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderAddFailed), "invalid JSON: "+err.Error()))
			return
		}
		if jp.Name == "" {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderAddFailed), "\"name\" is required"))
			return
		}
		prov = ProviderConfig{Name: jp.Name, APIKey: jp.APIKey, BaseURL: jp.BaseURL, Model: jp.Model, Env: jp.Env}
	} else {
		// Positional: /provider add <name> <api_key> [base_url] [model]
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderAddUsage))
			return
		}
		prov.Name = args[0]
		prov.APIKey = args[1]
		if len(args) > 2 {
			prov.BaseURL = args[2]
		}
		if len(args) > 3 {
			prov.Model = args[3]
		}
	}

	agent, _ := switcher.(Agent)
	if e.addProviderOnAgent(agent, prov) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderAddFailed), fmt.Sprintf("provider %q already exists", prov.Name)))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderAdded), prov.Name, prov.Name))
}

func (e *Engine) cmdProviderRemove(p Platform, msg *Message, switcher ProviderSwitcher, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, "Usage: /provider remove <name>")
		return
	}
	name := args[0]

	agent, _ := switcher.(Agent)
	if !e.removeProviderOnAgent(agent, name) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderNotFound), name))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderRemoved), name))
}

// resetAllSessions resets the agent session ID and clears history for all
// active sessions. Used when the provider changes via the management API
// (where there is no single session key context).
func (e *Engine) resetAllSessions() {
	for _, s := range e.sessions.AllSessions() {
		s.SetAgentSessionID("", "")
		s.ClearHistory()
	}
	e.sessions.Save()
}

func (e *Engine) switchProvider(p Platform, msg *Message, sessions *SessionManager, switcher ProviderSwitcher, name string) {
	agent, _ := switcher.(Agent)
	if !e.switchProviderOnAgent(agent, sessions, name) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderNotFound), name))
		return
	}
	e.cleanupInteractiveState(e.interactiveKeyForMessage(msg))

	s := sessions.GetOrCreateActive(e.messageLaneKey(msg))
	s.SetAgentSessionID("", "")
	s.ClearHistory()
	// Persist the provider choice so that a subsequent --resume after a
	// cc-connect process restart can re-bind the agent's activeIdx; without
	// this the agent reverts to its default provider while the saved
	// agent_session_id keeps the conversation going, producing "model X
	// does not exist" errors against the wrong base_url. See cc-connect
	// internal task t-20260614-qp7xnl.
	s.SetActiveProvider(name)
	sessions.Save()

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderSwitched), name))
	if pinned := e.pinnedModelMissingFromProvider(s, switcher.GetActiveProvider()); pinned != "" && !pinnedModelServedElsewhere(switcher, pinned) {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgModelSessionPinNotOnProvider, pinned, name))
	}
}

// pinnedModelMissingFromProvider returns the model pinned on s under
// model_scope = "session" when provider lists its models and the pinned one
// is not among them, so a provider switch can warn instead of letting the
// next turn fail with an opaque upstream error. It returns "" when nothing is
// pinned, the scope is global, or the provider does not list its models.
func (e *Engine) pinnedModelMissingFromProvider(s *Session, provider *ProviderConfig) string {
	if !e.sessionModelScope() || s == nil || provider == nil || len(provider.Models) == 0 {
		return ""
	}
	pinned := strings.TrimSpace(s.GetModel())
	if pinned == "" || strings.EqualFold(pinned, strings.TrimSpace(provider.Model)) {
		return ""
	}
	for _, m := range provider.Models {
		if strings.EqualFold(pinned, strings.TrimSpace(m.Name)) ||
			(m.Alias != "" && strings.EqualFold(pinned, strings.TrimSpace(m.Alias))) {
			return ""
		}
	}
	return pinned
}

// pinnedModelServedElsewhere reports whether the agent resolves a pinned model
// to its own provider (PinnedModelProviderResolver) and some configured
// provider serves it, either by listing it or by a "<provider>/" prefix.
func pinnedModelServedElsewhere(switcher ProviderSwitcher, pinned string) bool {
	resolver, ok := switcher.(PinnedModelProviderResolver)
	if !ok || !resolver.ResolvesPinnedModelProvider() {
		return false
	}
	prefix, _, hasPrefix := strings.Cut(pinned, "/")
	for _, p := range switcher.ListProviders() {
		if p.Model == pinned || (hasPrefix && strings.EqualFold(p.Name, prefix)) {
			return true
		}
		for _, m := range p.Models {
			if m.Name == pinned {
				return true
			}
		}
	}
	return false
}

// handlePendingProviderAdd checks for a pending provider add state (from the
// card-driven add flow) and completes the add if the user sends the required input.
func (e *Engine) handlePendingProviderAdd(p Platform, msg *Message, content string, interactiveKey string) bool {
	if strings.HasPrefix(content, "/") {
		return false
	}
	if interactiveKey == "" {
		interactiveKey = e.interactiveKeyForMessage(msg)
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return false
	}
	state.mu.Lock()
	pa := state.pendingProviderAdd
	if pa == nil {
		state.mu.Unlock()
		return false
	}
	paCopy := *pa
	state.pendingProviderAdd = nil
	state.mu.Unlock()

	if _, ok := e.agent.(ProviderSwitcher); !ok {
		return false
	}

	var prov ProviderConfig
	switch paCopy.phase {
	case "preset":
		apiKey := strings.TrimSpace(content)
		if apiKey == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderAddUsage))
			return true
		}
		prov = ProviderConfig{
			Name:             paCopy.name,
			APIKey:           apiKey,
			BaseURL:          paCopy.baseURL,
			Model:            paCopy.model,
			CodexWireAPI:     paCopy.codexWireAPI,
			CodexHTTPHeaders: paCopy.codexHTTPHeaders,
		}
	case "other":
		fields := strings.Fields(content)
		if len(fields) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgProviderAddUsage))
			return true
		}
		prov.Name = fields[0]
		prov.APIKey = fields[1]
		if len(fields) > 2 {
			prov.BaseURL = fields[2]
		}
		if len(fields) > 3 {
			prov.Model = fields[3]
		}
	default:
		return false
	}

	if e.addProviderOnAgent(e.agent, prov) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderAddFailed), fmt.Sprintf("provider %q already exists", prov.Name)))
		return true
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgProviderAdded), prov.Name, prov.Name))
	return true
}

// setPendingProviderAdd stores a pending provider add state for the card-driven flow.
func (e *Engine) setPendingProviderAdd(sessionKey string, pa *pendingProviderAddState) {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[interactiveKey]
	if !ok {
		state = &interactiveState{}
		e.interactiveStates[interactiveKey] = state
	}
	e.interactiveMu.Unlock()
	state.mu.Lock()
	state.pendingProviderAdd = pa
	state.mu.Unlock()
}

// getPendingProviderAdd retrieves pending provider add state without removing it.
func (e *Engine) getPendingProviderAdd(sessionKey string) *pendingProviderAddState {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.pendingProviderAdd == nil {
		return nil
	}
	cp := *state.pendingProviderAdd
	return &cp
}

// providerAddPresetButtons builds inline keyboard rows for platforms
// that support InlineButtonSender but not full cards.
func (e *Engine) providerAddPresetButtons() [][]ButtonOption {
	agentType := e.agent.Name()
	presets, err := FetchProviderPresets()
	if err != nil || presets == nil || len(presets.Providers) == 0 {
		return nil
	}
	var rows [][]ButtonOption
	var row []ButtonOption
	for _, preset := range presets.Providers {
		if !preset.SupportsAgent(agentType) {
			continue
		}
		row = append(row, ButtonOption{
			Text: preset.DisplayName,
			Data: "cmd:/provider add " + preset.Name,
		})
		if len(row) == 2 {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// tryProviderAddPreset handles "/provider add <name>" with a single arg that
// matches a preset name — sets up the pending API key flow.
func (e *Engine) tryProviderAddPreset(p Platform, msg *Message, switcher ProviderSwitcher, presetName string) bool {
	agentType := e.agent.Name()
	presets, err := FetchProviderPresets()
	if err != nil || presets == nil {
		return false
	}
	for _, preset := range presets.Providers {
		if preset.Name != presetName {
			continue
		}
		ac := preset.AgentConfig(agentType)
		if ac == nil {
			continue
		}
		pa := &pendingProviderAddState{
			phase:     "preset",
			name:      preset.Name,
			baseURL:   ac.BaseURL,
			model:     ac.Model,
			inviteURL: preset.InviteURL,
		}
		if ac.CodexConfig != nil {
			pa.codexWireAPI = ac.CodexConfig.WireAPI
			pa.codexHTTPHeaders = ac.CodexConfig.HTTPHeaders
		}
		e.setPendingProviderAdd(e.messageLaneKey(msg), pa)
		displayName := preset.DisplayName
		if displayName == "" {
			displayName = preset.Name
		}
		prompt := fmt.Sprintf(e.i18n.T(MsgProviderAddApiKeyPrompt), displayName)
		if preset.InviteURL != "" {
			prompt += "\n\n" + fmt.Sprintf(e.i18n.T(MsgProviderAddInviteHint), preset.InviteURL)
		}
		e.reply(p, msg.ReplyCtx, prompt)
		return true
	}
	return false
}

// ──────────────────────────────────────────────────────────────
// Helpers
// ──────────────────────────────────────────────────────────────

// SendToSession sends a message to an active session from an external caller (API/CLI).
// If sessionKey is empty, it picks the first active session.
func (e *Engine) SendToSession(sessionKey, message string) error {
	return e.SendToSessionWithAttachments(sessionKey, message, nil, nil, nil, false)
}

// SendOptions controls optional behavior for external send callers.
type SendOptions struct {
	WorkDir string
	AtUsers []string
	AtAll   bool
}

func (e *Engine) SendToSessionWithAttachments(sessionKey, message string, images []ImageAttachment, files []FileAttachment, atUsers []string, atAll bool) error {
	return e.SendToSessionWithOptions(sessionKey, message, images, files, SendOptions{AtUsers: atUsers, AtAll: atAll})
}

func (e *Engine) SendToSessionWithOptions(sessionKey, message string, images []ImageAttachment, files []FileAttachment, opts SendOptions) error {
	if strings.TrimSpace(opts.WorkDir) != "" {
		workDir, useWorkDirSession, err := e.resolveSendWorkDir(opts.WorkDir)
		if err != nil {
			return err
		}
		if useWorkDirSession {
			return e.SendToSessionInWorkDir(sessionKey, message, images, files, workDir, opts.AtUsers, opts.AtAll)
		}
	}

	state, p, replyCtx, err := e.resolveOutboundSessionTarget(sessionKey, len(images) > 0 || len(files) > 0)
	if err != nil {
		return err
	}

	if message == "" && len(images) == 0 && len(files) == 0 {
		return fmt.Errorf("message or attachment is required")
	}
	if (len(images) > 0 || len(files) > 0) && !e.attachmentSendEnabled {
		return ErrAttachmentSendDisabled
	}

	var imageSender ImageSender
	if len(images) > 0 {
		var ok bool
		imageSender, ok = p.(ImageSender)
		if !ok {
			return fmt.Errorf("platform %s: %w", p.Name(), ErrNotSupported)
		}
	}

	var fileSender FileSender
	if len(files) > 0 {
		var ok bool
		fileSender, ok = p.(FileSender)
		if !ok {
			return fmt.Errorf("platform %s: %w", p.Name(), ErrNotSupported)
		}
	}

	if message != "" {
		if err := e.waitOutgoing(p); err != nil {
			return err
		}
		// Use AtMentionSender when @users specified and platform supports it
		sendCtx, cancel := e.platformCallContext()
		var err error
		if len(opts.AtUsers) > 0 || opts.AtAll {
			if atSender, ok := p.(AtMentionSender); ok {
				err = atSender.ReplyWithAt(sendCtx, replyCtx, message, opts.AtUsers, opts.AtAll)
			} else {
				err = p.Send(sendCtx, replyCtx, message)
			}
		} else {
			err = p.Send(sendCtx, replyCtx, message)
		}
		cancel()
		if err != nil {
			return err
		}
		if state != nil {
			state.mu.Lock()
			state.sideText = strings.TrimSpace(message)
			state.mu.Unlock()
		}
	}
	if err := e.sendImages(p, replyCtx, imageSender, images); err != nil {
		return err
	}
	for _, file := range files {
		if err := e.waitOutgoing(p); err != nil {
			return err
		}
		if err := fileSender.SendFile(e.ctx, replyCtx, file); err != nil {
			return err
		}
	}
	return nil
}

type sendTarget struct {
	state      *interactiveState
	platform   Platform
	replyCtx   any
	sessionKey string
}

func (e *Engine) SendToSessionInWorkDir(sessionKey, message string, images []ImageAttachment, files []FileAttachment, workDir string, atUsers []string, atAll bool) error {
	if message == "" && len(images) == 0 && len(files) == 0 {
		return fmt.Errorf("message or attachment is required")
	}
	if (len(images) > 0 || len(files) > 0) && !e.attachmentSendEnabled {
		return ErrAttachmentSendDisabled
	}

	target, err := e.resolveSendTarget(sessionKey, len(images) > 0 || len(files) > 0)
	if err != nil {
		return err
	}
	if target.platform == nil {
		return fmt.Errorf("no active session found (key=%q)", sessionKey)
	}

	_, sessions, err := e.getOrCreateWorkspaceAgent(workDir)
	if err != nil {
		return err
	}
	session := sessions.NewSession(target.sessionKey, "send")
	if message != "" {
		session.AddHistory("assistant", message)
	}
	sessions.Save()
	e.bindSendWorkDir(target.sessionKey, workDir)

	var imageSender ImageSender
	if len(images) > 0 {
		var ok bool
		imageSender, ok = target.platform.(ImageSender)
		if !ok {
			return fmt.Errorf("platform %s: %w", target.platform.Name(), ErrNotSupported)
		}
	}

	var fileSender FileSender
	if len(files) > 0 {
		var ok bool
		fileSender, ok = target.platform.(FileSender)
		if !ok {
			return fmt.Errorf("platform %s: %w", target.platform.Name(), ErrNotSupported)
		}
	}

	if message != "" {
		if err := e.waitOutgoing(target.platform); err != nil {
			return err
		}
		sendCtx, cancel := e.platformCallContext()
		var err error
		if len(atUsers) > 0 || atAll {
			if atSender, ok := target.platform.(AtMentionSender); ok {
				err = atSender.ReplyWithAt(sendCtx, target.replyCtx, message, atUsers, atAll)
			} else {
				err = target.platform.Send(sendCtx, target.replyCtx, message)
			}
		} else {
			err = target.platform.Send(sendCtx, target.replyCtx, message)
		}
		cancel()
		if err != nil {
			return err
		}
		if target.state != nil {
			target.state.mu.Lock()
			target.state.sideText = strings.TrimSpace(message)
			target.state.mu.Unlock()
		}
	}
	if err := e.sendImages(target.platform, target.replyCtx, imageSender, images); err != nil {
		return err
	}
	for _, file := range files {
		if err := e.waitOutgoing(target.platform); err != nil {
			return err
		}
		if err := fileSender.SendFile(e.ctx, target.replyCtx, file); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) resolveSendTarget(sessionKey string, attachments bool) (sendTarget, error) {
	// External sends address the chat's current foreground conversation, not a
	// lane that /bg moved to the background.
	sessionKey = e.foregroundLaneKeyForSession(sessionKey)
	e.interactiveMu.Lock()

	resolvedSessionKey := sessionKey
	var state *interactiveState
	if sessionKey != "" {
		state = e.interactiveStates[sessionKey]
		if state == nil && e.multiWorkspace {
			if iKey := e.interactiveKeyForSessionKeyLocked(sessionKey); iKey != sessionKey {
				state = e.interactiveStates[iKey]
			}
		}
	} else if len(e.interactiveStates) == 1 {
		for key, s := range e.interactiveStates {
			resolvedSessionKey = key
			state = s
			break
		}
	} else if len(e.interactiveStates) > 1 && attachments {
		e.interactiveMu.Unlock()
		return sendTarget{}, fmt.Errorf("multiple active sessions; must specify --session to send attachments")
	} else {
		for key, s := range e.interactiveStates {
			resolvedSessionKey = key
			state = s
			break
		}
	}
	e.interactiveMu.Unlock()

	var p Platform
	var replyCtx any
	if state != nil {
		state.mu.Lock()
		p = state.platform
		replyCtx = state.replyCtx
		state.mu.Unlock()
	}

	if p == nil && resolvedSessionKey != "" {
		strippedKey := resolvedSessionKey
		platformName := ""
		if idx := strings.Index(strippedKey, ":"); idx > 0 {
			platformName = strippedKey[:idx]
		}
		var targetPlatform Platform
		for _, candidate := range e.platformSnapshot() {
			if candidate.Name() == platformName {
				targetPlatform = candidate
				break
			}
		}
		if targetPlatform == nil {
			for _, candidate := range e.platformSnapshot() {
				needle := ":" + candidate.Name() + ":"
				if idx := strings.Index(strippedKey, needle); idx >= 0 {
					targetPlatform = candidate
					strippedKey = strippedKey[idx+1:]
					break
				}
			}
		}
		if targetPlatform != nil {
			rc, ok := targetPlatform.(ReplyContextReconstructor)
			if !ok {
				return sendTarget{}, fmt.Errorf("platform %q does not support proactive messaging", targetPlatform.Name())
			}
			baseKey := BaseKeyForLaneKey(strippedKey)
			reconstructed, err := rc.ReconstructReplyCtx(baseKey)
			if err != nil {
				return sendTarget{}, fmt.Errorf("reconstruct reply context: %w", err)
			}
			p = targetPlatform
			replyCtx = reconstructed
			resolvedSessionKey = baseKey
		}
	}

	return sendTarget{
		state:      state,
		platform:   p,
		replyCtx:   replyCtx,
		sessionKey: resolvedSessionKey,
	}, nil
}

func (e *Engine) resolveSendWorkDir(workDir string) (string, bool, error) {
	current := e.currentSendWorkDir()
	target, err := normalizeSendWorkDir(workDir, current)
	if err != nil {
		return "", false, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", false, fmt.Errorf("work_dir %q: %w", target, err)
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("work_dir %q is not a directory", target)
	}

	if current != "" {
		if normalizedCurrent, err := normalizeSendWorkDir(current, ""); err == nil && normalizedCurrent == target {
			return target, false, nil
		}
	}
	return target, true, nil
}

func (e *Engine) currentSendWorkDir() string {
	if e.agent != nil {
		if wd, ok := e.agent.(interface{ GetWorkDir() string }); ok {
			if dir := strings.TrimSpace(wd.GetWorkDir()); dir != "" {
				return dir
			}
		}
	}
	if strings.TrimSpace(e.baseWorkDir) != "" {
		return strings.TrimSpace(e.baseWorkDir)
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return ""
}

func normalizeSendWorkDir(workDir, base string) (string, error) {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		return "", fmt.Errorf("work_dir is required")
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		if dir == "~" {
			dir = home
		} else {
			dir = filepath.Join(home, strings.TrimPrefix(dir, "~/"))
		}
	}
	if !filepath.IsAbs(dir) {
		if strings.TrimSpace(base) == "" {
			var err error
			base, err = os.Getwd()
			if err != nil {
				return "", fmt.Errorf("resolve current directory: %w", err)
			}
		}
		dir = filepath.Join(base, dir)
	}
	abs, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return "", err
	}
	return abs, nil
}

// SendTTSToSession synthesizes and sends a voice message to an active session.
// It is used by the local API/CLI so agents can call `cc-connect send --tts`.
func (e *Engine) SendTTSToSession(sessionKey, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("tts text is required")
	}
	_, p, replyCtx, err := e.resolveOutboundSessionTarget(sessionKey, false)
	if err != nil {
		return err
	}
	return e.synthesizeAndSendTTS(p, replyCtx, text)
}

// SendAudiosToSession routes outbound audio attachments to the
// platform's AudioSender (native voice bubble + transcoding) when
// supported, falling back to FileSender otherwise. Used by
// `cc-connect send --audio`. Mirrors SendToSessionWithAttachments for
// audio-typed clips so they don't get dispatched as generic files.
func (e *Engine) SendAudiosToSession(sessionKey string, audios []FileAttachment) error {
	if len(audios) == 0 {
		return nil
	}
	_, p, replyCtx, err := e.resolveOutboundSessionTarget(sessionKey, true)
	if err != nil {
		return err
	}
	if !e.attachmentSendEnabled {
		return ErrAttachmentSendDisabled
	}

	audioSender, audioOK := p.(AudioSender)
	fileSender, fileOK := p.(FileSender)
	if !audioOK && !fileOK {
		return fmt.Errorf("platform %s: %w", p.Name(), ErrNotSupported)
	}

	for _, a := range audios {
		if err := e.waitOutgoing(p); err != nil {
			return err
		}
		format := audioFormatHint(a)
		if audioOK {
			if err := audioSender.SendAudio(e.ctx, replyCtx, a.Data, format); err != nil {
				return err
			}
			continue
		}
		// Fallback: platform has no AudioSender. Send as a plain file so
		// the user still receives the clip — but warn so operators know
		// the native voice bubble was unavailable.
		slog.Warn("send: platform has no AudioSender, falling back to SendFile",
			"platform", p.Name(), "file_name", a.FileName, "format", format)
		if err := fileSender.SendFile(e.ctx, replyCtx, a); err != nil {
			return err
		}
	}
	return nil
}

// SendVideosToSession routes outbound video attachments to the
// platform's VideoSender (native video bubble) when supported, falling
// back to FileSender otherwise. Used by `cc-connect send --video`.
func (e *Engine) SendVideosToSession(sessionKey string, videos []FileAttachment) error {
	if len(videos) == 0 {
		return nil
	}
	_, p, replyCtx, err := e.resolveOutboundSessionTarget(sessionKey, true)
	if err != nil {
		return err
	}
	if !e.attachmentSendEnabled {
		return ErrAttachmentSendDisabled
	}

	videoSender, videoOK := p.(VideoSender)
	fileSender, fileOK := p.(FileSender)
	if !videoOK && !fileOK {
		return fmt.Errorf("platform %s: %w", p.Name(), ErrNotSupported)
	}

	for _, v := range videos {
		if err := e.waitOutgoing(p); err != nil {
			return err
		}
		format := videoFormatHint(v)
		if videoOK {
			if err := videoSender.SendVideo(e.ctx, replyCtx, v.Data, format, v.FileName); err != nil {
				return err
			}
			continue
		}
		slog.Warn("send: platform has no VideoSender, falling back to SendFile",
			"platform", p.Name(), "file_name", v.FileName, "format", format)
		if err := fileSender.SendFile(e.ctx, replyCtx, v); err != nil {
			return err
		}
	}
	return nil
}

// audioFormatHint extracts the short format hint (e.g. "mp3", "opus")
// from a FileAttachment. Filename extension wins over MIME type because
// the CLI-uploaded name is more reliable than detected MIME (raw
// audio bytes often sniff to application/octet-stream).
func audioFormatHint(a FileAttachment) string {
	if ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(a.FileName), ".")); ext != "" {
		return ext
	}
	if a.MimeType != "" {
		// "audio/mpeg" -> "mpeg"; "audio/ogg; codecs=opus" -> "ogg"
		mt := strings.ToLower(a.MimeType)
		if i := strings.Index(mt, ";"); i >= 0 {
			mt = mt[:i]
		}
		if i := strings.Index(mt, "/"); i >= 0 {
			return strings.TrimSpace(mt[i+1:])
		}
	}
	return ""
}

// videoFormatHint mirrors audioFormatHint for video clips.
func videoFormatHint(v FileAttachment) string {
	return audioFormatHint(v)
}

func (e *Engine) resolveOutboundSessionTarget(sessionKey string, hasAttachments bool) (*interactiveState, Platform, any, error) {
	// External sends address the chat's current foreground conversation.
	sessionKey = e.foregroundLaneKeyForSession(sessionKey)
	e.interactiveMu.Lock()

	var state *interactiveState
	if sessionKey != "" {
		state = e.interactiveStates[sessionKey]
		if state == nil && e.multiWorkspace {
			// We already hold interactiveMu, so call the *Locked variant
			// to avoid a self-deadlock on the non-reentrant mutex.
			if iKey := e.interactiveKeyForSessionKeyLocked(sessionKey); iKey != sessionKey {
				state = e.interactiveStates[iKey]
			}
		}
	} else if len(e.interactiveStates) == 1 {
		// Single session: use it when no sessionKey is provided (backward compatible)
		for _, s := range e.interactiveStates {
			state = s
			break
		}
	} else if len(e.interactiveStates) > 1 && hasAttachments {
		// Multiple sessions with attachments but no explicit sessionKey: ambiguous
		e.interactiveMu.Unlock()
		return nil, nil, nil, fmt.Errorf("multiple active sessions; must specify --session to send attachments")
	} else {
		// Multiple sessions but text-only: pick the first (legacy behavior)
		for _, s := range e.interactiveStates {
			state = s
			break
		}
	}
	e.interactiveMu.Unlock()

	var p Platform
	var replyCtx any
	if state != nil {
		state.mu.Lock()
		p = state.platform
		replyCtx = state.replyCtx
		state.mu.Unlock()
	}

	if p == nil && sessionKey != "" {
		strippedKey := sessionKey
		platformName := ""
		if idx := strings.Index(strippedKey, ":"); idx > 0 {
			platformName = strippedKey[:idx]
		}
		var targetPlatform Platform
		for _, candidate := range e.platformSnapshot() {
			if candidate.Name() == platformName {
				targetPlatform = candidate
				break
			}
		}
		// Fallback: multi-workspace mode may prefix the session key with the
		// workspace path (same heuristic as ExecuteCronJob / ExecuteHeartbeat).
		if targetPlatform == nil {
			for _, candidate := range e.platformSnapshot() {
				needle := ":" + candidate.Name() + ":"
				if idx := strings.Index(strippedKey, needle); idx >= 0 {
					targetPlatform = candidate
					strippedKey = strippedKey[idx+1:]
					break
				}
			}
		}
		if targetPlatform != nil {
			rc, ok := targetPlatform.(ReplyContextReconstructor)
			if !ok {
				return nil, nil, nil, fmt.Errorf("platform %q does not support proactive messaging", targetPlatform.Name())
			}
			reconstructed, err := rc.ReconstructReplyCtx(BaseKeyForLaneKey(strippedKey))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("reconstruct reply context: %w", err)
			}
			p = targetPlatform
			replyCtx = reconstructed
		}
	}

	if p == nil {
		return nil, nil, nil, fmt.Errorf("no active session found (key=%q)", sessionKey)
	}
	return state, p, replyCtx, nil
}

// sendPermissionPrompt sends a permission prompt with interactive buttons when
// the platform supports them. Fallback chain: InlineButtonSender → CardSender → plain text.
func (e *Engine) sendPermissionPrompt(p Platform, replyCtx any, prompt, toolName, toolInput, callbackID string, label ...string) {
	e.hooks.Emit(HookEvent{
		Event:    HookEventPermissionRequested,
		Platform: p.Name(),
		Content:  prompt,
		Extra:    map[string]any{"tool_name": toolName},
	})

	prefix := ""
	if len(label) > 0 {
		prefix = strings.TrimSpace(label[0])
	}
	outboundPrompt := prompt
	if prefix != "" && !strings.HasPrefix(outboundPrompt, prefix) {
		outboundPrompt = prefix + "\n\n" + outboundPrompt
	}

	// Try inline buttons first (Telegram)
	if bs, ok := p.(InlineButtonSender); ok {
		buttonPrefix := "perm:"
		if scoped, ok := p.(ScopedPermissionButtons); ok && scoped.SupportsScopedPermissionButtons() && callbackID != "" {
			buttonPrefix += callbackID + ":"
		}
		buttons := [][]ButtonOption{
			{
				{Text: e.i18n.T(MsgPermBtnAllow), Data: buttonPrefix + "allow"},
				{Text: e.i18n.T(MsgPermBtnDeny), Data: buttonPrefix + "deny"},
			},
			{
				{Text: e.i18n.T(MsgPermBtnAllowAll), Data: buttonPrefix + "allow_all"},
			},
		}
		if err := e.waitOutgoing(p); err != nil {
			slog.Warn("sendPermissionPrompt: outgoing wait cancelled", "platform", p.Name(), "error", err)
			return
		}
		if err := bs.SendWithButtons(e.ctx, replyCtx, outboundPrompt, buttons); err == nil {
			return
		} else {
			slog.Warn("sendPermissionPrompt: inline buttons failed, falling back", "error", err)
		}
	}

	// Try card with buttons (Feishu/Lark)
	if supportsCards(p) {
		body := fmt.Sprintf(e.i18n.T(MsgPermCardBody), toolName, toolInput)
		if prefix != "" {
			body = prefix + "\n\n" + body
		}
		extra := func(label, color string) map[string]string {
			return map[string]string{
				"perm_request_id": callbackID,
				"perm_label":      label,
				"perm_color":      color,
				"perm_body":       body,
			}
		}
		allowBtn := CardButton{Text: e.i18n.T(MsgPermBtnAllow), Type: "primary", Value: "perm:allow",
			Extra: extra("✅ "+e.i18n.T(MsgPermBtnAllow), "green")}
		denyBtn := CardButton{Text: e.i18n.T(MsgPermBtnDeny), Type: "danger", Value: "perm:deny",
			Extra: extra("❌ "+e.i18n.T(MsgPermBtnDeny), "red")}
		allowAllBtn := CardButton{Text: e.i18n.T(MsgPermBtnAllowAll), Type: "default", Value: "perm:allow_all",
			Extra: extra("✅ "+e.i18n.T(MsgPermBtnAllowAll), "green")}

		card := NewCard().
			Title(e.i18n.T(MsgPermCardTitle), "orange").
			Markdown(body).
			ButtonsEqual(allowBtn, denyBtn).
			Buttons(allowAllBtn)
		if prefix == "" {
			card.Note(e.i18n.T(MsgPermCardNote))
		}
		e.sendWithCard(p, replyCtx, card.Build())
		return
	}

	e.send(p, replyCtx, outboundPrompt)
}

// sendAskQuestionPrompt renders one question (by index) from the AskUserQuestion list.
// qIdx is the 0-based index of the question to display.
func (e *Engine) sendAskQuestionPrompt(p Platform, replyCtx any, questions []UserQuestion, qIdx int, requestID ...string) {
	if qIdx >= len(questions) {
		return
	}
	q := questions[qIdx]
	// The first ID scopes button callbacks. A second ID requests a
	// quoteable text prompt for platforms whose cards cannot be quoted.
	var quoteID string
	if len(requestID) > 1 {
		quoteID = requestID[1]
	}
	total := len(questions)
	answerValue := func(option int) string {
		if len(requestID) > 0 && requestID[0] != "" {
			return fmt.Sprintf("askq:%s:%d:%d", requestID[0], qIdx, option)
		}
		return fmt.Sprintf("askq:%d:%d", qIdx, option)
	}

	titleSuffix := ""
	if total > 1 {
		titleSuffix = fmt.Sprintf(" (%d/%d)", qIdx+1, total)
	}

	// Try card (Feishu/Lark)
	if quoteID == "" && supportsCards(p) {
		cb := NewCard().Title(e.i18n.T(MsgAskQuestionTitle)+titleSuffix, "blue")
		body := "**" + q.Question + "**"
		if q.MultiSelect {
			// For multiSelect, buttons would resolve on the first click and prevent
			// selecting multiple options. Render options as a numbered text list
			// instead, and instruct the user to reply with comma-separated numbers.
			body += e.i18n.T(MsgAskQuestionMulti) + "\n\n"
			for i, opt := range q.Options {
				body += fmt.Sprintf("%d. **%s**", i+1, opt.Label)
				if opt.Description != "" {
					body += " — " + opt.Description
				}
				if isCustomAnswerOption(opt) {
					body += " — " + e.i18n.T(MsgAskQuestionCustomInput)
				}
				body += "\n"
			}
			cb.Markdown(body)
			cb.Note(e.i18n.T(MsgAskQuestionNoteMulti))
		} else {
			// Single-select path. Issue #1658: rendering each option as a
			// column_set row (description column + button column) looked right
			// on Feishu desktop but the button clicks never dispatched on
			// Feishu mobile, and even on desktop the column_set > column >
			// button layout was reported as unreliable. Permission cards use a
			// flat action row (tag:"action") and their cmd: clicks dispatch
			// reliably on both desktop and mobile. So mirror that pattern:
			// description as markdown, then a per-option action row with a
			// single button. Each click carries the askq:qIdx:optIdx value
			// plus askq_label/askq_question extras so the Feishu callback
			// handler can render the post-answer card. The Note still tells
			// users how to fall back to numeric/text input if their client
			// happens to ignore the button row.
			cb.Markdown(body)
			for i, opt := range q.Options {
				desc := opt.Label
				if opt.Description != "" {
					desc += " — " + opt.Description
				}
				if isCustomAnswerOption(opt) {
					cb.Markdown("**" + desc + "** — " + e.i18n.T(MsgAskQuestionCustomInput))
					continue
				}
				answerData := answerValue(i + 1)
				cb.Markdown("**" + desc + "**")
				cb.Buttons(CardButton{
					Text:  opt.Label,
					Type:  "primary",
					Value: answerData,
					Extra: map[string]string{
						"askq_label":    opt.Label,
						"askq_question": q.Question,
					},
				})
			}
			cb.Note(e.i18n.T(MsgAskQuestionNote))
		}
		e.sendWithCard(p, replyCtx, cb.Build())
		return
	}

	// A multi-select button would submit the first choice immediately. Show
	// numbered text choices so the user can reply with several numbers.
	if bs, ok := p.(InlineButtonSender); ok && !q.MultiSelect && quoteID == "" {
		var textBuf strings.Builder
		textBuf.WriteString("❓ *")
		textBuf.WriteString(q.Question)
		textBuf.WriteString("*")
		textBuf.WriteString(titleSuffix)
		if q.MultiSelect {
			textBuf.WriteString(e.i18n.T(MsgAskQuestionMulti))
		}
		hasDesc := false
		for _, opt := range q.Options {
			if opt.Description != "" || isCustomAnswerOption(opt) {
				hasDesc = true
				break
			}
		}
		if hasDesc {
			textBuf.WriteString("\n")
			for i, opt := range q.Options {
				textBuf.WriteString(fmt.Sprintf("\n*%d. %s*", i+1, opt.Label))
				if opt.Description != "" {
					textBuf.WriteString(" — ")
					textBuf.WriteString(opt.Description)
				}
			}
			textBuf.WriteString("\n")
		}
		var rows [][]ButtonOption
		for i, opt := range q.Options {
			if isCustomAnswerOption(opt) {
				continue
			}
			rows = append(rows, []ButtonOption{{Text: opt.Label, Data: answerValue(i + 1)}})
		}
		if len(rows) != len(q.Options) {
			textBuf.WriteString("\n")
			textBuf.WriteString(e.i18n.T(MsgAskQuestionCustomInput))
		}
		if err := e.waitOutgoing(p); err != nil {
			slog.Warn("sendAskQuestionPrompt: outgoing wait cancelled", "platform", p.Name(), "error", err)
			return
		}
		if err := bs.SendWithButtons(e.ctx, replyCtx, textBuf.String(), rows); err == nil {
			return
		}
	}

	// Plain text fallback
	var sb strings.Builder
	if quoteID != "" {
		sb.WriteString(questionQuoteMarker(quoteID, qIdx) + " **")
	} else {
		sb.WriteString("❓ **")
	}
	sb.WriteString(q.Question)
	sb.WriteString("**")
	sb.WriteString(titleSuffix)
	if q.MultiSelect {
		sb.WriteString(e.i18n.T(MsgAskQuestionMulti))
	}
	sb.WriteString("\n\n")
	for i, opt := range q.Options {
		sb.WriteString(fmt.Sprintf("%d. **%s**", i+1, opt.Label))
		if opt.Description != "" {
			sb.WriteString(" — ")
			sb.WriteString(opt.Description)
		}
		if isCustomAnswerOption(opt) {
			sb.WriteString(" — ")
			sb.WriteString(e.i18n.T(MsgAskQuestionCustomInput))
		}
		sb.WriteString("\n")
	}
	note := MsgAskQuestionNote
	if quoteID != "" {
		note = MsgAskQuestionQuoteNote
	} else if q.MultiSelect {
		note = MsgAskQuestionNoteMulti
	}
	sb.WriteString("\n")
	sb.WriteString(e.i18n.T(note))
	e.send(p, replyCtx, sb.String())
}

// waitOutgoing blocks on the per-platform outgoing rate limiter when enabled.
func (e *Engine) waitOutgoing(p Platform) error {
	if e.outgoingRL == nil {
		return nil
	}
	return e.outgoingRL.Wait(e.ctx, p.Name())
}

func (e *Engine) renderOutgoingContentForWorkspace(p Platform, content, workspaceDir string) string {
	if strings.TrimSpace(content) == "" {
		return content
	}
	return TransformLocalReferences(content, e.references, e.agent.Name(), p.Name(), workspaceDir)
}

func (e *Engine) sendWithErrorForWorkspace(p Platform, replyCtx any, content, workspaceDir string) error {
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return err
	}
	content = e.renderOutgoingContentForWorkspace(p, content, workspaceDir)
	return e.sendAlreadyRenderedWithError(p, replyCtx, content)
}

func (e *Engine) sendForWorkspace(p Platform, replyCtx any, content, workspaceDir string) {
	_ = e.sendWithErrorForWorkspace(p, replyCtx, content, workspaceDir)
}

func (e *Engine) renderCardForPlatform(p Platform, card *Card) *Card {
	return e.renderCardForPlatformWorkspace(p, card, "")
}

func (e *Engine) renderCardForPlatformWorkspace(p Platform, card *Card, workspaceDir string) *Card {
	if card == nil {
		return nil
	}
	out := &Card{}
	if card.Header != nil {
		h := *card.Header
		out.Header = &h
	}
	out.Elements = make([]CardElement, 0, len(card.Elements))
	for _, elem := range card.Elements {
		switch v := elem.(type) {
		case CardMarkdown:
			content := v.Content
			if workspaceDir != "" {
				content = e.renderOutgoingContentForWorkspace(p, v.Content, workspaceDir)
			}
			out.Elements = append(out.Elements, CardMarkdown{Content: content})
		case CardNote:
			text := v.Text
			if workspaceDir != "" {
				text = e.renderOutgoingContentForWorkspace(p, v.Text, workspaceDir)
			}
			out.Elements = append(out.Elements, CardNote{Text: text, Tag: v.Tag})
		case CardListItem:
			text := v.Text
			if workspaceDir != "" {
				text = e.renderOutgoingContentForWorkspace(p, v.Text, workspaceDir)
			}
			out.Elements = append(out.Elements, CardListItem{
				Text:     text,
				BtnText:  v.BtnText,
				BtnType:  v.BtnType,
				BtnValue: v.BtnValue,
				Extra:    v.Extra,
			})
		default:
			out.Elements = append(out.Elements, elem)
		}
	}
	return out
}

// sendWithError applies outgoing rate limiting and p.Send. It logs wait
// cancellation and platform failures, and returns a non-nil error on either.
func (e *Engine) sendWithError(p Platform, replyCtx any, content string) error {
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return err
	}
	return e.sendAlreadyRenderedWithError(p, replyCtx, content)
}

// platformCallContext derives the deadline for a single platform round-trip
// from the engine context.
func (e *Engine) platformCallContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(e.ctx, platformSendTimeout)
}

// logPlatformSendError records a failed platform call. A call that failed
// because its own deadline expired is reported as delivery-unknown rather than
// as a failure: the platform may have accepted the message and only been slow
// to answer, so a retry can duplicate it.
func logPlatformSendError(op string, p Platform, ctxErr, err error, contentLen int) {
	if ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			slog.Warn("platform "+op+" outcome unknown: deadline expired; the platform may still have delivered it, a retry can duplicate the message",
				"platform", p.Name(), "error", err, "content_len", contentLen)
			return
		}
		slog.Warn("platform "+op+" interrupted by shutdown; outcome unknown",
			"platform", p.Name(), "error", err, "content_len", contentLen)
		return
	}
	// Check for context_token missing error (common for Weixin platform)
	if strings.Contains(err.Error(), "missing context_token") {
		slog.Error("platform send failed: context_token missing",
			"platform", p.Name(),
			"error", err,
			"content_len", contentLen,
			"hint", "user needs to send a message to the bot first so a context_token can be captured")
		return
	}
	slog.Error("platform send failed", "platform", p.Name(), "error", err, "content_len", contentLen)
}

func (e *Engine) sendAlreadyRenderedWithError(p Platform, replyCtx any, content string) error {
	start := time.Now()
	ctx, cancel := e.platformCallContext()
	defer cancel()
	if err := p.Send(ctx, replyCtx, content); err != nil {
		logPlatformSendError("send", p, ctx.Err(), err, len(content))
		return err
	}
	if elapsed := time.Since(start); elapsed >= slowPlatformSend {
		slog.Warn("slow platform send", "platform", p.Name(), "elapsed", elapsed, "content_len", len(content))
	}
	return nil
}

// send wraps p.Send with error logging, slow-operation warnings, and outgoing rate limiting.
func (e *Engine) send(p Platform, replyCtx any, content string) {
	_ = e.sendWithError(p, replyCtx, content)
}

// sendRaw sends content without local-reference rendering. This is used for raw
// tool outputs, where preserving the original text is preferable to applying the
// agent-facing reference display transform.
func (e *Engine) sendRaw(p Platform, replyCtx any, content string) {
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return
	}
	_ = e.sendAlreadyRenderedWithError(p, replyCtx, content)
}

// drainEvents discards any buffered events from the channel.
// Called before a new turn to prevent stale events from a previous turn's
// agent process from being mistaken for the new turn's response.
func drainEvents(ch <-chan Event) {
	drained := 0
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				// Channel is closed; stop immediately to avoid an infinite loop.
				return
			}
			drained++
		default:
			if drained > 0 {
				slog.Warn("drained stale events from previous turn", "count", drained)
			}
			return
		}
	}
}

// replyWithError applies outgoing rate limiting and p.Reply.
func (e *Engine) replyWithError(p Platform, replyCtx any, content string) error {
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return err
	}
	start := time.Now()
	ctx, cancel := e.platformCallContext()
	defer cancel()
	if err := p.Reply(ctx, replyCtx, content); err != nil {
		logPlatformSendError("reply", p, ctx.Err(), err, len(content))
		return err
	}
	if elapsed := time.Since(start); elapsed >= slowPlatformSend {
		slog.Warn("slow platform reply", "platform", p.Name(), "elapsed", elapsed, "content_len", len(content))
	}
	return nil
}

// reply wraps p.Reply with error logging, slow-operation warnings, and outgoing rate limiting.
func (e *Engine) reply(p Platform, replyCtx any, content string) {
	_ = e.replyWithError(p, replyCtx, content)
}

// replyWithButtons sends a reply with inline buttons if the platform supports it,
// otherwise falls back to plain text reply.
func (e *Engine) replyWithButtons(p Platform, replyCtx any, content string, buttons [][]ButtonOption) {
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return
	}
	if bs, ok := p.(InlineButtonSender); ok {
		if err := bs.SendWithButtons(e.ctx, replyCtx, content, buttons); err == nil {
			return
		}
	}
	e.reply(p, replyCtx, content)
}

func supportsCards(p Platform) bool {
	_, ok := p.(CardSender)
	return ok
}

// replyWithCard sends a structured card via CardSender.
// For platforms without card support, renders as plain text (no intermediate fallback).
func (e *Engine) replyWithCard(p Platform, replyCtx any, card *Card) {
	if card == nil {
		slog.Error("replyWithCard: nil card", "platform", p.Name())
		return
	}
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return
	}
	if cs, ok := p.(CardSender); ok {
		rendered := e.renderCardForPlatform(p, card)
		if err := cs.ReplyCard(e.ctx, replyCtx, rendered); err != nil {
			slog.Error("card reply failed", "platform", p.Name(), "error", err)
		}
		return
	}
	e.reply(p, replyCtx, e.renderCardForPlatform(p, card).RenderText())
}

// sendWithCard sends a card as a new message (not a reply).
func (e *Engine) sendWithCard(p Platform, replyCtx any, card *Card) {
	if card == nil {
		slog.Error("sendWithCard: nil card", "platform", p.Name())
		return
	}
	if err := e.waitOutgoing(p); err != nil {
		slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
		return
	}
	if cs, ok := p.(CardSender); ok {
		rendered := e.renderCardForPlatform(p, card)
		if err := cs.SendCard(e.ctx, replyCtx, rendered); err != nil {
			slog.Error("card send failed", "platform", p.Name(), "error", err)
		}
		return
	}
	e.send(p, replyCtx, e.renderCardForPlatform(p, card).RenderText())
}

// ──────────────────────────────────────────────────────────────
// Card navigation (in-place card updates)
// ──────────────────────────────────────────────────────────────

// handleCardNav is called by platforms that support in-place card updates.
// It routes nav: and act: prefixed actions to the appropriate render function.
func (e *Engine) handleCardNav(action string, sessionKey string) *Card {
	// Legacy adapters cannot identify the clicker. Never treat the card's
	// embedded session owner as the actor; identity-dependent actions fail
	// closed below until the adapter implements UserAwareCardNavigable.
	return e.handleCardNavForUser(action, sessionKey, "")
}

func (e *Engine) handleCardNavForUser(action, sessionKey, userID string) *Card {
	// Card callbacks carry the platform's base session key, but the card was
	// rendered for the conversation lane that was foreground at the time. Act
	// on the current foreground lane so /bg does not strand card actions on the
	// backgrounded lane. An explicit lane key (future adapters) passes through.
	sessionKey = e.foregroundLaneKeyForSession(BaseKeyForLaneKey(sessionKey))

	return e.handleCardNavWithPlatform(e.platformForSessionKey(sessionKey), action, sessionKey, userID)
}

// Keep the actual adapter bound to callbacks; an embedded key must not choose
// which platform's actor/shared-session policy is consulted.
func (e *Engine) handleCardNavWithPlatform(source Platform, action, sessionKey, userID string) *Card {
	// Identity checks belong to the platform chat key, not the lane bucket;
	// lane suffixes must not leak into platform actor parsing.
	policyKey := BaseKeyForLaneKey(sessionKey)
	if !sessionActorAllowed(source, policyKey, userID) {
		return e.simpleCard(e.i18n.T(MsgCardTitleCurrentSession), "red", e.i18n.T(MsgCardRequesterOnly))
	}
	var prefix, body string
	if i := strings.Index(action, ":"); i >= 0 {
		prefix = action[:i]
		body = action[i+1:]
	} else {
		return nil
	}

	cmd, args := body, ""
	if i := strings.IndexByte(body, ' '); i >= 0 {
		cmd = body[:i]
		args = strings.TrimSpace(body[i+1:])
	}

	// Card buttons reach commands without going through handleCommand, so a
	// disabled command must be refused here too: the /help card links to
	// /provider, /dir and /upgrade whatever disabled_commands says.
	if cmdID := cardActionCommandID(cmd); cmdID != "" {
		if sharedSessionCommand(source, policyKey, cmdID) {
			return e.simpleCard("/"+cmdID, "red", e.i18n.T(MsgSessionCommandsShared))
		}
		if e.disabledCmdsFor(userID)[cmdID] {
			slog.Info("audit: command_blocked",
				"user_id", userID, "project", e.name,
				"command", cmdID, "reason", "disabled", "via", "card")
			return e.simpleCard("/"+cmdID, "red", fmt.Sprintf(e.i18n.T(MsgCommandDisabled), "/"+cmdID))
		}
		privileged := isPrivilegedCommandInvocation(cmdID, splitCommandArgs(args))
		if userID == "" {
			e.userRolesMu.RLock()
			hasRoles := e.userRoles != nil
			e.userRolesMu.RUnlock()
			if privileged || (hasRoles && cardActionNeedsActor(prefix, cmdID)) {
				slog.Info("audit: command_blocked",
					"project", e.name, "command", cmdID,
					"reason", "missing_actor", "via", "card")
				return e.simpleCard("/"+cmdID, "red", e.i18n.T(MsgCardActorRequired))
			}
		}
		// Apply the same privilege gate as text commands before any rendering
		// or mutation. The card's session owner is not the acting user.
		if privileged && !e.isAdmin(userID) {
			slog.Info("audit: command_blocked",
				"user_id", userID, "project", e.name,
				"command", cmdID, "reason", "unauthorized", "via", "card")
			return e.simpleCard("/"+cmdID, "red", fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/"+cmdID))
		}
	}

	// Legacy adapters pass no clicker. The read-only /status and /whoami views
	// keep showing the user the session key names, as before; it is used for
	// display only; action choices always receive the actual clicker separately.
	displayUserID := userID
	if displayUserID == "" {
		displayUserID = extractUserID(policyKey)
	}

	if prefix == "act" && cmd == "/model" {
		return e.handleModelCardAction(args, sessionKey)
	}

	if prefix == "act" {
		e.executeCardAction(cmd, args, sessionKey)
	}

	switch cmd {
	case "/help":
		return e.renderHelpGroupCardFor(args, e.disabledCmdsFor(userID))
	case "/model":
		return e.renderModelCard(sessionKey)
	case "/reasoning":
		agent, sessions := e.sessionContextForKey(sessionKey)
		return e.renderReasoningCardFor(agent, sessions, sessionKey)
	case "/mode":
		return e.renderModeCard()
	case "/lang":
		return e.renderLangCard()
	case "/status":
		return e.renderStatusCardForActor(sessionKey, displayUserID, userID)
	case "/list":
		page := 1
		if args != "" {
			if n, err := strconv.Atoi(args); err == nil && n > 0 {
				page = n
			}
		}
		return e.renderListCardSafe(sessionKey, page)
	case "/dir":
		page := 1
		if args != "" {
			if n, err := strconv.Atoi(args); err == nil && n > 0 {
				page = n
			}
		}
		return e.renderDirCardSafe(sessionKey, page)
	case "/current":
		return e.renderCurrentCard(sessionKey, userID)
	case "/history":
		return e.renderHistoryCard(sessionKey)
	case "/provider":
		return e.renderProviderCard()
	case "/provider/add", "/provider/add-other", "/provider/add-cancel":
		return e.renderProviderAddCard(sessionKey)
	case "/cron":
		return e.renderCronCard(sessionKey, userID)
	case "/timer":
		return e.renderTimerCard(sessionKey, userID)
	case "/heartbeat":
		return e.renderHeartbeatCard()
	case "/commands":
		return e.renderCommandsCard()
	case "/alias":
		return e.renderAliasCard()
	case "/config":
		return e.renderConfigCard()
	case "/skills":
		return e.skillsCardForSession(sessionKey)
	case "/doctor":
		return e.renderDoctorCard()
	case "/whoami":
		return e.renderWhoamiCard(&Message{
			SessionKey: sessionKey,
			UserID:     displayUserID,
			Platform:   extractPlatformName(sessionKey),
		})
	case "/version":
		return e.renderVersionCard()
	case "/new":
		return e.renderCurrentCard(sessionKey, userID)
	case "/switch":
		return e.renderListCardSafe(sessionKey, 1)
	case "/delete-mode":
		if strings.HasPrefix(args, "cancel") {
			return e.renderListCardSafe(sessionKey, 1)
		}
		return e.renderDeleteModeCard(sessionKey)
	case "/stop":
		return e.renderStatusCardForActor(sessionKey, displayUserID, userID)
	case "/upgrade":
		return e.renderUpgradeCard()
	}
	return nil
}

func (e *Engine) handleModelCardAction(args, sessionKey string) *Card {
	agent, sessions := e.sessionContextForKey(sessionKey)
	switcher, ok := agent.(ModelSwitcher)
	if !ok {
		return e.simpleCard(e.i18n.T(MsgCardTitleModel), "indigo", e.i18n.T(MsgModelNotSupported))
	}

	target, ok := parseModelSwitchArgs(strings.Fields(args))
	if !ok {
		return e.renderModelCard(sessionKey)
	}
	target = strings.TrimSpace(target)
	if modelSwitchNeedsLookup(target) {
		fetchCtx, cancel := context.WithTimeout(e.ctx, modelListTimeoutFor(agent, defaultModelListFetchTimeout))
		models := modelOptionsForCurrentProvider(switcher, switcher.AvailableModels(fetchCtx))
		target = resolveModelSwitchTarget(target, models)
		cancel()
	}

	if e.sessionModelScope() {
		err := e.pinSessionModel(agent, sessions, sessionKey, target)
		if err == nil {
			interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
			if !e.deferRestartIfTurnInFlight(interactiveKey) {
				e.cleanupInteractiveState(interactiveKey)
			}
		}
		return e.renderModelSwitchResultCard(target, err)
	}

	resolved, err := e.switchModelOnAgent(agent, target, e.isPrimaryAgent(agent))
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	if err == nil {
		e.persistWorkspaceModelOverride(interactiveKey, sessionKey, agent, resolved)
	}
	e.cleanupInteractiveState(interactiveKey)
	if err == nil {
		sessions.Save()
	}

	return e.renderModelSwitchResultCard(resolved, err)
}

func (e *Engine) persistWorkspaceModelOverride(interactiveKey, sessionKey string, agent Agent, model string) {
	if e.projectState == nil || !e.multiWorkspace || model == "" {
		return
	}
	if agent == e.agent {
		return
	}
	workspace := workspaceModelOverrideKey(interactiveKey, sessionKey, agent)
	if workspace == "" {
		return
	}
	e.projectState.SetWorkspaceModelOverride(workspace, model)
	e.projectState.Save()
}

func workspaceModelOverrideKey(interactiveKey, sessionKey string, agent Agent) string {
	if wd, ok := agent.(interface{ GetWorkDir() string }); ok {
		if dir := strings.TrimSpace(wd.GetWorkDir()); dir != "" {
			return normalizeWorkspacePath(dir)
		}
	}
	return workspaceFromInteractiveKey(interactiveKey, sessionKey)
}

func workspaceFromInteractiveKey(interactiveKey, sessionKey string) string {
	if interactiveKey == "" || sessionKey == "" || interactiveKey == sessionKey {
		return ""
	}
	suffix := ":" + sessionKey
	if !strings.HasSuffix(interactiveKey, suffix) {
		return ""
	}
	return strings.TrimSuffix(interactiveKey, suffix)
}

// executeCardAction performs the side-effect for act: prefixed actions
// (e.g. switching model/mode/lang) before the card is re-rendered.
// cleanupInteractiveStateAfterSwitch snapshots the current state only after
// activation succeeds, and does not remove a replacement installed during Close.
func (e *Engine) cleanupInteractiveStateAfterSwitch(key string) {
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if state != nil {
		e.cleanupInteractiveState(key, state)
	}
}

func (e *Engine) switchFailureText(sessions *SessionManager, id, query string) string {
	if err := sessions.AgentSessionDeletionError(id); err != nil {
		return e.i18n.Tf(MsgError, err)
	}
	return e.i18n.Tf(MsgSwitchNoMatch, query)
}

// Card actions have no direct reply argument. Route a failed switch back to
// the existing chat without tearing down its running interactive session.
func (e *Engine) notifyCardSwitchFailure(sessionKey, text string) {
	if err := e.SendToSession(sessionKey, text); err != nil {
		slog.Warn("card switch feedback failed", "session_key", sessionKey, "error", err)
	}
}

func (e *Engine) executeCardAction(cmd, args, sessionKey string) {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)

	switch cmd {
	case "/model":
		if args == "" {
			return
		}
		agent, sessions := e.sessionContextForKey(sessionKey)
		switcher, ok := agent.(ModelSwitcher)
		if !ok {
			return
		}
		fetchCtx, cancel := context.WithTimeout(e.ctx, modelListTimeoutFor(agent, defaultModelListFetchTimeout))
		target, ok := parseModelSwitchArgs(strings.Fields(args))
		if !ok {
			cancel()
			return
		}
		target = strings.TrimSpace(target)
		if modelSwitchNeedsLookup(target) {
			models := modelOptionsForCurrentProvider(switcher, switcher.AvailableModels(fetchCtx))
			target = resolveModelSwitchTarget(target, models)
		}
		cancel()
		// model_scope is hot-reloadable: read it once here and hand the same
		// value to the async half, so a reload in between cannot turn a
		// session pin into a global switch (or skip the global switch).
		sessionScope := e.sessionModelScope()
		var pinErr error
		if sessionScope {
			// Pin before tearing the live process down, so a message that
			// arrives before the result card is pushed already starts on the
			// new model. An agent without per-session model support only gets
			// an "unsupported" result, so its live process is kept.
			pinErr = e.pinSessionModel(agent, sessions, sessionKey, target)
			if pinErr == nil {
				e.cleanupInteractiveState(interactiveKey)
			}
		} else {
			e.cleanupInteractiveState(interactiveKey)
		}
		e.interactiveMu.Lock()
		state := e.interactiveStates[interactiveKey]
		// When a failed pin kept the live process, the async switch must not
		// tear it down afterwards; otherwise it cleans up as before.
		keepLive := pinErr != nil
		if state == nil {
			state = &interactiveState{}
			e.interactiveStates[interactiveKey] = state
		}
		e.interactiveMu.Unlock()
		state.mu.Lock()
		state.modelSwitch = &modelSwitchState{phase: "switching", target: target}
		state.mu.Unlock()
		run := func() {
			e.performModelSwitchAsync(sessionKey, state, agent, sessions, target, sessionScope, pinErr, keepLive)
		}
		if e.runModelSwitchAsync != nil {
			e.runModelSwitchAsync(run)
		} else {
			go run()
		}

	case "/reasoning":
		if args == "" {
			return
		}
		agent, sessions := e.sessionContextForKey(sessionKey)
		if e.sessionReasoningScope(agent) {
			e.pinSessionReasoning(agent, sessions, sessionKey, interactiveKey, args)
			return
		}
		if _, _, ok := e.switchReasoningOnAgent(agent, args); ok {
			e.cleanupInteractiveState(interactiveKey)
			s := sessions.GetOrCreateActive(sessionKey)
			s.SetAgentSessionID("", "")
			s.ClearHistory()
			sessions.Save()
			return
		}

	case "/mode":
		if args == "" {
			return
		}
		switcher, ok := e.agent.(ModeSwitcher)
		if !ok {
			return
		}
		newMode := strings.ToLower(args)
		switcher.SetMode(newMode)
		if e.applyLiveModeChange(sessionKey, switcher.GetMode()) {
			e.cleanupInteractiveState(interactiveKey)
			return
		}
		e.cleanupInteractiveState(interactiveKey)
		// Mode change requires a new session to take effect
		s := e.sessions.GetOrCreateActive(sessionKey)
		s.SetAgentSessionID("", "")
		s.ClearHistory()
		e.sessions.Save()

	case "/lang":
		if args == "" {
			return
		}
		target := strings.ToLower(strings.TrimSpace(args))
		var lang Language
		switch target {
		case "en", "english":
			lang = LangEnglish
		case "zh", "cn", "chinese":
			lang = LangChinese
		case "zh-tw", "zh_tw", "zhtw":
			lang = LangTraditionalChinese
		case "ja", "jp", "japanese":
			lang = LangJapanese
		case "es", "spanish":
			lang = LangSpanish
		case "auto":
			lang = LangAuto
		default:
			return
		}
		e.i18n.SetLang(lang)

	case "/provider":
		if args == "" {
			return
		}
		provName := args
		if provName == "clear" {
			provName = ""
		}
		if e.switchProviderCardAction(provName) {
			e.cleanupInteractiveState(interactiveKey)
			s := e.sessions.GetOrCreateActive(sessionKey)
			s.SetAgentSessionID("", "")
			s.ClearHistory()
			e.sessions.Save()
		}

	case "/provider/add":
		if args == "" {
			return
		}
		agentType := e.agent.Name()
		presets, err := FetchProviderPresets()
		if err != nil || presets == nil {
			return
		}
		for _, preset := range presets.Providers {
			if preset.Name != args {
				continue
			}
			ac := preset.AgentConfig(agentType)
			if ac == nil {
				continue
			}
			pa := &pendingProviderAddState{
				phase:     "preset",
				name:      preset.Name,
				baseURL:   ac.BaseURL,
				model:     ac.Model,
				inviteURL: preset.InviteURL,
			}
			if ac.CodexConfig != nil {
				pa.codexWireAPI = ac.CodexConfig.WireAPI
				pa.codexHTTPHeaders = ac.CodexConfig.HTTPHeaders
			}
			e.setPendingProviderAdd(sessionKey, pa)
			return
		}

	case "/provider/add-other":
		e.setPendingProviderAdd(sessionKey, &pendingProviderAddState{
			phase: "other",
		})

	case "/provider/add-cancel":
		e.setPendingProviderAdd(sessionKey, nil)

	case "/provider/link":
		e.executeProviderLink(sessionKey, args)

	case "/new":
		_, sessions := e.sessionContextForKey(sessionKey)
		e.cleanupInteractiveState(interactiveKey)
		sessions.NewSession(sessionKey, "")

	case "/delete-mode":
		e.executeDeleteModeAction(sessionKey, args)

	case "/switch":
		if args == "" {
			return
		}
		agent, sessions := e.sessionContextForKey(sessionKey)
		agentSessions, err := e.listCommandSessions(agent, sessions, sessionKey)
		if err != nil {
			e.notifyCardSwitchFailure(sessionKey, e.i18n.Tf(MsgError, err))
			return
		}
		matched := e.matchSession(agentSessions, sessions, args)
		if matched == nil {
			e.notifyCardSwitchFailure(sessionKey, e.i18n.Tf(MsgSwitchNoMatch, args))
			return
		}
		if localID, local := strings.CutPrefix(matched.ID, localSessionPrefix); local {
			if _, err := sessions.SwitchSession(sessionKey, localID); err != nil {
				slog.Warn("card switch: local session unavailable", "session_id", localID, "error", err)
				e.notifyCardSwitchFailure(sessionKey, e.i18n.Tf(MsgError, err))
				return
			}
			e.cleanupInteractiveStateAfterSwitch(interactiveKey)
			return
		}
		// Same constraint as cmdSwitch: switching to a known agent session
		// returns the existing Session, whose History still reflects the
		// original conversation. Clearing it makes /status and /history report
		// zero messages right after a successful card switch. A fresh Session
		// already has nil History, so leaving it alone is a no-op there.
		if sessions.SwitchToAgentSession(sessionKey, matched.ID, agent.Name(), matched.Summary) == nil {
			e.notifyCardSwitchFailure(sessionKey, e.switchFailureText(sessions, matched.ID, args))
			return
		}
		e.cleanupInteractiveStateAfterSwitch(interactiveKey)

	case "/dir":
		fields := strings.Fields(args)
		if len(fields) == 0 {
			return
		}
		agent, sessions := e.sessionContextForKey(sessionKey)
		ik := e.interactiveKeyForSessionKey(sessionKey)
		var applyArgs []string
		switch fields[0] {
		case "select":
			if len(fields) < 2 {
				return
			}
			applyArgs = []string{fields[1]}
		case "reset":
			applyArgs = []string{"reset"}
		case "prev":
			applyArgs = []string{"-"}
		default:
			return
		}
		errMsg, _ := e.dirApply(agent, sessions, ik, sessionKey, applyArgs)
		if errMsg != "" {
			slog.Debug("dir card action failed", "message", errMsg)
		}

	case "/stop":
		e.stopInteractiveSession(interactiveKey, nil, nil)

	case "/heartbeat":
		if e.heartbeatScheduler == nil {
			return
		}
		switch args {
		case "pause", "stop":
			e.heartbeatScheduler.Pause(e.name)
		case "resume", "start":
			e.heartbeatScheduler.Resume(e.name)
		case "run", "trigger":
			e.heartbeatScheduler.TriggerNow(e.name)
		}

	case "/cron":
		if e.cronScheduler == nil || args == "" {
			return
		}
		subArgs := strings.Fields(args)
		if len(subArgs) < 2 {
			return
		}
		sub, id := subArgs[0], subArgs[1]
		switch sub {
		case "enable":
			if err := e.cronScheduler.EnableJob(id); err != nil {
				slog.Error("cron: enable job failed", "id", id, "error", err)
			}
		case "disable":
			if err := e.cronScheduler.DisableJob(id); err != nil {
				slog.Error("cron: disable job failed", "id", id, "error", err)
			}
		case "delete":
			e.cronScheduler.RemoveJob(id)
		case "mute":
			e.cronScheduler.Store().SetMute(id, true)
		case "unmute":
			e.cronScheduler.Store().SetMute(id, false)
		}

	case "/timer":
		if e.timerScheduler == nil || args == "" {
			return
		}
		subArgs := strings.Fields(args)
		if len(subArgs) < 2 {
			return
		}
		sub, id := subArgs[0], subArgs[1]
		switch sub {
		case "delete":
			e.timerScheduler.RemoveJob(id)
		case "mute":
			e.timerScheduler.SetMute(id, true)
		case "unmute":
			e.timerScheduler.SetMute(id, false)
		}
	}
}

func (e *Engine) getOrCreateDeleteModeState(sessionKey string, p Platform, replyCtx any) *deleteModeState {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[interactiveKey]
	if !ok || state == nil {
		state = &interactiveState{platform: p, replyCtx: replyCtx, eventsNeedResync: true}
		e.interactiveStates[interactiveKey] = state
	} else {
		state.platform = p
		state.replyCtx = replyCtx
	}
	e.interactiveMu.Unlock()

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.deleteMode == nil {
		state.deleteMode = &deleteModeState{}
	}
	dm := state.deleteMode
	dm.page = 1
	dm.phase = "select"
	dm.hint = ""
	dm.result = ""
	dm.selectedIDs = make(map[string]struct{})
	return dm
}

func (e *Engine) getDeleteModeState(sessionKey string) *deleteModeState {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.deleteMode == nil {
		return nil
	}
	cp := &deleteModeState{
		page:        state.deleteMode.page,
		selectedIDs: make(map[string]struct{}, len(state.deleteMode.selectedIDs)),
		phase:       state.deleteMode.phase,
		hint:        state.deleteMode.hint,
		result:      state.deleteMode.result,
	}
	for id := range state.deleteMode.selectedIDs {
		cp.selectedIDs[id] = struct{}{}
	}
	return cp
}

func (e *Engine) getModelSwitchState(sessionKey string) *modelSwitchState {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.modelSwitch == nil {
		return nil
	}
	cp := *state.modelSwitch
	return &cp
}

func (e *Engine) renderDeleteModeCard(sessionKey string) *Card {
	agent, sessions := e.sessionContextForKey(sessionKey)
	agentSessions, err := agent.ListSessions(e.ctx)
	if err != nil {
		return e.simpleCard(e.i18n.T(MsgDeleteModeTitle), "red", err.Error())
	}
	agentSessions = e.applySessionFilter(agentSessions, sessions, sessionKey)
	dm := e.getDeleteModeState(sessionKey)
	if dm == nil {
		return e.simpleCard(e.i18n.T(MsgDeleteModeTitle), "red", e.i18n.T(MsgDeleteUsage))
	}
	switch dm.phase {
	case "confirm":
		return e.renderDeleteModeConfirmCard(sessions, dm, agentSessions)
	case "result":
		return e.renderDeleteModeResultCard(dm)
	case "deleting":
		return e.renderDeleteModeDeletingCard(dm)
	default:
		return e.renderDeleteModeSelectCard(sessionKey, sessions, dm, agentSessions)
	}
}

func (e *Engine) renderDeleteModeSelectCard(sessionKey string, sessions *SessionManager, dm *deleteModeState, agentSessions []AgentSessionInfo) *Card {
	if len(agentSessions) == 0 {
		return e.simpleCard(e.i18n.T(MsgDeleteModeTitle), "red", e.i18n.T(MsgListEmpty))
	}
	total := len(agentSessions)
	totalPages := (total + listPageSize - 1) / listPageSize
	page := dm.page
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * listPageSize
	end := start + listPageSize
	if end > total {
		end = total
	}

	cb := NewCard().Title(e.i18n.T(MsgDeleteModeTitle), "carmine")
	activeAgentID := sessions.GetOrCreateActive(sessionKey).GetAgentSessionID()
	selectedCount := 0
	for i := start; i < end; i++ {
		s := agentSessions[i]
		isActive := activeAgentID == s.ID
		isSelected := false
		if !isActive {
			_, isSelected = dm.selectedIDs[s.ID]
		}
		marker := "◻"
		if isActive {
			marker = "▶"
		} else if isSelected {
			marker = "☑"
			selectedCount++
		}
		btnText := e.i18n.T(MsgDeleteModeSelect)
		btnType := "default"
		action := fmt.Sprintf("act:/delete-mode toggle %s", s.ID)
		if isActive {
			btnText = e.i18n.T(MsgCardTitleCurrentSession)
			btnType = "primary"
			action = fmt.Sprintf("act:/delete-mode noop %s", s.ID)
		} else if isSelected {
			btnText = e.i18n.T(MsgDeleteModeSelected)
			btnType = "primary"
		}
		cb.ListItemBtn(
			e.i18n.Tf(MsgListItem, marker, i+1, e.deleteSessionDisplayName(sessions, &s), s.MessageCount, s.ModifiedAt.Format("01-02 15:04")),
			btnText,
			btnType,
			action,
		)
	}
	cb.TaggedNote("delete-mode-selected-count", e.i18n.Tf(MsgDeleteModeSelectedCount, selectedCount))
	if dm.hint != "" {
		cb.Note(dm.hint)
	}
	cb.Buttons(
		DangerBtn(e.i18n.T(MsgDeleteModeDeleteSelected), "act:/delete-mode confirm"),
		DefaultBtn(e.i18n.T(MsgDeleteModeCancel), "act:/delete-mode cancel"),
	)

	var navBtns []CardButton
	if page > 1 {
		navBtns = append(navBtns, DefaultBtn(e.i18n.T(MsgCardPrev), fmt.Sprintf("act:/delete-mode page %d", page-1)))
	}
	if page < totalPages {
		navBtns = append(navBtns, DefaultBtn(e.i18n.T(MsgCardNext), fmt.Sprintf("act:/delete-mode page %d", page+1)))
	}
	if len(navBtns) > 0 {
		cb.Buttons(navBtns...)
	}
	return cb.Build()
}

func (e *Engine) renderDeleteModeConfirmCard(sessions *SessionManager, dm *deleteModeState, agentSessions []AgentSessionInfo) *Card {
	selectedNames := e.deleteModeSelectionNames(sessions, dm, agentSessions)
	body := strings.Join(selectedNames, "\n")
	if body == "" {
		body = e.i18n.T(MsgDeleteModeEmptySelection)
	}
	return NewCard().
		Title(e.i18n.T(MsgDeleteModeConfirmTitle), "carmine").
		Markdown(body).
		Buttons(
			DangerBtn(e.i18n.T(MsgDeleteModeConfirmButton), "act:/delete-mode submit"),
			DefaultBtn(e.i18n.T(MsgDeleteModeBackButton), "act:/delete-mode back"),
		).
		Build()
}

func (e *Engine) renderDeleteModeResultCard(dm *deleteModeState) *Card {
	return NewCard().
		Title(e.i18n.T(MsgDeleteModeResultTitle), "turquoise").
		Markdown(dm.result).
		Buttons(DefaultBtn(e.i18n.T(MsgCardBack), "nav:/list 1")).
		Build()
}

func (e *Engine) renderDeleteModeDeletingCard(dm *deleteModeState) *Card {
	return NewCard().
		Title(e.i18n.T(MsgDeleteModeDeletingTitle), "orange").
		Markdown(dm.hint).
		Build()
}

// performDeleteModeAsync runs the actual session deletions in a background
// goroutine so that the card callback can return immediately with a "deleting"
// indicator. Once all deletions finish it updates the interactive state and
// pushes a result card to the originating platform.
func (e *Engine) performDeleteModeAsync(sessionKey string, selectedIDs map[string]struct{}) {
	lines := e.submitDeleteModeSelection(sessionKey, selectedIDs)
	result := strings.Join(lines, "\n")

	// Update the interactive state to "result" phase.
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state != nil {
		state.mu.Lock()
		if state.deleteMode != nil {
			state.deleteMode.result = result
			state.deleteMode.hint = ""
			state.deleteMode.phase = "result"
		}
		state.mu.Unlock()
	}

	// Push the result card to the platform proactively.
	e.pushDeleteModeResultCard(sessionKey)
}

// pushDeleteModeResultCard resolves the platform from the session key and
// refreshes the "deleting" card in-place with the final result. Falls back to
// sending a new card if the platform does not support in-place card refresh.
func (e *Engine) pushDeleteModeResultCard(sessionKey string) {
	dm := e.getDeleteModeState(sessionKey)
	if dm == nil {
		return
	}
	card := e.renderDeleteModeResultCard(dm)

	platformName := extractPlatformName(sessionKey)
	var targetPlatform Platform
	for _, p := range e.platformSnapshot() {
		if p.Name() == platformName {
			targetPlatform = p
			break
		}
	}
	if targetPlatform == nil {
		slog.Warn("delete mode: platform not found for result card", "sessionKey", sessionKey)
		return
	}

	// Prefer in-place card refresh (updates the "deleting" card to show results).
	if refresher, ok := targetPlatform.(CardRefresher); ok {
		if err := refresher.RefreshCard(e.ctx, sessionKey, card); err != nil {
			slog.Warn("delete mode: refresh card failed, falling back to new message", "error", err)
		} else {
			return
		}
	}

	// Fallback: send a new card message.
	rc, ok := targetPlatform.(ReplyContextReconstructor)
	if !ok {
		slog.Warn("delete mode: platform does not support proactive messaging", "platform", platformName)
		return
	}
	rctx, err := rc.ReconstructReplyCtx(BaseKeyForLaneKey(sessionKey))
	if err != nil {
		slog.Error("delete mode: reconstruct reply ctx failed", "error", err)
		return
	}
	e.sendWithCard(targetPlatform, rctx, card)
}

// performModelSwitchAsync finishes a card-driven model switch and pushes the
// result card. sessionScope is the model_scope the caller read when the card
// action started. When it is set the caller has already pinned the model
// (pinErr is the outcome), so only the global switch runs here.
// keepLive is set when the pin failed and the caller kept the live process:
// then only the model-switch card state is cleared at the end instead of
// cleaning up the interactive state.
func (e *Engine) performModelSwitchAsync(sessionKey string, state *interactiveState, agent Agent, sessions *SessionManager, target string, sessionScope bool, pinErr error, keepLive bool) {
	resolved := target
	var err error
	if sessionScope {
		err = pinErr
	} else {
		resolved, err = e.switchModelOnAgent(agent, target, e.isPrimaryAgent(agent))
		if err == nil {
			interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
			e.persistWorkspaceModelOverride(interactiveKey, sessionKey, agent, resolved)
			sessions.Save()
		}
	}

	resultCard := e.renderModelSwitchResultCard(resolved, err)
	if state != nil {
		state.mu.Lock()
		if state.modelSwitch != nil {
			state.modelSwitch.phase = "result"
			state.modelSwitch.target = resolved
			if err != nil {
				state.modelSwitch.result = e.i18n.Tf(MsgModelCardSwitchFailed, err)
			} else {
				state.modelSwitch.result = e.i18n.Tf(MsgModelCardSwitched, resolved)
			}
		}
		state.mu.Unlock()
	}
	e.pushModelSwitchResultCard(sessionKey, resultCard)
	if !keepLive {
		e.cleanupInteractiveState(e.interactiveKeyForSessionKey(sessionKey), state)
	} else if state != nil {
		state.mu.Lock()
		state.modelSwitch = nil
		state.mu.Unlock()
	}
}

func (e *Engine) pushModelSwitchResultCard(sessionKey string, card *Card) {
	platformName := extractPlatformName(sessionKey)
	var targetPlatform Platform
	for _, p := range e.platformSnapshot() {
		if p.Name() == platformName {
			targetPlatform = p
			break
		}
	}
	if targetPlatform == nil {
		slog.Warn("model switch: platform not found for result card", "sessionKey", sessionKey)
		return
	}

	if refresher, ok := targetPlatform.(CardRefresher); ok {
		if err := refresher.RefreshCard(e.ctx, sessionKey, card); err != nil {
			slog.Warn("model switch: refresh card failed, falling back to new message", "error", err)
		} else {
			return
		}
	}

	rc, ok := targetPlatform.(ReplyContextReconstructor)
	if !ok {
		slog.Warn("model switch: platform does not support proactive messaging", "platform", platformName)
		return
	}
	rctx, err := rc.ReconstructReplyCtx(BaseKeyForLaneKey(sessionKey))
	if err != nil {
		slog.Error("model switch: reconstruct reply ctx failed", "error", err)
		return
	}
	e.sendWithCard(targetPlatform, rctx, card)
}

func (e *Engine) deleteModeSelectionNames(sessions *SessionManager, dm *deleteModeState, agentSessions []AgentSessionInfo) []string {
	names := make([]string, 0, len(dm.selectedIDs))
	for i := range agentSessions {
		if _, ok := dm.selectedIDs[agentSessions[i].ID]; ok {
			names = append(names, "- "+e.deleteSessionDisplayName(sessions, &agentSessions[i]))
		}
	}
	return names
}

func (e *Engine) executeDeleteModeAction(sessionKey, args string) {
	interactiveKey := e.interactiveKeyForSessionKey(sessionKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return
	}

	fields := strings.Fields(args)
	if len(fields) == 0 {
		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.deleteMode == nil {
		return
	}

	dm := state.deleteMode
	switch fields[0] {
	case "toggle":
		if len(fields) < 2 {
			return
		}
		id := fields[1]
		if _, ok := dm.selectedIDs[id]; ok {
			delete(dm.selectedIDs, id)
		} else {
			dm.selectedIDs[id] = struct{}{}
		}
		dm.phase = "select"
		dm.hint = ""
	case "page":
		if len(fields) < 2 {
			return
		}
		if n, err := strconv.Atoi(fields[1]); err == nil && n > 0 {
			dm.page = n
		}
		dm.phase = "select"
	case "confirm":
		if len(dm.selectedIDs) == 0 {
			dm.phase = "select"
			dm.hint = e.i18n.T(MsgDeleteModeEmptySelection)
			return
		}
		dm.phase = "confirm"
		dm.hint = ""
	case "back":
		dm.phase = "select"
	case "submit":
		// Capture selected IDs and switch to "deleting" phase immediately
		// so the card callback can return a loading card without blocking.
		ids := make(map[string]struct{}, len(dm.selectedIDs))
		for id := range dm.selectedIDs {
			ids[id] = struct{}{}
		}
		dm.selectedIDs = make(map[string]struct{})
		dm.phase = "deleting"
		dm.hint = e.i18n.Tf(MsgDeleteModeDeletingBody, len(ids))
		go e.performDeleteModeAsync(sessionKey, ids)
	case "form-submit":
		dm.selectedIDs = parseDeleteModeSelectedIDs(fields[1:])
		if len(dm.selectedIDs) == 0 {
			dm.phase = "select"
			dm.hint = e.i18n.T(MsgDeleteModeEmptySelection)
			return
		}
		dm.phase = "confirm"
		dm.hint = ""
	case "cancel":
		state.deleteMode = nil
	}
}

func parseDeleteModeSelectedIDs(args []string) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, arg := range args {
		for _, id := range strings.Split(arg, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			ids[id] = struct{}{}
		}
	}
	return ids
}

func (e *Engine) submitDeleteModeSelection(sessionKey string, selectedIDs map[string]struct{}) []string {
	agent, sessions := e.sessionContextForKey(sessionKey)
	deleter, ok := agent.(SessionDeleter)
	if !ok {
		return []string{e.i18n.T(MsgDeleteNotSupported)}
	}
	agentSessions, err := agent.ListSessions(e.ctx)
	if err != nil {
		return []string{e.i18n.Tf(MsgError, err)}
	}
	agentSessions = e.applySessionFilter(agentSessions, sessions, sessionKey)
	seen := make(map[string]struct{}, len(agentSessions))
	lines := make([]string, 0, len(selectedIDs))
	for i := range agentSessions {
		seen[agentSessions[i].ID] = struct{}{}
		if _, ok := selectedIDs[agentSessions[i].ID]; !ok {
			continue
		}
		if line := e.deleteSingleSessionReply(&Message{SessionKey: sessionKey}, deleter, &agentSessions[i], sessions); line != "" {
			lines = append(lines, line)
		}
	}
	missingIDs := make([]string, 0)
	for id := range selectedIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		missingIDs = append(missingIDs, id)
	}
	sort.Strings(missingIDs)
	for _, id := range missingIDs {
		lines = append(lines, fmt.Sprintf(e.i18n.T(MsgDeleteModeMissingSession), id))
	}
	if len(lines) == 0 {
		lines = append(lines, e.i18n.T(MsgDeleteModeEmptySelection))
	}
	return lines
}

func (e *Engine) renderLangCard() *Card {
	cur := e.i18n.CurrentLang()
	name := langDisplayName(cur)

	langs := []struct{ code, label string }{
		{"en", "English"}, {"zh", "中文"}, {"zh-TW", "繁體中文"},
		{"ja", "日本語"}, {"es", "Español"}, {"auto", "Auto"},
	}
	var opts []CardSelectOption
	initVal := ""
	for _, l := range langs {
		opts = append(opts, CardSelectOption{Text: l.label, Value: "act:/lang " + l.code})
		if string(cur) == l.code || (cur == LangAuto && l.code == "auto") {
			initVal = "act:/lang " + l.code
		}
	}

	return NewCard().
		Title(e.i18n.T(MsgCardTitleLanguage), "wathet").
		Markdown(e.i18n.Tf(MsgLangCurrent, name)).
		Select(e.i18n.T(MsgLangSelectPlaceholder), opts, initVal).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderModelCard(sessionKey string) *Card {
	if ms := e.getModelSwitchState(sessionKey); ms != nil && ms.phase == "switching" {
		return e.renderModelSwitchingCard(ms.target)
	}

	agent := e.agent
	sessions := e.sessions
	if sessionKey != "" {
		agent, sessions = e.sessionContextForKey(sessionKey)
	}

	switcher, ok := agent.(ModelSwitcher)
	if !ok {
		return e.simpleCard(e.i18n.T(MsgCardTitleModel), "indigo", e.i18n.T(MsgModelNotSupported))
	}

	fetchCtx, cancel := context.WithTimeout(e.ctx, modelListTimeoutFor(agent, defaultModelListFetchTimeout))
	defer cancel()
	models := modelOptionsForCurrentProvider(switcher, switcher.AvailableModels(fetchCtx))
	currentModel := e.effectiveSessionModel(agent, sessions, sessionKey)
	current := modelPickerSelection(currentModel, models)

	var sb strings.Builder
	if current == "" {
		sb.WriteString(e.i18n.T(MsgModelDefault))
	} else {
		sb.WriteString(e.i18n.Tf(MsgModelCurrent, current))
	}
	if e.sessionModelScope() {
		sb.WriteString("\n")
		sb.WriteString(e.i18n.Tf(MsgModelSessionDefault, e.runtimeModel(agent)))
	}

	var opts []CardSelectOption
	initVal := ""
	for i, m := range models {
		label := m.Name
		if m.Alias != "" {
			label = m.Alias + " - " + m.Name
		} else if m.Desc != "" {
			label += " — " + m.Desc
		}
		val := fmt.Sprintf("act:/model switch %d", i+1)
		opts = append(opts, CardSelectOption{Text: label, Value: val})
		if m.Name == current {
			initVal = val
		}
	}

	cb := NewCard().Title(e.i18n.T(MsgCardTitleModel), "indigo").
		Markdown(sb.String()).
		Select(e.i18n.T(MsgModelSelectPlaceholder), opts, initVal).
		Buttons(e.cardBackButton())
	cb.Note(e.i18n.T(MsgModelUsage))
	return cb.Build()
}

func (e *Engine) renderModelSwitchingCard(target string) *Card {
	return NewCard().
		Title(e.i18n.T(MsgCardTitleModel), "orange").
		Markdown(e.i18n.Tf(MsgModelCardSwitching, target)).
		Build()
}

func (e *Engine) renderModelSwitchResultCard(target string, err error) *Card {
	if err != nil {
		return NewCard().
			Title(e.i18n.T(MsgCardTitleModel), "red").
			Markdown(e.i18n.Tf(MsgModelCardSwitchFailed, err)).
			Buttons(e.modelCardBackButton()).
			Build()
	}
	return NewCard().
		Title(e.i18n.T(MsgCardTitleModel), "green").
		Markdown(e.i18n.Tf(MsgModelCardSwitched, target)).
		Buttons(e.modelCardBackButton()).
		Build()
}

func (e *Engine) renderReasoningCard(agent Agent) *Card {
	return e.renderReasoningCardFor(agent, nil, "")
}

// renderReasoningCardFor renders the /reasoning card; with sessions set, an
// effort pinned to the active session of sessionKey is shown as current.
func (e *Engine) renderReasoningCardFor(agent Agent, sessions *SessionManager, sessionKey string) *Card {
	efforts, current, ok := e.sessionReasoningSnapshot(agent, sessions, sessionKey)
	if !ok || len(efforts) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleReasoning), "orange", e.i18n.T(MsgReasoningNotSupported))
	}

	var sb strings.Builder
	if current == "" {
		sb.WriteString(e.i18n.T(MsgReasoningDefault))
	} else {
		sb.WriteString(e.i18n.Tf(MsgReasoningCurrent, current))
	}

	var opts []CardSelectOption
	initVal := ""
	for i, effort := range efforts {
		val := fmt.Sprintf("act:/reasoning %d", i+1)
		opts = append(opts, CardSelectOption{Text: effort, Value: val})
		if effort == current {
			initVal = val
		}
	}

	cb := NewCard().Title(e.i18n.T(MsgCardTitleReasoning), "orange").
		Markdown(sb.String()).
		Select(e.i18n.T(MsgReasoningSelectPlaceholder), opts, initVal).
		Buttons(e.cardBackButton())
	cb.Note(e.reasoningUsage(efforts))
	return cb.Build()
}

func (e *Engine) renderModeCard() *Card {
	switcher, ok := e.agent.(ModeSwitcher)
	if !ok {
		return e.simpleCard(e.i18n.T(MsgCardTitleMode), "violet", e.i18n.T(MsgModeNotSupported))
	}

	current := switcher.GetMode()
	modes := switcher.PermissionModes()
	zhLike := e.i18n.IsZhLike()

	var sb strings.Builder
	for _, m := range modes {
		marker := "◻"
		if m.Key == current {
			marker = "▶"
		}
		if zhLike {
			sb.WriteString(fmt.Sprintf("%s **%s** — %s\n", marker, m.NameZh, m.DescZh))
		} else {
			sb.WriteString(fmt.Sprintf("%s **%s** — %s\n", marker, m.Name, m.Desc))
		}
	}

	var opts []CardSelectOption
	initVal := ""
	for _, m := range modes {
		label := m.Name
		if zhLike {
			label = m.NameZh
		}
		val := "act:/mode " + m.Key
		opts = append(opts, CardSelectOption{Text: label, Value: val})
		if m.Key == current {
			initVal = val
		}
	}

	cb := NewCard().Title(e.i18n.T(MsgCardTitleMode), "violet").
		Markdown(sb.String()).
		Select(e.i18n.T(MsgModeSelectPlaceholder), opts, initVal).
		Buttons(e.cardBackButton())
	cb.Note(e.modeUsageText(modes))
	return cb.Build()
}

func (e *Engine) renderListCard(sessionKey string, page int) (*Card, error) {
	agent, sessions := e.sessionContextForKey(sessionKey)
	agentSessions, err := e.listCommandSessions(agent, sessions, sessionKey)
	if err != nil {
		return nil, fmt.Errorf(e.i18n.T(MsgListError), err)
	}
	if len(agentSessions) == 0 {
		return e.simpleCard(e.i18n.Tf(MsgCardTitleSessions, agent.Name(), 0), "turquoise", e.i18n.T(MsgListEmpty)), nil
	}

	total := len(agentSessions)
	totalPages := (total + listPageSize - 1) / listPageSize
	if page > totalPages {
		page = totalPages
	}

	start := (page - 1) * listPageSize
	end := start + listPageSize
	if end > total {
		end = total
	}

	agentName := agent.Name()
	activeSession := sessions.GetOrCreateActive(sessionKey)
	activeAgentID := activeSession.GetAgentSessionID()

	var titleStr string
	if totalPages > 1 {
		titleStr = e.i18n.Tf(MsgCardTitleSessionsPaged, agentName, total, page, totalPages)
	} else {
		titleStr = e.i18n.Tf(MsgCardTitleSessions, agentName, total)
	}

	cb := NewCard().Title(titleStr, "turquoise")
	for i := start; i < end; i++ {
		s := agentSessions[i]
		marker := "◻"
		if s.ID == activeAgentID && activeAgentID != "" || s.ID == localSessionPrefix+activeSession.ID {
			marker = "▶"
		}
		displayName := sessions.GetSessionName(s.ID)
		if displayName != "" {
			displayName = "📌 " + displayName
		} else {
			displayName = strings.ReplaceAll(s.Summary, "\n", " ")
			displayName = strings.Join(strings.Fields(displayName), " ")
			if displayName == "" {
				displayName = e.i18n.T(MsgListEmptySummary)
			}
			if len([]rune(displayName)) > 40 {
				displayName = string([]rune(displayName)[:40]) + "…"
			}
		}
		btnType := "default"
		if s.ID == activeAgentID && activeAgentID != "" || s.ID == localSessionPrefix+activeSession.ID {
			btnType = "primary"
		}
		cb.ListItemBtn(
			e.i18n.Tf(MsgListItem, marker, i+1, displayName, s.MessageCount, s.ModifiedAt.Format("01-02 15:04")),
			fmt.Sprintf("#%d", i+1),
			btnType,
			"act:/switch "+sessionPickerQuery(sessions, s.ID),
		)
	}

	var navBtns []CardButton
	if page > 1 {
		navBtns = append(navBtns, e.cardPrevButton(fmt.Sprintf("nav:/list %d", page-1)))
	}
	navBtns = append(navBtns, e.cardBackButton())
	if page < totalPages {
		navBtns = append(navBtns, e.cardNextButton(fmt.Sprintf("nav:/list %d", page+1)))
	}
	cb.Buttons(navBtns...)

	if totalPages > 1 {
		cb.Note(fmt.Sprintf(e.i18n.T(MsgListPageHint), page, totalPages))
	}

	return cb.Build(), nil
}

// dirCardTruncPath shortens absolute paths for card list rows.
func dirCardTruncPath(absPath string) string {
	r := []rune(absPath)
	if len(r) <= 56 {
		return absPath
	}
	return string(r[:53]) + "…"
}

func (e *Engine) renderDirCard(sessionKey string, page int) (*Card, error) {
	agent, _ := e.sessionContextForKey(sessionKey)
	switcher, ok := agent.(WorkDirSwitcher)
	if !ok {
		return nil, fmt.Errorf("%s", e.i18n.T(MsgDirNotSupported))
	}
	currentDir := switcher.GetWorkDir()
	var history []string
	if e.dirHistory != nil {
		history = e.dirHistory.List(e.name)
	}
	total := len(history)
	totalPages := 1
	if total > 0 {
		totalPages = (total + dirCardPageSize - 1) / dirCardPageSize
	}
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * dirCardPageSize
	end := start + dirCardPageSize
	if end > total {
		end = total
	}

	cb := NewCard().Title(e.i18n.T(MsgDirCardTitle), "turquoise")
	cb.Markdown(e.i18n.Tf(MsgDirCurrent, currentDir))
	if total == 0 {
		cb.Note(e.i18n.T(MsgDirCardEmptyHistory))
	} else {
		cb.Divider()
		for i := start; i < end; i++ {
			dir := history[i]
			marker := "◻"
			if dir == currentDir {
				marker = "▶"
			}
			btnType := "default"
			if dir == currentDir {
				btnType = "primary"
			}
			displayPath := dirCardTruncPath(dir)
			cb.ListItemBtn(
				fmt.Sprintf("%s **%d.** `%s`", marker, i+1, displayPath),
				fmt.Sprintf("#%d", i+1),
				btnType,
				fmt.Sprintf("act:/dir select %d", i+1),
			)
		}
	}

	var actionRow []CardButton
	if e.dirHistory != nil && len(history) >= 2 {
		actionRow = append(actionRow, DefaultBtn(e.i18n.T(MsgDirCardPrev), "act:/dir prev"))
	}
	actionRow = append(actionRow, DefaultBtn(e.i18n.T(MsgDirCardReset), "act:/dir reset"))
	cb.Buttons(actionRow...)

	var navBtns []CardButton
	if totalPages > 1 && page > 1 {
		navBtns = append(navBtns, e.cardPrevButton(fmt.Sprintf("nav:/dir %d", page-1)))
	}
	navBtns = append(navBtns, e.cardBackButton())
	if totalPages > 1 && page < totalPages {
		navBtns = append(navBtns, e.cardNextButton(fmt.Sprintf("nav:/dir %d", page+1)))
	}
	cb.Buttons(navBtns...)

	if totalPages > 1 {
		cb.Note(fmt.Sprintf(e.i18n.T(MsgDirCardPageHint), page, totalPages))
	}

	return cb.Build(), nil
}

// ──────────────────────────────────────────────────────────────
// Navigable sub-cards (for in-place card updates)
// ──────────────────────────────────────────────────────────────

func (e *Engine) currentSessionDisplayName(agent Agent, sessions *SessionManager, agentID string) string {
	if agentID == "" || agentID == e.i18n.T(MsgSessionNotStarted) {
		return e.i18n.T(MsgUntitled)
	}
	displayName := sessions.GetSessionName(agentID)
	if displayName != "" {
		return displayName
	}
	agentSessions, err := agent.ListSessions(e.ctx)
	if err == nil {
		for _, as := range agentSessions {
			if as.ID == agentID {
				displayName = compactSessionDisplayName(as.Summary)
				break
			}
		}
	}
	if displayName == "" {
		if tp, ok := agent.(SessionTitleProvider); ok {
			displayName = tp.GetSessionTitle(agentID)
		}
	}
	if displayName == "" {
		return e.i18n.T(MsgUntitled)
	}
	return displayName
}

func (e *Engine) renderCurrentCard(sessionKey, userID string) *Card {
	agent, sessions := e.sessionContextForKey(sessionKey)
	if !e.activeSessionOwned(sessions, sessionKey) {
		return e.simpleCard(e.i18n.T(MsgCardTitleCurrentSession), "red", e.i18n.T(MsgSessionOwnershipUnknown))
	}
	s := sessions.GetOrCreateActive(sessionKey)
	return e.addRecoveryButtons(NewCard().
		Title(e.i18n.T(MsgCardTitleCurrentSession), "turquoise").
		Markdown(e.currentSessionContent(agent, sessions, s)), userID).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) currentSessionContent(agent Agent, sessions *SessionManager, s *Session) string {
	agentID := s.GetAgentSessionID()
	if agentID == "" {
		return e.i18n.Tf(MsgCurrentSession, e.i18n.T(MsgUntitled), e.i18n.T(MsgSessionNotStarted), s.HistoryLen())
	}
	displayName := e.currentSessionDisplayName(agent, sessions, agentID)
	content := e.i18n.Tf(MsgCurrentSession, displayName, agentID, s.HistoryLen())
	if provider, ok := agent.(SessionResumeCommandProvider); ok {
		if command := provider.SessionResumeCommand(agentID); command != "" {
			content += "\n\n" + e.i18n.T(MsgSessionResumeInTerminal) + "\n```\n" + command + "\n```"
		}
	}
	return content
}

func (e *Engine) renderHistoryCard(sessionKey string) *Card {
	agent, sessions := e.sessionContextForKey(sessionKey)
	if !e.activeSessionOwned(sessions, sessionKey) {
		return e.simpleCard(e.i18n.T(MsgCardTitleCurrentSession), "red", e.i18n.T(MsgSessionOwnershipUnknown))
	}
	s := sessions.GetOrCreateActive(sessionKey)
	entries := s.GetHistory(10)

	agentSID := s.GetAgentSessionID()
	if len(entries) == 0 && agentSID != "" {
		if hp, ok := agent.(HistoryProvider); ok {
			agentEntries, err := hp.GetSessionHistory(e.ctx, agentSID, 10)
			if err != nil {
				slog.Warn("history: agent transcript read failed", "session_id", agentSID, "error", err)
				return e.simpleCard(e.i18n.T(MsgCardTitleHistory), "turquoise", e.i18n.T(MsgHistoryReadFailed))
			}
			entries = agentEntries
		}
	}

	if len(entries) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleHistory), "turquoise", e.i18n.T(MsgHistoryEmpty))
	}

	var sb strings.Builder
	maxLen := e.historyEntryMaxLen()
	for _, h := range entries {
		icon := "👤"
		if h.Role == "assistant" {
			icon = "🤖"
		}
		content := truncateHistoryEntry(h.Content, maxLen)
		sb.WriteString(fmt.Sprintf("%s [%s]\n%s\n\n", icon, h.Timestamp.Format("15:04:05"), content))
	}

	return NewCard().
		Title(e.i18n.Tf(MsgCardTitleHistoryLast, len(entries)), "turquoise").
		Markdown(sb.String()).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderProviderCard() *Card {
	providers, current, ok := e.providerSnapshot(e.agent)
	if !ok {
		return e.simpleCard(e.i18n.T(MsgCardTitleProvider), "indigo", e.i18n.T(MsgProviderNotSupported))
	}

	if current == nil && len(providers) == 0 {
		cb := NewCard().Title(e.i18n.T(MsgCardTitleProvider), "indigo").
			Markdown(e.i18n.T(MsgProviderNone))
		cb.Buttons(PrimaryBtn("➕ "+e.i18n.T(MsgCardTitleProviderAdd), "nav:/provider/add"), e.cardBackButton())
		return cb.Build()
	}

	var body strings.Builder
	if current != nil {
		body.WriteString(fmt.Sprintf(e.i18n.T(MsgProviderCurrent), current.Name))
		body.WriteString("\n\n")
	}

	cb := NewCard().Title(e.i18n.T(MsgCardTitleProvider), "indigo").Markdown(body.String())
	if len(providers) > 0 {
		var opts []CardSelectOption
		initVal := ""
		if current != nil {
			opts = append(opts, CardSelectOption{
				Text:  "🚫 " + e.i18n.T(MsgProviderClearOption),
				Value: "act:/provider clear",
			})
		}
		for _, prov := range providers {
			label := prov.Name
			if prov.BaseURL != "" {
				label += " (" + prov.BaseURL + ")"
			}
			val := "act:/provider " + prov.Name
			opts = append(opts, CardSelectOption{Text: label, Value: val})
			if current != nil && prov.Name == current.Name {
				initVal = val
			}
		}
		cb.Select(e.i18n.T(MsgProviderSelectPlaceholder), opts, initVal)
	}
	cb.Buttons(PrimaryBtn("➕ "+e.i18n.T(MsgCardTitleProviderAdd), "nav:/provider/add"), e.cardBackButton())
	return cb.Build()
}

func (e *Engine) renderProviderAddCard(sessionKey string) *Card {
	if pa := e.getPendingProviderAdd(sessionKey); pa != nil {
		switch pa.phase {
		case "preset":
			body := fmt.Sprintf(e.i18n.T(MsgProviderAddApiKeyPrompt), pa.name)
			if pa.inviteURL != "" {
				body += "\n\n" + fmt.Sprintf(e.i18n.T(MsgProviderAddInviteHint), pa.inviteURL)
			}
			cb := NewCard().Title(e.i18n.T(MsgCardTitleProviderAdd), "indigo").
				Markdown(body)
			cb.Buttons(DefaultBtn(e.i18n.T(MsgCardBack), "act:/provider/add-cancel"))
			return cb.Build()
		case "other":
			cb := NewCard().Title(e.i18n.T(MsgCardTitleProviderAdd), "indigo").
				Markdown(e.i18n.T(MsgProviderAddUsage))
			cb.Buttons(DefaultBtn(e.i18n.T(MsgCardBack), "act:/provider/add-cancel"))
			return cb.Build()
		}
	}

	// Show preset selection card
	agentType := e.agent.Name()
	lang := e.i18n.CurrentLang()

	cb := NewCard().Title(e.i18n.T(MsgCardTitleProviderAdd), "indigo").
		Markdown(e.i18n.T(MsgProviderAddPickHint))

	presets, err := FetchProviderPresets()
	if err == nil && presets != nil {
		for _, preset := range presets.Providers {
			if !preset.SupportsAgent(agentType) {
				continue
			}
			desc := preset.Description
			if lang == LangChinese || lang == LangTraditionalChinese {
				if preset.DescriptionZh != "" {
					desc = preset.DescriptionZh
				}
			}
			label := preset.DisplayName
			if desc != "" {
				label += " — " + desc
			}
			cb.ListItem(label, preset.DisplayName, "act:/provider/add "+preset.Name)
		}
	}

	// Show linkable global providers not yet in this project
	if e.listGlobalProvidersFunc != nil {
		globals, gErr := e.listGlobalProvidersFunc(agentType)
		if gErr == nil && len(globals) > 0 {
			var existing map[string]bool
			if providers, _, ok := e.providerSnapshot(e.agent); ok {
				existing = make(map[string]bool, len(providers))
				for _, p := range providers {
					existing[p.Name] = true
				}
			}
			var linkable []ProviderConfig
			for _, g := range globals {
				if existing[g.Name] {
					continue
				}
				linkable = append(linkable, g)
			}
			if len(linkable) > 0 {
				cb.Divider()
				cb.Markdown("🔗 " + e.i18n.T(MsgProviderLinkGlobal))
				for _, g := range linkable {
					label := g.Name
					if g.Model != "" {
						label += " · " + g.Model
					}
					cb.ListItem(label, g.Name, "act:/provider/link "+g.Name)
				}
			}
		}
	}

	cb.Divider()
	cb.Buttons(
		DefaultBtn("✏️ "+e.i18n.T(MsgProviderAddOther), "act:/provider/add-other"),
		DefaultBtn(e.i18n.T(MsgCardBack), "nav:/provider"),
	)
	return cb.Build()
}

func (e *Engine) executeProviderLink(sessionKey, name string) {
	name = strings.TrimSpace(name)
	if name == "" || e.listGlobalProvidersFunc == nil {
		return
	}
	agentType := e.agent.Name()
	globals, err := e.listGlobalProvidersFunc(agentType)
	if err != nil {
		slog.Warn("provider link: list global providers", "error", err)
		return
	}
	var target *ProviderConfig
	for i := range globals {
		if globals[i].Name == name {
			target = &globals[i]
			break
		}
	}
	if target == nil {
		slog.Warn("provider link: global provider not found or incompatible agent type", "name", name, "agentType", agentType)
		return
	}

	e.linkProviderOnEngine(name, *target)
}

func (e *Engine) linkProviderOnEngine(name string, target ProviderConfig) {
	sw, ok := e.agent.(ProviderSwitcher)
	if !ok {
		return
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()

	providers := sw.ListProviders()
	for _, p := range providers {
		if p.Name == name {
			return // already linked
		}
	}
	updated := append(append([]ProviderConfig(nil), providers...), target)
	sw.SetProviders(updated)

	// Save the updated provider_refs
	if e.providerRefsSaveFunc != nil {
		refs := make([]string, 0, len(updated))
		for _, p := range updated {
			refs = append(refs, p.Name)
		}
		if err := e.providerRefsSaveFunc(refs); err != nil {
			slog.Error("provider link: save refs", "error", err)
		}
	}
}

func (e *Engine) renderCronCard(sessionKey string, userID string) *Card {
	if e.cronScheduler == nil {
		return e.simpleCard(e.i18n.T(MsgCardTitleCron), "orange", e.i18n.T(MsgCronNotAvailable))
	}

	jobs := e.cronScheduler.Store().ListBySessionKey(sessionKey)
	if len(jobs) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleCron), "orange", e.i18n.T(MsgCronEmpty))
	}

	lang := e.i18n.CurrentLang()
	now := time.Now()

	cb := NewCard().Title(e.i18n.T(MsgCardTitleCron), "orange")
	cb.Markdown(fmt.Sprintf(e.i18n.T(MsgCronListTitle), len(jobs)))

	for _, j := range jobs {
		status := "✅"
		if !j.Enabled {
			status = "⏸"
		}

		desc := j.Description
		if desc == "" {
			if j.IsShellJob() {
				desc = "🖥 " + truncateStr(j.Exec, 60)
			} else {
				desc = truncateStr(j.Prompt, 60)
			}
		}
		if j.Mute {
			desc += " [mute]"
		}

		human := cronDisplaySchedule(j.CronExpr, lang)
		loc := cronDisplayLocation(j.CronExpr)

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("%s %s\n", status, desc))
		sb.WriteString(e.i18n.Tf(MsgCronIDLabel, j.ID))
		sb.WriteString(e.i18n.Tf(MsgCronScheduleLabel, human, j.CronExpr))
		nextRun := e.cronScheduler.NextRun(j.ID).In(loc)
		if !nextRun.IsZero() {
			fmtStr := cronTimeFormat(nextRun, now.In(loc))
			sb.WriteString(e.i18n.Tf(MsgCronNextRunLabel, nextRun.Format(fmtStr)))
		}
		if !j.LastRun.IsZero() {
			lastRun := j.LastRun.In(loc)
			fmtStr := cronTimeFormat(lastRun, now.In(loc))
			sb.WriteString(e.i18n.Tf(MsgCronLastRunLabel, lastRun.Format(fmtStr)))
			if j.LastError != "" {
				sb.WriteString(e.i18n.Tf(MsgCronFailedSuffix, truncateStr(j.LastError, 40)))
			}
			sb.WriteString("\n")
		}
		cb.Markdown(sb.String())

		var btns []CardButton
		if j.Enabled {
			btns = append(btns, DefaultBtn(e.i18n.T(MsgCronBtnDisable), fmt.Sprintf("act:/cron disable %s", j.ID)))
		} else {
			btns = append(btns, PrimaryBtn(e.i18n.T(MsgCronBtnEnable), fmt.Sprintf("act:/cron enable %s", j.ID)))
		}
		if j.Mute {
			btns = append(btns, DefaultBtn(e.i18n.T(MsgCronBtnUnmute), fmt.Sprintf("act:/cron unmute %s", j.ID)))
		} else {
			btns = append(btns, DefaultBtn(e.i18n.T(MsgCronBtnMute), fmt.Sprintf("act:/cron mute %s", j.ID)))
		}
		btns = append(btns, DangerBtn(e.i18n.T(MsgCronBtnDelete), fmt.Sprintf("act:/cron delete %s", j.ID)))
		cb.ButtonsEqual(btns...)
	}

	cb.Divider()
	cb.Note(e.i18n.T(MsgCronCardHint))
	cb.Buttons(e.cardBackButton())
	return cb.Build()
}

func (e *Engine) renderTimerCard(sessionKey string, userID string) *Card {
	if e.timerScheduler == nil {
		return e.simpleCard(e.i18n.T(MsgCardTitleTimer), "blue", e.i18n.T(MsgTimerNotAvailable))
	}

	jobs := e.timerScheduler.Store().ListPending()
	// Filter to current session
	var filtered []*TimerJob
	for _, j := range jobs {
		if j.SessionKey == sessionKey {
			filtered = append(filtered, j)
		}
	}
	if len(filtered) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleTimer), "blue", e.i18n.T(MsgTimerEmpty))
	}

	cb := NewCard().Title(e.i18n.T(MsgCardTitleTimer), "blue")
	cb.Markdown(fmt.Sprintf(e.i18n.T(MsgTimerListTitle), len(filtered)))

	for _, j := range filtered {
		desc := j.Description
		if desc == "" {
			if j.IsShellJob() {
				desc = "🖥 " + truncateStr(j.Exec, 60)
			} else {
				desc = truncateStr(j.Prompt, 60)
			}
		}
		if j.Mute {
			desc += " [mute]"
		}

		remaining := FormatTimerRemaining(j.ScheduledAt)

		var sb strings.Builder
		fmt.Fprintf(&sb, "⏰ %s\n", desc)
		sb.WriteString(e.i18n.Tf(MsgTimerIDLabel, j.ID))
		sb.WriteString(e.i18n.Tf(MsgTimerScheduledLabel, j.ScheduledAt.Format("2006-01-02 15:04"), remaining))
		if j.LastError != "" {
			sb.WriteString(e.i18n.Tf(MsgTimerFailedSuffix, truncateStr(j.LastError, 40)))
		}
		cb.Markdown(sb.String())

		var btns []CardButton
		if j.Mute {
			btns = append(btns, DefaultBtn(e.i18n.T(MsgTimerBtnUnmute), fmt.Sprintf("act:/timer unmute %s", j.ID)))
		} else {
			btns = append(btns, DefaultBtn(e.i18n.T(MsgTimerBtnMute), fmt.Sprintf("act:/timer mute %s", j.ID)))
		}
		btns = append(btns, DangerBtn(e.i18n.T(MsgTimerBtnDelete), fmt.Sprintf("act:/timer delete %s", j.ID)))
		cb.ButtonsEqual(btns...)
	}

	cb.Divider()
	cb.Note(e.i18n.T(MsgTimerCardHint))
	cb.Buttons(e.cardBackButton())
	return cb.Build()
}

func (e *Engine) renderCommandsCard() *Card {
	cmds := e.commands.ListAll()
	if len(cmds) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleCommands), "purple", e.i18n.T(MsgCommandsEmpty))
	}

	var sb strings.Builder
	sb.WriteString(e.i18n.Tf(MsgCommandsTitle, len(cmds)))
	for _, c := range cmds {
		tag := ""
		if c.Source == "agent" {
			tag = e.i18n.T(MsgCommandsTagAgent)
		} else if c.Exec != "" {
			tag = e.i18n.T(MsgCommandsTagShell)
		}
		desc := c.Description
		if desc == "" {
			if c.Exec != "" {
				desc = "$ " + truncateStr(c.Exec, 60)
			} else {
				desc = truncateStr(c.Prompt, 60)
			}
		}
		sb.WriteString(fmt.Sprintf("/%s%s — %s\n", c.Name, tag, desc))
	}

	return NewCard().Title(e.i18n.T(MsgCardTitleCommands), "purple").
		Markdown(sb.String()).
		Note(e.i18n.T(MsgCommandsHint)).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderAliasCard() *Card {
	e.aliasMu.RLock()
	defer e.aliasMu.RUnlock()

	if len(e.aliases) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleAlias), "purple", e.i18n.T(MsgAliasEmpty))
	}

	names := make([]string, 0, len(e.aliases))
	for n := range e.aliases {
		names = append(names, n)
	}
	sort.Strings(names)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(e.i18n.T(MsgAliasListHeader), len(e.aliases)))
	sb.WriteString("\n")
	for _, n := range names {
		sb.WriteString(fmt.Sprintf("`%s` → `%s`\n", n, e.aliases[n]))
	}

	return NewCard().Title(e.i18n.T(MsgCardTitleAlias), "purple").
		Markdown(sb.String()).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderConfigCard() *Card {
	items := e.configItems()
	isZh := e.i18n.IsZhLike()

	var sb strings.Builder
	sb.WriteString(e.i18n.T(MsgConfigTitle))
	for _, item := range items {
		sb.WriteString(fmt.Sprintf("`%s` = `%s`\n  %s\n\n", item.key, item.getFunc(), item.description(isZh)))
	}

	return NewCard().Title(e.i18n.T(MsgCardTitleConfig), "grey").
		Markdown(sb.String()).
		Note(e.i18n.T(MsgConfigHint)).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderSkillsCard(registry *SkillRegistry) *Card {
	skills := registry.ListAll()
	if len(skills) == 0 {
		return e.simpleCard(e.i18n.T(MsgCardTitleSkills), "purple", e.i18n.T(MsgSkillsEmpty))
	}

	var sb strings.Builder
	sb.WriteString(e.i18n.Tf(MsgSkillsTitle, e.agent.Name(), len(skills)))
	for _, s := range skills {
		sb.WriteString(fmt.Sprintf("  /%s — %s\n", s.Name, s.Description))
	}

	return NewCard().Title(e.i18n.T(MsgCardTitleSkills), "purple").
		Markdown(sb.String()).
		Note(e.i18n.T(MsgSkillsHint)).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderDoctorCard() *Card {
	results := RunDoctorChecks(e.ctx, e.agent, e.platformSnapshot(), e.dataDir)
	report := FormatDoctorResults(results, e.i18n)
	return NewCard().
		Title(e.i18n.T(MsgCardTitleDoctor), "orange").
		Markdown(report).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderVersionCard() *Card {
	return NewCard().
		Title(e.i18n.T(MsgCardTitleVersion), "grey").
		Markdown(VersionInfo).
		Buttons(e.cardBackButton()).
		Build()
}

func (e *Engine) renderUpgradeCard() *Card {
	title := e.i18n.T(MsgCardTitleUpgrade)
	cur := CurrentVersion
	if cur == "" || cur == "dev" {
		return e.simpleCard(title, "grey", e.i18n.T(MsgUpgradeDevBuild))
	}

	type result struct {
		release *ReleaseInfo
		err     error
	}
	ch := make(chan result, 1)
	useGitee := e.i18n.IsZhLike()
	go func() {
		r, err := CheckForUpdate(cur, useGitee)
		ch <- result{r, err}
	}()

	var content string
	select {
	case res := <-ch:
		if res.err != nil {
			content = e.i18n.Tf(MsgError, res.err)
		} else if res.release == nil {
			content = fmt.Sprintf(e.i18n.T(MsgUpgradeUpToDate), cur)
		} else {
			body := res.release.Body
			if len([]rune(body)) > 300 {
				body = string([]rune(body)[:300]) + "…"
			}
			content = fmt.Sprintf(e.i18n.T(MsgUpgradeAvailable), cur, res.release.TagName, body)
		}
	case <-time.After(8 * time.Second):
		content = "⏱ " + e.i18n.T(MsgUpgradeChecking) + e.i18n.T(MsgUpgradeTimeoutSuffix)
	}

	return NewCard().
		Title(title, "grey").
		Markdown(content).
		Buttons(e.cardBackButton()).
		Build()
}

// ──────────────────────────────────────────────────────────────
// /memory command
// ──────────────────────────────────────────────────────────────

func (e *Engine) cmdMemory(p Platform, msg *Message, args []string) {
	agent, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	mp, ok := agent.(MemoryFileProvider)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryNotSupported))
		return
	}

	if len(args) == 0 {
		// /memory — show project memory
		e.showMemoryFile(p, msg, mp.ProjectMemoryFile(), false)
		return
	}

	sub := matchSubCommand(strings.ToLower(args[0]), []string{"add", "global", "show", "help"})
	switch sub {
	case "add":
		text := strings.TrimSpace(strings.Join(args[1:], " "))
		if text == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryAddUsage))
			return
		}
		e.appendMemoryFile(p, msg, mp.ProjectMemoryFile(), text)

	case "global":
		if len(args) == 1 {
			// /memory global — show global memory
			e.showMemoryFile(p, msg, mp.GlobalMemoryFile(), true)
			return
		}
		if strings.ToLower(args[1]) == "add" {
			text := strings.TrimSpace(strings.Join(args[2:], " "))
			if text == "" {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryAddUsage))
				return
			}
			e.appendMemoryFile(p, msg, mp.GlobalMemoryFile(), text)
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryAddUsage))
		}

	case "show":
		e.showMemoryFile(p, msg, mp.ProjectMemoryFile(), false)

	case "help", "--help", "-h":
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryAddUsage))

	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryAddUsage))
	}
}

func (e *Engine) showMemoryFile(p Platform, msg *Message, filePath string, isGlobal bool) {
	if filePath == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryNotSupported))
		return
	}

	data, err := os.ReadFile(filePath)
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryEmpty), filePath))
		return
	}

	content := string(data)
	if len([]rune(content)) > 2000 {
		content = string([]rune(content)[:2000]) + "\n\n... (truncated)"
	}

	if isGlobal {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryShowGlobal), filePath, content))
	} else {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryShowProject), filePath, content))
	}
}

func (e *Engine) appendMemoryFile(p Platform, msg *Message, filePath, text string) {
	if filePath == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMemoryNotSupported))
		return
	}

	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryAddFailed), err))
		return
	}

	f, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryAddFailed), err))
		return
	}
	defer f.Close()

	entry := "\n- " + text + "\n"
	if _, err := f.WriteString(entry); err != nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryAddFailed), err))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgMemoryAdded), filePath))
}

// ──────────────────────────────────────────────────────────────
// /cron command
// ──────────────────────────────────────────────────────────────

func (e *Engine) cmdCron(p Platform, msg *Message, args []string) {
	if e.cronScheduler == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronNotAvailable))
		return
	}

	if len(args) == 0 {
		if !supportsCards(p) {
			e.cmdCronList(p, msg)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderCronCard(msg.SessionKey, msg.UserID))
		return
	}

	sub := matchSubCommand(strings.ToLower(args[0]), []string{
		"add", "addexec", "list", "exec", "run", "trigger", "del", "delete", "rm", "remove", "enable", "disable", "mute", "unmute", "setup",
	})
	switch sub {
	case "add":
		e.cmdCronAdd(p, msg, args[1:])
	case "addexec":
		e.cmdCronAddExec(p, msg, args[1:])
	case "list":
		e.cmdCronList(p, msg)
	case "exec", "run", "trigger":
		e.cmdCronExec(p, msg, args[1:])
	case "del", "delete", "rm", "remove":
		e.cmdCronDel(p, msg, args[1:])
	case "enable":
		e.cmdCronToggle(p, msg, args[1:], true)
	case "disable":
		e.cmdCronToggle(p, msg, args[1:], false)
	case "mute":
		e.cmdCronMute(p, msg, args[1:], true)
	case "unmute":
		e.cmdCronMute(p, msg, args[1:], false)
	case "setup":
		e.cmdCronSetup(p, msg)
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronUsage))
	}
}

func (e *Engine) cmdCronAdd(p Platform, msg *Message, args []string) {
	// /cron add <min> <hour> <day> <month> <weekday> <prompt...>
	if len(args) < 6 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronAddUsage))
		return
	}

	cronExpr := strings.Join(args[:5], " ")
	prompt := strings.Join(args[5:], " ")

	job := &CronJob{
		ID:         GenerateCronID(),
		Project:    e.name,
		SessionKey: msg.SessionKey,
		CronExpr:   cronExpr,
		Prompt:     prompt,
		Enabled:    true,
		CreatedAt:  time.Now(),
	}

	if err := e.cronScheduler.AddJob(job); err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronAdded), job.ID, cronExpr, truncateStr(prompt, 60)))
}

func (e *Engine) cmdCronAddExec(p Platform, msg *Message, args []string) {
	if !e.isAdmin(msg.UserID) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/cron addexec"))
		return
	}

	// /cron addexec <min> <hour> <day> <month> <weekday> <shell command...>
	if len(args) < 6 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronAddExecUsage))
		return
	}

	cronExpr := strings.Join(args[:5], " ")
	shellCmd := strings.Join(args[5:], " ")

	job := &CronJob{
		ID:         GenerateCronID(),
		Project:    e.name,
		SessionKey: msg.SessionKey,
		CronExpr:   cronExpr,
		Exec:       shellCmd,
		Enabled:    true,
		CreatedAt:  time.Now(),
	}

	if err := e.cronScheduler.AddJob(job); err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronAddedExec), job.ID, cronExpr, truncateStr(shellCmd, 60)))
}

func (e *Engine) cmdCronList(p Platform, msg *Message) {
	jobs := e.cronScheduler.Store().ListByProject(e.name)
	if len(jobs) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronEmpty))
		return
	}

	lang := e.i18n.CurrentLang()
	now := time.Now()
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(e.i18n.T(MsgCronListTitle), len(jobs)))
	sb.WriteString("\n")
	sb.WriteString("\n")

	for i, j := range jobs {
		if i > 0 {
			sb.WriteString("\n")
		}

		status := "✅"
		if !j.Enabled {
			status = "⏸"
		}
		desc := j.Description
		if desc == "" {
			if j.IsShellJob() {
				desc = "🖥 " + truncateStr(j.Exec, 60)
			} else {
				desc = truncateStr(j.Prompt, 60)
			}
		}
		if j.Mute {
			desc += " [mute]"
		}
		sb.WriteString(fmt.Sprintf("%s %s\n", status, desc))

		sb.WriteString(fmt.Sprintf("ID: %s\n", j.ID))

		human := cronDisplaySchedule(j.CronExpr, lang)
		loc := cronDisplayLocation(j.CronExpr)
		sb.WriteString(e.i18n.Tf(MsgCronScheduleLabel, human, j.CronExpr))

		nextRun := e.cronScheduler.NextRun(j.ID).In(loc)
		if !nextRun.IsZero() {
			fmtStr := cronTimeFormat(nextRun, now.In(loc))
			sb.WriteString(e.i18n.Tf(MsgCronNextRunLabel, nextRun.Format(fmtStr)))
		}

		if !j.LastRun.IsZero() {
			lastRun := j.LastRun.In(loc)
			fmtStr := cronTimeFormat(lastRun, now.In(loc))
			sb.WriteString(e.i18n.Tf(MsgCronLastRunLabel, lastRun.Format(fmtStr)))
			if j.LastError != "" {
				sb.WriteString(fmt.Sprintf(" (failed: %s)", truncateStr(j.LastError, 40)))
			}
			sb.WriteString("\n")
		}
	}

	sb.WriteString(fmt.Sprintf("\n%s", e.i18n.T(MsgCronListFooter)))
	e.reply(p, msg.ReplyCtx, sb.String())
}

func (e *Engine) cmdCronExec(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronExecUsage))
		return
	}
	id := args[0]
	job := e.cronScheduler.store.Get(id)
	if job == nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronNotFound), id))
		return
	}
	if job.IsShellJob() && !e.isAdmin(msg.UserID) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/cron exec"))
		return
	}
	if err := e.cronScheduler.RunJobNow(id); err != nil {
		switch {
		case errors.Is(err, ErrCronJobNotFound):
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronNotFound), id))
		case errors.Is(err, ErrCronProjectNotFound):
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronProjectUnavailable))
		default:
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		}
		return
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronTriggered), id))
}

func (e *Engine) cmdCronDel(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronDelUsage))
		return
	}
	id := args[0]
	if e.cronScheduler.RemoveJob(id) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronDeleted), id))
	} else {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronNotFound), id))
	}
}

func (e *Engine) cmdCronToggle(p Platform, msg *Message, args []string, enable bool) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronDelUsage))
		return
	}
	id := args[0]
	var err error
	if enable {
		err = e.cronScheduler.EnableJob(id)
	} else {
		err = e.cronScheduler.DisableJob(id)
	}
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	if enable {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronEnabled), id))
	} else {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronDisabled), id))
	}
}

func (e *Engine) cmdCronMute(p Platform, msg *Message, args []string, mute bool) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCronDelUsage))
		return
	}
	id := args[0]
	if !e.cronScheduler.Store().SetMute(id, mute) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronNotFound), id))
		return
	}
	if mute {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronMuted), id))
	} else {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronUnmuted), id))
	}
}

func (e *Engine) cmdCronSetup(p Platform, msg *Message) {
	result, baseName, err := e.setupMemoryFile()
	switch result {
	case setupNative:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSetupNative))
	case setupNoMemory:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelaySetupNoMemory))
	case setupExists:
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelaySetupExists), baseName))
	case setupError:
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
	case setupOK:
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCronSetupOK), baseName))
	}
}

// ──────────────────────────────────────────────────────────────
// /timer command
// ──────────────────────────────────────────────────────────────

func (e *Engine) cmdTimer(p Platform, msg *Message, args []string) {
	if e.timerScheduler == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerNotAvailable))
		return
	}

	if len(args) == 0 {
		if !supportsCards(p) {
			e.cmdTimerList(p, msg)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderTimerCard(msg.SessionKey, msg.UserID))
		return
	}

	sub := matchSubCommand(strings.ToLower(args[0]), []string{
		"add", "addexec", "list", "del", "delete", "rm", "remove", "mute", "unmute",
	})
	switch sub {
	case "add":
		e.cmdTimerAdd(p, msg, args[1:])
	case "addexec":
		e.cmdTimerAddExec(p, msg, args[1:])
	case "list":
		e.cmdTimerList(p, msg)
	case "del", "delete", "rm", "remove":
		e.cmdTimerDel(p, msg, args[1:])
	case "mute":
		e.cmdTimerMute(p, msg, args[1:], true)
	case "unmute":
		e.cmdTimerMute(p, msg, args[1:], false)
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerUsage))
	}
}

func (e *Engine) cmdTimerAdd(p Platform, msg *Message, args []string) {
	// /timer add <delay_or_time> <prompt...>
	if len(args) < 2 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerAddUsage))
		return
	}

	fireAt, err := ParseDelayOrTime(args[0])
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	prompt := strings.Join(args[1:], " ")

	job := &TimerJob{
		ID:          GenerateTimerID(),
		Project:     e.name,
		SessionKey:  msg.SessionKey,
		ScheduledAt: fireAt,
		Prompt:      prompt,
		CreatedAt:   time.Now(),
	}

	if err := e.timerScheduler.AddJob(job); err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	remaining := FormatTimerRemaining(fireAt)
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTimerAdded), job.ID, remaining, truncateStr(prompt, 60)))
}

func (e *Engine) cmdTimerAddExec(p Platform, msg *Message, args []string) {
	if !e.isAdmin(msg.UserID) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/timer addexec"))
		return
	}

	// /timer addexec <delay_or_time> <shell command...>
	if len(args) < 2 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerAddExecUsage))
		return
	}

	fireAt, err := ParseDelayOrTime(args[0])
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	shellCmd := strings.Join(args[1:], " ")

	job := &TimerJob{
		ID:          GenerateTimerID(),
		Project:     e.name,
		SessionKey:  msg.SessionKey,
		ScheduledAt: fireAt,
		Exec:        shellCmd,
		CreatedAt:   time.Now(),
	}

	if err := e.timerScheduler.AddJob(job); err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	remaining := FormatTimerRemaining(fireAt)
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTimerAddedExec), job.ID, remaining, truncateStr(shellCmd, 60)))
}

func (e *Engine) cmdTimerList(p Platform, msg *Message) {
	jobs := e.timerScheduler.Store().ListPending()
	// Filter to current session
	var filtered []*TimerJob
	for _, j := range jobs {
		if j.SessionKey == msg.SessionKey {
			filtered = append(filtered, j)
		}
	}
	if len(filtered) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerEmpty))
		return
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, e.i18n.T(MsgTimerListTitle), len(filtered))
	sb.WriteString("\n")

	for i, j := range filtered {
		if i > 0 {
			sb.WriteString("\n")
		}
		desc := j.Description
		if desc == "" {
			if j.IsShellJob() {
				desc = "🖥 " + truncateStr(j.Exec, 60)
			} else {
				desc = truncateStr(j.Prompt, 60)
			}
		}
		if j.Mute {
			desc += " [mute]"
		}
		remaining := FormatTimerRemaining(j.ScheduledAt)
		fmt.Fprintf(&sb, "⏰ %s (%s)\n", desc, remaining)
		fmt.Fprintf(&sb, "ID: %s\n", j.ID)
	}

	fmt.Fprintf(&sb, "\n%s", e.i18n.T(MsgTimerListFooter))
	e.reply(p, msg.ReplyCtx, sb.String())
}

func (e *Engine) cmdTimerDel(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerDelUsage))
		return
	}
	id := args[0]
	if !e.timerScheduler.RemoveJob(id) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerNotFound))
		return
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTimerDeleted), id))
}

func (e *Engine) cmdTimerMute(p Platform, msg *Message, args []string, mute bool) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerMuteUsage))
		return
	}
	id := args[0]
	if !e.timerScheduler.SetMute(id, mute) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgTimerNotFound))
		return
	}
	if mute {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTimerMuted), id))
	} else {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgTimerUnmuted), id))
	}
}

// ──────────────────────────────────────────────────────────────
// Heartbeat management commands
// ──────────────────────────────────────────────────────────────

func (e *Engine) cmdHeartbeat(p Platform, msg *Message, args []string) {
	if e.heartbeatScheduler == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatNotAvailable))
		return
	}

	status := e.heartbeatScheduler.Status(e.name)
	if status == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatNotAvailable))
		return
	}

	sub := "status"
	if len(args) > 0 {
		sub = matchSubCommand(strings.ToLower(args[0]), []string{
			"status", "pause", "stop", "resume", "start", "run", "trigger", "interval",
		})
	}

	switch sub {
	case "status", "":
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderHeartbeatCard())
			return
		}
		e.cmdHeartbeatStatusText(p, msg, status)
	case "pause", "stop":
		e.heartbeatScheduler.Pause(e.name)
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderHeartbeatCard())
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatPaused))
		}
	case "resume", "start":
		e.heartbeatScheduler.Resume(e.name)
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderHeartbeatCard())
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatResumed))
		}
	case "run", "trigger":
		e.heartbeatScheduler.TriggerNow(e.name)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatTriggered))
	case "interval":
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatUsage))
			return
		}
		mins, err := strconv.Atoi(args[1])
		if err != nil || mins <= 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatInvalidMins))
			return
		}
		e.heartbeatScheduler.SetInterval(e.name, mins)
		if supportsCards(p) {
			e.replyWithCard(p, msg.ReplyCtx, e.renderHeartbeatCard())
		} else {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgHeartbeatInterval), mins))
		}
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgHeartbeatUsage))
	}
}

func (e *Engine) cmdHeartbeatStatusText(p Platform, msg *Message, st *HeartbeatStatus) {
	stateStr, yesNo := e.heartbeatLocalizedHelpers()

	lastRunStr := ""
	if !st.LastRun.IsZero() {
		lang := e.i18n.CurrentLang()
		switch lang {
		case LangChinese, LangTraditionalChinese:
			lastRunStr = "上次执行: " + st.LastRun.Format("01-02 15:04:05") + "\n"
		case LangJapanese:
			lastRunStr = "最終実行: " + st.LastRun.Format("01-02 15:04:05") + "\n"
		default:
			lastRunStr = "Last run: " + st.LastRun.Format("01-02 15:04:05") + "\n"
		}
		if st.LastError != "" {
			lastRunStr += "⚠️ " + truncateStr(st.LastError, 80) + "\n"
		}
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgHeartbeatStatus),
		stateStr(st.Paused),
		st.IntervalMins,
		yesNo(st.OnlyWhenIdle),
		yesNo(st.Silent),
		st.RunCount,
		st.ErrorCount,
		st.SkippedBusy,
		lastRunStr,
	))
}

func (e *Engine) heartbeatLocalizedHelpers() (stateStr func(paused bool) string, yesNo func(bool) string) {
	lang := e.i18n.CurrentLang()
	switch lang {
	case LangChinese, LangTraditionalChinese:
		stateStr = func(paused bool) string {
			if paused {
				return "⏸ 已暂停"
			}
			return "▶️ 运行中"
		}
		yesNo = func(b bool) string {
			if b {
				return "是"
			}
			return "否"
		}
	case LangJapanese:
		stateStr = func(paused bool) string {
			if paused {
				return "⏸ 一時停止"
			}
			return "▶️ 実行中"
		}
		yesNo = func(b bool) string {
			if b {
				return "はい"
			}
			return "いいえ"
		}
	default:
		stateStr = func(paused bool) string {
			if paused {
				return "⏸ paused"
			}
			return "▶️ running"
		}
		yesNo = func(b bool) string {
			if b {
				return "yes"
			}
			return "no"
		}
	}
	return
}

func (e *Engine) renderHeartbeatCard() *Card {
	if e.heartbeatScheduler == nil {
		return e.simpleCard(e.i18n.T(MsgCardTitleHeartbeat), "purple", e.i18n.T(MsgHeartbeatNotAvailable))
	}
	st := e.heartbeatScheduler.Status(e.name)
	if st == nil {
		return e.simpleCard(e.i18n.T(MsgCardTitleHeartbeat), "purple", e.i18n.T(MsgHeartbeatNotAvailable))
	}

	stateStr, yesNo := e.heartbeatLocalizedHelpers()
	lang := e.i18n.CurrentLang()

	lastRunStr := ""
	if !st.LastRun.IsZero() {
		switch lang {
		case LangChinese, LangTraditionalChinese:
			lastRunStr = "上次执行: " + st.LastRun.Format("01-02 15:04:05") + "\n"
		case LangJapanese:
			lastRunStr = "最終実行: " + st.LastRun.Format("01-02 15:04:05") + "\n"
		default:
			lastRunStr = "Last run: " + st.LastRun.Format("01-02 15:04:05") + "\n"
		}
		if st.LastError != "" {
			lastRunStr += "⚠️ " + truncateStr(st.LastError, 80) + "\n"
		}
	}

	body := fmt.Sprintf(e.i18n.T(MsgHeartbeatStatus),
		stateStr(st.Paused),
		st.IntervalMins,
		yesNo(st.OnlyWhenIdle),
		yesNo(st.Silent),
		st.RunCount,
		st.ErrorCount,
		st.SkippedBusy,
		lastRunStr,
	)

	cb := NewCard().Title(e.i18n.T(MsgCardTitleHeartbeat), "purple").Markdown(body)

	var actionBtns []CardButton
	if st.Paused {
		actionBtns = append(actionBtns, PrimaryBtn("▶️ Resume", "act:/heartbeat resume"))
	} else {
		actionBtns = append(actionBtns, DefaultBtn("⏸ Pause", "act:/heartbeat pause"))
	}
	actionBtns = append(actionBtns, DefaultBtn("💓 Run Now", "act:/heartbeat run"))
	cb.Buttons(actionBtns...)

	cb.Buttons(e.cardBackButton())

	return cb.Build()
}

// ──────────────────────────────────────────────────────────────
// Custom command execution & management
// ──────────────────────────────────────────────────────────────

func (e *Engine) executeCustomCommand(p Platform, msg *Message, cmd *CustomCommand, args []string) {
	if cmd.Exec != "" && !e.isAdmin(msg.UserID) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/"+cmd.Name))
		return
	}
	// If this is an exec command, run shell command directly
	if cmd.Exec != "" {
		go e.executeShellCommand(p, msg, cmd, args)
		return
	}

	// Otherwise, use prompt template
	prompt := ExpandPrompt(cmd.Prompt, args)

	// Resolve workspace-aware agent in multi-workspace mode. Without this the
	// custom command always runs against the global e.agent (with the
	// project-level work_dir), bypassing any per-channel binding written by
	// /workspace bind.
	agent, sessions, interactiveKey, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	laneKey := e.messageLaneKey(msg)
	// The session bucket is keyed by the foreground lane (the plain chat key
	// before the first /bg). In multi-workspace mode interactiveKey adds the
	// workspace prefix, which would create a second, hidden session.
	session := sessions.GetOrCreateActive(laneKey)
	lockGen, locked := session.TryLock()
	if !locked {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}

	slog.Info("executing custom command",
		"command", cmd.Name,
		"source", cmd.Source,
		"user", msg.UserName,
		"workspace", workspaceDir,
	)

	msg.Content = prompt
	go e.processInteractiveMessageWith(p, msg, session, agent, sessions, interactiveKey, workspaceDir, msg.SessionKey, laneKey, lockGen)
}

// executeShellCommand runs a shell command and sends the output to the user.
func (e *Engine) executeShellCommand(p Platform, msg *Message, cmd *CustomCommand, args []string) {
	slog.Info("executing shell command",
		"command", cmd.Name,
		"exec", cmd.Exec,
		"user", msg.UserName,
	)

	// Expand placeholders in exec command
	execCmd := ExpandPrompt(cmd.Exec, args)

	// Determine working directory
	workDir := cmd.WorkDir
	if workDir == "" {
		// Default to agent's work_dir if available
		if e.agent != nil {
			if agentOpts, ok := e.agent.(interface{ GetWorkDir() string }); ok {
				workDir = agentOpts.GetWorkDir()
			}
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	if cmd.Quiet {
		_ = e.runShellQuiet(p, msg.ReplyCtx, execCmd, workDir, 60*time.Second, 4000)
		return
	}
	_ = e.runShellWithProgress(p, msg.ReplyCtx, execCmd, workDir, 60*time.Second, 4000)
}

// runShellQuiet runs a quiet exec command (CustomCommand.Quiet): no progress
// message, stdout sent as plain text and nothing at all when it is empty. A
// failure is reported like runShellWithProgress reports it, preserving both
// stdout and stderr; a timeout likewise.
func (e *Engine) runShellQuiet(p Platform, replyCtx any, command, workDir string, timeout time.Duration, maxOutput int) error {
	cmdLabel := truncateStr(command, 60)
	ctx, cancel := context.WithTimeout(e.ctx, timeout)
	defer cancel()
	cmd := shellExecCommand(ctx, e.shell, e.shellFlag, e.shellProfile, command)
	cmd.Dir = workDir
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := strings.TrimSpace(stdout.String())
	errOut := strings.TrimSpace(stderr.String())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		combined := joinShellStreams(out, errOut)
		e.send(p, replyCtx, e.formatShellTimeout(cmdLabel, combined, maxOutput))
		return fmt.Errorf("command timed out after %s", timeout)
	}
	// If the command itself exited 0 and only WaitDelay expired because a
	// background child kept stdout/stderr open, do not report a failure.
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
		err = nil
	}
	if err != nil {
		detail := joinShellStreams(out, errOut)
		if detail == "" {
			detail = err.Error()
		}
		exitCode := -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		e.reply(p, replyCtx, fmt.Sprintf("❌ `%s` (exit code %d)\n```\n%s\n```", cmdLabel, exitCode, truncateRunes(detail, maxOutput)))
		return err
	}
	if out != "" {
		e.reply(p, replyCtx, truncateRunes(out, maxOutput))
	}
	return nil
}

func joinShellStreams(stdout, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		return stdout + "\n" + stderr
	case stdout != "":
		return stdout
	default:
		return stderr
	}
}

func (e *Engine) cmdCommands(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		if !supportsCards(p) {
			e.cmdCommandsList(p, msg)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderCommandsCard())
		return
	}

	sub := matchSubCommand(strings.ToLower(args[0]), []string{
		"list", "add", "addexec", "del", "delete", "rm", "remove",
	})
	switch sub {
	case "list":
		e.cmdCommandsList(p, msg)
	case "add":
		e.cmdCommandsAdd(p, msg, args[1:])
	case "addexec":
		e.cmdCommandsAddExec(p, msg, args[1:])
	case "del", "delete", "rm", "remove":
		e.cmdCommandsDel(p, msg, args[1:])
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsUsage))
	}
}

func (e *Engine) cmdCommandsList(p Platform, msg *Message) {
	cmds := e.commands.ListAll()
	if len(cmds) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsEmpty))
		return
	}

	var sb strings.Builder
	sb.WriteString(e.i18n.Tf(MsgCommandsTitle, len(cmds)))

	for _, c := range cmds {
		// Tag
		tag := ""
		if c.Source == "agent" {
			tag = " [agent]"
		} else if c.Exec != "" {
			tag = " [shell]"
		}
		sb.WriteString(fmt.Sprintf("/%s%s\n", c.Name, tag))

		// Description or fallback
		desc := c.Description
		if desc == "" {
			if c.Exec != "" {
				desc = "$ " + truncateStr(c.Exec, 60)
			} else {
				desc = truncateStr(c.Prompt, 60)
			}
		}
		sb.WriteString(fmt.Sprintf("  %s\n\n", desc))
	}

	sb.WriteString(e.i18n.T(MsgCommandsHint))
	e.reply(p, msg.ReplyCtx, sb.String())
}

func (e *Engine) cmdCommandsAdd(p Platform, msg *Message, args []string) {
	// /commands add <name> <prompt...>
	if len(args) < 2 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsAddUsage))
		return
	}

	name := strings.ToLower(args[0])
	prompt := strings.Join(args[1:], " ")

	if _, exists := e.commands.Resolve(name); exists {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandsAddExists), name, name))
		return
	}

	e.commands.Add(name, "", prompt, "", "", "config")

	if e.commandSaveAddFunc != nil {
		if err := e.commandSaveAddFunc(name, "", prompt, "", ""); err != nil {
			slog.Error("failed to persist command", "error", err)
		}
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandsAdded), name, truncateStr(prompt, 80)))
}

func (e *Engine) cmdCommandsAddExec(p Platform, msg *Message, args []string) {
	if !e.isAdmin(msg.UserID) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAdminRequired), "/commands addexec"))
		return
	}
	// /commands addexec <name> <shell command...>
	// /commands addexec --work-dir <dir> <name> <shell command...>
	if len(args) < 2 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsAddExecUsage))
		return
	}

	// Parse --work-dir flag
	workDir := ""
	i := 0
	if args[0] == "--work-dir" && len(args) >= 3 {
		workDir = args[1]
		i = 2
	}

	if i >= len(args) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsAddExecUsage))
		return
	}

	name := strings.ToLower(args[i])
	execCmd := ""
	if i+1 < len(args) {
		execCmd = strings.Join(args[i+1:], " ")
	}

	if execCmd == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsAddExecUsage))
		return
	}

	if _, exists := e.commands.Resolve(name); exists {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandsAddExists), name, name))
		return
	}

	e.commands.Add(name, "", "", execCmd, workDir, "config")

	if e.commandSaveAddFunc != nil {
		if err := e.commandSaveAddFunc(name, "", "", execCmd, workDir); err != nil {
			slog.Error("failed to persist command", "error", err)
		}
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandsExecAdded), name, truncateStr(execCmd, 80)))
}

func (e *Engine) cmdCommandsDel(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCommandsDelUsage))
		return
	}
	name := strings.ToLower(args[0])

	if !e.commands.Remove(name) {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandsNotFound), name))
		return
	}

	if e.commandSaveDelFunc != nil {
		if err := e.commandSaveDelFunc(name); err != nil {
			slog.Error("failed to persist command removal", "error", err)
		}
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgCommandsDeleted), name))
}

// ──────────────────────────────────────────────────────────────
// Skill discovery & execution
// ──────────────────────────────────────────────────────────────

func (e *Engine) executeSkill(p Platform, msg *Message, skill *Skill, args []string) {
	prompt := BuildSkillInvocationPrompt(skill, args)
	_, _, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	// Resolve workspace-aware agent in multi-workspace mode. Without this the
	// skill always runs against the global e.agent (with the project-level
	// work_dir), bypassing any per-channel binding written by /workspace bind.
	agent, sessions, interactiveKey, workspaceDir, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}

	laneKey := e.messageLaneKey(msg)
	// The session bucket is keyed by the foreground lane (the plain chat key
	// before the first /bg). In multi-workspace mode interactiveKey adds the
	// workspace prefix, which would create a second, hidden session.
	session := sessions.GetOrCreateActive(laneKey)
	lockGen, locked := session.TryLock()
	if !locked {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}

	slog.Info("executing skill",
		"skill", skill.Name,
		"source", skill.Source,
		"user", msg.UserName,
		"workspace", workspaceDir,
	)

	msg.Content = prompt
	go e.processInteractiveMessageWith(p, msg, session, agent, sessions, interactiveKey, workspaceDir, msg.SessionKey, laneKey, lockGen)
}

func (e *Engine) cmdSkills(p Platform, msg *Message) {
	registry, err := e.skillsForMessage(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	if !supportsCards(p) {
		skills := registry.ListAll()
		if len(skills) == 0 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSkillsEmpty))
			return
		}

		var sb strings.Builder
		sb.WriteString(e.i18n.Tf(MsgSkillsTitle, e.agent.Name(), len(skills)))

		for _, s := range skills {
			sb.WriteString(fmt.Sprintf("  /%s — %s\n", displayCommandForPlatform(p.Name(), s.Name), s.Description))
		}

		sb.WriteString("\n" + e.i18n.T(MsgSkillsHint))
		if _, skillsOmitted := e.menuCommandsForPlatform(p.Name()); skillsOmitted && strings.EqualFold(p.Name(), "telegram") {
			sb.WriteString("\n" + e.i18n.T(MsgSkillsTelegramMenuHint))
		}
		e.reply(p, msg.ReplyCtx, sb.String())
		return
	}

	e.replyWithCard(p, msg.ReplyCtx, e.renderSkillsCard(registry))
}

func displayCommandForPlatform(platformName, command string) string {
	if !strings.EqualFold(platformName, "telegram") {
		return command
	}
	if sanitized := sanitizeTelegramDisplayCommand(command); sanitized != "" {
		return sanitized
	}
	return command
}

func sanitizeTelegramDisplayCommand(cmd string) string {
	cmd = strings.ToLower(cmd)
	var b strings.Builder
	for _, c := range cmd {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	result := b.String()
	for strings.Contains(result, "__") {
		result = strings.ReplaceAll(result, "__", "_")
	}
	result = strings.Trim(result, "_")
	if len(result) == 0 || result[0] < 'a' || result[0] > 'z' {
		return ""
	}
	if len(result) > 32 {
		result = result[:32]
	}
	return result
}

// ── /config command ──────────────────────────────────────────

// configItem describes a configurable runtime parameter.
type configItem struct {
	key     string
	desc    string // en description
	descZh  string // zh description
	getFunc func() string
	setFunc func(string) error
}

func (ci configItem) description(isZh bool) string {
	if isZh && ci.descZh != "" {
		return ci.descZh
	}
	return ci.desc
}

func (e *Engine) configItems() []configItem {
	return []configItem{
		{
			key:    "mode",
			desc:   "Display mode: full, compact, quiet",
			descZh: "显示模式: full, compact, quiet",
			getFunc: func() string {
				if e.display.Mode == "" {
					return "full"
				}
				return e.display.Mode
			},
			setFunc: func(v string) error {
				switch v {
				case "full":
					e.display.Mode = "full"
					e.display.ThinkingMessages = true
					e.display.ToolMessages = true
				case "compact", "quiet":
					e.display.Mode = v
					e.display.ThinkingMessages = false
					e.display.ToolMessages = false
				default:
					return fmt.Errorf("must be full, compact, or quiet")
				}
				if e.displaySaveFunc != nil {
					tm := e.display.ThinkingMessages
					tool := e.display.ToolMessages
					return e.displaySaveFunc(&v, &tm, nil, nil, &tool)
				}
				return nil
			},
		},
		{
			key:    "thinking_messages",
			desc:   "Whether thinking messages are shown (true/false)",
			descZh: "是否显示思考消息 (true/false)",
			getFunc: func() string {
				return fmt.Sprintf("%t", e.display.ThinkingMessages)
			},
			setFunc: func(v string) error {
				b, err := strconv.ParseBool(v)
				if err != nil {
					return fmt.Errorf("invalid boolean: %s", v)
				}
				e.display.ThinkingMessages = b
				if e.displaySaveFunc != nil {
					return e.displaySaveFunc(nil, &b, nil, nil, nil)
				}
				return nil
			},
		},
		{
			key:    "thinking_max_len",
			desc:   "Max chars for thinking messages (0=no truncation)",
			descZh: "思考消息最大长度 (0=不截断)",
			getFunc: func() string {
				return fmt.Sprintf("%d", e.display.ThinkingMaxLen)
			},
			setFunc: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return fmt.Errorf("invalid integer: %s", v)
				}
				if n < 0 {
					return fmt.Errorf("value must be >= 0")
				}
				e.display.ThinkingMaxLen = n
				if e.displaySaveFunc != nil {
					return e.displaySaveFunc(nil, nil, &n, nil, nil)
				}
				return nil
			},
		},
		{
			key:    "tool_messages",
			desc:   "Whether tool progress messages are shown (true/false)",
			descZh: "是否显示工具进度消息 (true/false)",
			getFunc: func() string {
				return fmt.Sprintf("%t", e.display.ToolMessages)
			},
			setFunc: func(v string) error {
				b, err := strconv.ParseBool(v)
				if err != nil {
					return fmt.Errorf("invalid boolean: %s", v)
				}
				e.display.ToolMessages = b
				if e.displaySaveFunc != nil {
					return e.displaySaveFunc(nil, nil, nil, nil, &b)
				}
				return nil
			},
		},
		{
			key:    "tool_max_len",
			desc:   "Max chars for tool use messages (0=no truncation)",
			descZh: "工具消息最大长度 (0=不截断)",
			getFunc: func() string {
				return fmt.Sprintf("%d", e.display.ToolMaxLen)
			},
			setFunc: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return fmt.Errorf("invalid integer: %s", v)
				}
				if n < 0 {
					return fmt.Errorf("value must be >= 0")
				}
				e.display.ToolMaxLen = n
				if e.displaySaveFunc != nil {
					return e.displaySaveFunc(nil, nil, nil, &n, nil)
				}
				return nil
			},
		},
	}
}

func (e *Engine) cmdConfig(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		if !supportsCards(p) {
			items := e.configItems()
			isZh := e.i18n.IsZhLike()
			var sb strings.Builder
			sb.WriteString(e.i18n.T(MsgConfigTitle))
			for _, item := range items {
				sb.WriteString(fmt.Sprintf("`%s` = `%s`\n  %s\n\n", item.key, item.getFunc(), item.description(isZh)))
			}
			sb.WriteString(e.i18n.T(MsgConfigHint))
			e.reply(p, msg.ReplyCtx, sb.String())
			return
		}

		e.replyWithCard(p, msg.ReplyCtx, e.renderConfigCard())
		return
	}

	items := e.configItems()
	isZh := e.i18n.IsZhLike()
	sub := matchSubCommand(strings.ToLower(args[0]), []string{"get", "set", "reload"})

	switch sub {
	case "reload":
		e.cmdConfigReload(p, msg)
		return
	case "get":
		if len(args) < 2 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgConfigGetUsage))
			return
		}
		key := strings.ToLower(args[1])
		for _, item := range items {
			if item.key == key {
				e.reply(p, msg.ReplyCtx, fmt.Sprintf("`%s` = `%s`\n  %s", key, item.getFunc(), item.description(isZh)))
				return
			}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgConfigKeyNotFound, key))

	case "set":
		if len(args) < 3 {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgConfigSetUsage))
			return
		}
		key := strings.ToLower(args[1])
		value := args[2]
		for _, item := range items {
			if item.key == key {
				if err := item.setFunc(value); err != nil {
					e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
					return
				}
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgConfigUpdated, key, item.getFunc()))
				return
			}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgConfigKeyNotFound, key))

	default:
		key := strings.ToLower(sub)
		for _, item := range items {
			if item.key == key {
				if len(args) >= 2 {
					if err := item.setFunc(args[1]); err != nil {
						e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
						return
					}
					e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgConfigUpdated, key, item.getFunc()))
				} else {
					e.reply(p, msg.ReplyCtx, fmt.Sprintf("`%s` = `%s`\n  %s", key, item.getFunc(), item.description(isZh)))
				}
				return
			}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgConfigKeyNotFound, key))
	}
}

// ── /whoami command ─────────────────────────────────────────

func (e *Engine) cmdWhoami(p Platform, msg *Message) {
	if supportsCards(p) {
		e.replyWithCard(p, msg.ReplyCtx, e.renderWhoamiCard(msg))
		return
	}
	e.reply(p, msg.ReplyCtx, e.formatWhoamiText(msg))
}

func (e *Engine) formatWhoamiText(msg *Message) string {
	var sb strings.Builder
	sb.WriteString(e.i18n.T(MsgWhoamiTitle))
	sb.WriteString("\n")

	if msg.UserID != "" {
		sb.WriteString(fmt.Sprintf("User ID: `%s`\n", msg.UserID))
	} else {
		sb.WriteString("User ID: (unknown)\n")
	}
	if msg.UserName != "" {
		sb.WriteString(fmt.Sprintf("Name: %s\n", msg.UserName))
	}
	if msg.Platform != "" {
		sb.WriteString(fmt.Sprintf("Platform: %s\n", msg.Platform))
	}

	chatID := effectiveChannelID(msg)
	if chatID != "" {
		sb.WriteString(fmt.Sprintf("Chat ID: `%s`\n", chatID))
	}
	sb.WriteString(fmt.Sprintf("Session Key: `%s`\n", msg.SessionKey))

	sb.WriteString("\n")
	sb.WriteString(e.i18n.T(MsgWhoamiUsage))
	return sb.String()
}

func (e *Engine) renderWhoamiCard(msg *Message) *Card {
	userID := msg.UserID
	if userID == "" {
		userID = "(unknown)"
	}

	var body strings.Builder
	body.WriteString(fmt.Sprintf("**User ID:**  `%s`\n", userID))
	if msg.UserName != "" {
		body.WriteString(fmt.Sprintf("**%s:**  %s\n", e.i18n.T(MsgWhoamiName), msg.UserName))
	}
	if msg.Platform != "" {
		body.WriteString(fmt.Sprintf("**%s:**  %s\n", e.i18n.T(MsgWhoamiPlatform), msg.Platform))
	}
	chatID := effectiveChannelID(msg)
	if chatID != "" {
		body.WriteString(fmt.Sprintf("**Chat ID:**  `%s`\n", chatID))
	}
	body.WriteString(fmt.Sprintf("**Session Key:**  `%s`\n", msg.SessionKey))

	return NewCard().
		Title(e.i18n.T(MsgWhoamiCardTitle), "blue").
		Markdown(body.String()).
		Divider().
		Note(e.i18n.T(MsgWhoamiUsage)).
		Buttons(e.cardBackButton()).
		Build()
}

// ── /doctor command ─────────────────────────────────────────

func (e *Engine) cmdDoctor(p Platform, msg *Message) {
	results := RunDoctorChecks(e.ctx, e.agent, e.platformSnapshot(), e.dataDir)
	report := FormatDoctorResults(results, e.i18n)
	e.reply(p, msg.ReplyCtx, report)
}

func (e *Engine) cmdUpgrade(p Platform, msg *Message, args []string) {
	subCmd := ""
	if len(args) > 0 {
		subCmd = matchSubCommand(args[0], []string{"confirm", "check"})
	}

	if subCmd == "confirm" {
		e.cmdUpgradeConfirm(p, msg)
		return
	}

	// Default: check for updates
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgUpgradeChecking))

	cur := CurrentVersion
	if cur == "" || cur == "dev" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgUpgradeDevBuild))
		return
	}

	useGitee := e.i18n.IsZhLike()
	release, err := CheckForUpdate(cur, useGitee)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	if release == nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgUpgradeUpToDate), cur))
		return
	}

	body := release.Body
	if len([]rune(body)) > 300 {
		body = string([]rune(body)[:300]) + "…"
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgUpgradeAvailable), cur, release.TagName, body))
}

func (e *Engine) cmdUpgradeConfirm(p Platform, msg *Message) {
	cur := CurrentVersion
	if cur == "" || cur == "dev" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgUpgradeDevBuild))
		return
	}

	useGitee := e.i18n.IsZhLike()
	release, err := CheckForUpdate(cur, useGitee)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	if release == nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgUpgradeUpToDate), cur))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgUpgradeDownloading), release.TagName))

	if err := SelfUpdate(release.TagName, useGitee); err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgUpgradeSuccess), release.TagName))

	// Auto-restart to apply the update
	select {
	case RestartCh <- RestartRequest{
		SessionKey: msg.SessionKey,
		Platform:   p.Name(),
	}:
	default:
	}
}

func (e *Engine) cmdConfigReload(p Platform, msg *Message) {
	if e.configReloadFunc == nil {
		e.reply(p, msg.ReplyCtx, "❌ Config reload not available")
		return
	}
	result, err := e.configReloadFunc()
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgConfigReloaded),
		result.DisplayUpdated, result.ProvidersUpdated, result.CommandsUpdated))
}

func (e *Engine) cmdRestart(p Platform, msg *Message) {
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRestarting))
	select {
	case RestartCh <- RestartRequest{
		SessionKey: msg.SessionKey,
		Platform:   p.Name(),
	}:
	default:
	}
}

func (e *Engine) cmdAlias(p Platform, msg *Message, args []string) {
	if len(args) == 0 {
		if !supportsCards(p) {
			e.cmdAliasList(p, msg)
			return
		}
		e.replyWithCard(p, msg.ReplyCtx, e.renderAliasCard())
		return
	}

	sub := matchSubCommand(strings.ToLower(args[0]), []string{"list", "add", "del", "delete", "remove"})
	switch sub {
	case "list":
		e.cmdAliasList(p, msg)
	case "add":
		e.cmdAliasAdd(p, msg, args[1:])
	case "del", "delete", "remove":
		e.cmdAliasDel(p, msg, args[1:])
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgAliasUsage))
	}
}

func (e *Engine) cmdAliasList(p Platform, msg *Message) {
	e.aliasMu.RLock()
	defer e.aliasMu.RUnlock()

	if len(e.aliases) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgAliasEmpty))
		return
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(e.i18n.T(MsgAliasListHeader), len(e.aliases)))
	sb.WriteString("\n")

	names := make([]string, 0, len(e.aliases))
	for n := range e.aliases {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, n := range names {
		sb.WriteString(fmt.Sprintf("  %s → %s\n", n, e.aliases[n]))
	}
	e.reply(p, msg.ReplyCtx, strings.TrimRight(sb.String(), "\n"))
}

func (e *Engine) cmdAliasAdd(p Platform, msg *Message, args []string) {
	if len(args) < 2 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgAliasUsage))
		return
	}
	name := args[0]
	command := strings.Join(args[1:], " ")
	if !strings.HasPrefix(command, "/") {
		command = "/" + command
	}

	e.aliasMu.Lock()
	e.aliases[name] = command
	e.aliasMu.Unlock()

	if e.aliasSaveAddFunc != nil {
		if err := e.aliasSaveAddFunc(name, command); err != nil {
			slog.Error("alias: save failed", "error", err)
		}
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAliasAdded), name, command))
}

func (e *Engine) cmdAliasDel(p Platform, msg *Message, args []string) {
	if len(args) < 1 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgAliasUsage))
		return
	}
	name := args[0]

	e.aliasMu.Lock()
	_, exists := e.aliases[name]
	if exists {
		delete(e.aliases, name)
	}
	e.aliasMu.Unlock()

	if !exists {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAliasNotFound), name))
		return
	}

	if e.aliasSaveDelFunc != nil {
		if err := e.aliasSaveDelFunc(name); err != nil {
			slog.Error("alias: save failed", "error", err)
		}
	}

	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgAliasDeleted), name))
}

func (e *Engine) cmdDelete(p Platform, msg *Message, args []string) {
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	deleter, ok := agent.(SessionDeleter)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteNotSupported))
		return
	}

	if len(args) == 0 {
		if supportsCards(p) {
			_ = e.getOrCreateDeleteModeState(e.messageLaneKey(msg), p, msg.ReplyCtx)
			e.replyWithCard(p, msg.ReplyCtx, e.renderDeleteModeCard(e.messageLaneKey(msg)))
			return
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteUsage))
		return
	}
	if len(args) > 1 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteUsage))
		return
	}

	agentSessions, err := agent.ListSessions(e.ctx)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	agentSessions = e.applySessionFilter(agentSessions, sessions, e.messageLaneKey(msg))

	prefix := strings.TrimSpace(args[0])
	if isExplicitDeleteBatchArg(prefix) {
		indices, err := parseDeleteBatchIndices(prefix, len(agentSessions))
		if err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteUsage))
			return
		}
		e.cmdDeleteBatch(p, msg, deleter, agentSessions, indices, sessions)
		return
	}
	var matched *AgentSessionInfo

	if idx, err := strconv.Atoi(prefix); err == nil && idx >= 1 && idx <= len(agentSessions) {
		matched = &agentSessions[idx-1]
	} else {
		for i := range agentSessions {
			if strings.HasPrefix(agentSessions[i].ID, prefix) {
				matched = &agentSessions[i]
				break
			}
		}
	}

	if matched == nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgSwitchNoMatch), prefix))
		return
	}

	e.deleteSingleSession(p, msg, deleter, matched, sessions)
}

func isExplicitDeleteBatchArg(arg string) bool {
	if strings.Contains(arg, ",") {
		return true
	}
	if !strings.Contains(arg, "-") {
		return false
	}
	for _, r := range arg {
		if (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func parseDeleteBatchIndices(spec string, max int) ([]int, error) {
	parts := strings.Split(spec, ",")
	if len(parts) == 0 {
		return nil, fmt.Errorf("empty batch spec")
	}
	seen := make(map[int]struct{}, len(parts))
	indices := make([]int, 0, len(parts))

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty batch item")
		}

		if strings.Contains(part, "-") {
			bounds := strings.Split(part, "-")
			if len(bounds) != 2 || bounds[0] == "" || bounds[1] == "" {
				return nil, fmt.Errorf("invalid range %q", part)
			}
			start, err := strconv.Atoi(bounds[0])
			if err != nil {
				return nil, err
			}
			end, err := strconv.Atoi(bounds[1])
			if err != nil {
				return nil, err
			}
			if start < 1 || end < 1 || start > end || end > max {
				return nil, fmt.Errorf("range %q out of bounds", part)
			}
			for idx := start; idx <= end; idx++ {
				if _, ok := seen[idx]; ok {
					continue
				}
				seen[idx] = struct{}{}
				indices = append(indices, idx)
			}
			continue
		}

		idx, err := strconv.Atoi(part)
		if err != nil {
			return nil, err
		}
		if idx < 1 || idx > max {
			return nil, fmt.Errorf("index %d out of bounds", idx)
		}
		if _, ok := seen[idx]; ok {
			continue
		}
		seen[idx] = struct{}{}
		indices = append(indices, idx)
	}

	return indices, nil
}

func (e *Engine) cmdDeleteBatch(p Platform, msg *Message, deleter SessionDeleter, sessions []AgentSessionInfo, indices []int, owner *SessionManager) {
	lines := make([]string, 0, len(indices))
	for _, idx := range indices {
		matched := &sessions[idx-1]
		if line := e.deleteSingleSessionReply(msg, deleter, matched, owner); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteUsage))
		return
	}
	e.reply(p, msg.ReplyCtx, strings.Join(lines, "\n"))
}

func (e *Engine) deleteSingleSession(p Platform, msg *Message, deleter SessionDeleter, matched *AgentSessionInfo, owner *SessionManager) {
	e.reply(p, msg.ReplyCtx, e.deleteSingleSessionReply(msg, deleter, matched, owner))
}

func (e *Engine) deleteSingleSessionReply(msg *Message, deleter SessionDeleter, matched *AgentSessionInfo, sessions *SessionManager) string {
	if matched == nil {
		return ""
	}

	// Prevent deleting the currently active session
	laneKey := e.messageLaneKey(msg)
	if _, ok := sessions.OwnedAgentSessionIDs(laneKey)[matched.ID]; !ok {
		return e.i18n.T(MsgSessionOwnershipUnknown)
	}
	activeSession := sessions.GetOrCreateActive(laneKey)
	if activeSession.GetAgentSessionID() == matched.ID {
		return e.i18n.T(MsgDeleteActiveDenied)
	}
	displayName := e.deleteSessionDisplayName(sessions, matched)
	err := sessions.DeleteAgentSessionIfInactive(matched.ID, laneKey, func() error {
		return deleter.DeleteSession(e.ctx, matched.ID)
	})
	switch {
	case errors.Is(err, ErrAgentSessionActive):
		return e.i18n.T(MsgDeleteActiveDenied)
	case errors.Is(err, ErrAgentSessionActiveElsewhere):
		return e.i18n.Tf(MsgDeleteInUseDenied, displayName)
	case errors.Is(err, ErrSessionDeletionNotSupported):
		return e.i18n.T(MsgDeleteNotSupported)
	case err != nil:
		return e.i18n.Tf(MsgFailedToDeleteSession, displayName, err)
	}

	return fmt.Sprintf(e.i18n.T(MsgDeleteSuccess), displayName)
}

func (e *Engine) deleteSessionDisplayName(sessions *SessionManager, matched *AgentSessionInfo) string {
	displayName := sessions.GetSessionName(matched.ID)
	if displayName == "" {
		displayName = matched.Summary
	}
	if displayName == "" {
		shortID := matched.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		displayName = shortID
	}
	return displayName
}

// toolCodeLang picks the code block language hint for tool display.
func toolCodeLang(toolName, input string) string {
	switch toolName {
	case "shell", "run_shell_command", "Bash":
		return "bash"
	case "write_file", "WriteFile", "replace", "ReplaceInFile":
		if strings.Contains(input, "\n- ") || strings.Contains(input, "\n+ ") {
			return "diff"
		}
	}
	// Fallback: detect diff-like content
	if strings.Contains(input, "\n- ") && strings.Contains(input, "\n+ ") {
		return "diff"
	}
	return ""
}

func (e *Engine) formatToolResultEventFallback(toolName, result, status string, exitCode *int, success *bool) string {
	statusLabel := e.i18n.T(MsgToolResultFmtStatus)
	exitLabel := e.i18n.T(MsgToolResultFmtExit)
	noOutput := e.i18n.T(MsgToolResultFmtNoOutput)
	dot := "⚪"
	if success != nil {
		if *success {
			dot = "🟢"
		} else {
			dot = "🔴"
		}
	}
	var lines []string
	first := "🧾"
	if strings.TrimSpace(toolName) != "" {
		first += " " + strings.TrimSpace(toolName)
	}
	lines = append(lines, first)
	if strings.TrimSpace(status) != "" || success != nil {
		s := strings.TrimSpace(status)
		if s == "" {
			if success != nil && *success {
				s = e.i18n.T(MsgToolResultFmtOk)
			} else if success != nil && !*success {
				s = e.i18n.T(MsgToolResultFmtFailed)
			}
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s", dot, statusLabel, s))
	}
	if exitCode != nil {
		lines = append(lines, fmt.Sprintf("🔢 %s: %d", exitLabel, *exitCode))
	}
	if strings.TrimSpace(result) != "" {
		lines = append(lines, "```text\n"+strings.TrimSpace(result)+"\n```")
	} else {
		lines = append(lines, "_"+noOutput+"_")
	}
	return strings.Join(lines, "\n")
}

// truncateIf truncates s to maxLen runes. 0 means no truncation.
func truncateIf(s string, maxLen int) string {
	if maxLen <= 0 {
		return s
	}
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	return string([]rune(s)[:maxLen]) + "..."
}

func splitMessage(text string, maxLen int) []string {
	runes := []rune(text)
	if len(runes) <= maxLen {
		return []string{text}
	}
	var chunks []string

	for len(runes) > 0 {
		if len(runes) <= maxLen {
			chunks = append(chunks, string(runes))
			break
		}

		end := maxLen

		// Try to split at newline boundary within the rune window.
		// Convert the candidate chunk back to a string for newline search.
		candidate := string(runes[:end])
		if idx := strings.LastIndex(candidate, "\n"); idx > 0 {
			// idx is a byte offset within candidate; convert to rune offset.
			runeIdx := utf8.RuneCountInString(candidate[:idx])
			if runeIdx >= end/2 {
				end = runeIdx + 1
			}
		}

		chunks = append(chunks, string(runes[:end]))
		runes = runes[end:]
	}
	return chunks
}

// sendTTSReply synthesizes fullResponse text and sends audio to the platform.
// Called asynchronously after EventResult; text reply is always sent first.
func (e *Engine) sendTTSReply(p Platform, replyCtx any, text string) {
	slog.Debug("tts: sendTTSReply called", "platform", p.Name(), "text_len", len(text))
	if err := e.synthesizeAndSendTTS(p, replyCtx, text); err != nil {
		slog.Error("tts: voice reply failed", "platform", p.Name(), "error", err)
	}
}

func (e *Engine) synthesizeAndSendTTS(p Platform, replyCtx any, text string) error {
	if e.tts == nil || !e.tts.Enabled {
		return fmt.Errorf("tts is not configured")
	}
	if e.tts.TTS == nil {
		return fmt.Errorf("tts provider is not configured")
	}
	if e.tts.MaxTextLen > 0 && utf8.RuneCountInString(text) > e.tts.MaxTextLen {
		return fmt.Errorf("text exceeds max_text_len (%d > %d)", utf8.RuneCountInString(text), e.tts.MaxTextLen)
	}
	as, ok := p.(AudioSender)
	if !ok {
		return fmt.Errorf("platform %s does not support audio sending", p.Name())
	}
	slog.Info("tts: starting synthesis", "voice", e.tts.Voice, "speed", e.tts.Speed, "text_len", len(text))
	opts := TTSSynthesisOpts{
		Voice:        e.tts.Voice,
		LanguageType: e.tts.LanguageType,
		Speed:        e.tts.Speed,
	}
	audioData, format, err := e.tts.TTS.Synthesize(e.ctx, StripMarkdown(text), opts)
	if err != nil {
		return fmt.Errorf("synthesize: %w", err)
	}
	slog.Info("tts: synthesis successful", "format", format, "audio_size", len(audioData))
	if err := as.SendAudio(e.ctx, replyCtx, audioData, format); err != nil {
		return fmt.Errorf("send audio: %w", err)
	}
	slog.Info("tts: audio sent successfully", "platform", p.Name())
	return nil
}

// ──────────────────────────────────────────────────────────────
// Bot-to-bot relay
// ──────────────────────────────────────────────────────────────

type platformNameOnly struct {
	name string
}

func (p platformNameOnly) Name() string                           { return p.name }
func (platformNameOnly) Start(MessageHandler) error               { return nil }
func (platformNameOnly) Reply(context.Context, any, string) error { return nil }
func (platformNameOnly) Send(context.Context, any, string) error  { return nil }
func (platformNameOnly) Stop() error                              { return nil }

func relayConversationKey(fromProject, platformName, chatID string) string {
	return "relay:" + fromProject + ":" + workspaceChannelKey(platformName, chatID)
}

func (e *Engine) platformForName(name string) Platform {
	for _, p := range e.platformSnapshot() {
		if strings.EqualFold(p.Name(), name) {
			return p
		}
	}
	return platformNameOnly{name: name}
}

func (e *Engine) relayContextForSourceSessionKey(fromProject, sourceSessionKey string) (Agent, *SessionManager, string, error) {
	agent, sessions, relaySessionKey, _, err := e.relayContextForSourceSessionKeyWithWorkspace(fromProject, sourceSessionKey)
	return agent, sessions, relaySessionKey, err
}

func (e *Engine) relayContextForSourceSessionKeyWithWorkspace(fromProject, sourceSessionKey string) (Agent, *SessionManager, string, string, error) {
	platformName, chatID, err := parseSessionKeyParts(sourceSessionKey)
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("invalid source session key: %w", err)
	}

	relaySessionKey := relayConversationKey(fromProject, platformName, chatID)
	if !e.multiWorkspace || e.workspaceBindings == nil {
		return e.agent, e.sessions, relaySessionKey, "", nil
	}

	channelKey := workspaceChannelKey(platformName, chatID)
	workspace, _, err := e.resolveWorkspace(e.platformForName(platformName), chatID)
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("resolve relay workspace: %w", err)
	}
	if workspace == "" {
		if b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey); b != nil && !usable {
			return nil, nil, "", "", fmt.Errorf("workspace binding unavailable for source channel %q", channelKey)
		}
		return nil, nil, "", "", fmt.Errorf("no workspace binding for source channel %q", channelKey)
	}

	agent, sessions, err := e.getOrCreateWorkspaceAgent(workspace)
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("get relay workspace agent: %w", err)
	}
	if ws := e.workspacePool.Get(workspace); ws != nil {
		ws.Touch()
	}
	return agent, sessions, relaySessionKey, workspace, nil
}

func waitForRelaySessionLock(ctx context.Context, session *Session) (uint64, error) {
	for {
		if lockGen, ok := session.TryLock(); ok {
			return lockGen, nil
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
}

// HandleRelayLive injects a relay message through the normal interactive path.
// Unlike HandleRelay, this renders the target turn's progress to the target
// platform and waits without the relay response timeout.
func (e *Engine) HandleRelayLive(ctx context.Context, fromProject, sourceSessionKey, message string) (string, error) {
	platformName, chatID, err := parseSessionKeyParts(sourceSessionKey)
	if err != nil {
		return "", fmt.Errorf("invalid source session key: %w", err)
	}
	agent, sessions, relaySessionKey, workspaceDir, err := e.relayContextForSourceSessionKeyWithWorkspace(fromProject, sourceSessionKey)
	if err != nil {
		return "", err
	}
	platform := e.platformForName(platformName)
	rc, ok := platform.(ReplyContextReconstructor)
	if !ok {
		return "", fmt.Errorf("platform %q does not support relay progress", platformName)
	}
	replyCtx, err := rc.ReconstructReplyCtx(platformName + ":" + chatID)
	if err != nil {
		return "", fmt.Errorf("reconstruct relay reply context: %w", err)
	}

	session := sessions.GetOrCreateActive(relaySessionKey)
	lockGen, err := waitForRelaySessionLock(ctx, session)
	if err != nil {
		return "", err
	}

	iKey := platformName + ":" + chatID + "#relay:" + fromProject
	if workspaceDir != "" {
		iKey = workspaceDir + ":" + iKey
	}
	e.clearRelayStopped(iKey)
	msg := &Message{
		SessionKey: platformName + ":" + chatID,
		Platform:   platformName,
		UserID:     "relay:" + fromProject,
		UserName:   fromProject,
		Content:    message,
		ReplyCtx:   replyCtx,
	}
	prevHistLen := session.HistoryLen()
	e.processInteractiveMessageWith(platform, msg, session, agent, sessions, iKey, workspaceDir, sourceSessionKey, sourceSessionKey, lockGen)
	stopped := e.takeRelayStopped(iKey)
	e.cleanupInteractiveState(iKey)
	if session.HistoryLen() < prevHistLen+2 {
		if stopped {
			return "", fmt.Errorf("relay live: stopped")
		}
		return "", fmt.Errorf("relay live: no response (execution failed; see group card)")
	}
	history := session.GetHistory(1)
	if len(history) == 0 || history[0].Role != "assistant" || strings.TrimSpace(history[0].Content) == "" {
		return "", fmt.Errorf("relay live: empty response")
	}
	return history[0].Content, nil
}

// HandleRelay processes a relay message synchronously: starts or resumes a
// dedicated relay session, sends the message to the agent, and blocks until
// the complete response is collected (or the relay context times out).
func (e *Engine) HandleRelay(ctx context.Context, fromProject, sourceSessionKey, message string) (string, error) {
	return e.handleRelay(ctx, fromProject, sourceSessionKey, message, nil)
}

func (e *Engine) handleRelay(ctx context.Context, fromProject, sourceSessionKey, message string, onVisibleResponse func(string)) (response string, err error) {
	agent, sessions, relaySessionKey, err := e.relayContextForSourceSessionKey(fromProject, sourceSessionKey)
	if err != nil {
		return "", err
	}
	session := sessions.GetOrCreateActive(relaySessionKey)
	lockGen, err := waitForRelaySessionLock(ctx, session)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("relay session is occupied by another task: %w", err)
		}
		return "", err
	}
	lockHeld := true
	defer func() {
		if lockHeld {
			session.Unlock(lockGen)
		}
	}()

	if inj, ok := agent.(SessionEnvInjector); ok {
		envVars := []string{
			"CC_PROJECT=" + e.name,
			"CC_SESSION_KEY=" + sourceSessionKey,
		}
		if exePath, err := os.Executable(); err == nil {
			binDir := filepath.Dir(exePath)
			if curPath := os.Getenv("PATH"); curPath != "" {
				envVars = append(envVars, "PATH="+binDir+string(filepath.ListSeparator)+curPath)
			}
		}
		inj.SetSessionEnv(envVars)
	}

	// Use the engine context (not the relay timeout context) so that the
	// agent process is not killed when the relay deadline fires. The relay
	// timeout only controls how long we *wait* for the response.
	agentSession, err := e.startRelayAgentSession(agent, session, sessions, relaySessionKey)
	if err != nil {
		// Surface only the safe user-facing guidance (e.g. the agent
		// version-upgrade instruction); keep probe diagnostics in the log.
		var userErr UserFacingError
		if errors.As(err, &userErr) && userErr.UserMessage() != "" {
			slog.Warn("relay: session start failed", "relay_key", relaySessionKey, "error", err)
			return "", errors.New(userErr.UserMessage())
		}
		return "", fmt.Errorf("start relay session: %w", err)
	}

	saveRelaySessionID := func(id string, force bool) {
		if id == "" {
			return
		}
		changed := false
		if force {
			session.SetAgentSessionID(id, agent.Name())
			changed = true
		} else {
			changed = session.CompareAndSetAgentSessionID(id, agent.Name())
		}
		if !changed {
			return
		}
		if pendingName := session.PendingAgentSessionName(); pendingName != "" {
			sessions.SetSessionName(id, pendingName)
		}
		sessions.Save()
	}

	saveRelaySessionID(agentSession.CurrentSessionID(), false)

	if err := agentSession.Send(message, "", nil, nil); err != nil {
		agentSession.Close()
		return "", fmt.Errorf("send relay message: %w", err)
	}

	var textParts []string
	var visibleResponse string
	retried := false
	defer func() {
		if visibleResponse == "" && len(textParts) > 0 {
			// Preserve the caller's timeout notice around partial assistant text.
			visibleResponse = response
		}
		if retried {
			resetNotice := e.i18n.T(MsgSessionResumeReset)
			if err != nil {
				err = fmt.Errorf("%s\n%w", resetNotice, err)
			} else if response != "" {
				response = resetNotice + "\n\n" + response
				if visibleResponse != "" && !isSilentReply(visibleResponse) {
					visibleResponse = resetNotice + "\n\n" + visibleResponse
				}
			}
		}
		if onVisibleResponse != nil {
			onVisibleResponse(visibleResponse)
		}
	}()
	firstEvent := true
	for event := range agentSession.Events() {
		canRetry := firstEvent && event.ResumeFailure != nil
		firstEvent = false
		switch event.Type {
		case EventText:
			if event.Content != "" {
				textParts = append(textParts, event.Content)
			}
			if event.SessionID != "" {
				saveRelaySessionID(event.SessionID, false)
			}
		case EventToolResult:
			// Tool output is intermediate state, not an answer. It is
			// deliberately NOT accumulated into textParts: on the timeout
			// path textParts is handed back to the caller verbatim, so a
			// tool dump would be billed into the caller's context — and
			// re-billed on every later turn of that session.
			slog.Debug("relay: tool result (not relayed)",
				"from", fromProject, "to", e.name, "tool", event.ToolName)
		case EventResult:
			// Use agentSession.CurrentSessionID() for the same reason as above.
			if currentID := agentSession.CurrentSessionID(); currentID != "" {
				// A concurrent relay may have filled the cleared slot first.
				saveRelaySessionID(currentID, !retried)
			}
			resp := event.Content
			visibleResponse = event.Content
			if resp == "" && len(textParts) > 0 {
				resp = strings.Join(textParts, "")
			}
			if resp == "" {
				resp = "(empty response)"
			}
			slog.Info("relay: turn complete", "from", fromProject, "to", e.name, "response_len", len(resp))
			agentSession.Close()
			return resp, nil
		case EventError:
			if canRetry && ctx.Err() == nil && e.ctx.Err() == nil &&
				session.clearFailedResume(event.ResumeFailure, 0) {
				sessions.Save()
				if ctx.Err() != nil || e.ctx.Err() != nil {
					_ = agentSession.Close()
					return "", errors.Join(ctx.Err(), e.ctx.Err())
				}
				retried = true
				event.Error = event.ResumeFailure.RetryFresh()
				if event.Error == nil {
					continue
				}
			}
			agentSession.Close()
			if event.Error != nil {
				return "", event.Error
			}
			return "", fmt.Errorf("agent error (no details)")
		case EventPermissionRequest:
			e.respondToInternalPermission(agentSession, event)
		}
		if ctx.Err() != nil {
			// Relay timed out. Let the agent finish its turn in the
			// background so the session state is saved cleanly and the
			// session remains resumable for the next relay call.
			lockHeld = false
			go e.drainRelaySession(agentSession, session, sessions, agent.Name(), relaySessionKey, lockGen)
			return e.relayPartialResponseOrError(ctx.Err(), textParts, fromProject, e.name)
		}
	}

	// Event channel closed without EventResult.
	agentSession.Close()

	if ctx.Err() != nil {
		return e.relayPartialResponseOrError(ctx.Err(), textParts, fromProject, e.name)
	}

	if len(textParts) > 0 {
		return strings.Join(textParts, ""), nil
	}
	return "", fmt.Errorf("relay: agent process exited without response")
}

// relayPartialNoticeMaxRunes bounds the partial text handed back to the caller
// when a relay times out. Tool output never reaches textParts (see
// HandleRelay), so this only ever caps assistant prose.
const relayPartialNoticeMaxRunes = 2000

// relayPartialResponseOrError reports a relay that hit its deadline before the
// target agent produced a final EventResult. The partial text is wrapped in an
// explicit timeout notice: without one the caller cannot tell a truncated
// fragment from a real answer, and silently treats it as the answer.
func (e *Engine) relayPartialResponseOrError(ctxErr error, textParts []string, fromProject, toProject string) (string, error) {
	partial := strings.TrimSpace(strings.Join(textParts, ""))
	if partial == "" {
		return "", ctxErr
	}
	partial = truncateRelay(partial, relayPartialNoticeMaxRunes)

	slog.Warn("relay: context done before final result; returning partial response",
		"from", fromProject,
		"to", toProject,
		"error", ctxErr,
		"response_len", len(partial),
	)
	return fmt.Sprintf(e.i18n.T(MsgRelayPartial), partial), nil
}

// drainRelaySession runs in a goroutine after a relay timeout. It lets the
// agent finish its current turn (saving the session ID for future resumption),
// responds to permission requests without a reviewer, and then closes the session. A 10-minute
// safety timeout prevents the goroutine from leaking if the agent hangs.
func (e *Engine) drainRelaySession(agentSession AgentSession, session *Session, sessions *SessionManager, agentName, relaySessionKey string, lockGen uint64) {
	timer := time.NewTimer(10 * time.Minute)
	defer timer.Stop()
	defer session.Unlock(lockGen)

	for {
		select {
		case ev, ok := <-agentSession.Events():
			if !ok {
				// Event channel closed — session ended naturally.
				agentSession.Close()
				return
			}
			if ev.SessionID != "" {
				session.SetAgentSessionID(ev.SessionID, agentName)
				sessions.Save()
			}
			switch ev.Type {
			case EventResult:
				slog.Info("relay: background drain completed (agent finished turn)",
					"relay_key", relaySessionKey)
				agentSession.Close()
				return
			case EventError:
				slog.Warn("relay: background drain got error",
					"relay_key", relaySessionKey, "error", ev.Error)
				agentSession.Close()
				return
			case EventPermissionRequest:
				e.respondToInternalPermission(agentSession, ev)
			}
		case <-timer.C:
			slog.Warn("relay: background drain timed out, closing session",
				"relay_key", relaySessionKey)
			agentSession.Close()
			return
		case <-e.ctx.Done():
			agentSession.Close()
			return
		}
	}
}

// cmdBind handles /bind — establishes a relay binding between bots in a group chat.
//
// Usage:
//
//	/bind <project>           — bind current bot with another project in this group
//	/bind remove              — remove all bindings for this group
//	/bind -<project>          — remove specific project from binding
//	/bind                     — show current binding status
//
// The <project> argument is the project name from config.toml [[projects]].
// Multiple projects can be bound together for relay.
func (e *Engine) cmdBind(p Platform, msg *Message, args []string) {
	if e.relayManager == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelayNotAvailable))
		return
	}

	_, chatID, err := parseSessionKeyParts(msg.SessionKey)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelayNotAvailable))
		return
	}

	if len(args) == 0 {
		e.cmdBindStatus(p, msg.ReplyCtx, chatID)
		return
	}

	otherProject := args[0]

	// Handle removal commands
	if otherProject == "remove" || otherProject == "rm" || otherProject == "unbind" || otherProject == "del" || otherProject == "clear" {
		e.relayManager.Unbind(chatID)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelayUnbound))
		return
	}

	if otherProject == "setup" {
		e.cmdBindSetup(p, msg)
		return
	}

	if otherProject == "help" || otherProject == "-h" || otherProject == "--help" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelayUsage))
		return
	}

	// Handle removal with - prefix: /bind -project
	if strings.HasPrefix(otherProject, "-") {
		projectToRemove := strings.TrimPrefix(otherProject, "-")
		if e.relayManager.RemoveFromBind(chatID, projectToRemove) {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelayBindRemoved), projectToRemove))
		} else {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelayBindNotFound), projectToRemove))
		}
		return
	}

	if otherProject == e.name {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelayBindSelf))
		return
	}

	// Validate the target project exists
	if !e.relayManager.HasEngine(otherProject) {
		available := e.relayManager.ListEngineNames()
		var others []string
		for _, n := range available {
			if n != e.name {
				others = append(others, n)
			}
		}
		if len(others) == 0 {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelayNoTarget), otherProject))
		} else {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelayNotFound), otherProject, strings.Join(others, ", ")))
		}
		return
	}

	// Add current project and target project to binding
	e.relayManager.AddToBind(p.Name(), chatID, e.name)
	e.relayManager.AddToBind(p.Name(), chatID, otherProject)

	// Get all bound projects for status message
	binding := e.relayManager.GetBinding(chatID)
	var boundProjects []string
	for proj := range binding.Bots {
		boundProjects = append(boundProjects, proj)
	}

	reply := fmt.Sprintf(e.i18n.T(MsgRelayBindSuccess), strings.Join(boundProjects, " ↔ "), otherProject, otherProject)

	if _, ok := e.agent.(SystemPromptSupporter); !ok {
		if mp, ok := e.agent.(MemoryFileProvider); ok {
			reply += fmt.Sprintf(e.i18n.T(MsgRelaySetupHint), filepath.Base(mp.ProjectMemoryFile()))
		}
	}

	e.reply(p, msg.ReplyCtx, reply)
}

func (e *Engine) cmdBindStatus(p Platform, replyCtx any, chatID string) {
	binding := e.relayManager.GetBinding(chatID)
	if binding == nil {
		e.reply(p, replyCtx, e.i18n.T(MsgRelayNoBinding))
		return
	}
	var parts []string
	for proj := range binding.Bots {
		parts = append(parts, proj)
	}
	e.reply(p, replyCtx, fmt.Sprintf(e.i18n.T(MsgRelayBound), strings.Join(parts, " ↔ ")))
}

const ccConnectInstructionMarker = "<!-- cc-connect-instructions -->"

type setupResult int

const (
	setupOK       setupResult = iota // instructions written successfully
	setupExists                      // instructions already present
	setupNative                      // agent supports system prompt natively
	setupNoMemory                    // agent has no memory file support
	setupError                       // write error
)

// setupMemoryFile appends AgentSystemPrompt() to the agent's project memory
// file. It returns the result, the filename (for messages), and any error.
func (e *Engine) setupMemoryFile() (setupResult, string, error) {
	if _, ok := e.agent.(SystemPromptSupporter); ok {
		return setupNative, "", nil
	}

	mp, ok := e.agent.(MemoryFileProvider)
	if !ok {
		return setupNoMemory, "", nil
	}

	filePath := mp.ProjectMemoryFile()
	if filePath == "" {
		return setupNoMemory, "", nil
	}

	baseName := filepath.Base(filePath)

	existing, _ := os.ReadFile(filePath)
	existingText := string(existing)
	// Use the engine's configured language so memory-file prompts reflect the
	// operator's locale (Issue #1655). AgentSystemPromptForLang handles
	// fallback to English internally when a tool key is missing.
	prompt := AgentSystemPromptForLang(e.i18n.CurrentLang())
	block := "\n" + ccConnectInstructionMarker + "\n" + prompt + "\n"
	if idx := strings.Index(existingText, ccConnectInstructionMarker); idx >= 0 {
		if strings.Contains(existingText[idx:], prompt) {
			return setupExists, baseName, nil
		}
		updated := strings.TrimRight(existingText[:idx], "\n") + block
		if err := os.WriteFile(filePath, []byte(updated), 0o644); err != nil {
			return setupError, baseName, err
		}
		return setupOK, baseName, nil
	}

	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return setupError, baseName, err
	}

	f, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return setupError, baseName, err
	}
	defer f.Close()

	if _, err := f.WriteString(block); err != nil {
		return setupError, baseName, err
	}

	return setupOK, baseName, nil
}

func (e *Engine) cmdBindSetup(p Platform, msg *Message) {
	result, baseName, err := e.setupMemoryFile()
	switch result {
	case setupNative:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSetupNative))
	case setupNoMemory:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRelaySetupNoMemory))
	case setupExists:
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelaySetupExists), baseName))
	case setupError:
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
	case setupOK:
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgRelaySetupOK), baseName))
	}
}

// buildSenderPrompt prepends a sender identity header to content when
// injectSender is enabled and userID is non-empty. When userName is available
// it is included as sender_name so the agent can identify who sent the message
// by display name (useful in shared channel sessions with multiple users).
func (e *Engine) buildSenderPrompt(content, userID, userName, platform, sessionKey, channelKey string, sentAtMs int64) string {
	if !e.injectSender || userID == "" {
		return content
	}
	chatID := channelKey
	if chatID == "" {
		chatID = extractChannelID(sessionKey)
	}
	sentAt := ""
	if cfg := e.sentAtCfg.Load(); cfg != nil && cfg.enabled && sentAtMs > 0 {
		sentAt = fmt.Sprintf(" sent_at=\"%s\"", formatSentAt(sentAtMs, cfg.loc))
	}
	if userName != "" {
		safeName := strings.NewReplacer(`"`, `'`, "\n", " ", "\r", "").Replace(userName)
		return fmt.Sprintf("[cc-connect sender_id=%s sender_name=\"%s\" platform=%s chat_id=%s%s]\n%s", userID, safeName, platform, chatID, sentAt, content)
	}
	return fmt.Sprintf("[cc-connect sender_id=%s platform=%s chat_id=%s%s]\n%s", userID, platform, chatID, sentAt, content)
}

// formatSentAt renders a platform send time (Unix ms) in loc (nil means the
// host's local zone), with the numeric offset so the agent never has to guess
// the zone. loc comes from the same snapshot as the enabled switch.
func formatSentAt(ms int64, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	return time.UnixMilli(ms).In(loc).Format("2006-01-02 15:04:05 -0700")
}

func extractChannelID(sessionKey string) string {
	// /bg lane buckets append a synthetic suffix to the platform key; strip it
	// before parsing so lane keys can never corrupt the chat identity.
	sessionKey = BaseKeyForLaneKey(sessionKey)
	// Format: "platform:channelID:userID" or "platform:channelID"
	// Some platforms encode a short type tag as an extra segment, e.g.
	// "platform:t:channelID:userID" or "platform:t:channelID" (shared session)
	// where t is a single-char tag. When parts[1] is a single char and at
	// least one more segment follows, treat parts[2] as the real channel ID.
	parts := strings.SplitN(sessionKey, ":", 4)
	if len(parts) >= 3 && len(parts[1]) == 1 {
		return parts[2]
	}
	if len(parts) >= 2 {
		return parts[1]
	}
	return ""
}

func extractUserID(sessionKey string) string {
	sessionKey = BaseKeyForLaneKey(sessionKey)
	// Format: "platform:channelID:userID" or "platform:type:channelID:userID"
	// When parts[1] is a single-char type tag, the user ID is in parts[3]
	// (4-segment form). The 3-segment form with a type tag (shared session,
	// e.g. "dingtalk:g:cid") has no per-user ID, so return "".
	parts := strings.SplitN(sessionKey, ":", 5)
	if len(parts) >= 3 && len(parts[1]) == 1 {
		if len(parts) >= 4 {
			return parts[3]
		}
		return ""
	}
	if len(parts) >= 3 {
		return parts[2]
	}
	return ""
}

func stringSliceContains(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func extractPlatformName(sessionKey string) string {
	if i := strings.IndexByte(sessionKey, ':'); i >= 0 {
		return sessionKey[:i]
	}
	return sessionKey
}

func workspaceChannelKey(platformName, channelID string) string {
	if channelID == "" {
		return ""
	}
	if platformName == "" {
		return channelID
	}
	return platformName + ":" + channelID
}

func extractWorkspaceChannelKey(sessionKey string) string {
	return workspaceChannelKey(extractPlatformName(sessionKey), extractChannelID(sessionKey))
}

// extractWorkspaceChannelKey resolves the workspace binding key for a sessionKey,
// asking the originating platform first when it can describe its own key layout.
//
// The generic parse cannot recover a per-thread scope: a Feishu thread session key
// is "<platform>:<chatID>:root:<rootID>" and extractChannelID returns only the
// chat ID, so every thread in one chat collapses onto the same binding key. Core
// must not hardcode platform-private markers such as "root:", so platforms opt in
// through ChannelScopedSessionKey.
func (e *Engine) extractWorkspaceChannelKey(sessionKey string) string {
	sessionKey = BaseKeyForLaneKey(sessionKey)
	platformName := extractPlatformName(sessionKey)
	if e != nil {
		if scoped, ok := e.platformForName(platformName).(ChannelScopedSessionKey); ok {
			if channelKey, ok := scoped.ChannelKeyFromSessionKey(sessionKey); ok && channelKey != "" {
				return workspaceChannelKey(platformName, channelKey)
			}
		}
	}
	return workspaceChannelKey(platformName, extractChannelID(sessionKey))
}

// effectiveChannelID returns the channel identifier from a Message.
// It prefers the platform-provided ChannelKey (e.g. "chatID:threadID" for forum topics)
// and falls back to parsing the session key.
func effectiveChannelID(msg *Message) string {
	if msg.ChannelKey != "" {
		return msg.ChannelKey
	}
	return extractChannelID(msg.SessionKey)
}

// effectiveWorkspaceChannelKey returns the workspace binding key from a Message.
func (e *Engine) effectiveWorkspaceChannelKey(msg *Message) string {
	if msg.ChannelKey != "" {
		return workspaceChannelKey(msg.Platform, msg.ChannelKey)
	}
	return e.extractWorkspaceChannelKey(msg.SessionKey)
}

// migrateLegacyWorkspaceBindings moves bindings from a platform-provided
// legacy channel scope to the current scope before workspace resolution. The
// platform owns both opaque identifiers; core only adds the platform prefix.
func (e *Engine) migrateLegacyWorkspaceBindings(msg *Message) {
	if e.workspaceBindings == nil || msg == nil || msg.ChannelKey == "" || msg.LegacyChannelKey == "" {
		return
	}
	oldChannelKey := workspaceChannelKey(msg.Platform, msg.LegacyChannelKey)
	newChannelKey := workspaceChannelKey(msg.Platform, msg.ChannelKey)
	if oldChannelKey == "" || newChannelKey == "" || oldChannelKey == newChannelKey {
		return
	}

	for _, projectKey := range []string{"project:" + e.name, sharedWorkspaceBindingsKey} {
		if e.workspaceBindings.MigrateChannelKey(projectKey, oldChannelKey, newChannelKey) {
			slog.Info("workspace binding migrated",
				"project", projectKey,
				"old_channel_key", oldChannelKey,
				"new_channel_key", newChannelKey)
		}
	}
}

// commandContext resolves the appropriate agent, session manager, and interactive key
// for a command. In multi-workspace mode, it routes to the bound workspace if present.
func (e *Engine) commandContext(p Platform, msg *Message) (Agent, *SessionManager, string, error) {
	agent, sessions, interactiveKey, _, err := e.commandContextWithWorkspace(p, msg)
	return agent, sessions, interactiveKey, err
}

// commandContextWithWorkspace is like commandContext but additionally returns
// the resolved workspace path for callers that need to forward it to
// processInteractiveMessageWith (idle reaper bookkeeping, reply footer, etc).
func (e *Engine) commandContextWithWorkspace(p Platform, msg *Message) (Agent, *SessionManager, string, string, error) {
	laneKey := e.messageLaneKey(msg)
	if !e.multiWorkspace {
		return e.agent, e.sessions, laneKey, "", nil
	}
	channelID := effectiveChannelID(msg)
	channelKey := e.effectiveWorkspaceChannelKey(msg)
	if channelKey == "" || channelID == "" {
		return e.agent, e.sessions, laneKey, "", nil
	}
	workspace, _, err := e.resolveWorkspace(p, channelID)
	if err != nil {
		return nil, nil, "", "", err
	}
	if workspace == "" {
		return e.agent, e.sessions, laneKey, "", nil
	}
	agent, sessions, interactiveKey, effectiveDir, err := e.workspaceContext(workspace, laneKey)
	if err != nil {
		return nil, nil, "", "", err
	}
	return agent, sessions, interactiveKey, effectiveDir, nil
}

// sessionContextForKey resolves the agent and session manager for a sessionKey.
// It uses existing workspace bindings and falls back to global context if unresolved.
func (e *Engine) sessionContextForKey(sessionKey string) (Agent, *SessionManager) {
	if workspace := e.sendWorkDirForSession(sessionKey); workspace != "" {
		if wsAgent, wsSessions, err := e.getOrCreateWorkspaceAgent(workspace); err == nil {
			return wsAgent, wsSessions
		}
	}
	if !e.multiWorkspace || e.workspaceBindings == nil {
		return e.agent, e.sessions
	}
	if channelKey := e.extractWorkspaceChannelKey(sessionKey); channelKey != "" {
		if b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey); usable {
			workspace := normalizeWorkspacePath(b.Workspace)
			// Resolve through workspaceContext so a /dir inside the topic is
			// honoured: multi-workspace /dir records a per-interactive-key
			// override (dirApply) rather than rebinding the channel, and only
			// resolveChannelWorkDir applies it. Reading the binding directly
			// would pin the topic to its workspace and silently drop the
			// override, leaving /status and /dir disagreeing with the agent.
			if wsAgent, wsSessions, _, _, err := e.workspaceContext(workspace, sessionKey); err == nil && wsAgent != nil {
				return wsAgent, wsSessions
			}
			if wsAgent, wsSessions, err := e.getOrCreateWorkspaceAgent(workspace); err == nil {
				return wsAgent, wsSessions
			}
		}
	}
	// Live-state fallback: when channel-derived binding misses (Discord
	// thread_isolation case where binding is keyed by parent channel but
	// sessionKey is the thread ID), recover the workspace from any live
	// interactive state keyed as "<workspace>:<sessionKey>". Without this,
	// callers would route to the global agent while interactiveKeyForSessionKey
	// returns the workspace-prefixed key, allowing concurrent unlocked sends
	// to the same agent session.
	if workspace := e.workspaceFromLiveState(sessionKey); workspace != "" {
		if wsAgent, wsSessions, err := e.getOrCreateWorkspaceAgent(workspace); err == nil {
			return wsAgent, wsSessions
		}
	}
	return e.agent, e.sessions
}

func (e *Engine) bindSendWorkDir(sessionKey, workDir string) {
	if sessionKey == "" || workDir == "" {
		return
	}
	keys := []string{sessionKey}
	if participantKey := directParticipantKeyForSession(sessionKey); participantKey != "" {
		keys = append(keys, participantKey)
	}
	e.sendWorkDirMu.Lock()
	defer e.sendWorkDirMu.Unlock()
	if e.sendWorkDirs == nil {
		e.sendWorkDirs = make(map[string]string)
	}
	for _, key := range keys {
		if key != "" {
			e.sendWorkDirs[key] = workDir
		}
	}
}

func (e *Engine) sendWorkDirForSession(sessionKey string) string {
	if sessionKey == "" {
		return ""
	}
	participantKey := directParticipantKeyForSession(sessionKey)
	e.sendWorkDirMu.RLock()
	defer e.sendWorkDirMu.RUnlock()
	if workDir := e.sendWorkDirs[sessionKey]; workDir != "" {
		return workDir
	}
	if participantKey != "" {
		return e.sendWorkDirs[participantKey]
	}
	return ""
}

func directParticipantKeyForSession(sessionKey string) string {
	platformName := extractPlatformName(sessionKey)
	if platformName == "" {
		return ""
	}
	parts := strings.SplitN(sessionKey, ":", 5)
	if len(parts) < 4 || parts[1] != "d" || strings.TrimSpace(parts[3]) == "" {
		return ""
	}
	return platformName + ":direct-user:" + strings.TrimSpace(parts[3])
}

// workspaceFromLiveState extracts the workspace path embedded in a live
// interactive state key for sessionKey, or "" if no live state references
// this sessionKey. Used as a recovery path when channel-binding-derived
// workspace resolution misses.
func (e *Engine) workspaceFromLiveState(sessionKey string) string {
	if sessionKey == "" {
		return ""
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	suffix := ":" + sessionKey
	for k := range e.interactiveStates {
		if strings.HasSuffix(k, suffix) {
			return strings.TrimSuffix(k, suffix)
		}
	}
	return ""
}

// interactiveKeyForSessionKey returns the interactive state key for a sessionKey.
// In multi-workspace mode, it prefixes with the bound workspace path when available.
func (e *Engine) interactiveKeyForSessionKey(sessionKey string) string {
	if workspace := e.sendWorkDirForSession(sessionKey); workspace != "" {
		return workspace + ":" + sessionKey
	}
	// Single-workspace fast path: no scan, no binding lookup, no lock.
	if !e.multiWorkspace || e.workspaceBindings == nil {
		return sessionKey
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	return e.interactiveKeyForSessionKeyLocked(sessionKey)
}

// messageLaneKey returns the SessionManager bucket key for a message. Before
// the first /bg this is simply the platform chat key.
func (e *Engine) messageLaneKey(msg *Message) string {
	if msg == nil {
		return ""
	}
	if msg.LaneKey != "" {
		return msg.LaneKey
	}
	return msg.SessionKey
}

// interactiveKeyForMessage resolves a message's live interactive-state key.
// It prefers the message's lane key, which may differ from the platform chat
// key after /bg, then falls back to the historical workspace-aware lookup.
func (e *Engine) interactiveKeyForMessage(msg *Message) string {
	if msg == nil {
		return ""
	}
	return e.interactiveKeyForSessionKey(e.messageLaneKey(msg))
}

// sessionContextForMessage returns the agent and SessionManager that own a
// message's foreground lane.
func (e *Engine) sessionContextForMessage(msg *Message) (Agent, *SessionManager) {
	if msg == nil {
		return e.agent, e.sessions
	}
	return e.sessionContextForKey(e.messageLaneKey(msg))
}

// foregroundLaneKeyForSession maps a platform chat key to the chat's current
// foreground lane bucket. Explicit lane keys pass through unchanged. Used by
// external/scheduled entry points that never see a Message.
func (e *Engine) foregroundLaneKeyForSession(sessionKey string) string {
	if sessionKey == "" || IsLaneKey(sessionKey) {
		return sessionKey
	}
	_, sessions := e.sessionContextForKey(sessionKey)
	if sessions != nil {
		if lane := sessions.ForegroundLane(sessionKey); lane != nil && lane.Key != "" {
			return lane.Key
		}
	}
	return sessionKey
}

// interactiveKeyForSessionKeyLocked is the lock-free variant of
// interactiveKeyForSessionKey. It assumes the caller already holds
// e.interactiveMu (e.g. SendToSessionWithAttachments which scans
// interactiveStates under the lock and then needs to resolve the
// canonical key for a session).
//
// Resolution precedence:
//
//  1. Exact match — if state already exists under raw sessionKey, prefer it
//     so a single-workspace placeholder isn't shadowed by a workspace-
//     prefixed state created later.
//  2. Channel-binding-derived — if the channel resolves to a workspace,
//     return "<workspace>:<sessionKey>". This is deterministic even when
//     multiple workspace-prefixed states for the same sessionKey coexist
//     (e.g. a channel rebound to a new workspace while the old workspace's
//     state hasn't been cleaned up yet) — the *current* binding wins, and
//     any stale workspace state becomes unreachable through this lookup,
//     which is exactly what we want.
//  3. Live-state suffix scan — only fires when channel-binding lookup
//     fails. This is the recovery path for Discord thread_isolation: the
//     binding is keyed by the parent channel, but sessionKey is the thread
//     ID, so step 2 misses. The state map was keyed correctly at processing
//     time, so we recover the workspace prefix from there.
func (e *Engine) interactiveKeyForSessionKeyLocked(sessionKey string) string {
	if workspace := e.sendWorkDirForSession(sessionKey); workspace != "" {
		return workspace + ":" + sessionKey
	}
	if !e.multiWorkspace || e.workspaceBindings == nil {
		return sessionKey
	}
	if _, ok := e.interactiveStates[sessionKey]; ok {
		return sessionKey
	}
	if channelKey := e.extractWorkspaceChannelKey(sessionKey); channelKey != "" {
		if b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey); usable {
			return normalizeWorkspacePath(b.Workspace) + ":" + sessionKey
		}
	}
	if found := findInteractiveKeyInStatesLocked(e.interactiveStates, sessionKey); found != "" {
		return found
	}
	return sessionKey
}

// findInteractiveKeyForSession scans the live interactiveStates map for an
// interactive key that matches sessionKey, either as the key itself or as
// the trailing "<workspace>:<sessionKey>" segment. Returns "" when no live
// state references this sessionKey. Acquires e.interactiveMu internally;
// callers that already hold the lock must use findInteractiveKeyInStatesLocked.
//
// The scan is bounded by the number of in-flight interactive sessions
// (typically <10), so the linear cost is negligible compared to even one
// binding lookup. Avoiding a parallel sessionKey→interactiveKey map keeps
// the engine's state surface single-source-of-truth.
func (e *Engine) findInteractiveKeyForSession(sessionKey string) string {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	return findInteractiveKeyInStatesLocked(e.interactiveStates, sessionKey)
}

// findInteractiveKeyInStatesLocked is the lock-free body of the scan; it
// assumes the caller holds e.interactiveMu.
//
// Precedence is exact match first, then suffix scan. The exact path matters
// because Go map iteration order is randomized: if both `sessionKey` and
// `<workspace>:<sessionKey>` are live (e.g. a raw placeholder created before
// multi-workspace was enabled coexisting with a workspace-prefixed turn),
// a pure scan could non-deterministically return either, sending /stop or
// pending-permission handling at the wrong state.
func findInteractiveKeyInStatesLocked(states map[string]*interactiveState, sessionKey string) string {
	if sessionKey == "" {
		return ""
	}
	if _, ok := states[sessionKey]; ok {
		return sessionKey
	}
	suffix := ":" + sessionKey
	for k := range states {
		if strings.HasSuffix(k, suffix) {
			return k
		}
	}
	return ""
}

// lookupEffectiveWorkspaceBinding returns the effective binding for a channel
// plus whether the bound workspace is currently usable.
func (e *Engine) lookupEffectiveWorkspaceBinding(channelKey string) (*WorkspaceBinding, string, bool) {
	if !e.multiWorkspace || e.workspaceBindings == nil || channelKey == "" {
		return nil, "", false
	}

	projectKey := "project:" + e.name
	b, bindingKey := e.workspaceBindings.LookupEffective(projectKey, channelKey)
	if b == nil {
		return nil, "", false
	}

	// When run_as_user isolation is active, the workspace lives in the target
	// user's space (typically under their HOME, set to mode 0700 by `sudo -i`).
	// The supervisor process runs as a different user, so os.Stat here would
	// hit EACCES on the target user's private path and we'd wrongly conclude
	// the directory is "missing" — then Unbind() it, permanently dropping a
	// perfectly valid binding. The agent that actually uses the workspace runs
	// as the target user and can access it fine, so skip the supervisor-side
	// existence check entirely under isolation and trust the binding.
	if e.runAsUser() != "" {
		return b, bindingKey, true
	}

	info, err := os.Stat(b.Workspace)
	if err != nil {
		// Only a genuine "does not exist" justifies dropping the binding. A
		// permission error (or any other transient stat failure) must NOT
		// unbind: the directory may well exist but be inaccessible to the
		// supervisor. Treating those as "missing" silently loses user bindings.
		if !os.IsNotExist(err) {
			slog.Warn("bound workspace stat failed; keeping binding (not treating as missing)",
				"workspace", b.Workspace, "channel_key", channelKey, "binding_scope", bindingKey, "err", err)
			return b, bindingKey, true
		}
		slog.Warn("bound workspace directory missing",
			"workspace", b.Workspace, "channel_key", channelKey, "binding_scope", bindingKey)
		// Keep recovery history even if an ordinary message discovers the
		// missing directory before /workspace recent is requested.
		if bindingKey != sharedWorkspaceBindingsKey && len(b.PreviousWorkspaces) == 0 {
			e.workspaceBindings.Unbind(bindingKey, channelKey)
		}
		return b, bindingKey, false
	}

	if !info.IsDir() {
		slog.Warn("bound workspace is not a directory", "workspace", b.Workspace, "channel_key", channelKey)
		return b, bindingKey, false
	}
	return b, bindingKey, true
}

// runAsUser returns the configured run_as_user for the engine's agent, or ""
// if OS-level user isolation is not active. Mirrors the capability probe used
// when copying isolation settings to per-workspace agents (getOrCreateWorkspaceAgent).
func (e *Engine) runAsUser() string {
	if ma, ok := e.agent.(interface{ GetRunAsUser() string }); ok {
		return ma.GetRunAsUser()
	}
	return ""
}

// resolveWorkspace resolves a channel to a workspace directory.
// Returns (workspacePath, channelName, error).
// If workspacePath is empty, the init flow should be triggered.
func (e *Engine) resolveWorkspace(p Platform, channelID string) (string, string, error) {
	channelKey := workspaceChannelKey(p.Name(), channelID)

	// Step 1: Check existing binding
	if b, _, usable := e.lookupEffectiveWorkspaceBinding(channelKey); b != nil {
		if !usable {
			return "", b.ChannelName, nil
		}
		return normalizeWorkspacePath(b.Workspace), b.ChannelName, nil
	}

	// Step 2: Resolve channel name for convention match
	channelName := ""
	if resolver, ok := p.(ChannelNameResolver); ok {
		name, err := resolver.ResolveChannelName(channelID)
		if err != nil {
			slog.Warn("failed to resolve channel name", "channel", channelID, "err", err)
		} else {
			channelName = name
		}
	}

	if channelName == "" {
		return "", "", nil
	}

	// Step 3: Convention match — check if base_dir/<channel-name> exists
	candidate := filepath.Join(e.baseDir, channelName)
	if info, err := os.Stat(candidate); err == nil && info.IsDir() {
		// Auto-bind
		projectKey := "project:" + e.name
		normalized := normalizeWorkspacePath(candidate)
		e.workspaceBindings.Bind(projectKey, channelKey, channelName, normalized)
		slog.Info("workspace auto-bound by convention",
			"channel", channelName, "workspace", normalized)
		return normalized, channelName, nil
	}

	return "", channelName, nil
}

// handleWorkspaceInitFlow manages the conversational workspace setup.
// Returns true if the message was consumed by the init flow.
func (e *Engine) handleWorkspaceInitFlow(p Platform, msg *Message, channelName string) bool {
	channelKey := e.effectiveWorkspaceChannelKey(msg)

	e.initFlowsMu.Lock()
	flow, exists := e.initFlows[channelKey]
	e.initFlowsMu.Unlock()

	content := strings.TrimSpace(msg.Content)
	looksLikeAllowedLocalDir := e.workspaceInitAllowLocalPaths && looksLikeLocalDir(content)

	if !exists {
		if strings.HasPrefix(content, "/") && !looksLikeAllowedLocalDir {
			return false
		}
		if e.skipGit {
			cloneTo := filepath.Join(e.baseDir, channelName)
			flow = &workspaceInitFlow{
				state:       "awaiting_confirm",
				channelName: channelName,
				cloneTo:     cloneTo,
			}
			e.initFlowsMu.Lock()
			e.initFlows[channelKey] = flow
			e.initFlowsMu.Unlock()
			e.reply(p, msg.ReplyCtx, fmt.Sprintf("I'll mkdir `%s` and bind it to this channel. OK? (yes/no)", channelName))
			return true
		}
		flow = &workspaceInitFlow{
			state:       "awaiting_url",
			channelName: channelName,
		}
		e.initFlowsMu.Lock()
		e.initFlows[channelKey] = flow
		e.initFlowsMu.Unlock()
		// If the first message is already a path or URL, process it now;
		// otherwise show the hint and wait for the next message.
		if !looksLikeAllowedLocalDir && !looksLikeGitURL(content) {
			hintKey := MsgWsNotFoundHintGitOnly
			if e.workspaceInitAllowLocalPaths {
				hintKey = MsgWsNotFoundHint
			}
			e.reply(p, msg.ReplyCtx, e.i18n.T(hintKey))
			return true
		}
	}

	// Slash commands always take priority over the init flow — let them
	// pass through to handleCommand. Clean up the stale flow since the
	// user is issuing explicit commands instead of following the clone guide.
	if exists && strings.HasPrefix(content, "/") && !looksLikeAllowedLocalDir {
		e.initFlowsMu.Lock()
		delete(e.initFlows, channelKey)
		e.initFlowsMu.Unlock()
		return false
	}

	switch flow.state {
	case "awaiting_url":
		// Accept local directory paths: bind directly without cloning.
		if looksLikeAllowedLocalDir {
			dirPath, resolveErr := resolveLocalDirPath(content, e.baseDir)
			if resolveErr != nil {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsInitDirNotFound, content))
				return true
			}
			info, err := os.Stat(dirPath)
			if err != nil || !info.IsDir() {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsInitDirNotFound, content))
				return true
			}
			projectKey := "project:" + e.name
			e.workspaceBindings.Bind(projectKey, channelKey, flow.channelName, normalizeWorkspacePath(dirPath))
			e.initFlowsMu.Lock()
			delete(e.initFlows, channelKey)
			e.initFlowsMu.Unlock()
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsBindSuccess, dirPath))
			return true
		}
		if !e.workspaceInitAllowLocalPaths && looksLikeLocalDir(content) && !looksLikeGitURL(content) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsInitLocalPathsDisabled))
			return true
		}

		if !looksLikeGitURL(content) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsInitInvalidTarget))
			return true
		}
		repoName := extractRepoName(content)
		cloneTo := filepath.Join(e.baseDir, repoName)

		e.initFlowsMu.Lock()
		flow.repoURL = content
		flow.cloneTo = cloneTo
		flow.state = "awaiting_confirm"
		e.initFlowsMu.Unlock()

		e.reply(p, msg.ReplyCtx, fmt.Sprintf(
			"I'll clone `%s` to `%s` and bind it to this channel. OK? (yes/no)", content, cloneTo))
		return true

	case "awaiting_confirm":
		lower := strings.ToLower(content)
		if lower != "yes" && lower != "y" {
			e.initFlowsMu.Lock()
			delete(e.initFlows, channelKey)
			e.initFlowsMu.Unlock()
			e.reply(p, msg.ReplyCtx, "Cancelled. Send a repo URL anytime to try again.")
			return true
		}

		var err error
		var message string
		if e.skipGit {
			err = os.MkdirAll(flow.cloneTo, 0o755)
			message = fmt.Sprintf("mkdir failed: %v", err)
		} else {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf("Cloning `%s` to `%s`...", flow.repoURL, flow.cloneTo))
			err = gitClone(flow.repoURL, flow.cloneTo)
			message = fmt.Sprintf("Clone failed: %v\nSend a repo URL to try again.", err)
		}
		if err != nil {
			e.initFlowsMu.Lock()
			delete(e.initFlows, channelKey)
			e.initFlowsMu.Unlock()
			e.reply(p, msg.ReplyCtx, message)
			return true
		}

		projectKey := "project:" + e.name
		e.workspaceBindings.Bind(projectKey, channelKey, flow.channelName, normalizeWorkspacePath(flow.cloneTo))

		e.initFlowsMu.Lock()
		delete(e.initFlows, channelKey)
		e.initFlowsMu.Unlock()

		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsCloneSuccess, flow.cloneTo))
		return true
	}

	return false
}

func looksLikeGitURL(s string) bool {
	return strings.HasPrefix(s, "https://") ||
		strings.HasPrefix(s, "http://") ||
		strings.HasPrefix(s, "git@") ||
		strings.HasPrefix(s, "ssh://")
}

// resolveLocalDirPath resolves a user-provided directory path to an absolute
// path, expanding ~/... and joining relative paths with baseDir. It rejects
// paths that escape baseDir via ../ traversal.
func resolveLocalDirPath(target, baseDir string) (string, error) {
	dirPath := target
	if dirPath == "~" || strings.HasPrefix(dirPath, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot resolve home directory: %w", err)
		}
		dirPath = filepath.Join(home, dirPath[2:])
	} else if !filepath.IsAbs(dirPath) {
		dirPath = filepath.Join(baseDir, dirPath)
	}
	cleaned := filepath.Clean(dirPath)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		resolved = cleaned
	}
	if baseDir != "" && !filepath.IsAbs(target) && !strings.HasPrefix(target, "~") {
		cleanBase := filepath.Clean(baseDir)
		if evalBase, err := filepath.EvalSymlinks(cleanBase); err == nil {
			cleanBase = evalBase
		}
		if !strings.HasPrefix(resolved, cleanBase+string(filepath.Separator)) && resolved != cleanBase {
			return "", fmt.Errorf("path escapes workspace base directory")
		}
	}
	return resolved, nil
}

// looksLikeLocalDir returns true if the string looks like a local directory
// path (absolute path, home-relative, dot-relative, or a bare name that
// doesn't look like a URL). Slash commands like /dir are not local dirs.
func looksLikeLocalDir(s string) bool {
	if s == "" {
		return false
	}
	if strings.Contains(s, "://") || strings.Contains(s, "@") {
		return false
	}
	if strings.HasPrefix(s, "~/") || s == "~" || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return true
	}
	// A single /word could be a slash command or an absolute path like /root.
	// Check against known commands; if it matches, it's not a local dir.
	if strings.HasPrefix(s, "/") {
		name := strings.ToLower(strings.SplitN(s[1:], " ", 2)[0])
		for _, c := range builtinCommands {
			for _, n := range c.names {
				if name == n {
					return false
				}
			}
		}
	}
	return true
}

func extractRepoName(url string) string {
	url = strings.TrimSuffix(url, ".git")
	// Handle git@host:org/repo format
	if idx := strings.LastIndex(url, ":"); idx != -1 && strings.HasPrefix(url, "git@") {
		remainder := url[idx+1:]
		parts := strings.Split(remainder, "/")
		if len(parts) > 0 {
			return parts[len(parts)-1]
		}
	}
	// Handle https://host/org/repo format
	parts := strings.Split(url, "/")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return "workspace"
}

func gitClone(repoURL, dest string) error {
	cmd := exec.Command("git", "clone", repoURL, dest)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(output)), err)
	}
	return nil
}

// ── Context usage indicator ──────────────────────────────────

const modelContextWindow = 200_000 // generic fallback window for heuristic context estimates

func contextIndicatorText(inputTokens, contextWindow int) string {
	if inputTokens <= 0 || contextWindow <= 0 {
		return ""
	}
	pct := inputTokens * 100 / contextWindow
	if pct > 100 {
		pct = 100
	}
	return fmt.Sprintf("[ctx: ~%d%%]", pct)
}

// ctxSelfReportRe matches agent self-reported context lines like "[ctx: ~42%]".
// Used to strip such markers from delivered text — the ctx indicator is now
// rendered exclusively in the reply footer.
var ctxSelfReportRe = regexp.MustCompile(`(?m)\n?\[ctx: ~\d+%\]`)

// agentFooterLineRe matches standalone agent-emitted status footer lines such as:
// *claude-opus-4-8[1m] · out 788 · in 442 cw 0 cr 395.1k · ctx 40%*
// The line must contain all three metrics so ordinary prose is left untouched.
var agentFooterLineRe = regexp.MustCompile(`^[ \t]*\*?[A-Za-z0-9][^\n]*\s+·\s+out\s+[0-9][0-9A-Za-z.]*\b[^\n]*\bin\s+[0-9][0-9A-Za-z.]*\b[^\n]*\bctx\s+[0-9]+(?:\.[0-9]+)?%[^\n]*\*?[ \t]*$`)

func stripAgentFooterLines(text string) string {
	if text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	removed := false
	for _, line := range lines {
		if agentFooterLineRe.MatchString(line) {
			removed = true
			continue
		}
		kept = append(kept, line)
	}
	if !removed {
		return text
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n ")
}

// silentReplyRe matches a bare NO_REPLY marker (case-insensitive, optional surrounding whitespace).
// When the agent emits exactly this as its full response, the platform send is suppressed
// so the agent stays silent in group chats where a reply would be noise.
var silentReplyRe = regexp.MustCompile(`(?i)^\s*NO_REPLY\s*$`)

// silentReplyTrailingRe matches a trailing NO_REPLY marker preceded by whitespace or
// markdown emphasis (`*`). Lets agents that narrate their reasoning before the marker
// still suppress the marker from the delivered text (mirroring OpenClaw's stripSilentToken).
var silentReplyTrailingRe = regexp.MustCompile(`(?i)(?:^|\s+|\*+)NO_REPLY\s*$`)

// isSilentReply reports whether text is exactly a NO_REPLY marker.
func isSilentReply(text string) bool {
	return silentReplyRe.MatchString(text)
}

// stripTrailingSilent removes a trailing NO_REPLY marker and returns the stripped text
// along with whether a strip occurred. Caller must first check isSilentReply for the
// bare-marker case; this helper assumes mixed content.
func stripTrailingSilent(text string) (string, bool) {
	stripped := silentReplyTrailingRe.ReplaceAllString(text, "")
	if stripped == text {
		return text, false
	}
	return strings.TrimRight(stripped, " \t\r\n"), true
}

// resolveUnsolicitedReply applies NO_REPLY semantics to a background (unsolicited)
// turn's final text: a bare marker means "deliver nothing" (silent=true); a
// trailing marker is stripped from otherwise normal content.
func resolveUnsolicitedReply(text string) (string, bool) {
	if isSilentReply(text) {
		return "", true
	}
	stripped, ok := stripTrailingSilent(text)
	return stripped, ok && strings.TrimSpace(stripped) == ""
}

// stripTrailingSilentWithBoundary strips a trailing NO_REPLY marker from
// baseResponse, and also checks the segment accumulated after a hidden
// thinking/tool boundary so concatenated non-preview segments (e.g.
// "I started the background checks." + "NO_REPLY") drop the silent marker
// without modifying normal concatenated prose (e.g. "AAA" + "BBB").
func stripTrailingSilentWithBoundary(baseResponse string, textParts []string, silentBoundary int, hideFooter bool) (string, bool) {
	if stripped, ok := stripTrailingSilent(baseResponse); ok {
		return stripped, true
	}
	if silentBoundary <= 0 || silentBoundary >= len(textParts) {
		return baseResponse, false
	}
	prefix := strings.Join(textParts[:silentBoundary], "")
	if hideFooter {
		prefix = stripAgentFooterLines(prefix)
	}
	prefix = strings.TrimRight(ctxSelfReportRe.ReplaceAllString(prefix, ""), "\n ")
	if prefix == "" || !strings.HasPrefix(baseResponse, prefix) {
		return baseResponse, false
	}
	tail := baseResponse[len(prefix):]
	if isSilentReply(tail) {
		return strings.TrimRight(prefix, " \t\r\n"), true
	}
	if strippedTail, ok := stripTrailingSilent(tail); ok {
		trimmedTail := strings.TrimRight(strippedTail, " \t\r\n")
		if trimmedTail == "" {
			return strings.TrimRight(prefix, " \t\r\n"), true
		}
		return prefix + trimmedTail, true
	}
	return baseResponse, false
}

// stripSilentRemainder joins the not-yet-surfaced text parts and removes a
// bare or trailing NO_REPLY marker, mirroring the baseResponse handling for
// the remainder sent after tool boundaries or commentary flushes. boundary is
// relative to parts.
func stripSilentRemainder(parts []string, boundary int, hideFooter bool) string {
	text := strings.Join(parts, "")
	if isSilentReply(text) {
		return ""
	}
	if stripped, ok := stripTrailingSilentWithBoundary(text, parts, boundary, hideFooter); ok {
		return stripped
	}
	return text
}

// couldBeSilentPrefix reports whether the trimmed text is still a case-insensitive
// prefix of "NO_REPLY". Used during streaming to hold the preview until we know
// whether the response will resolve to a pure NO_REPLY marker.
func couldBeSilentPrefix(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return true
	}
	return strings.HasPrefix("NO_REPLY", strings.ToUpper(t))
}

func isEllipsisOnly(text string) bool {
	t := strings.TrimSpace(text)
	return t == "..." || t == "…"
}

// parseSelfReportedCtx extracts the percentage from a self-reported "[ctx: ~XX%]" line.
func parseSelfReportedCtx(s string) int {
	m := ctxSelfReportRe.FindString(s)
	if m == "" {
		return 0
	}
	start := strings.Index(m, "~") + 1
	end := strings.Index(m, "%")
	if start <= 0 || end <= start {
		return 0
	}
	v, _ := strconv.Atoi(m[start:end])
	return v
}

func (e *Engine) cmdWeb(p Platform, msg *Message, args []string) {
	subCmd := ""
	if len(args) > 0 {
		subCmd = matchSubCommand(strings.ToLower(args[0]),
			[]string{"setup", "status"})
	}

	switch subCmd {
	case "setup":
		e.cmdWebSetup(p, msg)
	default:
		e.cmdWebStatus(p, msg)
	}
}

func (e *Engine) cmdWebSetup(p Platform, msg *Message) {
	if !WebAssetsAvailable() {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWebNotSupported))
		return
	}
	if e.webSetupFunc == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWebNotSupported))
		return
	}

	port, token, needRestart, err := e.webSetupFunc()
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	url := fmt.Sprintf("http://localhost:%d", port)
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgWebSetupSuccess), url, token))
	if needRestart {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWebNeedRestart))
	}
}

func (e *Engine) cmdWebStatus(p Platform, msg *Message) {
	if !WebAssetsAvailable() {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWebNotSupported))
		return
	}
	if e.webStatusFunc == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWebNotSupported))
		return
	}

	url := e.webStatusFunc()
	if url == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWebNotEnabled))
		return
	}
	e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgWebStatus), url))
}

func (e *Engine) startRelayAgentSession(agent Agent, session *Session, sessions *SessionManager, relaySessionKey string) (AgentSession, error) {
	if e.isPrimaryAgent(agent) {
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
	}
	agentSession, err := agent.StartSession(e.ctx, session.GetAgentSessionID())
	if err != nil && session.GetAgentSessionID() != "" {
		// Resume failed — fall back to a fresh session so the relay is not
		// permanently broken by a corrupted/stale session ID.
		slog.Warn("relay: session resume failed, trying fresh session",
			"relay_key", relaySessionKey, "error", err)
		session.SetAgentSessionID("", agent.Name())
		sessions.Save()
		agentSession, err = agent.StartSession(e.ctx, "")
	}
	return agentSession, err
}

// restoreActiveProviderFromSession syncs the agent's active provider to the
// one persisted in the session, but only when the choice survived a
// cc-connect process restart (i.e. the in-memory active provider is not
// already the desired one). It is a no-op when:
//   - the agent does not implement ProviderSwitcher,
//   - the session never recorded a provider choice (`/provider switch` was
//     never called for this conversation), or
//   - the agent already has the correct provider active (steady-state path
//     within a single process lifetime).
//
// The empty-session-value case is intentionally a no-op rather than
// `SetActiveProvider("")`: clearing the agent here would clobber a
// project-level default for sessions that predate this field.
func restoreActiveProviderFromSession(agent Agent, session *Session) bool {
	if agent == nil || session == nil {
		return false
	}
	want := session.GetActiveProvider()
	if want == "" {
		return false
	}
	ps, ok := agent.(ProviderSwitcher)
	if !ok {
		return false
	}
	if cur := ps.GetActiveProvider(); cur != nil && cur.Name == want {
		return false
	}
	if !ps.SetActiveProvider(want) {
		slog.Warn("session.active_provider no longer registered; leaving agent default",
			"session_id", session.ID, "wanted_provider", want)
		return false
	}
	slog.Info("restored active provider from session",
		"session_id", session.ID, "provider", want)
	return true
}
