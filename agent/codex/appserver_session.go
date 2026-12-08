package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type rpcResponseEnvelope struct {
	ID     any             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcNotificationEnvelope struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return strings.TrimSpace(e.Message)
}

func isStaleSteerTurnError(err error) bool {
	var rpcErr *rpcError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code != -32602 && rpcErr.Code != -32600 {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(rpcErr.Message))
	for _, needle := range []string{
		"no active turn",
		"expected active turn",
		"expectedturnid",
		"turn not found",
		"turn is not active",
		"inactive turn",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

type initResponse struct {
	ProtocolVersion string `json:"protocolVersion"`
}

// appServerActivePermissionProfile identifies the permissions selected by Codex.
type appServerActivePermissionProfile struct {
	ID string `json:"id"`
}

// threadStartResponse carries the new thread metadata and permission provenance.
type threadStartResponse struct {
	ActivePermissionProfile *appServerActivePermissionProfile `json:"activePermissionProfile"`
	Cwd                     string                            `json:"cwd"`
	Model                   string                            `json:"model"`
	ReasoningEffort         *string                           `json:"reasoningEffort"`
	Thread                  struct {
		ID string `json:"id"`
	} `json:"thread"`
}

// threadResumeResponse carries the resumed thread metadata and permission provenance.
type threadResumeResponse struct {
	ActivePermissionProfile *appServerActivePermissionProfile `json:"activePermissionProfile"`
	Cwd                     string                            `json:"cwd"`
	Model                   string                            `json:"model"`
	ReasoningEffort         *string                           `json:"reasoningEffort"`
	Thread                  struct {
		ID string `json:"id"`
	} `json:"thread"`
}

type turnStartResponse struct {
	Turn struct {
		ID string `json:"id"`
	} `json:"turn"`
}

type turnSteerResponse struct {
	TurnID string `json:"turnId"`
}

type turnNotification struct {
	ThreadID string `json:"threadId"`
	Turn     struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message        string          `json:"message"`
			CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
		} `json:"error"`
	} `json:"turn"`
}

type itemNotification struct {
	ThreadID string         `json:"threadId"`
	TurnID   string         `json:"turnId"`
	Item     map[string]any `json:"item"`
}

type errorNotification struct {
	Message string `json:"message"`
}

type appServerRateLimitsResponse struct {
	RateLimits          appServerRateLimitSnapshot            `json:"rateLimits"`
	RateLimitsByLimitID map[string]appServerRateLimitSnapshot `json:"rateLimitsByLimitId"`
}

type appServerRateLimitSnapshot struct {
	LimitID   string                    `json:"limitId"`
	LimitName string                    `json:"limitName"`
	PlanType  string                    `json:"planType"`
	Primary   *appServerRateLimitWindow `json:"primary"`
	Secondary *appServerRateLimitWindow `json:"secondary"`
	Credits   *appServerCreditsSnapshot `json:"credits"`
}

type appServerRateLimitWindow struct {
	UsedPercent        int   `json:"usedPercent"`
	WindowDurationMins int   `json:"windowDurationMins"`
	ResetsAt           int64 `json:"resetsAt"`
}

type appServerCreditsSnapshot struct {
	Balance    *string `json:"balance"`
	HasCredits bool    `json:"hasCredits"`
	Unlimited  bool    `json:"unlimited"`
}

type appServerRequestUserInputParams struct {
	ThreadID  string                              `json:"threadId"`
	TurnID    string                              `json:"turnId"`
	ItemID    string                              `json:"itemId"`
	Questions []appServerRequestUserInputQuestion `json:"questions"`
}

type appServerRequestUserInputQuestion struct {
	ID       string                            `json:"id"`
	Header   string                            `json:"header"`
	Question string                            `json:"question"`
	IsOther  bool                              `json:"isOther"`
	IsSecret bool                              `json:"isSecret"`
	Options  []appServerRequestUserInputOption `json:"options"`
}

type appServerRequestUserInputOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type appServerRequestUserInputResponse struct {
	Answers map[string]appServerRequestUserInputAnswer `json:"answers"`
}

type appServerRequestUserInputAnswer struct {
	Answers []string `json:"answers"`
}

// appServerSession owns the stdio JSON-RPC transport and the active thread state.
type appServerSession struct {
	cliBin            string
	cliExtraArgs      []string
	url               string
	workDir           string
	model             string
	effort            string
	mode              string
	permissionProfile string
	baseURL           string
	modelProvider     string
	extraEnv          []string
	codexHome         string
	promptPreamble    string

	// requestUserInputTimeout bounds the wait for an AskUserQuestion answer;
	// <= 0 means defaultRequestUserInputTimeout.
	requestUserInputTimeout time.Duration

	workspaceDependencies workspaceDependenciesConfig
	workspaceLookupBusy   atomic.Bool

	events       chan core.Event
	eventsMu     sync.RWMutex // publishers share the lock; Close owns channel closure
	eventsClosed bool

	ctx    context.Context
	cancel context.CancelFunc

	cmd     *exec.Cmd
	stdin   io.WriteCloser
	procMu  sync.Mutex
	writeMu sync.Mutex

	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan rpcResponseEnvelope

	approvalsMu      sync.Mutex
	pendingApprovals map[string]chan core.PermissionResult

	threadID atomic.Value
	alive    atomic.Bool

	closeOnce sync.Once
	wg        sync.WaitGroup
	readDone  chan struct{} // drain stdout before cmd.Wait closes its pipe

	cardPreviews bool
	// Only the notification reader mutates this per-item preview.
	previewItem string
	previewText strings.Builder
	previewLast time.Time

	stateMu      sync.Mutex
	pendingMsgs  []string
	currentTurn  string
	turnRevision uint64 // terminal notifications can precede the turn/start response
	preambleSent bool

	goal         *core.Goal
	goalRevision uint64
	runtimeMu    sync.RWMutex
	usage        *core.UsageReport
	context      *core.ContextUsage

	// Shared app-server mode (nil shared: the session owns its process).
	shared        *sharedAppServer
	sharedInbox   *sharedInbox
	sharedGateMu  sync.Mutex
	sharedGate    chan struct{} // non-nil while the shared process recovers
	sharedGateGen uint64        // recovery generation owning sharedGate
	threadEnv     []string      // per-session env, applied to the thread
	threadMarker  string        // sharedThreadMarkerEnv value of this thread
}

// appServerSessionConfig is what a session is opened with.
type appServerSessionConfig struct {
	cliBin                  string
	cliExtraArgs            []string
	url                     string
	workDir                 string
	model                   string
	effort                  string
	mode                    string
	resumeID                string
	baseURL                 string
	modelProvider           string
	extraEnv                []string
	codexHome               string
	systemPrompt            string
	appendPrompt            string
	permissionProfile       string
	requestUserInputTimeout time.Duration
	workspaceDependencies   workspaceDependenciesConfig
}

const (
	appServerRequestTimeout      = 120 * time.Second
	appServerUsageRefreshTimeout = 1500 * time.Millisecond
	// Longer stderr lines are logged truncated; the rest is discarded.
	appServerStderrLineLimit = 64 * 1024

	// defaultRequestUserInputTimeout is how long an item/tool/requestUserInput
	// (AskUserQuestion) waits for the user's answer before declining.
	defaultRequestUserInputTimeout = 5 * time.Minute
)

// userInputTimeout returns the configured AskUserQuestion wait, or the default.
func (s *appServerSession) userInputTimeout() time.Duration {
	if s.requestUserInputTimeout > 0 {
		return s.requestUserInputTimeout
	}
	return defaultRequestUserInputTimeout
}

