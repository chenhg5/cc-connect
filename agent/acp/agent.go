package acp

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/chenhg5/cc-connect/agent/kimi"
	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("acp", New)
}

// Agent runs an ACP (Agent Client Protocol) agent subprocess over stdio JSON-RPC.
type Agent struct {
	workDir      string
	cmd          string
	cliExtraArgs []string // extra args from cmd, prepended before args
	args         []string
	staticEnv    map[string]string
	extraEnv     []string
	sessionEnv   []string
	authMethod   string // optional, e.g. "cursor_login" for Cursor CLI (see authenticate RPC)
	displayName  string // optional, for doctor (default "ACP")

	// mode is the pending permission mode to apply to new sessions.
	// When set, StartSession applies it via session/set_mode right after
	// session/new. Empty means "use whatever the agent selects by default".
	mode string

	// listUnsupported caches a negative result after we probe the agent
	// for sessionCapabilities.list once. Eliminates spawn cost on
	// subsequent `/ls` invocations against agents that don't implement
	// session/list (e.g. some Copilot/OpenClaw builds).
	listUnsupported atomic.Bool

	// modesCache holds the latest `modes` block we observed via
	// session/new or session/load. It's populated by the session
	// handshake so that future PermissionModes() calls can reflect the
	// actual modes this specific ACP agent offers (rather than a
	// hard-coded fallback that may not match).
	modesMu      sync.RWMutex
	modesCache   []core.PermissionModeInfo
	modesCurrent string

	modelsMu     sync.RWMutex
	modelsCache  []core.ModelOption
	currentModel string
	// modelOverride is set only by SetModel (a user-initiated /model
	// switch). It must survive session restarts: the engine closes the
	// session on switch, and the next handshake's session/load would
	// otherwise report the model persisted at creation time and silently
	// revert the user's choice.
	modelOverride string

	// thoughtMu guards the reasoning-effort state of agents that expose a
	// `thought_level` config option (published by CodeBuddy over ACP).
	// Kept separate from modelsMu because the two options are refreshed by
	// the same absorbConfigOptions call but consumed independently.
	thoughtMu           sync.RWMutex
	thoughtLevels       []string
	currentThoughtLevel string
	// thoughtLevelOverride mirrors modelOverride for /reasoning: a
	// user-initiated switch must survive session restarts, otherwise the
	// next session/load reports the level persisted at creation time and
	// silently reverts the choice.
	thoughtLevelOverride string

	activeSession atomic.Pointer[acpSession]

	mu sync.RWMutex
}

// sessionCallbacks lets a running acpSession report what it learned
// during the handshake back to its parent Agent. The session is owned
// by cc-connect's engine (not the agent), so without this the agent
// would never see availableModes / capability advertisements.
type sessionCallbacks interface {
	reportModes(block acpModesBlock)
	reportListSupported(supported bool)
	reportModels(current string, models []core.ModelOption)
	reportThoughtLevels(current string, levels []string)
	reportActiveSession(s *acpSession)
}

// Ensure *Agent satisfies sessionCallbacks at compile time.
var _ sessionCallbacks = (*Agent)(nil)

// New builds an acp agent from project options.
// Required: options["command"] — executable name or path for the ACP agent.
// Optional: options["args"], options["env"], options["auth_method"],
// options["display_name"], options["mode"].
func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	cmdStr, cliExtraArgs := core.ParseCmdOpts(opts, "")
	if cmdStr == "" {
		return nil, fmt.Errorf("acp: agent option \"cmd\" or \"command\" is required (path or name of the ACP agent binary)")
	}
	if _, err := exec.LookPath(cmdStr); err != nil {
		return nil, fmt.Errorf("acp: command %q not found in PATH: %w", cmdStr, err)
	}

	args := parseStringSlice(opts["args"])
	staticEnv := envMapFromOpts(opts)
	extra := envPairsFromOpts(opts)
	authMethod, _ := opts["auth_method"].(string)
	authMethod = strings.TrimSpace(authMethod)
	displayName, _ := opts["display_name"].(string)
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = "ACP"
	}
	mode, _ := opts["mode"].(string)
	mode = strings.TrimSpace(mode)

	// reasoning_effort reuses the option name the Claude Code adapter uses,
	// so a project can switch between the two without rewriting config.
	// For ACP it seeds the `thought_level` config option when the agent
	// advertises one.
	effort, _ := opts["reasoning_effort"].(string)
	effort = strings.TrimSpace(effort)
	model, _ := opts["model"].(string)
	model = strings.TrimSpace(model)

	return &Agent{
		workDir:      workDir,
		cmd:          cmdStr,
		cliExtraArgs: cliExtraArgs,
		args:         args,
		staticEnv:    staticEnv,
		extraEnv:     extra,
		authMethod:   authMethod,
		displayName:  displayName,
		mode:         mode,

		currentModel:         model,
		modelOverride:        model,
		currentThoughtLevel:  effort,
		thoughtLevelOverride: effort,
	}, nil
}

