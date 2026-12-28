// Package dsh bridges cc-connect to a running DeepSeek Harness web server.
// Authenticated releases use the Remote API and multiplexed Remote streams;
// older deployments retain their legacy typed RPC and event-stream transport.
// Sessions use the project's work_dir and resume the native conversation.
package dsh

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("dsh", New)
}

// Agent drives a remote dsh web server instance.
type Agent struct {
	mu             sync.RWMutex
	baseURL        string // dsh web server, e.g. "http://127.0.0.1:3080"
	workDir        string // project directory used as the session cwd
	agentPreset    string // optional dsh agent preset for new sessions
	model          string // optional "provider/model" override applied at session start
	timeout        time.Duration
	sessionEnv     []string
	platformPrompt string

	// Defaults for new sessions. Live permission changes belong to the
	// requesting dshSession, never to an agent-global last session.
	mode        string
	effort      string
	effortCache []string // efforts of the current model, refreshed per StartSession
	client      *rpcClient

	managed         managedConfig
	ctrlMu          sync.Mutex
	ctrlServer      *managedServer
	ctrlClient      *rpcClient
	ctrlIdleTimer   *time.Timer
	ctrlGen         uint64
	activeServersMu sync.Mutex
	activeServers   map[*managedServer]struct{}
	stopped         bool
	stopCtx         context.Context
	stopCancel      context.CancelFunc
}

// normalizeMode maps cc-connect permission modes onto dsh permission presets.
//
//	"default" → dsh preset "workspace-write" (sandbox workspace-write, approval ask)
//	"yolo"    → dsh preset "danger-full-access" (sandbox danger-full-access, approval never)
//	"plan"    → dsh preset "read-only" (when the deployment defines it)
//
// Unknown values fall back to "default".
func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yolo", "auto", "force", "bypasspermissions", "bypass":
		return "yolo"
	case "plan", "read-only", "readonly":
		return "plan"
	default:
		return "default"
	}
}

// modePreset maps a normalized mode to the dsh /permission preset name.
func modePreset(mode string) string {
	switch mode {
	case "yolo":
		return "danger-full-access"
	case "plan":
		return "read-only"
	default:
		return "workspace-write"
	}
}

// New creates the dsh agent.
//
// Options:
//
//	base_url              dsh web server URL (default "http://127.0.0.1:3080")
//	token                 Remote API launch token (or DSH_TOKEN / launch URL query)
//	managed               auto-manage one isolated `dsh web` process per session (bool)
//	cmd                   dsh executable name or path in managed mode (default "dsh")
//	patch                 optional --patch config file path passed to managed `dsh web`
//	dsh_home              optional DSH_HOME override for managed processes and skills
//	env                    optional extra environment table for managed processes
//	shell_env_passthrough  optional list of env names preserved for managed bash calls via BASH_ENV
//	startup_timeout_secs   startup timeout in seconds for managed processes (default 60)
//	work_dir              project directory used as session cwd (default ".")
//	agent_preset          optional dsh agent preset name for new sessions
//	model                 optional "provider/model" override applied at session start
//	timeout_mins          optional per-turn timeout in minutes (0 = unlimited)
//
// In external mode the server is NOT required to be reachable at construction
// time — startup stays non-blocking.
func New(opts map[string]any) (core.Agent, error) {
	managed, err := parseManagedConfig(opts)
	if err != nil {
		return nil, err
	}

	var baseURL, token string
	if !managed.enabled {
		baseURL, token, err = connectionOptions(opts)
		if err != nil {
			return nil, err
		}
	}

	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	// dsh session headers require an absolute cwd — resolve before use.
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	} else {
		slog.Warn("dsh: cannot absolutize work_dir", "work_dir", workDir, "error", err)
	}

	agentPreset, _ := opts["agent_preset"].(string)
	model, _ := opts["model"].(string)
	effort, _ := opts["reasoning_effort"].(string)
	mode := optsString(opts, "mode")
	if mode != "" {
		mode = normalizeMode(mode)
	}

	var timeout time.Duration
	switch v := opts["timeout_mins"].(type) {
	case int64:
		timeout = time.Duration(v) * time.Minute
	case int:
		timeout = time.Duration(v) * time.Minute
	case float64:
		timeout = time.Duration(v * float64(time.Minute))
	}

	stopCtx, stopCancel := context.WithCancel(context.Background())

	var client *rpcClient
	if managed.enabled {
		slog.Info("dsh: agent created", "managed", true, "cmd", managed.cmd,
			"patch", managed.patch, "dsh_home", managed.dshHome,
			"work_dir", workDir, "agent_preset", agentPreset, "model", model,
			"effort", effort, "timeout", timeout)
	} else {
		slog.Info("dsh: agent created", "base_url", baseURL, "work_dir", workDir,
			"agent_preset", agentPreset, "model", model, "effort", effort, "timeout", timeout)

		// Soft reachability probe: warn early about a missing server without
		// blocking project startup (the server may still be booting).
		client = newRPCClient(baseURL)
		client.token = token
		probeCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if err := client.call(probeCtx, "session.list", map[string]any{}, nil); err != nil {
			slog.Warn("dsh: web server is not ready",
				"base_url", baseURL, "detail", probeFailureDetail(err))
		} else {
			slog.Info("dsh: web server reachable", "base_url", baseURL)
		}
	}

	return &Agent{
		baseURL:       baseURL,
		workDir:       workDir,
		agentPreset:   agentPreset,
		model:         model,
		effort:        effort,
		mode:          mode,
		timeout:       timeout,
		client:        client,
		managed:       managed,
		activeServers: map[*managedServer]struct{}{},
		stopCtx:       stopCtx,
		stopCancel:    stopCancel,
	}, nil
}