// newAppServerSession connects to Codex and verifies the requested permissions before returning a usable session.
func newAppServerSession(ctx context.Context, cliBin string, cliExtraArgs []string, url, workDir, model, effort, mode, resumeID, baseURL, modelProvider string, extraEnv []string, codexHome string, systemPrompt string, appendPrompt string, permissionProfile string, requestUserInputTimeout time.Duration, workspaceDependencies workspaceDependenciesConfig) (*appServerSession, error) {
	s := newAppServerSessionState(ctx, appServerSessionConfig{
		cliBin:                  cliBin,
		cliExtraArgs:            cliExtraArgs,
		url:                     url,
		workDir:                 workDir,
		model:                   model,
		effort:                  effort,
		mode:                    mode,
		resumeID:                resumeID,
		baseURL:                 baseURL,
		modelProvider:           modelProvider,
		extraEnv:                extraEnv,
		codexHome:               codexHome,
		systemPrompt:            systemPrompt,
		appendPrompt:            appendPrompt,
		permissionProfile:       permissionProfile,
		requestUserInputTimeout: requestUserInputTimeout,
		workspaceDependencies:   workspaceDependencies,
	})

	if err := s.connect(); err != nil {
		s.cancel()
		return nil, err
	}

	if err := s.initialize(); err != nil {
		_ = s.Close()
		return nil, err
	}

	if err := s.openThread(resumeID); err != nil {
		return nil, err
	}
	return s, nil
}

func newAppServerSessionState(ctx context.Context, cfg appServerSessionConfig) *appServerSession {
	sessionCtx, cancel := context.WithCancel(ctx)
	s := &appServerSession{
		cardPreviews:            core.CardPreviewsEnabled(ctx),
		cliBin:                  cfg.cliBin,
		cliExtraArgs:            append([]string(nil), cfg.cliExtraArgs...),
		url:                     cfg.url,
		workDir:                 cfg.workDir,
		model:                   cfg.model,
		effort:                  cfg.effort,
		mode:                    cfg.mode,
		permissionProfile:       cfg.permissionProfile,
		baseURL:                 cfg.baseURL,
		modelProvider:           cfg.modelProvider,
		extraEnv:                append([]string(nil), cfg.extraEnv...),
		codexHome:               strings.TrimSpace(cfg.codexHome),
		promptPreamble:          buildCodexPromptPreamble(cfg.systemPrompt, cfg.appendPrompt),
		requestUserInputTimeout: cfg.requestUserInputTimeout,
		workspaceDependencies:   cfg.workspaceDependencies,
		events:                  make(chan core.Event, 128),
		ctx:                     sessionCtx,
		cancel:                  cancel,
		pending:                 make(map[int64]chan rpcResponseEnvelope),
		pendingApprovals:        make(map[string]chan core.PermissionResult),
		preambleSent:            cfg.resumeID != "" && cfg.resumeID != core.ContinueSession,
	}
	s.alive.Store(true)
	return s
}

// openThread starts or resumes the thread on a connected session; on failure
// the session is closed.
func (s *appServerSession) openThread(resumeID string) error {
	if err := s.ensureThread(resumeID); err != nil {
		_ = s.Close()
		return err
	}
	s.probeGoal(resumeID)
	if err := s.refreshUsage(context.Background()); err != nil {
		slog.Debug("codex app-server: initial rate limit fetch failed", "error", err)
	}
	return nil
}

// appServerListenURL returns the --listen value for the spawn. A stdio
// transport ("stdio" / "stdio://", case-insensitive, matching
// normalizeAppServerURL's EqualFold handling) must not open a listener:
// on codex 0.152+ any --listen value switches the app-server to serve the
// protocol over the listener only, leaving stdio unresponsive and timing
// out every initialize (see #1781).
func appServerListenURL(url string) string {
	listenURL := strings.TrimSpace(url)
	if strings.EqualFold(listenURL, "stdio://") || strings.EqualFold(listenURL, "stdio") {
		return ""
	}
	return listenURL
}

// appServerCommand is the resolved binary and arguments of the app-server.
func (s *appServerSession) appServerCommand() (string, []string, error) {
	args := []string{"app-server"}
	// With url "stdio://" the session speaks JSON-RPC over the stdio pipes.
	// Pass no --listen flag in that case: on codex 0.152+ a --listen value
	// (including ws://) switches the app-server to serve the protocol over
	// the listener only, leaving stdio unresponsive and causing every
	// initialize request to time out (see #1781). --listen stdio:// is kept
	// for explicitness on older codex versions where it is a no-op, but a
	// bare stdio transport should simply not open a listener.
	if listenURL := appServerListenURL(s.url); listenURL != "" {
		args = append(args, "--listen", listenURL)
	}
	if model := strings.TrimSpace(s.model); model != "" {
		args = append(args, "-c", fmt.Sprintf("model=%q", model))
	}
	if effort := strings.TrimSpace(s.effort); effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", effort))
	}
	if provider := strings.TrimSpace(s.modelProvider); provider != "" {
		args = append(args, "-c", fmt.Sprintf("model_provider=%q", provider))
	}
	if baseURL := strings.TrimSpace(s.baseURL); baseURL != "" {
		args = append(args, "-c", fmt.Sprintf("openai_base_url=%q", baseURL))
	}
	bin, err := resolveCodexExecutable(s.cliBin)
	if err != nil {
		return "", nil, fmt.Errorf("codex app-server resolve CLI: %w", err)
	}
	return bin, append(append([]string(nil), s.cliExtraArgs...), args...), nil
}