func envMapFromOpts(opts map[string]any) map[string]string {
	raw, ok := opts["env"]
	if !ok || raw == nil {
		return nil
	}
	switch m := raw.(type) {
	case map[string]string:
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	case map[string]any:
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = fmt.Sprint(v)
		}
		return out
	default:
		return nil
	}
}

func envPairsFromOpts(opts map[string]any) []string {
	raw, ok := opts["env"]
	if !ok || raw == nil {
		return nil
	}
	switch m := raw.(type) {
	case map[string]string:
		var out []string
		for k, v := range m {
			out = append(out, k+"="+v)
		}
		return out
	case map[string]any:
		var out []string
		for k, v := range m {
			out = append(out, fmt.Sprintf("%s=%v", k, v))
		}
		return out
	default:
		return nil
	}
}

func parseStringSlice(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case []string:
		return append([]string(nil), x...)
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			switch t := e.(type) {
			case string:
				out = append(out, t)
			default:
				out = append(out, fmt.Sprint(t))
			}
		}
		return out
	default:
		return nil
	}
}

func (a *Agent) Name() string { return "acp" }

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	a.workDir = dir
	a.mu.Unlock()
	slog.Info("acp: work_dir changed", "work_dir", dir)
}

func (a *Agent) GetWorkDir() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workDir
}

func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{
		"cmd": a.cmd,
	}
	if len(a.args) > 0 {
		opts["args"] = append([]string(nil), a.args...)
	}
	if len(a.staticEnv) > 0 {
		env := make(map[string]string, len(a.staticEnv))
		for k, v := range a.staticEnv {
			env[k] = v
		}
		opts["env"] = env
	}
	if a.authMethod != "" {
		opts["auth_method"] = a.authMethod
	}
	if a.displayName != "" {
		opts["display_name"] = a.displayName
	}
	return opts
}

func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	a.sessionEnv = env
	a.mu.Unlock()
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	return a.StartSessionWithOptions(ctx, sessionID, core.SessionStartOptions{})
}

func (a *Agent) StartSessionWithOptions(ctx context.Context, sessionID string, opts core.SessionStartOptions) (core.AgentSession, error) {
	a.mu.RLock()
	command := a.cmd
	allArgs := append(append([]string{}, a.cliExtraArgs...), a.args...)
	workDir := a.workDir
	authMethod := a.authMethod
	pendingMode := a.mode
	extra := append([]string(nil), a.extraEnv...)
	extra = append(extra, a.sessionEnv...)
	a.mu.RUnlock()

	if wd := strings.TrimSpace(opts.WorkDir); wd != "" {
		workDir = wd
	}

	a.modelsMu.RLock()
	pendingModel := a.modelOverride
	a.modelsMu.RUnlock()
	if m := strings.TrimSpace(opts.Model); m != "" {
		pendingModel = m
	}

	a.thoughtMu.RLock()
	pendingThought := a.thoughtLevelOverride
	a.thoughtMu.RUnlock()
	if e := strings.TrimSpace(opts.ReasoningEffort); e != "" {
		pendingThought = e
	}

	return newACPSession(ctx, acpSessionConfig{
		command:             command,
		args:                allArgs,
		extraEnv:            extra,
		workDir:             workDir,
		resumeSessionID:     sessionID,
		authMethod:          authMethod,
		initialMode:         pendingMode,
		initialModel:        pendingModel,
		initialThoughtLevel: pendingThought,
		callbacks:           a,
	})
}

var _ core.SessionOptionsStarter = (*Agent)(nil)

func (a *Agent) Stop() error { return nil }