func optsString(opts map[string]any, key string) string {
	if v, ok := opts[key].(string); ok {
		return v
	}
	return ""
}

func (a *Agent) Name() string { return "dsh" }

func (a *Agent) newStartContext(ctx context.Context) (context.Context, context.CancelFunc) {
	startCtx, cancel := context.WithCancel(ctx)
	if a.stopCtx == nil {
		return startCtx, cancel
	}
	stopWatch := context.AfterFunc(a.stopCtx, cancel)
	return startCtx, func() {
		stopWatch()
		cancel()
	}
}

func (a *Agent) isStopped() bool {
	a.activeServersMu.Lock()
	defer a.activeServersMu.Unlock()
	return a.stopped
}

func (a *Agent) registerServer(srv *managedServer) bool {
	a.activeServersMu.Lock()
	defer a.activeServersMu.Unlock()
	if a.stopped {
		return false
	}
	if a.activeServers == nil {
		a.activeServers = map[*managedServer]struct{}{}
	}
	a.activeServers[srv] = struct{}{}
	return true
}

func (a *Agent) unregisterServer(srv *managedServer) {
	if srv == nil {
		return
	}
	a.activeServersMu.Lock()
	delete(a.activeServers, srv)
	a.activeServersMu.Unlock()
}

func (a *Agent) firstLiveServer() *managedServer {
	a.activeServersMu.Lock()
	defer a.activeServersMu.Unlock()
	for srv := range a.activeServers {
		if srv != nil && !srv.exited() {
			return srv
		}
	}
	return nil
}

func (a *Agent) resetCtrlIdleLocked() {
	if a.ctrlIdleTimer != nil {
		a.ctrlIdleTimer.Stop()
	}
	a.ctrlGen++
	gen := a.ctrlGen
	a.ctrlIdleTimer = time.AfterFunc(managedControlIdleTimeout, func() {
		a.stopIdleCtrl(gen)
	})
}

func (a *Agent) stopIdleCtrl(gen uint64) {
	a.ctrlMu.Lock()
	if a.ctrlGen != gen {
		a.ctrlMu.Unlock()
		return
	}
	srv := a.ctrlServer
	client := a.ctrlClient
	a.ctrlServer = nil
	a.ctrlClient = nil
	a.ctrlIdleTimer = nil
	a.ctrlMu.Unlock()

	if client != nil {
		client.closeRemote()
	}
	if srv != nil {
		_ = srv.stop()
	}
}

func (a *Agent) stopCtrlNow() error {
	a.ctrlMu.Lock()
	a.ctrlGen++
	if a.ctrlIdleTimer != nil {
		a.ctrlIdleTimer.Stop()
		a.ctrlIdleTimer = nil
	}
	srv := a.ctrlServer
	client := a.ctrlClient
	a.ctrlServer = nil
	a.ctrlClient = nil
	a.ctrlMu.Unlock()

	if client != nil {
		client.closeRemote()
	}
	if srv != nil {
		return srv.stop()
	}
	return nil
}