func (s *appServerSession) connect() error {
	bin, args, err := s.appServerCommand()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(s.ctx, bin, args...)
	prepareAppServerCmd(cmd)
	cmd.Dir = s.workDir
	env := append([]string(nil), s.extraEnv...)
	if s.codexHome != "" {
		env = append(env, "CODEX_HOME="+s.codexHome)
	}
	if len(env) > 0 {
		cmd.Env = core.MergeEnv(os.Environ(), env)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("codex app-server stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("codex app-server stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("codex app-server stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("codex app-server start: %w", err)
	}

	s.procMu.Lock()
	s.cmd = cmd
	s.stdin = stdin
	s.procMu.Unlock()

	slog.Info("codex app-server session started", "transport", "stdio", "pid", cmd.Process.Pid, "work_dir", s.workDir)

	s.wg.Add(3)
	s.readDone = make(chan struct{})
	go s.readLoop(stdout)
	go s.stderrLoop(stderr)
	go s.waitLoop()
	return nil
}

func optOutNotificationMethods(cardPreviews bool) []string {
	skip := []string{
		"command/exec/outputDelta",
		"item/plan/delta",
		"item/fileChange/outputDelta",
		"item/reasoning/summaryTextDelta",
		"item/reasoning/textDelta",
	}
	if !cardPreviews {
		skip = append(skip, "item/agentMessage/delta")
	}
	return skip
}

func (s *appServerSession) optOutNotificationMethods() []string {
	return optOutNotificationMethods(s.cardPreviews)
}

func (s *appServerSession) initialize() error {
	var resp initResponse
	if err := s.request("initialize", appServerInitializeParams(s.optOutNotificationMethods()), &resp); err != nil {
		return fmt.Errorf("codex app-server initialize: %w", err)
	}
	if err := s.notify("initialized", nil); err != nil {
		return fmt.Errorf("codex app-server initialized notify: %w", err)
	}
	return nil
}

func appServerInitializeParams(optOut []string) map[string]any {
	return map[string]any{
		"clientInfo": map[string]any{
			"name":    "cc-connect-codex-agent",
			"title":   "CC Connect Codex Agent",
			"version": "0.1.0",
		},
		"capabilities": map[string]any{
			"experimentalApi":           true,
			"optOutNotificationMethods": optOut,
		},
	}
}

// ensureThread starts or resumes a thread and checks that its configured permission profile took effect.
func (s *appServerSession) ensureThread(resumeID string) error {
	if resumeID != "" && resumeID != core.ContinueSession {
		params := s.threadRequestParams()
		params["threadId"] = resumeID
		// Without an override, Codex restores the thread's saved directory.
		// Keep that behavior for the default work_dir. The subprocess already
		// runs in workDir, so passing a relative path would apply it twice.
		if dir := s.GetWorkDir(); dir != "" && dir != "." {
			cwd, err := filepath.Abs(dir)
			if err != nil {
				return fmt.Errorf("codex app-server: resolve resume directory: %w", err)
			}
			params["cwd"] = cwd
		}
		// cc-connect only needs the thread metadata; without this Codex
		// hydrates every past turn into the response, which grows with the
		// thread and can reach tens of MB on one JSON-RPC line.
		params["excludeTurns"] = true

		var resp threadResumeResponse
		if err := s.request("thread/resume", params, &resp); err != nil {
			return err
		}
		if resp.Thread.ID == "" {
			return fmt.Errorf("codex app-server resume returned empty thread id")
		}
		if resp.Thread.ID != resumeID {
			return fmt.Errorf("codex app-server resumed a different thread")
		}
		if err := s.validatePermissionProfile(resp.ActivePermissionProfile); err != nil {
			return err
		}
		s.applyThreadRuntimeState(resp.Cwd, resp.Model, resp.ReasoningEffort)
		s.threadID.Store(resp.Thread.ID)
		slog.Info("codex app-server thread resumed", "thread_id", resp.Thread.ID)
		return nil
	}

	var resp threadStartResponse
	params := s.threadRequestParams()
	if s.workspaceDependenciesEnabled() {
		params["dynamicTools"] = workspaceDependenciesDynamicTools()
	}
	if err := s.request("thread/start", params, &resp); err != nil {
		return err
	}
	if resp.Thread.ID == "" {
		return fmt.Errorf("codex app-server start returned empty thread id")
	}
	if err := s.validatePermissionProfile(resp.ActivePermissionProfile); err != nil {
		return err
	}
	s.applyThreadRuntimeState(resp.Cwd, resp.Model, resp.ReasoningEffort)
	s.threadID.Store(resp.Thread.ID)
	slog.Info("codex app-server thread started", "thread_id", resp.Thread.ID)
	return nil
}

// validatePermissionProfile rejects ignored or replaced profiles, including older servers that do not support the field.
func (s *appServerSession) validatePermissionProfile(active *appServerActivePermissionProfile) error {
	if s.permissionProfile == "" {
		return nil
	}
	if active == nil {
		return fmt.Errorf("codex app-server: permission profile %q was not confirmed; use a Codex version supporting named permission profiles", s.permissionProfile)
	}
	if active.ID != s.permissionProfile {
		return fmt.Errorf("codex app-server: requested permission profile %q, received %q", s.permissionProfile, active.ID)
	}
	return nil
}

// threadRequestParams selects either named permissions or a legacy sandbox, never both.
func (s *appServerSession) threadRequestParams() map[string]any {
	params := map[string]any{
		"experimentalRawEvents":  false,
		"persistExtendedHistory": false,
	}
	if model := s.GetModel(); model != "" {
		params["model"] = model
	}
	if approval, sandbox := appServerModeSettings(s.mode); approval != "" {
		params["approvalPolicy"] = approval
		if s.permissionProfile != "" {
			params["permissions"] = s.permissionProfile
		} else if sandbox != "" {
			params["sandbox"] = sandbox
		}
	}
	if s.shared != nil {
		// A shared process has one cwd and env: the thread carries its own.
		params["cwd"] = s.GetWorkDir()
		params["config"] = s.sharedThreadConfig()
	}
	return params
}

func appServerModeSettings(mode string) (approval string, sandbox string) {
	switch normalizeMode(mode) {
	case "auto-edit", "full-auto":
		return "never", "workspace-write"
	case "yolo":
		return "never", "danger-full-access"
	default:
		return "on-request", "read-only"
	}
}

func (s *appServerSession) applyThreadRuntimeState(workDir, model string, effort *string) {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	if dir := strings.TrimSpace(workDir); dir != "" {
		s.workDir = dir
	}
	if m := strings.TrimSpace(model); m != "" {
		s.model = m
	}
	s.effort = normalizeRuntimeReasoningEffort(stringValue(effort))
}

func (s *appServerSession) refreshUsage(ctx context.Context) error {
	timeout := appServerUsageRefreshTimeout
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			if until := time.Until(deadline); until > 0 && until < timeout {
				timeout = until
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if timeout <= 0 {
		return context.DeadlineExceeded
	}

	var resp appServerRateLimitsResponse
	if err := s.requestWithTimeout("account/rateLimits/read", map[string]any{}, &resp, timeout); err != nil {
		return err
	}
	s.storeUsage(mapAppServerRateLimits(resp))
	return nil
}

func (s *appServerSession) cachedUsage() *core.UsageReport {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return cloneUsageReport(s.usage)
}

func (s *appServerSession) cachedContextUsage() *core.ContextUsage {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return cloneContextUsage(s.context)
}

func (s *appServerSession) storeUsage(report *core.UsageReport) {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	s.usage = cloneUsageReport(report)
}

func (s *appServerSession) storeContextUsage(usage *core.ContextUsage) {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	s.context = cloneContextUsage(usage)
}

func (s *appServerSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !s.alive.Load() {
		return fmt.Errorf("session is closed")
	}

	if len(files) > 0 {
		filePaths := core.SaveFilesToDisk(s.GetWorkDir(), messageID, files)
		prompt = core.AppendFileRefs(prompt, filePaths)
	}

	prompt, imagePaths, err := s.stageImages(prompt, images)
	if err != nil {
		return err
	}

	s.stateMu.Lock()
	turnRevision := s.turnRevision
	activeTurn := s.currentTurn
	if activeTurn == "" && !s.preambleSent {
		prompt = prependCodexPromptPreamble(prompt, s.promptPreamble)
		s.preambleSent = true
	}
	s.stateMu.Unlock()

	threadID := s.CurrentSessionID()
	if threadID == "" {
		return fmt.Errorf("codex app-server thread id is empty")
	}

	input := codexTurnInput(prompt, imagePaths)

	if activeTurn != "" {
		return s.steerTurn(threadID, activeTurn, input)
	}
	return s.startTurn(threadID, input, turnRevision)
}

// codexTurnInput builds the app-server input array for a prompt and its staged
// images. Every path that sends a turn uses it, so the shape stays in one place.
func codexTurnInput(prompt string, imagePaths []string) []map[string]any {
	input := make([]map[string]any, 0, 1+len(imagePaths))
	input = append(input, map[string]any{
		"type":          "text",
		"text":          prompt,
		"text_elements": []any{},
	})
	for _, path := range imagePaths {
		input = append(input, map[string]any{
			"type": "localImage",
			"path": path,
		})
	}
	return input
}

func (s *appServerSession) startTurn(threadID string, input []map[string]any, turnRevision uint64) error {
	params := map[string]any{
		"threadId": threadID,
		"input":    input,
	}
	if model := s.GetModel(); model != "" {
		params["model"] = model
	}
	if effort := s.GetReasoningEffort(); effort != "" {
		params["effort"] = effort
	}
	if approval, _ := appServerModeSettings(s.mode); approval != "" {
		params["approvalPolicy"] = approval
	}

	var resp turnStartResponse
	if err := s.request("turn/start", params, &resp); err != nil {
		return fmt.Errorf("codex app-server turn/start: %w", err)
	}
	if resp.Turn.ID == "" {
		return fmt.Errorf("codex app-server turn/start returned empty turn id")
	}

	s.stateMu.Lock()
	if s.turnRevision != turnRevision {
		// A notification already finished this turn while its response waited.
		s.stateMu.Unlock()
		return nil
	}
	if !s.alive.Load() {
		s.stateMu.Unlock()
		return fmt.Errorf("codex app-server connection closed during turn/start: %w", io.EOF)
	}
	// turn/started may already have opened this turn and its messages
	// collected while the response waited for this goroutine.
	if s.currentTurn != resp.Turn.ID {
		s.currentTurn = resp.Turn.ID
		s.pendingMsgs = s.pendingMsgs[:0]
	}
	s.stateMu.Unlock()

	return nil
}

func (s *appServerSession) steerTurn(threadID, expectedTurnID string, input []map[string]any) error {
	params := map[string]any{
		"threadId":       threadID,
		"expectedTurnId": expectedTurnID,
		"input":          input,
	}

	var resp turnSteerResponse
	if err := s.request("turn/steer", params, &resp); err != nil {
		if isStaleSteerTurnError(err) {
			s.stateMu.Lock()
			if s.currentTurn == expectedTurnID {
				// A turn can finish before its delayed turn/start response is
				// installed. Do not strand every later message on a stale ID;
				// the next user message gets a normal turn/start instead.
				s.currentTurn = ""
				s.turnRevision++
			}
			s.stateMu.Unlock()
		}
		return fmt.Errorf("codex app-server turn/steer: %w", err)
	}
	if resp.TurnID == "" {
		return fmt.Errorf("codex app-server turn/steer returned empty turn id")
	}
	if resp.TurnID != expectedTurnID {
		return fmt.Errorf("codex app-server turn/steer returned turn id %q, want %q", resp.TurnID, expectedTurnID)
	}
	return nil
}

func (s *appServerSession) stageImages(prompt string, images []core.ImageAttachment) (string, []string, error) {
	if len(images) == 0 {
		return prompt, nil, nil
	}

	imgDir := filepath.Join(s.GetWorkDir(), ".cc-connect", "images")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("codex app-server: create image dir: %w", err)
	}

	imagePaths := make([]string, 0, len(images))
	for i, img := range images {
		ext := codexImageExt(img.MimeType)
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(imgDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			return "", nil, fmt.Errorf("codex app-server: save image: %w", err)
		}
		imagePaths = append(imagePaths, fpath)
	}

	if strings.TrimSpace(prompt) == "" {
		prompt = "Please analyze the attached image(s)."
	}

	return prompt, imagePaths, nil
}

func (s *appServerSession) RespondPermission(requestID string, result core.PermissionResult) error {
	s.approvalsMu.Lock()
	ch := s.pendingApprovals[requestID]
	s.approvalsMu.Unlock()
	if ch == nil {
		return fmt.Errorf("codex app-server: no pending approval for request %s", requestID)
	}
	select {
	case ch <- result:
	default:
	}
	return nil
}

func approvalRequestID(rawID json.RawMessage, procGen uint64) string {
	id := string(rawID)
	if procGen == 0 {
		return id
	}
	return fmt.Sprintf("g%d:%s", procGen, id)
}

func (s *appServerSession) handleServerRequest(probe map[string]json.RawMessage) {
	s.handleServerRequestWithGen(probe, 0)
}

func (s *appServerSession) handleServerRequestWithGen(probe map[string]json.RawMessage, procGen uint64) {
	rawID := probe["id"]
	var method string
	if err := json.Unmarshal(probe["method"], &method); err != nil {
		return
	}
	params := probe["params"]
	if s.rejectForeignServerRequestWithGen(rawID, method, params, procGen) {
		return
	}

	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		s.handleApprovalRequestWithGen(rawID, method, params, procGen)
	case "item/permissions/requestApproval":
		s.handlePermissionsApprovalWithGen(rawID, params, procGen)
	case "item/tool/requestUserInput":
		s.handleRequestUserInputWithGen(rawID, params, procGen)
	case "item/tool/call":
		s.handleDynamicToolCallWithGen(rawID, params, procGen)
	default:
		_ = s.writeServerResponse(procGen, map[string]any{
			"jsonrpc": "2.0", "id": rawID,
			"error": map[string]any{"code": -32601, "message": "method not found"},
		})
	}
}

// rejectForeignServerRequest answers child-thread requests without forwarding
// their permissions or questions to the parent conversation.
func (s *appServerSession) rejectForeignServerRequestWithGen(rawID json.RawMessage, method string, paramsRaw json.RawMessage, procGen uint64) bool {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"item/permissions/requestApproval", "item/tool/requestUserInput", "item/tool/call":
	default:
		return false
	}
	var ids struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	if err := json.Unmarshal(paramsRaw, &ids); err != nil || s.acceptsTurnNotification(method, ids.ThreadID, ids.TurnID) {
		return false
	}

	var result any
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		result = map[string]any{"decision": "decline"}
	case "item/permissions/requestApproval":
		result = map[string]any{"permissions": map[string]any{}}
	case "item/tool/requestUserInput":
		result = appServerRequestUserInputResponse{Answers: map[string]appServerRequestUserInputAnswer{}}
	case "item/tool/call":
		s.rejectDynamicToolCallWithGen(rawID, procGen)
		return true
	}
	_ = s.writeServerResponse(procGen, map[string]any{"jsonrpc": "2.0", "id": rawID, "result": result})
	return true
}