// GetSessionHistory implements core.HistoryProvider. ACP itself defines no
// history retrieval RPC, but backends like Kimi Code CLI (`kimi acp`) persist
// transcripts locally; read them so /last and /history work after /switch.
// For non-Kimi backends this reports "session not found", which the engine
// surfaces as an ordinary lookup failure.
func (a *Agent) GetSessionHistory(_ context.Context, sessionID string, limit int) ([]core.HistoryEntry, error) {
	a.mu.RLock()
	extra := append([]string(nil), a.extraEnv...)
	extra = append(extra, a.sessionEnv...)
	a.mu.RUnlock()
	return kimi.ReadSessionHistory(sessionID, limit, extra...)
}

var _ core.HistoryProvider = (*Agent)(nil)

// CompressCommand implements core.ContextCompressor. ACP has no dedicated
// compaction RPC; servers that support compaction (e.g. kimi acp) intercept
// "/compact" as a builtin slash command inside session/prompt. Servers
// without it answer with an "unknown command" notice, which is harmless.
func (a *Agent) CompressCommand() string { return "/compact" }

// -- AgentDoctorInfo --

func (a *Agent) CLIBinaryName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return filepath.Base(a.cmd)
}

func (a *Agent) CLIDisplayName() string {
	a.mu.RLock()
	n := a.displayName
	a.mu.RUnlock()
	if n == "" {
		return "ACP"
	}
	return n
}

// -- ModeSwitcher --
//
// cc-connect's engine treats ModeSwitcher as the point of truth for
// both displaying `/mode` options and applying a mode selection. For
// the generic ACP adapter we keep the Key == ACP modeId so downstream
// `session/set_mode` calls don't need any translation.

// SetMode stores a permission mode to apply to future sessions started
// via StartSession. If the caller-provided mode matches a known cached
// mode id (case-insensitive), it is normalised to that id. Otherwise
// it is stored as-is — some IM users may configure modes before the
// agent has started any session and thus advertised its mode list.
func (a *Agent) SetMode(mode string) {
	normalised := mode
	if m := a.matchModeID(mode); m != "" {
		normalised = m
	}
	a.mu.Lock()
	a.mode = normalised
	a.mu.Unlock()
	slog.Info("acp: mode changed for future sessions", "mode", normalised)
}

// GetMode returns the mode cc-connect will treat as "current" when
// rendering the `/mode` picker or applying SetLiveMode.
//
// Precedence: the most recent explicit SetMode wins (that's the user's
// intent — `/mode plan` should immediately be reflected in the next
// `/mode` listing even before the session/set_mode RPC has returned).
// Only if no one has ever called SetMode for this Agent do we fall
// back to whatever the server advertised as currentModeId during the
// last handshake.
func (a *Agent) GetMode() string {
	a.mu.RLock()
	pending := a.mode
	a.mu.RUnlock()
	if pending != "" {
		return pending
	}
	a.modesMu.RLock()
	defer a.modesMu.RUnlock()
	return a.modesCurrent
}

// PermissionModes returns the modes this ACP agent offers. The list is
// populated from the latest `modes.availableModes` observed on
// session/new or session/load; before the first successful handshake
// it returns an empty slice, and the engine will hide the mode picker.
//
// ACP doesn't send per-mode Desc/NameZh, so Description (if the server
// sent one) maps to Desc for both locales. IM-side translators are
// free to map well-known ids to localised strings later.
func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	a.modesMu.RLock()
	defer a.modesMu.RUnlock()
	out := make([]core.PermissionModeInfo, len(a.modesCache))
	copy(out, a.modesCache)
	return out
}

// matchModeID returns the canonical mode id for a user-typed string
// (case-insensitive match on id or display name). Empty string if no
// match or if we haven't observed modes yet.
func (a *Agent) matchModeID(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	lower := strings.ToLower(input)
	a.modesMu.RLock()
	defer a.modesMu.RUnlock()
	for _, m := range a.modesCache {
		if strings.ToLower(m.Key) == lower || strings.ToLower(m.Name) == lower {
			return m.Key
		}
	}
	return ""
}

// -- sessionCallbacks impl --