func (a *Agent) catalogClient(ctx context.Context) (*rpcClient, error) {
	if !a.managed.enabled {
		return a.client, nil
	}
	if a.isStopped() {
		return nil, fmt.Errorf("dsh: agent is stopped")
	}
	if srv := a.firstLiveServer(); srv != nil {
		return srv.catalogClient(), nil
	}

	a.mu.RLock()
	cfg := a.managed
	workDir := a.workDir
	a.mu.RUnlock()

	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if a.isStopped() {
		return nil, fmt.Errorf("dsh: agent is stopped")
	}
	if a.ctrlServer != nil && !a.ctrlServer.exited() && a.ctrlClient != nil {
		a.resetCtrlIdleLocked()
		return a.ctrlClient, nil
	}
	if a.ctrlClient != nil {
		a.ctrlClient.closeRemote()
		a.ctrlClient = nil
	}
	if a.ctrlServer != nil {
		_ = a.ctrlServer.stop()
		a.ctrlServer = nil
	}

	startCtx, cancel := a.newStartContext(ctx)
	defer cancel()
	srv, err := startManagedServer(startCtx, cfg, workDir, nil)
	if err != nil {
		return nil, err
	}
	if a.isStopped() {
		_ = srv.stop()
		return nil, fmt.Errorf("dsh: agent is stopped")
	}
	a.ctrlServer = srv
	a.ctrlClient = srv.readonlyClient()
	a.resetCtrlIdleLocked()
	return a.ctrlClient, nil
}

// StartSession creates or resumes a dsh session for this project and
// attaches the aggregated event stream.
func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	a.mu.RLock()
	workDir, preset, model, timeout := a.workDir, a.agentPreset, a.model, a.timeout
	effort, mode := a.effort, a.mode
	platformPrompt := a.platformPrompt
	env := append([]string(nil), a.sessionEnv...)
	managedCfg := a.managed
	sharedClient := a.client
	a.mu.RUnlock()

	var srv *managedServer
	var client *rpcClient
	if managedCfg.enabled {
		if a.isStopped() {
			return nil, fmt.Errorf("dsh: agent is stopped")
		}
		startCtx, cancel := a.newStartContext(ctx)
		defer cancel()
		var err error
		srv, err = startManagedServer(startCtx, managedCfg, workDir, env)
		if err != nil {
			return nil, err
		}
		if !a.registerServer(srv) {
			_ = srv.stop()
			return nil, fmt.Errorf("dsh: agent is stopped")
		}
		client = srv.sessionClient()
	} else {
		client = sharedClient.sessionClient()
	}

	s, err := newDshSession(ctx, client, workDir, sessionID, preset, model, effort, timeout, env)
	if err != nil {
		if client.sessionOwned {
			client.closeRemote()
		}
		if srv != nil {
			_ = srv.stop()
			a.unregisterServer(srv)
		}
		return nil, err
	}

	s.server = srv
	s.onServerStop = a.unregisterServer

	s.envBlock = core.AgentSystemPrompt() + "\n" + platformPrompt + "\n" + s.envBlock
	if mode != "" {
		if err := s.setMode(mode); err != nil {
			_ = s.Close()
			return nil, err
		}
	}

	// Refresh outside the lock: the server may be slow or disconnected.
	efforts := fetchEffortOptions(ctx, client, s.CurrentSessionID())
	a.mu.Lock()
	if efforts != nil {
		a.effortCache = efforts
	}
	a.mu.Unlock()
	return s, nil
}

// ListSessions returns the dsh sessions persisted for this project's cwd.
func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	a.mu.RLock()
	workDir := a.workDir
	a.mu.RUnlock()

	client, err := a.catalogClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("dsh: list sessions: %w", err)
	}

	absDir, err := filepath.Abs(workDir)
	if err != nil {
		absDir = workDir
	}
	absDir = filepath.Clean(absDir)

	var out struct {
		Items []sessionSummary `json:"items"`
	}
	if err := client.call(ctx, "session.list", map[string]any{}, &out); err != nil {
		return nil, fmt.Errorf("dsh: list sessions: %w", err)
	}

	var sessions []core.AgentSessionInfo
	for _, s := range out.Items {
		if filepath.Clean(s.Cwd) != absDir {
			continue
		}
		info := core.AgentSessionInfo{
			ID:         s.SessionID,
			ModifiedAt: time.UnixMilli(int64(s.UpdatedAt)),
		}
		if s.Projections != nil && s.Projections.Values.Title != nil {
			info.Summary = truncate(*s.Projections.Values.Title, 60)
		}
		sessions = append(sessions, info)
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModifiedAt.After(sessions[j].ModifiedAt)
	})
	return sessions, nil
}