func (s *appServerSession) handleApprovalRequestWithGen(rawID json.RawMessage, method string, paramsRaw json.RawMessage, procGen uint64) {
	requestID := approvalRequestID(rawID, procGen)
	var params map[string]any
	if err := json.Unmarshal(paramsRaw, &params); err != nil {
		return
	}

	toolName, toolInput := method, appServerJSON(params)
	switch method {
	case "item/commandExecution/requestApproval":
		toolName = "Bash"
		if cmd, _ := params["command"].(string); cmd != "" {
			toolInput = cmd
			if cwd, _ := params["cwd"].(string); cwd != "" {
				toolInput += "\n(in " + cwd + ")"
			}
		}
	case "item/fileChange/requestApproval":
		toolName = "Patch"
		if reason, _ := params["reason"].(string); reason != "" {
			toolInput = reason
		}
	}

	ch := make(chan core.PermissionResult, 1)
	s.approvalsMu.Lock()
	s.pendingApprovals[requestID] = ch
	s.approvalsMu.Unlock()

	s.flushPendingAsThinking()
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     toolName,
		ToolInput:    toolInput,
		ToolInputRaw: params,
	})

	go func() {
		timer := time.NewTimer(5 * time.Minute)
		defer timer.Stop()
		var result core.PermissionResult
		select {
		case result = <-ch:
		case <-s.ctx.Done():
			result = core.PermissionResult{Behavior: "deny"}
		case <-timer.C:
			result = core.PermissionResult{Behavior: "deny"}
		}
		s.approvalsMu.Lock()
		if s.pendingApprovals[requestID] == ch {
			delete(s.pendingApprovals, requestID)
		}
		s.approvalsMu.Unlock()

		decision := "decline"
		if strings.EqualFold(result.Behavior, "allow") {
			decision = "accept"
		}
		_ = s.writeServerResponse(procGen, map[string]any{
			"jsonrpc": "2.0", "id": rawID,
			"result": map[string]any{"decision": decision},
		})
	}()
}

func (s *appServerSession) handlePermissionsApprovalWithGen(rawID json.RawMessage, paramsRaw json.RawMessage, procGen uint64) {
	requestID := approvalRequestID(rawID, procGen)
	var params map[string]any
	if err := json.Unmarshal(paramsRaw, &params); err != nil {
		return
	}

	ch := make(chan core.PermissionResult, 1)
	s.approvalsMu.Lock()
	s.pendingApprovals[requestID] = ch
	s.approvalsMu.Unlock()

	s.flushPendingAsThinking()
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     "Permissions",
		ToolInput:    appServerJSON(params),
		ToolInputRaw: params,
	})

	go func() {
		timer := time.NewTimer(5 * time.Minute)
		defer timer.Stop()
		var result core.PermissionResult
		select {
		case result = <-ch:
		case <-s.ctx.Done():
			result = core.PermissionResult{Behavior: "deny"}
		case <-timer.C:
			result = core.PermissionResult{Behavior: "deny"}
		}
		s.approvalsMu.Lock()
		if s.pendingApprovals[requestID] == ch {
			delete(s.pendingApprovals, requestID)
		}
		s.approvalsMu.Unlock()

		if strings.EqualFold(result.Behavior, "allow") {
			perms := params["permissions"]
			if perms == nil {
				perms = map[string]any{}
			}
			_ = s.writeServerResponse(procGen, map[string]any{
				"jsonrpc": "2.0", "id": rawID,
				"result": map[string]any{"permissions": perms, "scope": "turn"},
			})
		} else {
			_ = s.writeServerResponse(procGen, map[string]any{
				"jsonrpc": "2.0", "id": rawID,
				"result": map[string]any{"permissions": map[string]any{}},
			})
		}
	}()
}