func (a *Agent) reportModes(block acpModesBlock) {
	infos := make([]core.PermissionModeInfo, 0, len(block.AvailableModes))
	for _, m := range block.AvailableModes {
		infos = append(infos, core.PermissionModeInfo{
			Key:    m.ID,
			Name:   m.Name,
			NameZh: m.Name,
			Desc:   m.Description,
			DescZh: m.Description,
		})
	}
	a.modesMu.Lock()
	a.modesCache = infos
	a.modesCurrent = block.CurrentModeID
	a.modesMu.Unlock()
}

func (a *Agent) reportListSupported(supported bool) {
	if !supported {
		a.listUnsupported.Store(true)
	} else {
		a.listUnsupported.Store(false)
	}
}

func (a *Agent) reportModels(current string, models []core.ModelOption) {
	if len(models) == 0 {
		return
	}
	a.modelsMu.Lock()
	a.modelsCache = models
	// A server-reported current value (e.g. restored by session/load after
	// a restart, or a per-session live switch on one thread) must not clobber
	// an explicit /model override or an already-known default.
	if current != "" && a.modelOverride == "" && a.currentModel == "" {
		a.currentModel = current
	}
	a.modelsMu.Unlock()
}

func (a *Agent) reportActiveSession(s *acpSession) {
	a.activeSession.Store(s)
}

// -- ModelSwitcher --

func (a *Agent) GetModel() string {
	a.modelsMu.RLock()
	defer a.modelsMu.RUnlock()
	if a.modelOverride != "" {
		return a.modelOverride
	}
	if a.currentModel != "" {
		return a.currentModel
	}
	if len(a.modelsCache) > 0 {
		return a.modelsCache[0].Name
	}
	return ""
}

func (a *Agent) SetModel(model string) {
	a.modelsMu.Lock()
	a.currentModel = model
	a.modelOverride = model
	a.modelsMu.Unlock()

	if sess := a.activeSession.Load(); sess != nil {
		sess.SetLiveModel(model)
	}
}

func (a *Agent) AvailableModels(_ context.Context) []core.ModelOption {
	a.modelsMu.RLock()
	if len(a.modelsCache) > 0 {
		cached := make([]core.ModelOption, len(a.modelsCache))
		copy(cached, a.modelsCache)
		a.modelsMu.RUnlock()
		return cached
	}
	a.modelsMu.RUnlock()

	// Before the first handshake there is nothing server-reported yet;
	// return nil so callers fall back to their own defaults.
	return nil
}

var _ core.ModelSwitcher = (*Agent)(nil)

func (a *Agent) reportThoughtLevels(current string, levels []string) {
	if len(levels) == 0 {
		return
	}
	a.thoughtMu.Lock()
	a.thoughtLevels = levels
	// A server-reported current value (e.g. restored by session/load after
	// a restart, or a per-session live switch on one thread) must not clobber
	// an explicit /reasoning override or an already-known default.
	if current != "" && a.thoughtLevelOverride == "" && a.currentThoughtLevel == "" {
		a.currentThoughtLevel = current
	}
	a.thoughtMu.Unlock()
}

// -- ReasoningEffortSwitcher --
//
// Some ACP agents publish a `thought_level` config option next to `model`
// (CodeBuddy Code reports the levels "high" and "enabled"). Exposing it
// through the interface the engine already uses for reasoning effort makes
// /reasoning work without touching core.

func (a *Agent) GetReasoningEffort() string {
	a.thoughtMu.RLock()
	defer a.thoughtMu.RUnlock()
	if a.thoughtLevelOverride != "" {
		return a.thoughtLevelOverride
	}
	if a.currentThoughtLevel != "" {
		return a.currentThoughtLevel
	}
	if len(a.thoughtLevels) > 0 {
		return a.thoughtLevels[0]
	}
	return ""
}

func (a *Agent) SetReasoningEffort(effort string) {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return
	}
	a.thoughtMu.Lock()
	a.currentThoughtLevel = effort
	a.thoughtLevelOverride = effort
	a.thoughtMu.Unlock()

	if sess := a.activeSession.Load(); sess != nil {
		sess.SetLiveThoughtLevel(effort)
	}
}

func (a *Agent) AvailableReasoningEfforts() []string {
	a.thoughtMu.RLock()
	defer a.thoughtMu.RUnlock()
	out := make([]string, len(a.thoughtLevels))
	copy(out, a.thoughtLevels)
	return out
}

var _ core.ReasoningEffortSwitcher = (*Agent)(nil)