// Stop closes this agent's catalog connection and stops any managed server processes.
func (a *Agent) Stop() error {
	if a.stopCancel != nil {
		a.stopCancel()
	}

	a.activeServersMu.Lock()
	a.stopped = true
	var servers []*managedServer
	for srv := range a.activeServers {
		servers = append(servers, srv)
	}
	a.activeServers = nil
	a.activeServersMu.Unlock()

	if a.client != nil {
		a.client.closeRemote()
	}
	firstErr := a.stopCtrlNow()
	for _, srv := range servers {
		if err := srv.stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ── WorkDirSwitcher ─────────────────────────────────────────────

func (a *Agent) SetWorkDir(dir string) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	a.mu.Lock()
	changed := a.workDir != dir
	a.workDir = dir
	managed := a.managed.enabled
	a.mu.Unlock()
	if changed && managed {
		_ = a.stopCtrlNow()
	}
	slog.Info("dsh: work_dir changed", "work_dir", dir)
}

func (a *Agent) GetWorkDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.workDir
}

// ── SessionIDValidator ──────────────────────────────────────────

// ValidateSessionID verifies the stored id belongs to a dsh session whose
// cwd is this project (issue #599 cross-project leakage guard).
func (a *Agent) ValidateSessionID(ctx context.Context, sessionID, _ string) bool {
	if sessionID == "" {
		return false
	}
	a.mu.RLock()
	workDir := a.workDir
	a.mu.RUnlock()

	client, err := a.catalogClient(ctx)
	if err != nil {
		slog.Warn("dsh: validate session id: connect failed", "error", err)
		return false
	}

	absDir, err := filepath.Abs(workDir)
	if err != nil {
		absDir = workDir
	}
	absDir = filepath.Clean(absDir)

	var out struct {
		Items []sessionSummary `json:"items"`
	}
	if err := client.call(ctx, "session.list", map[string]any{}, &out); err != nil {
		slog.Warn("dsh: validate session id: list failed", "error", err)
		return false
	}
	for _, s := range out.Items {
		if s.SessionID == sessionID && filepath.Clean(s.Cwd) == absDir {
			return true
		}
	}
	return false
}

// ── SessionEnvInjector ──────────────────────────────────────────

// SetSessionEnv stores the per-session cc-connect environment (CC_PROJECT,
// CC_SESSION_KEY, CC_DATA_DIR). Since dsh sessions run in a remote server
// process, the values are injected into the first prompt of each fresh
// session instead of the process environment.
func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = append([]string(nil), env...)
}

// ── MemoryFileProvider ──────────────────────────────────────────

// ProjectMemoryFile returns AGENTS.md: dsh natively loads AGENTS.md (and
// CLAUDE.md) from the session cwd, so cc-connect's instruction block
// (relay/cron guidance) lands where the harness already reads it.
func (a *Agent) ProjectMemoryFile() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	absDir, err := filepath.Abs(a.workDir)
	if err != nil {
		absDir = a.workDir
	}
	return filepath.Join(absDir, "AGENTS.md")
}

func (a *Agent) GlobalMemoryFile() string { return "" }

// ── ModelSwitcher ───────────────────────────────────────────────

// SetModel stores a "provider/model" (or bare model) override applied to the
// next session via session.selectModel.
func (a *Agent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
	slog.Info("dsh: model changed", "model", model)
}

func (a *Agent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

// AvailableModels queries the catalog of the most recently started session.
// Remote servers expose their full catalog before the first session. Legacy
// servers need an existing project session to query their catalog.
func (a *Agent) AvailableModels(ctx context.Context) []core.ModelOption {
	client, err := a.catalogClient(ctx)
	if err != nil {
		slog.Warn("dsh: model discovery connect failed", "error", err)
		return nil
	}

	if a.managed.enabled || (client != nil && client.token != "") {
		var models sessionModels
		if err := client.call(ctx, "session.models", map[string]any{}, &models); err != nil {
			slog.Warn("dsh: model discovery failed", "error", err)
			return nil
		}
		return modelOptions(models)
	}
	// Find any session of this project to read the catalog from.
	var out struct {
		Items []sessionSummary `json:"items"`
	}
	if err := client.call(ctx, "session.list", map[string]any{}, &out); err != nil {
		return nil
	}
	absDir := a.absWorkDir()
	var sessionID string
	for _, s := range out.Items {
		if filepath.Clean(s.Cwd) == absDir && s.SessionID != "" {
			sessionID = s.SessionID
			break
		}
	}
	if sessionID == "" {
		return nil
	}

	var models sessionModels
	if err := client.call(ctx, "session.models", map[string]any{"sessionId": sessionID}, &models); err != nil {
		slog.Debug("dsh: fetch models failed", "error", err)
		return nil
	}
	return modelOptions(models)
}

func modelOptions(models sessionModels) []core.ModelOption {
	var opts []core.ModelOption
	for _, g := range models.Groups {
		for _, m := range g.Models {
			desc := m.Name
			if m.Description != "" {
				desc = m.Description
			}
			opts = append(opts, core.ModelOption{
				Name:  g.ID + "/" + m.ID,
				Desc:  desc,
				Alias: m.ID,
			})
		}
	}
	return opts
}

func (a *Agent) absWorkDir() string {
	a.mu.RLock()
	workDir := a.workDir
	a.mu.RUnlock()
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return filepath.Clean(workDir)
	}
	return filepath.Clean(abs)
}