func (s *appServerSession) handleRequestUserInputWithGen(rawID json.RawMessage, paramsRaw json.RawMessage, procGen uint64) {
	requestID := approvalRequestID(rawID, procGen)
	var params appServerRequestUserInputParams
	if err := json.Unmarshal(paramsRaw, &params); err != nil {
		_ = s.writeServerResponse(procGen, map[string]any{
			"jsonrpc": "2.0", "id": rawID,
			"error": map[string]any{"code": -32602, "message": "invalid params"},
		})
		return
	}

	questions := appServerRequestUserInputQuestions(params.Questions)
	if len(questions) == 0 {
		_ = s.writeServerResponse(procGen, map[string]any{
			"jsonrpc": "2.0", "id": rawID,
			"result": appServerRequestUserInputResponse{Answers: map[string]appServerRequestUserInputAnswer{}},
		})
		return
	}

	rawInput := appServerRequestUserInputRawInput(params)
	ch := make(chan core.PermissionResult, 1)
	s.approvalsMu.Lock()
	s.pendingApprovals[requestID] = ch
	s.approvalsMu.Unlock()

	s.flushPendingAsThinking()
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     "AskUserQuestion",
		ToolInput:    appServerJSON(rawInput),
		ToolInputRaw: rawInput,
		Questions:    questions,
	})

	go func() {
		timer := time.NewTimer(s.userInputTimeout())
		defer timer.Stop()
		var result core.PermissionResult
		select {
		case result = <-ch:
		case <-s.ctx.Done():
			result = core.PermissionResult{Behavior: "deny"}
		case <-timer.C:
			result = core.PermissionResult{Behavior: "deny"}
		}
		s.approvalsMu.Lock()
		if s.pendingApprovals[requestID] == ch {
			delete(s.pendingApprovals, requestID)
		}
		s.approvalsMu.Unlock()

		response := appServerRequestUserInputResponseFromResult(params.Questions, result)
		_ = s.writeServerResponse(procGen, map[string]any{
			"jsonrpc": "2.0", "id": rawID,
			"result": response,
		})
	}()
}

func appServerRequestUserInputQuestions(input []appServerRequestUserInputQuestion) []core.UserQuestion {
	questions := make([]core.UserQuestion, 0, len(input))
	for _, in := range input {
		questionText := strings.TrimSpace(in.Question)
		if questionText == "" {
			continue
		}
		q := core.UserQuestion{
			Question: questionText,
			Header:   strings.TrimSpace(in.Header),
		}
		for _, opt := range in.Options {
			q.Options = append(q.Options, core.UserQuestionOption{
				Label:       strings.TrimSpace(opt.Label),
				Description: strings.TrimSpace(opt.Description),
			})
		}
		questions = append(questions, q)
	}
	return questions
}

func appServerRequestUserInputRawInput(params appServerRequestUserInputParams) map[string]any {
	questions := make([]any, 0, len(params.Questions))
	for _, in := range params.Questions {
		q := map[string]any{
			"id":       in.ID,
			"header":   in.Header,
			"question": in.Question,
			"isOther":  in.IsOther,
			"isSecret": in.IsSecret,
			"options":  appServerRequestUserInputRawOptions(in.Options),
		}
		questions = append(questions, q)
	}
	return map[string]any{
		"threadId":  params.ThreadID,
		"turnId":    params.TurnID,
		"itemId":    params.ItemID,
		"questions": questions,
	}
}

func appServerRequestUserInputRawOptions(options []appServerRequestUserInputOption) []any {
	out := make([]any, 0, len(options))
	for _, opt := range options {
		out = append(out, map[string]any{
			"label":       opt.Label,
			"description": opt.Description,
		})
	}
	return out
}

func appServerRequestUserInputResponseFromResult(questions []appServerRequestUserInputQuestion, result core.PermissionResult) appServerRequestUserInputResponse {
	response := appServerRequestUserInputResponse{Answers: map[string]appServerRequestUserInputAnswer{}}
	if !strings.EqualFold(result.Behavior, "allow") {
		return response
	}

	answersRaw, _ := result.UpdatedInput["answers"].(map[string]any)
	if len(answersRaw) == 0 {
		return response
	}

	for _, q := range questions {
		id := strings.TrimSpace(q.ID)
		text := strings.TrimSpace(q.Question)
		if id == "" || text == "" {
			continue
		}
		values := appServerRequestUserInputAnswerValues(answersRaw[text])
		if len(values) == 0 {
			continue
		}
		response.Answers[id] = appServerRequestUserInputAnswer{Answers: values}
	}
	return response
}

func appServerRequestUserInputAnswerValues(raw any) []string {
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{v}
	case []string:
		values := make([]string, 0, len(v))
		for _, s := range v {
			if strings.TrimSpace(s) != "" {
				values = append(values, s)
			}
		}
		return values
	case []any:
		values := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				values = append(values, s)
			}
		}
		return values
	case map[string]any:
		return appServerRequestUserInputAnswerValues(v["answers"])
	case appServerRequestUserInputAnswer:
		return appServerRequestUserInputAnswerValues(v.Answers)
	default:
		return nil
	}
}

func (s *appServerSession) rejectPendingApprovals(err error) {
	s.approvalsMu.Lock()
	defer s.approvalsMu.Unlock()
	for id, ch := range s.pendingApprovals {
		delete(s.pendingApprovals, id)
		select {
		case ch <- core.PermissionResult{Behavior: "deny"}:
		default:
		}
	}
}

func (s *appServerSession) Events() <-chan core.Event {
	return s.events
}

func (s *appServerSession) CurrentSessionID() string {
	v, _ := s.threadID.Load().(string)
	return v
}

func (s *appServerSession) GetWorkDir() string {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return s.workDir
}

func (s *appServerSession) GetModel() string {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return strings.TrimSpace(s.model)
}

func (s *appServerSession) GetReasoningEffort() string {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return strings.TrimSpace(s.effort)
}

func (s *appServerSession) GetUsage(ctx context.Context) (*core.UsageReport, error) {
	if err := s.refreshUsage(ctx); err != nil {
		if cached := s.cachedUsage(); cached != nil {
			return cached, nil
		}
		return nil, err
	}
	if cached := s.cachedUsage(); cached != nil {
		return cached, nil
	}
	return nil, fmt.Errorf("codex app-server usage unavailable")
}

func (s *appServerSession) GetContextUsage() *core.ContextUsage {
	return s.cachedContextUsage()
}

func (s *appServerSession) Alive() bool {
	return s.alive.Load()
}

var appServerCloseWait = 2 * time.Second

func (s *appServerSession) Close() error {
	if s.shared != nil {
		return s.closeShared()
	}
	s.alive.Store(false)
	s.cancel()

	var killErr error
	var pid int
	s.procMu.Lock()
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
	}
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
		if err := s.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			killErr = err
		}
	}
	s.procMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	var closeErr error
	select {
	case <-done:
	case <-time.After(appServerCloseWait):
		if killErr != nil {
			closeErr = fmt.Errorf("codex app-server (pid %d) did not exit within %s after kill error: %w", pid, appServerCloseWait, killErr)
		} else {
			closeErr = fmt.Errorf("codex app-server (pid %d) did not exit within %s", pid, appServerCloseWait)
		}
	}

	s.closeOnce.Do(func() {
		s.eventsMu.Lock()
		defer s.eventsMu.Unlock()
		s.eventsClosed = true
		close(s.events)
	})
	return closeErr
}

func (s *appServerSession) readLoop(r io.Reader) {
	defer s.wg.Done()
	if s.readDone != nil {
		defer close(s.readDone)
	}

	err := readJSONLines(r, func(data []byte) error {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		default:
		}

		var probe map[string]json.RawMessage
		if err := json.Unmarshal(data, &probe); err != nil {
			slog.Debug("codex app-server: invalid JSON", "error", err)
			return nil
		}

		_, hasID := probe["id"]
		_, hasMethod := probe["method"]

		switch {
		case hasID && !hasMethod:
			// Response to one of our requests.
			var resp rpcResponseEnvelope
			if err := json.Unmarshal(data, &resp); err != nil {
				slog.Debug("codex app-server: bad response envelope", "error", err)
				return nil
			}
			s.handleResponse(resp)

		case hasID && hasMethod:
			// Server-initiated request that requires a response (e.g. approval).
			s.handleServerRequest(probe)

		default:
			// Notification (no id).
			var notif rpcNotificationEnvelope
			if err := json.Unmarshal(data, &notif); err != nil {
				slog.Debug("codex app-server: bad notification envelope", "error", err)
				return nil
			}
			s.handleNotification(notif.Method, notif.Params)
		}
		return nil
	})

	if err == nil {
		err = io.EOF
	}
	s.finishTransport(fmt.Errorf("codex app-server connection closed: %w", err))
}

func (s *appServerSession) stderrLoop(r io.Reader) {
	defer s.wg.Done()
	reader := bufio.NewReaderSize(r, appServerStderrLineLimit)
	for {
		chunk, err := reader.ReadSlice('\n')
		line := strings.TrimSpace(string(chunk))
		if errors.Is(err, bufio.ErrBufferFull) {
			// Keep draining past an over-long line: once nobody reads the
			// pipe, Codex blocks on its next stderr write and the session hangs.
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = reader.ReadSlice('\n')
			}
			slog.Debug("codex app-server stderr (truncated)", "line", line)
		} else if line != "" {
			slog.Debug("codex app-server stderr", "line", line)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && s.ctx.Err() == nil {
				slog.Debug("codex app-server stderr read failed", "error", err)
			}
			return
		}
	}
}

func (s *appServerSession) waitLoop() {
	defer s.wg.Done()

	s.procMu.Lock()
	cmd := s.cmd
	s.procMu.Unlock()
	if cmd == nil {
		return
	}

	if s.readDone != nil {
		select {
		case <-s.readDone:
		case <-s.contextDone():
		}
	}
	err := cmd.Wait()
	if err == nil {
		err = io.EOF
	}
	s.finishTransport(fmt.Errorf("codex app-server exited: %w", err))
}

func (s *appServerSession) finishTransport(err error) { s.endTransport(err, true) }

// Retire the active turn once. Release RPC/approval waiters before event
// delivery, which may be blocked behind a slow consumer. A shared session
// stays alive: its thread is resumed on the restarted process.
func (s *appServerSession) endTransport(err error, markDead bool) {
	s.stateMu.Lock()
	if markDead {
		s.alive.Store(false)
	}
	active := s.currentTurn != ""
	if active {
		s.currentTurn = ""
		s.pendingMsgs = s.pendingMsgs[:0]
		s.turnRevision++
	}
	s.stateMu.Unlock()
	s.rejectPending(err)
	s.rejectPendingApprovals(err)
	if active {
		s.emitError(err)
	}
}

func (s *appServerSession) handleResponse(resp rpcResponseEnvelope) {
	id, ok := rpcIDToInt64(resp.ID)
	if !ok {
		return
	}

	s.pendingMu.Lock()
	ch := s.pending[id]
	delete(s.pending, id)
	s.pendingMu.Unlock()

	if ch == nil {
		return
	}

	select {
	case ch <- resp:
	default:
	}
}

// Preview snapshots are never appended to history. The completed item remains
// authoritative, including any corrections or interrupted response handling.
func (s *appServerSession) resetCardPreview() {
	s.previewItem = ""
	s.previewText.Reset()
	s.previewLast = time.Time{}
}

func (s *appServerSession) previewDelta(raw json.RawMessage) {
	var n struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		ItemID   string `json:"itemId"`
		Delta    string `json:"delta"`
	}
	if s.previewItem == "" || json.Unmarshal(raw, &n) != nil || n.ItemID != s.previewItem ||
		n.ThreadID == "" || n.ThreadID != s.CurrentSessionID() || n.Delta == "" {
		return
	}
	s.stateMu.Lock()
	active := s.currentTurn != "" && s.currentTurn == n.TurnID
	s.stateMu.Unlock()
	if !active {
		return
	}
	s.previewText.WriteString(n.Delta)
	// Bound snapshot work on the engine even when tokens arrive in bursts.
	// Leave queue space for canonical items if a platform write stalls.
	if time.Since(s.previewLast) < 100*time.Millisecond || len(s.events) >= cap(s.events)/2 {
		return
	}
	s.previewLast = time.Now()
	s.emit(core.Event{Type: core.EventCardPreview, Content: s.previewText.String()})
}

func (s *appServerSession) handleNotification(method string, paramsRaw json.RawMessage) {
	switch method {
	case "thread/goal/updated", "thread/goal/cleared":
		s.handleGoalNotification(method, paramsRaw)
	case "turn/started":
		var notif turnNotification
		if err := json.Unmarshal(paramsRaw, &notif); err == nil && s.acceptsThreadNotification(method, notif.ThreadID) {
			s.resetCardPreview()
			s.stateMu.Lock()
			s.currentTurn = notif.Turn.ID
			s.pendingMsgs = s.pendingMsgs[:0]
			s.stateMu.Unlock()
			s.storeContextUsage(nil)
		}

	case "item/agentMessage/delta":
		s.previewDelta(paramsRaw)

	case "item/started":
		var notif itemNotification
		if err := json.Unmarshal(paramsRaw, &notif); err == nil && s.acceptsTurnNotification(method, notif.ThreadID, notif.TurnID) {
			if notif.Item["type"] == "agentMessage" && s.cardPreviews {
				s.resetCardPreview()
				phase, _ := notif.Item["phase"].(string)
				answer := phase == "final_answer" || phase == "partial_answer" || phase == ""
				if answer && notif.Item["delivery"] != "async" && notif.Item["moderation"] == nil {
					s.previewItem, _ = notif.Item["id"].(string)
				}
			}
			s.handleItemStarted(notif.Item)
		}

	case "item/completed":
		var notif itemNotification
		if err := json.Unmarshal(paramsRaw, &notif); err == nil && s.acceptsTurnNotification(method, notif.ThreadID, notif.TurnID) {
			if notif.Item["id"] == s.previewItem {
				s.resetCardPreview()
			}
			s.handleItemCompleted(notif.Item)
		}

	case "turn/completed":
		var notif turnNotification
		if err := json.Unmarshal(paramsRaw, &notif); err == nil && s.acceptsTurnNotification(method, notif.ThreadID, notif.Turn.ID) {
			s.resetCardPreview()
			if strings.EqualFold(strings.TrimSpace(notif.Turn.Status), "failed") || notif.Turn.Error != nil {
				errMsg := ""
				if notif.Turn.Error != nil {
					errMsg = strings.TrimSpace(notif.Turn.Error.Message)
				}
				if errMsg == "" {
					errMsg = "turn failed (no details)"
				}
				// TurnError.codexErrorInfo is the app-server v2 typed error;
				// usageLimitExceeded is a unit variant, so it decodes as a string.
				if notif.Turn.Error != nil {
					var code string
					_ = json.Unmarshal(notif.Turn.Error.CodexErrorInfo, &code)
					if code == "usageLimitExceeded" {
						s.failTurn(quotaError{})
						break
					}
				}
				s.failTurn(fmt.Errorf("%s", errMsg))
			} else {
				s.completeTurn()
			}
		}

	case "thread/status/changed":
		// Thread status has neither a turn ID nor a terminal outcome. An idle
		// notification may precede the final items or a failed turn/completed,
		// and a delayed idle may belong to the previous turn. Only the matching
		// turn/completed notification can finish the active turn.
		return

	case "account/rateLimits/updated":
		var notif appServerRateLimitsResponse
		if err := json.Unmarshal(paramsRaw, &notif); err == nil {
			s.storeUsage(mapAppServerRateLimits(notif))
		}

	case "thread/tokenUsage/updated":
		var notif appServerThreadTokenUsageNotification
		if err := json.Unmarshal(paramsRaw, &notif); err == nil && s.acceptsTurnNotification(method, notif.ThreadID, notif.TurnID) {
			s.storeContextUsage(mapAppServerTokenUsage(notif))
		}

	case "error":
		var notif errorNotification
		if err := json.Unmarshal(paramsRaw, &notif); err == nil && strings.TrimSpace(notif.Message) != "" {
			err := fmt.Errorf("%s", notif.Message)
			if !s.failTurn(err) {
				s.emitError(err) // retain connection errors outside an active turn
			}
		}
	}
}

func (s *appServerSession) acceptsThreadNotification(method, threadID string) bool {
	currentThreadID := s.CurrentSessionID()
	if threadID == "" || currentThreadID == "" || threadID == currentThreadID {
		return true
	}
	slog.Debug("codex app-server: ignoring notification for another thread",
		"method", method, "thread_id", threadID, "current_thread_id", currentThreadID)
	return false
}

func (s *appServerSession) acceptsTurnNotification(method, threadID, turnID string) bool {
	if !s.acceptsThreadNotification(method, threadID) {
		return false
	}
	if turnID == "" {
		return true
	}

	s.stateMu.Lock()
	currentTurn := s.currentTurn
	s.stateMu.Unlock()
	if currentTurn == "" || turnID == currentTurn {
		return true
	}
	slog.Debug("codex app-server: ignoring notification for another turn",
		"method", method, "turn_id", turnID, "current_turn_id", currentTurn)
	return false
}