// ── ModeSwitcher ────────────────────────────────────────────────

// SetMode stores the default for future sessions. The engine applies live
// changes through the requesting session's LiveModeSwitcher.
func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizeMode(mode)
}

func (a *Agent) GetMode() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.mode
}

func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "default", Name: "Default", NameZh: "默认",
			Desc:   "Follow the dsh session's workspace-write preset (per-tool approval)",
			DescZh: "使用 dsh 的 workspace-write 预设（工具级审批）"},
		{Key: "yolo", Name: "YOLO", NameZh: "全自动",
			Desc:   "Switch the dsh session to danger-full-access (no approval prompts)",
			DescZh: "切换 dsh 会话到 danger-full-access（不再弹出审批）"},
		{Key: "plan", Name: "Plan", NameZh: "规划模式",
			Desc:   "Switch the dsh session to read-only (requires a read-only preset)",
			DescZh: "切换 dsh 会话到只读（需要部署配置了 read-only 预设）"},
	}
}

// ── ReasoningEffortSwitcher ─────────────────────────────────────

// SetReasoningEffort stores the effort override; it is applied at the next
// session start via session.selectModel(reasoningEffort).
func (a *Agent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.effort = strings.TrimSpace(effort)
	slog.Info("dsh: reasoning effort changed", "effort", a.effort)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.effort
}

// AvailableReasoningEfforts returns the effort options of the current model,
// refreshed whenever a session starts. Empty when no session has been queried
// yet (the engine then shows only the default).
func (a *Agent) AvailableReasoningEfforts() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]string(nil), a.effortCache...)
}

// fetchEffortOptions reads the reasoning-effort catalog of one session's
// current model. Returns nil on any failure (callers keep the old cache).
func fetchEffortOptions(ctx context.Context, client *rpcClient, sessionID string) []string {
	if client == nil {
		return nil
	}
	var models sessionModels
	if err := client.call(ctx, "session.models", map[string]any{"sessionId": sessionID}, &models); err != nil {
		slog.Debug("dsh: fetch effort options failed", "error", err)
		return nil
	}
	for _, g := range models.Groups {
		if g.ID != models.Current.Provider {
			continue
		}
		for _, m := range g.Models {
			if m.ID != models.Current.Model {
				continue
			}
			var efforts []string
			for _, e := range m.Reasoning.Efforts {
				efforts = append(efforts, e.ID)
			}
			return efforts
		}
	}
	return nil
}

// ── AgentDoctorInfo + DoctorChecker ─────────────────────────────

func (a *Agent) CLIBinaryName() string {
	a.mu.RLock()
	managed := a.managed
	a.mu.RUnlock()
	if managed.enabled && managed.cmd != "" {
		return managed.cmd
	}
	return defaultManagedCmd
}
func (a *Agent) CLIDisplayName() string { return "DeepSeek Harness (dsh)" }

// WorkspaceAgentOptions preserves connection and runtime settings while the
// engine supplies the new workspace's work_dir and session environment.
func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.managed.enabled {
		opts := map[string]any{
			"managed":          true,
			"agent_preset":     a.agentPreset,
			"model":            a.model,
			"reasoning_effort": a.effort,
			"mode":             a.mode,
			"timeout_mins":     a.timeout.Minutes(),
		}
		if a.managed.cmd != "" {
			opts["cmd"] = a.managed.cmd
		}
		if a.managed.patch != "" {
			opts["patch"] = a.managed.patch
		}
		if a.managed.dshHome != "" {
			opts["dsh_home"] = a.managed.dshHome
		}
		if len(a.managed.env) > 0 {
			envCopy := make(map[string]string, len(a.managed.env))
			for k, v := range a.managed.env {
				envCopy[k] = v
			}
			opts["env"] = envCopy
		}
		if len(a.managed.shellEnvPassthrough) > 0 {
			opts["shell_env_passthrough"] = append([]string(nil), a.managed.shellEnvPassthrough...)
		}
		if a.managed.startupTimeout > 0 {
			opts["startup_timeout_secs"] = int(a.managed.startupTimeout.Seconds())
		}
		return opts
	}
	var token string
	if a.client != nil {
		token = a.client.token
	}
	return map[string]any{
		"base_url":         a.baseURL,
		"token":            token,
		"agent_preset":     a.agentPreset,
		"model":            a.model,
		"reasoning_effort": a.effort,
		"mode":             a.mode,
		"timeout_mins":     a.timeout.Minutes(),
	}
}