func (s *appServerSession) handleItemStarted(item map[string]any) {
	itemType, _ := item["type"].(string)
	if itemType == "" {
		return
	}

	switch itemType {
	case "agentMessage", "reasoning", "userMessage", "plan", "hookPrompt", "contextCompaction":
		return
	}

	s.flushPendingAsThinking()

	switch itemType {
	case "commandExecution":
		command, _ := item["command"].(string)
		s.emit(core.Event{Type: core.EventToolUse, ToolName: "Bash", ToolInput: command})

	case "mcpToolCall":
		server, _ := item["server"].(string)
		tool, _ := item["tool"].(string)
		name := strings.Trim(strings.Join([]string{server, tool}, ":"), ":")
		s.emit(core.Event{Type: core.EventToolUse, ToolName: "MCP", ToolInput: name + "\n" + appServerJSON(item["arguments"])})

	case "webSearch":
		query, _ := item["query"].(string)
		s.emit(core.Event{Type: core.EventToolUse, ToolName: "WebSearch", ToolInput: query})

	case "dynamicToolCall":
		tool, _ := item["tool"].(string)
		s.emit(core.Event{Type: core.EventToolUse, ToolName: tool, ToolInput: appServerJSON(item["arguments"])})

	case "fileChange":
		s.emit(core.Event{Type: core.EventToolUse, ToolName: "Patch", ToolInput: appServerJSON(item["changes"])})
	}
}

func (s *appServerSession) handleItemCompleted(item map[string]any) {
	itemType, _ := item["type"].(string)
	if itemType == "" {
		return
	}

	switch itemType {
	case "reasoning":
		text := appServerReasoningText(item)
		if text != "" {
			s.emit(core.Event{Type: core.EventThinking, Content: text})
		}

	case "agentMessage":
		if s.handleAsyncUserInput(item) {
			return
		}
		text, _ := item["text"].(string)
		if strings.TrimSpace(text) != "" {
			s.stateMu.Lock()
			s.pendingMsgs = append(s.pendingMsgs, text)
			s.stateMu.Unlock()
		}

	case "commandExecution":
		command, _ := item["command"].(string)
		status, _ := item["status"].(string)
		output, _ := item["aggregatedOutput"].(string)
		exitCode, hasExitCode := toInt(item["exitCode"])
		var exitCodePtr *int
		if hasExitCode {
			exitCodePtr = &exitCode
		}
		success := appServerToolSuccess(status, exitCodePtr)
		s.emit(core.Event{
			Type:         core.EventToolResult,
			ToolName:     "Bash",
			ToolInput:    command,
			ToolResult:   truncate(strings.TrimSpace(output), 500),
			ToolStatus:   strings.TrimSpace(status),
			ToolExitCode: exitCodePtr,
			ToolSuccess:  &success,
		})

	case "mcpToolCall":
		tool, _ := item["tool"].(string)
		status, _ := item["status"].(string)
		result := appServerJSON(item["result"])
		if errText := appServerJSON(item["error"]); strings.TrimSpace(errText) != "" && result == "" {
			result = errText
		}
		success := appServerToolSuccess(status, nil)
		s.emit(core.Event{
			Type:        core.EventToolResult,
			ToolName:    tool,
			ToolResult:  truncate(strings.TrimSpace(result), 500),
			ToolStatus:  strings.TrimSpace(status),
			ToolSuccess: &success,
		})

	case "webSearch":
		query, _ := item["query"].(string)
		s.emit(core.Event{
			Type:       core.EventToolResult,
			ToolName:   "WebSearch",
			ToolResult: truncate(strings.TrimSpace(query), 500),
		})

	case "dynamicToolCall":
		tool, _ := item["tool"].(string)
		status, _ := item["status"].(string)
		result := appServerDynamicToolText(item["contentItems"])
		success := appServerToolSuccess(status, nil)
		s.emit(core.Event{
			Type:        core.EventToolResult,
			ToolName:    tool,
			ToolResult:  truncate(strings.TrimSpace(result), 500),
			ToolStatus:  strings.TrimSpace(status),
			ToolSuccess: &success,
		})
	}
}

func appServerReasoningText(item map[string]any) string {
	var parts []string
	if summary, ok := item["summary"].([]any); ok {
		for _, entry := range summary {
			if text, ok := entry.(string); ok && strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
	}
	if len(parts) == 0 {
		if content, ok := item["content"].([]any); ok {
			for _, entry := range content {
				if text, ok := entry.(string); ok && strings.TrimSpace(text) != "" {
					parts = append(parts, text)
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

func appServerDynamicToolText(raw any) string {
	items, ok := raw.([]any)
	if !ok {
		return appServerJSON(raw)
	}
	var parts []string
	for _, entry := range items {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if text, _ := m["text"].(string); strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return appServerJSON(raw)
	}
	return strings.Join(parts, "\n")
}

func appServerToolSuccess(status string, exitCode *int) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	if exitCode != nil {
		return *exitCode == 0
	}
	return s == "completed" || s == "success" || s == "succeeded" || s == "ok"
}

func mapAppServerRateLimits(payload appServerRateLimitsResponse) *core.UsageReport {
	report := &core.UsageReport{Provider: "codex"}

	var snapshots []appServerRateLimitSnapshot
	if len(payload.RateLimitsByLimitID) > 0 {
		keys := make([]string, 0, len(payload.RateLimitsByLimitID))
		for key := range payload.RateLimitsByLimitID {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			snapshots = append(snapshots, payload.RateLimitsByLimitID[key])
		}
	} else if payload.RateLimits.LimitID != "" || payload.RateLimits.Primary != nil || payload.RateLimits.Secondary != nil || payload.RateLimits.Credits != nil {
		snapshots = append(snapshots, payload.RateLimits)
	}

	for _, snapshot := range snapshots {
		if report.Plan == "" && strings.TrimSpace(snapshot.PlanType) != "" {
			report.Plan = strings.TrimSpace(snapshot.PlanType)
		}
		if report.Credits == nil && snapshot.Credits != nil {
			report.Credits = &core.UsageCredits{
				HasCredits: snapshot.Credits.HasCredits,
				Unlimited:  snapshot.Credits.Unlimited,
			}
			if snapshot.Credits.Balance != nil {
				report.Credits.Balance = strings.TrimSpace(*snapshot.Credits.Balance)
			}
		}

		windows := appServerUsageWindows(snapshot)
		if len(windows) == 0 {
			continue
		}
		limitReached := false
		for _, window := range windows {
			if window.UsedPercent >= 100 {
				limitReached = true
				break
			}
		}

		report.Buckets = append(report.Buckets, core.UsageBucket{
			Name:         appServerBucketName(snapshot),
			Allowed:      !limitReached,
			LimitReached: limitReached,
			Windows:      windows,
		})
	}

	return report
}

func appServerBucketName(snapshot appServerRateLimitSnapshot) string {
	if name := strings.TrimSpace(snapshot.LimitName); name != "" {
		return name
	}
	if id := strings.TrimSpace(snapshot.LimitID); id != "" {
		return id
	}
	return "Rate limit"
}

func appServerUsageWindows(snapshot appServerRateLimitSnapshot) []core.UsageWindow {
	var windows []core.UsageWindow
	if snapshot.Primary != nil {
		windows = append(windows, appServerUsageWindow("Primary", snapshot.Primary))
	}
	if snapshot.Secondary != nil {
		windows = append(windows, appServerUsageWindow("Secondary", snapshot.Secondary))
	}
	return windows
}

func appServerUsageWindow(name string, window *appServerRateLimitWindow) core.UsageWindow {
	resetAfter := 0
	if window != nil && window.ResetsAt > 0 {
		resetAfter = int(time.Until(time.Unix(window.ResetsAt, 0)).Seconds())
		if resetAfter < 0 {
			resetAfter = 0
		}
	}
	return core.UsageWindow{
		Name:              name,
		UsedPercent:       window.UsedPercent,
		WindowSeconds:     window.WindowDurationMins * 60,
		ResetAfterSeconds: resetAfter,
		ResetAtUnix:       window.ResetsAt,
	}
}

func cloneUsageReport(report *core.UsageReport) *core.UsageReport {
	if report == nil {
		return nil
	}
	cloned := *report
	if len(report.Buckets) > 0 {
		cloned.Buckets = make([]core.UsageBucket, len(report.Buckets))
		for i, bucket := range report.Buckets {
			cloned.Buckets[i] = bucket
			if len(bucket.Windows) > 0 {
				cloned.Buckets[i].Windows = append([]core.UsageWindow(nil), bucket.Windows...)
			}
		}
	}
	if report.Credits != nil {
		credits := *report.Credits
		cloned.Credits = &credits
	}
	return &cloned
}

func normalizeRuntimeReasoningEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "med":
		return "medium"
	case "x-high", "very-high":
		return "xhigh"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func stringValue(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

func appServerJSON(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	if s == "null" || s == "{}" || s == "[]" || s == `""` {
		return ""
	}
	return s
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func rpcIDToInt64(v any) (int64, bool) {
	switch id := v.(type) {
	case float64:
		return int64(id), true
	case int64:
		return id, true
	case int:
		return int64(id), true
	case json.Number:
		i, err := id.Int64()
		return i, err == nil
	}
	return 0, false
}

func (s *appServerSession) completeTurn() {
	s.stateMu.Lock()
	if s.currentTurn == "" {
		s.stateMu.Unlock()
		return
	}
	s.currentTurn = ""
	s.turnRevision++
	s.stateMu.Unlock()
	s.flushPendingAsText()
	s.emit(core.Event{Type: core.EventResult, SessionID: s.CurrentSessionID(), Done: true})
}

func (s *appServerSession) failTurn(err error) bool {
	s.stateMu.Lock()
	if s.currentTurn == "" {
		s.stateMu.Unlock()
		return false
	}
	s.currentTurn = ""
	s.turnRevision++
	s.pendingMsgs = s.pendingMsgs[:0]
	s.stateMu.Unlock()
	s.emitError(err)
	return true
}

func (s *appServerSession) flushPendingAsThinking() {
	s.stateMu.Lock()
	msgs := append([]string(nil), s.pendingMsgs...)
	s.pendingMsgs = s.pendingMsgs[:0]
	s.stateMu.Unlock()

	for _, text := range msgs {
		if strings.TrimSpace(text) != "" {
			s.emit(core.Event{Type: core.EventThinking, Content: text})
		}
	}
}

func (s *appServerSession) flushPendingAsText() {
	s.stateMu.Lock()
	msgs := append([]string(nil), s.pendingMsgs...)
	s.pendingMsgs = s.pendingMsgs[:0]
	s.stateMu.Unlock()

	for _, text := range msgs {
		if strings.TrimSpace(text) != "" {
			s.emit(core.Event{Type: core.EventText, Content: text})
		}
	}
}

func (s *appServerSession) emit(event core.Event) {
	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	if s.eventsClosed {
		return
	}
	select {
	case <-s.contextDone():
		return
	default:
	}
	select {
	case s.events <- event:
		return
	default:
	}
	if event.Type == core.EventResult || event.Type == core.EventError || event.Done {
		// Preserve FIFO and terminal delivery. Close cancels this wait before
		// taking eventsMu to close the channel.
		select {
		case s.events <- event:
		case <-s.contextDone():
		}
		return
	}
	slog.Warn("codex appserver: event channel full, dropping event", "type", event.Type)
}

// A structured, terminal quota refusal; raw provider messages are not retained.
type quotaError struct{}

func (quotaError) Error() string { return "quota exhausted" }

func (s *appServerSession) emitError(err error) {
	if err == nil {
		return
	}
	event := core.Event{Type: core.EventError, Error: err}
	var quota quotaError
	if errors.As(err, &quota) {
		event.Metadata = map[string]any{"quota_exhausted": true}
	}
	s.emit(event)
}

func (s *appServerSession) rejectPending(err error) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for id, ch := range s.pending {
		delete(s.pending, id)
		select {
		case ch <- rpcResponseEnvelope{ID: id, Error: &rpcError{Message: err.Error()}}:
		default:
		}
	}
}

func (s *appServerSession) request(method string, params any, out any) error {
	return s.requestWithTimeout(method, params, out, appServerRequestTimeout)
}

func (s *appServerSession) requestWithTimeout(method string, params any, out any, timeout time.Duration) error {
	return s.requestWithTimeoutGate(method, params, out, timeout, true)
}

// requestWithTimeoutGate sends a request; with gate a shared session first
// waits out a recovery of its process (recovery itself must not).
func (s *appServerSession) requestWithTimeoutGate(method string, params any, out any, timeout time.Duration, gate bool) error {
	if s.shared != nil && gate {
		if err := s.waitSharedReady(timeout); err != nil {
			return err
		}
	}
	var id int64
	if s.shared != nil {
		id = s.shared.registerRequest(s, method)
	} else {
		id = s.nextID.Add(1)
	}
	ch := make(chan rpcResponseEnvelope, 1)

	s.pendingMu.Lock()
	if s.pending == nil {
		s.pending = make(map[int64]chan rpcResponseEnvelope)
	}
	s.pending[id] = ch
	s.pendingMu.Unlock()

	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}

	deadline := time.Now().Add(timeout)
	if err := s.writeJSONWithTimeout(method, payload, timeout); err != nil {
		s.forgetRequest(id)
		return err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		s.forgetRequest(id)
		return fmt.Errorf("%s timed out", method)
	}

	timer := time.NewTimer(remaining)
	defer timer.Stop()
	ctxDone := s.contextDone()
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode %s response: %w", method, err)
			}
		}
		return nil
	case <-ctxDone:
		s.forgetRequest(id)
		return s.contextErr()
	case <-timer.C:
		s.forgetRequest(id)
		return fmt.Errorf("%s timed out", method)
	}
}

func (s *appServerSession) forgetRequest(id int64) {
	s.pendingMu.Lock()
	delete(s.pending, id)
	s.pendingMu.Unlock()
	if s.shared != nil {
		s.shared.forgetRequest(id)
	}
}

func (s *appServerSession) writeJSONWithTimeout(method string, v any, timeout time.Duration) error {
	return s.writeWithTimeout(method, timeout, func() error {
		return s.writeJSON(v)
	})
}

func (s *appServerSession) writeServerResponseWithTimeout(procGen uint64, method string, v any, timeout time.Duration) error {
	return s.writeWithTimeout(method, timeout, func() error {
		return s.writeServerResponse(procGen, v)
	})
}

func (s *appServerSession) writeWithTimeout(method string, timeout time.Duration, sendFn func() error) error {
	done := make(chan error, 1)
	go func() {
		done <- sendFn()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	ctxDone := s.contextDone()
	select {
	case err := <-done:
		return err
	case <-ctxDone:
		return s.contextErr()
	case <-timer.C:
		err := fmt.Errorf("%s write timed out", method)
		slog.Warn("codex app-server write timed out, closing session", "method", method, "timeout", timeout)
		s.abortTransport()
		return err
	}
}

func (s *appServerSession) contextDone() <-chan struct{} {
	if s.ctx == nil {
		return nil
	}
	return s.ctx.Done()
}

func (s *appServerSession) contextErr() error {
	if s.ctx == nil {
		return context.Canceled
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

func (s *appServerSession) abortTransport() {
	if s.shared != nil {
		// A stuck shared stdin stalls every thread: restart the process
		// and let recovery resume them all.
		s.shared.abort()
		return
	}
	s.alive.Store(false)
	if s.cancel != nil {
		s.cancel()
	}

	s.procMu.Lock()
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	s.procMu.Unlock()
}

func (s *appServerSession) notify(method string, params any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	return s.writeJSON(payload)
}

func (s *appServerSession) writeServerResponse(procGen uint64, v any) error {
	if s.shared != nil {
		return s.shared.writeServerResponse(s, procGen, v)
	}
	return s.writeJSON(v)
}

func (s *appServerSession) writeJSON(v any) error {
	if s.shared != nil {
		return s.shared.write(s, v)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("codex app-server encode: %w", err)
	}

	s.procMu.Lock()
	stdin := s.stdin
	s.procMu.Unlock()
	if stdin == nil {
		return fmt.Errorf("codex app-server connection is closed")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := stdin.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("codex app-server write: %w", err)
	}
	return nil
}