// Probe failures are not all connectivity failures: a reachable Remote server
// may reject credentials or lack an initialized workspace.
func probeFailureDetail(err error) string {
	text := err.Error()
	switch {
	case strings.Contains(text, "authentication"):
		return fmt.Sprintf("authentication failed; check the running server's launch token: %v", err)
	case strings.Contains(text, "missing workspace baseline"):
		return fmt.Sprintf("workspace not ready; initialize it with `dsh web --init`: %v", err)
	default:
		return fmt.Sprintf("server probe failed; check connectivity and whether `dsh web` is running: %v", err)
	}
}

// DoctorChecks reports managed binary readiness or external server reachability.
func (a *Agent) DoctorChecks(ctx context.Context) []core.DoctorCheckResult {
	a.mu.RLock()
	managed := a.managed
	client := a.client
	baseURL := a.baseURL
	a.mu.RUnlock()

	if managed.enabled {
		cmdName := managed.cmd
		if cmdName == "" {
			cmdName = defaultManagedCmd
		}
		start := time.Now()
		resolved, err := exec.LookPath(cmdName)
		latency := time.Since(start)
		if err != nil {
			return []core.DoctorCheckResult{{
				Name:   "dsh binary",
				Status: core.DoctorFail,
				Detail: fmt.Sprintf("%q not found: %v", cmdName, err),
			}}
		}
		checks := []core.DoctorCheckResult{{
			Name:    "dsh binary",
			Status:  core.DoctorPass,
			Detail:  resolved,
			Latency: latency,
		}}
		if managed.patch != "" {
			if _, err := os.Stat(managed.patch); err != nil {
				checks = append(checks, core.DoctorCheckResult{
					Name:   "dsh patch config",
					Status: core.DoctorFail,
					Detail: fmt.Sprintf("%s not readable: %v", managed.patch, err),
				})
			} else {
				checks = append(checks, core.DoctorCheckResult{
					Name:   "dsh patch config",
					Status: core.DoctorPass,
					Detail: managed.patch,
				})
			}
		}
		return checks
	}

	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := client.call(probeCtx, "session.list", map[string]any{}, nil)
	latency := time.Since(start)

	if err != nil {
		return []core.DoctorCheckResult{{
			Name:   "dsh web server",
			Status: core.DoctorFail,
			Detail: fmt.Sprintf("%s: %s", baseURL, probeFailureDetail(err)),
		}}
	}
	return []core.DoctorCheckResult{{
		Name:    "dsh web server",
		Status:  core.DoctorPass,
		Detail:  fmt.Sprintf("%s reachable", baseURL),
		Latency: latency,
	}}
}

// Interface assertions.
var (
	_ core.Agent                           = (*Agent)(nil)
	_ core.WorkDirSwitcher                 = (*Agent)(nil)
	_ core.SessionIDValidator              = (*Agent)(nil)
	_ core.SessionEnvInjector              = (*Agent)(nil)
	_ core.MemoryFileProvider              = (*Agent)(nil)
	_ core.ModelSwitcher                   = (*Agent)(nil)
	_ core.ModeSwitcher                    = (*Agent)(nil)
	_ core.ReasoningEffortSwitcher         = (*Agent)(nil)
	_ core.AgentDoctorInfo                 = (*Agent)(nil)
	_ core.DoctorChecker                   = (*Agent)(nil)
	_ core.AgentSession                    = (*dshSession)(nil)
	_ core.AgentSessionCanceller           = (*dshSession)(nil)
	_ core.StartupEventPreserver           = (*dshSession)(nil)
	_ core.LiveModeSwitcher                = (*dshSession)(nil)
	_ core.WorkspaceAgentOptionSnapshotter = (*Agent)(nil)
)
