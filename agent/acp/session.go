package acp

import (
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

	"github.com/chenhg5/cc-connect/core"
)

// toolInputCacheMaxEntries caps toolInputByID growth; beyond this we evict
// roughly half the map (iteration order is arbitrary) to bound memory.
const toolInputCacheMaxEntries = 1000

type acpSession struct {
	workDir string
	events  chan core.Event
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	alive   atomic.Bool

	cmd *exec.Cmd
	tr  *transport

	acpSessMu sync.RWMutex
	acpSessID string

	sendMu sync.Mutex

	permMu   sync.Mutex
	permByID map[string]permState

	toolInputMu   sync.Mutex
	toolInputByID map[string]string // toolCallId -> summarized tool input
	toolNameMu    sync.Mutex
	toolNameByID  map[toolCallKey]string

	// modesMu guards availableModes and currentMode. Both fields are
	// populated on handshake (session/new or session/load response) and
	// updated whenever SetLiveMode succeeds or the server announces a
	// mode change via session/update.
	modesMu        sync.RWMutex
	usageMu        sync.RWMutex
	lastUsage      core.ContextUsage
	haveUsage      bool
	availableModes []acpModeInfo
	currentMode    string

	// promptInFlight tracks active session/prompt RPCs. Text chunks that
	// arrive while no prompt is in flight belong to background work (kimi
	// acp runs /compact asynchronously and reports "Compaction completed"
	// long after the /compact prompt's turn has ended) — they get a
	// synthetic EventResult so the engine's unsolicited reader relays them
	// to the platform instead of buffering them until the next turn.
	promptInFlight atomic.Int32

	callbacks sessionCallbacks // may be nil (tests, integration harness)
}

type permState struct {
	RPCID   json.RawMessage
	Options []permissionOption
	// Elicitation is non-nil when this pending request arrived via
	// elicitation/create instead of session/request_permission; it carries
	// what RespondPermission needs to build a CreateElicitationResponse.
	Elicitation *elicitationState
}

// acpSessionConfig bundles the inputs newACPSession needs. It's a
// struct rather than a long positional argument list because we keep
// adding optional knobs (initialMode, callbacks) and would otherwise
// break every call site each time.
type acpSessionConfig struct {
	command         string
	args            []string
	extraEnv        []string
	workDir         string
	resumeSessionID string
	authMethod      string
	initialMode     string // if non-empty, applied via session/set_mode after session/new
	initialModel    string // if non-empty, applied via session/set_config_option after handshake
	// initialThoughtLevel is applied the same way as initialModel, using the
	// `thought_level` config option that some agents publish (CodeBuddy).
	initialThoughtLevel string
	callbacks           sessionCallbacks // may be nil
}

func newACPSession(ctx context.Context, cfg acpSessionConfig) (*acpSession, error) {
	absWorkDir, err := filepath.Abs(cfg.workDir)
	if err != nil {
		absWorkDir = cfg.workDir
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	s := &acpSession{
		workDir:       absWorkDir,
		events:        make(chan core.Event, 128),
		ctx:           sessionCtx,
		cancel:        cancel,
		permByID:      make(map[string]permState),
		toolInputByID: make(map[string]string),
		acpSessID:     cfg.resumeSessionID,
		callbacks:     cfg.callbacks,
	}
	s.alive.Store(true)

	cmd := exec.CommandContext(sessionCtx, cfg.command, cfg.args...)
	cmd.Dir = absWorkDir
	cmd.Env = core.MergeEnv(os.Environ(), cfg.extraEnv)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(&stderrBuf, os.Stderr)

	s.cmd = cmd
	s.tr = newTransport(stdout, stdin, s.onNotification, s.onServerRequest)

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("acp: start %s: %w", cfg.command, err)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.tr.readLoop(sessionCtx)
		waitErr := cmd.Wait()
		if waitErr != nil {
			msg := stderrBuf.String()
			if msg != "" {
				slog.Error("acp: process exited", "error", waitErr, "stderr", msg)
				s.emit(core.Event{Type: core.EventError, Error: fmt.Errorf("%s", strings.TrimSpace(msg))})
			} else {
				slog.Debug("acp: process exited", "error", waitErr)
			}
		}
		s.alive.Store(false)
	}()

	if err := s.handshake(cfg.resumeSessionID, cfg.authMethod); err != nil {
		_ = s.Close()
		return nil, err
	}

	// Apply the agent-level mode preference now that we have a session
	// id. If set_mode fails (e.g. modeId unknown to this backend) we
	// log and carry on with whatever mode the server defaulted to —
	// the alternative would be to reject the session entirely, which
	// is worse UX for a non-critical control.
	if strings.TrimSpace(cfg.initialMode) != "" {
		if ok := s.SetLiveMode(cfg.initialMode); !ok {
			slog.Warn("acp: initial mode could not be applied",
				"mode", cfg.initialMode,
				"session_id", s.currentACPSessionID(),
			)
		}
	}

	// A model chosen via /model outlives the session it was set on (the
	// engine closes the session on switch and starts a fresh one for the
	// next turn), so re-apply it here: session/load would otherwise
	// restore the model that was persisted when the session was created.
	if strings.TrimSpace(cfg.initialModel) != "" {
		if ok := s.SetLiveModel(cfg.initialModel); !ok {
			slog.Warn("acp: initial model could not be applied",
				"model", cfg.initialModel,
				"session_id", s.currentACPSessionID(),
			)
		}
	}

	if strings.TrimSpace(cfg.initialThoughtLevel) != "" {
		if ok := s.SetLiveThoughtLevel(cfg.initialThoughtLevel); !ok {
			slog.Warn("acp: initial thought level could not be applied",
				"thought_level", cfg.initialThoughtLevel,
				"session_id", s.currentACPSessionID(),
			)
		}
	}

	if s.callbacks != nil {
		s.callbacks.reportActiveSession(s)
	}

	return s, nil
}

// handshake runs initialize → optional authenticate → session/load or
// session/new, and caches any modes the server advertises so
// SetLiveMode / PermissionModes can answer correctly.
func (s *acpSession) handshake(resumeSessionID string, authMethod string) error {
	initParams := map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
			// Advertise form-mode elicitation so agents with a structured
			// question bridge (kimi acp routes AskUserQuestion through
			// elicitation/create when this is set) use it instead of
			// degrading to a single-question request_permission prompt.
			"elicitation": map[string]any{
				"form": map[string]any{},
			},
		},
		"clientInfo": map[string]any{
			"name":    "cc-connect",
			"version": "1.0.0",
		},
	}
	res, err := s.tr.call(s.ctx, "initialize", initParams)
	if err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}

	var initOut acpInitializeResult
	if err := json.Unmarshal(res, &initOut); err != nil {
		return fmt.Errorf("acp: parse initialize result: %w", err)
	}
	listSupported := len(initOut.AgentCapabilities.SessionCapabilities.List) > 0
	resumeSupported := len(initOut.AgentCapabilities.SessionCapabilities.Resume) > 0
	slog.Debug("acp: initialized",
		"protocol", initOut.ProtocolVersion,
		"load_session", initOut.AgentCapabilities.LoadSession,
		"resume_session", resumeSupported,
		"list_sessions", listSupported,
	)
	if s.callbacks != nil {
		s.callbacks.reportListSupported(listSupported)
	}

	if strings.TrimSpace(authMethod) != "" {
		if _, err := s.tr.call(s.ctx, "authenticate", map[string]any{
			"methodId": authMethod,
		}); err != nil {
			return fmt.Errorf("acp: authenticate (%s): %w", authMethod, err)
		}
		slog.Debug("acp: authenticated", "method_id", authMethod)
	}

	// Resume the persisted session when the identifier is a real one and
	// the server advertises a way to do it. ACP offers two optional
	// capabilities: `session/load` (loadSession) and `session/resume`
	// (sessionCapabilities.resume). Servers are free to implement only
	// the latter, so prefer the newer `session/resume` and fall back to
	// `session/load`; a server advertising neither is simply started
	// fresh. Resuming by a new session id would silently drop the
	// conversation, so this must not degrade to `session/new` while a
	// resume capability is still on the table.
	if resumeSessionID != "" && resumeSessionID != core.ContinueSession {
		var resumeMethod string
		switch {
		case resumeSupported:
			resumeMethod = "session/resume"
		case initOut.AgentCapabilities.LoadSession:
			resumeMethod = "session/load"
		}
		// Both resume methods may replay conversation history the way
		// `session/load` does, and a long replay can fill the bounded
		// events channel and stall the transport read loop. PR #2038
		// addresses that with a `replaying` guard on acpSession; it is
		// not merged yet, so this call site cannot set the flag. When
		// that guard lands it has to cover this path too, otherwise
		// servers advertising `resume` reintroduce the deadlock #2038
		// was written to fix.
		if resumeMethod != "" {
			resumeRes, err := s.tr.call(s.ctx, resumeMethod, map[string]any{
				"sessionId":  resumeSessionID,
				"cwd":        s.workDir,
				"mcpServers": []any{},
			})
			if err != nil {
				slog.Warn("acp: session resume failed, starting new session",
					"method", resumeMethod, "error", err)
			} else {
				var rr struct {
					SessionID     string            `json:"sessionId"`
					Modes         *acpModesBlock    `json:"modes"`
					ConfigOptions []acpConfigOption `json:"configOptions"`
				}
				if uerr := json.Unmarshal(resumeRes, &rr); uerr != nil {
					// The body is allowed to be a configOptions-only
					// object, but a malformed one is worth a trace: we
					// adopt the requested id regardless, so this line is
					// the only evidence it happened.
					slog.Debug("acp: parse resume result failed, keeping requested session id",
						"method", resumeMethod, "error", uerr)
				}
				// A successful resume acknowledges the id we asked for.
				// Servers may echo it back, but some (e.g. servers that
				// only return configOptions) omit it - adopting the
				// requested id is the correct reading either way. Without
				// this, a server that returns no sessionId would never be
				// resumed and the conversation would be silently replaced
				// by a fresh session.
				resumedID := rr.SessionID
				if resumedID == "" {
					resumedID = resumeSessionID
				}
				s.setACPSessionID(resumedID)
				s.absorbModes(rr.Modes)
				s.absorbConfigOptions(rr.ConfigOptions)
				return nil
			}
		}
	}

	newParams := map[string]any{
		"cwd":        s.workDir,
		"mcpServers": []any{},
	}
	newRes, err := s.tr.call(s.ctx, "session/new", newParams)
	if err != nil {
		return fmt.Errorf("acp: session/new: %w", err)
	}
	var sn struct {
		SessionID     string            `json:"sessionId"`
		Modes         *acpModesBlock    `json:"modes"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(newRes, &sn); err != nil {
		return fmt.Errorf("acp: parse session/new: %w", err)
	}
	if sn.SessionID == "" {
		return fmt.Errorf("acp: session/new: empty sessionId")
	}
	s.setACPSessionID(sn.SessionID)
	s.absorbModes(sn.Modes)
	s.absorbConfigOptions(sn.ConfigOptions)
	return nil
}

// absorbModes copies a modes block into the session's cache and fans
// it out to the parent agent callbacks (if any). Both the session and
// the agent need the information: the session uses it to validate
// SetLiveMode inputs; the agent uses it to render `/mode` menus in IM.
func (s *acpSession) absorbModes(block *acpModesBlock) {
	if block == nil || len(block.AvailableModes) == 0 {
		return
	}
	s.modesMu.Lock()
	s.availableModes = append(s.availableModes[:0], block.AvailableModes...)
	if block.CurrentModeID != "" {
		s.currentMode = block.CurrentModeID
	}
	s.modesMu.Unlock()
	if s.callbacks != nil {
		s.callbacks.reportModes(*block)
	}
}

type acpConfigOption struct {
	Type         string `json:"type"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value       string `json:"value"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"options"`
}

// UnmarshalJSON accepts non-string currentValue (CodeBuddy sends a boolean
// "multitask" option) by coercing it to string form.
func (o *acpConfigOption) UnmarshalJSON(data []byte) error {
	type plain acpConfigOption
	var raw struct {
		plain
		CurrentValue any `json:"currentValue"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*o = acpConfigOption(raw.plain)
	switch v := raw.CurrentValue.(type) {
	case nil:
	case string:
		o.CurrentValue = v
	default:
		o.CurrentValue = fmt.Sprint(v)
	}
	return nil
}

func (s *acpSession) absorbConfigOptions(options []acpConfigOption) {
	for _, opt := range options {
		if opt.ID == "model" {
			models := make([]core.ModelOption, 0, len(opt.Options))
			for _, o := range opt.Options {
				alias := o.Name
				if alias == "" {
					alias = o.Value
				}
				models = append(models, core.ModelOption{
					Name:  o.Value,
					Alias: alias,
					Desc:  o.Description,
				})
			}
			if s.callbacks != nil {
				s.callbacks.reportModels(opt.CurrentValue, models)
			}
		}
		if opt.ID == "thought_level" {
			levels := make([]string, 0, len(opt.Options))
			for _, o := range opt.Options {
				if o.Value != "" {
					levels = append(levels, o.Value)
				}
			}
			if s.callbacks != nil {
				s.callbacks.reportThoughtLevels(opt.CurrentValue, levels)
			}
		}
	}
}

// SetLiveModel changes the model of the active session via `session/set_config_option`.
func (s *acpSession) SetLiveModel(model string) bool {
	if !s.alive.Load() {
		return false
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false
	}
	res, err := s.tr.call(s.ctx, "session/set_config_option", map[string]any{
		"sessionId": sid,
		"configId":  "model",
		"value":     model,
	})
	if err != nil {
		slog.Warn("acp: session/set_config_option model failed", "error", err, "model", model)
		return false
	}
	var resp struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(res, &resp) == nil && len(resp.ConfigOptions) > 0 {
		s.absorbConfigOptions(resp.ConfigOptions)
	}
	slog.Info("acp: live model applied", "model", model, "session_id", sid)
	return true
}

// SetLiveThoughtLevel changes the reasoning effort of the active session via
// `session/set_config_option` for agents that publish a `thought_level`
// config option.
func (s *acpSession) SetLiveThoughtLevel(level string) bool {
	if !s.alive.Load() {
		return false
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false
	}
	res, err := s.tr.call(s.ctx, "session/set_config_option", map[string]any{
		"sessionId": sid,
		"configId":  "thought_level",
		"value":     level,
	})
	if err != nil {
		slog.Warn("acp: session/set_config_option thought_level failed",
			"error", err, "thought_level", level)
		return false
	}
	var resp struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(res, &resp) == nil && len(resp.ConfigOptions) > 0 {
		s.absorbConfigOptions(resp.ConfigOptions)
	}
	slog.Info("acp: live thought level applied", "thought_level", level, "session_id", sid)
	return true
}

func (s *acpSession) setACPSessionID(id string) {
	s.acpSessMu.Lock()
	s.acpSessID = id
	s.acpSessMu.Unlock()
}

func (s *acpSession) currentACPSessionID() string {
	s.acpSessMu.RLock()
	defer s.acpSessMu.RUnlock()
	return s.acpSessID
}

// CurrentMode returns the ACP modeId most recently applied or reported
// for this session. Empty when the server never sent a modes block.
func (s *acpSession) CurrentMode() string {
	s.modesMu.RLock()
	defer s.modesMu.RUnlock()
	return s.currentMode
}

// SetLiveMode applies a permission mode change to the running session
// via `session/set_mode`. Returns true on success, false if the mode
// is unknown / the call errors / the session is closed.
//
// This is the implementation of core.LiveModeSwitcher for ACP
// sessions; the engine invokes it when the user runs `/mode <x>`,
// `/plan`, `/bypass`, etc. while a session is active.
//
// Client-side validation is important because at least one ACP server
// (devin acp in 2026.4.9) silently accepts unknown modeIds without
// any error, so a server-only check would let typos go undetected.
func (s *acpSession) SetLiveMode(mode string) bool {
	if !s.alive.Load() {
		return false
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false
	}
	modeID := s.matchAvailableMode(mode)
	if modeID == "" {
		slog.Debug("acp: SetLiveMode rejected unknown mode",
			"mode", mode,
			"session_id", sid,
		)
		return false
	}
	if _, err := s.tr.call(s.ctx, "session/set_mode", map[string]any{
		"sessionId": sid,
		"modeId":    modeID,
	}); err != nil {
		slog.Warn("acp: session/set_mode failed",
			"mode", modeID,
			"session_id", sid,
			"error", err,
		)
		return false
	}
	s.modesMu.Lock()
	s.currentMode = modeID
	s.modesMu.Unlock()
	if s.callbacks != nil {
		// Re-publish current modeId so Agent.GetMode stays in sync.
		s.modesMu.RLock()
		available := append([]acpModeInfo(nil), s.availableModes...)
		s.modesMu.RUnlock()
		s.callbacks.reportModes(acpModesBlock{
			CurrentModeID:  modeID,
			AvailableModes: available,
		})
	}
	slog.Info("acp: live mode applied", "mode", modeID, "session_id", sid)
	return true
}

// matchAvailableMode resolves a user-typed mode string to a known ACP
// modeId from the cached availableModes list. Matching is case-
// insensitive on both id and display name to accommodate IM input.
// Returns "" if nothing matches or if modes are unknown (first session
// hasn't handshaked yet).
func (s *acpSession) matchAvailableMode(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	lower := strings.ToLower(input)
	s.modesMu.RLock()
	defer s.modesMu.RUnlock()
	for _, m := range s.availableModes {
		if strings.ToLower(m.ID) == lower || strings.ToLower(m.Name) == lower {
			return m.ID
		}
	}
	return ""
}

func (s *acpSession) onNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		slog.Debug("acp: notification", "method", method)
		return
	}
	s.cacheToolCallInput(params)
	toolName := s.resolveToolCallName(params)
	s.maybeAbsorbCurrentModeUpdate(params)
	s.maybeAbsorbUsageUpdate(params)
	s.maybeAbsorbConfigOptionUpdate(params)
	sid := s.currentACPSessionID()
	slog.Debug("acp: session/update", "session_id", sid, "params_bytes", len(params))
	hasVisible := false
	for _, ev := range mapSessionUpdate(sid, params) {
		if ev.Type == core.EventToolResult && toolName != "" {
			ev.ToolName = toolName
		}
		if ev.Type == core.EventText && ev.Content != "" {
			hasVisible = true
		}
		s.emit(ev)
	}
	// Out-of-turn text (background work reporting after its turn ended —
	// e.g. kimi acp's "Compaction completed" chunk) would otherwise sit in
	// the events buffer until the next foreground turn drains and drops it
	// as stale. Close it with a synthetic result so the unsolicited reader
	// relays it immediately.
	if hasVisible && s.promptInFlight.Load() == 0 {
		s.emit(core.Event{Type: core.EventResult, SessionID: sid, Done: true})
	}
}

// maybeAbsorbUsageUpdate watches session/update notifications for
// `usage_update` (opencode extension: {"used": N, "size": M}) and records
// real context usage for the reply footer / auto-compress heuristics.
func (s *acpSession) maybeAbsorbUsageUpdate(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		Kind string `json:"sessionUpdate"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil || head.Kind != "usage_update" {
		return
	}
	var u struct {
		Used int `json:"used"`
		Size int `json:"size"`
	}
	if json.Unmarshal(wrap.Update, &u) != nil {
		return
	}
	s.usageMu.Lock()
	s.lastUsage.UsedTokens = u.Used
	s.lastUsage.ContextWindow = u.Size
	s.haveUsage = true
	s.usageMu.Unlock()
}

// GetContextUsage implements core.ContextUsageReporter with real figures
// captured from usage_update + session/prompt responses.
func (s *acpSession) GetContextUsage() *core.ContextUsage {
	s.usageMu.RLock()
	defer s.usageMu.RUnlock()
	if !s.haveUsage {
		return nil
	}
	cu := s.lastUsage
	return &cu
}

// maybeAbsorbCurrentModeUpdate watches session/update notifications
// for `current_mode_update` (server-driven mode switch, e.g. when the
// user toggles modes via the Windsurf/IDE UI while cc-connect is
// connected). Keeping currentMode in sync here means the IM `/mode`
// indicator reflects the true server state rather than the last
// client-initiated value.
func (s *acpSession) maybeAbsorbCurrentModeUpdate(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		Kind          string `json:"sessionUpdate"`
		CurrentModeID string `json:"currentModeId"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil {
		return
	}
	if head.Kind != "current_mode_update" || head.CurrentModeID == "" {
		return
	}
	s.modesMu.Lock()
	s.currentMode = head.CurrentModeID
	available := append([]acpModeInfo(nil), s.availableModes...)
	s.modesMu.Unlock()
	if s.callbacks != nil {
		s.callbacks.reportModes(acpModesBlock{
			CurrentModeID:  head.CurrentModeID,
			AvailableModes: available,
		})
	}
}

func (s *acpSession) maybeAbsorbConfigOptionUpdate(params json.RawMessage) {
	var wrap struct {
		Update struct {
			Kind          string            `json:"sessionUpdate"`
			ConfigOptions []acpConfigOption `json:"configOptions"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update.ConfigOptions) == 0 {
		return
	}
	s.absorbConfigOptions(wrap.Update.ConfigOptions)
}

// cacheToolCallInput extracts and caches rawInput from tool_call and tool_call_update
// session updates so that handlePermissionRequest can look it up by toolCallId.
// OpenCode ACP bug (#7370): rawInput is empty in tool_call and request_permission,
// but populated in tool_call_update. We cache from both sources.
func (s *acpSession) evictToolInputCacheIfNeededLocked() {
	if len(s.toolInputByID) < toolInputCacheMaxEntries {
		return
	}
	target := toolInputCacheMaxEntries / 2
	for k := range s.toolInputByID {
		if len(s.toolInputByID) <= target {
			break
		}
		delete(s.toolInputByID, k)
	}
}

func (s *acpSession) cacheToolCallInput(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil {
		return
	}
	switch head.SessionUpdate {
	case "tool_call":
		var tc struct {
			ToolCallID string          `json:"toolCallId"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		}
		if json.Unmarshal(wrap.Update, &tc) != nil || tc.ToolCallID == "" || len(tc.RawInput) == 0 {
			return
		}
		s.toolInputMu.Lock()
		s.evictToolInputCacheIfNeededLocked()
		input := summarizeACPToolInput(tc.Kind, tc.RawInput)
		s.toolInputByID[tc.ToolCallID] = input
		s.toolInputMu.Unlock()
		slog.Info("acp: cached tool_call input", "toolCallId", tc.ToolCallID, "kind", tc.Kind, "input_bytes", len(input))
	case "tool_call_update":
		var tc struct {
			ToolCallID string          `json:"toolCallId"`
			RawInput   json.RawMessage `json:"rawInput"`
		}
		if json.Unmarshal(wrap.Update, &tc) != nil || tc.ToolCallID == "" || len(tc.RawInput) == 0 {
			return
		}
		input := summarizeACPToolInput("", tc.RawInput)
		if input == "" {
			return
		}
		s.toolInputMu.Lock()
		s.evictToolInputCacheIfNeededLocked()
		s.toolInputByID[tc.ToolCallID] = input
		s.toolInputMu.Unlock()
		slog.Info("acp: cached tool_call_update input", "toolCallId", tc.ToolCallID, "input_bytes", len(input))
	}
}

func (s *acpSession) onServerRequest(method string, id json.RawMessage, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		s.handlePermissionRequest(id, params)
	case "elicitation/create":
		s.handleElicitationRequest(id, params)
	case "cursor/ask_question", "cursor/create_plan", "cursor/update_todos", "cursor/task", "cursor/generate_image":
		// Cursor CLI extensions — acknowledge so tool flows do not block; IM UX is limited for these.
		slog.Debug("acp: cursor extension request (no-op ack)", "method", method)
		_ = s.tr.respondSuccess(id, map[string]any{})
	default:
		if strings.HasPrefix(method, "cursor/") {
			slog.Debug("acp: unknown cursor extension, ack empty", "method", method)
			_ = s.tr.respondSuccess(id, map[string]any{})
			return
		}
		slog.Info("acp: unhandled server request", "method", method)
		_ = s.tr.respondError(id, -32601, "method not implemented")
	}
}

func (s *acpSession) handlePermissionRequest(id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []permissionOption `json:"options"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		_ = s.tr.respondError(id, -32602, "invalid params")
		return
	}
	slog.Debug("acp: permission request", "params_bytes", len(params))
	reqKey := jsonIDKey(id)
	toolName := p.ToolCall.Title
	if toolName == "" {
		toolName = p.ToolCall.Kind
	}
	if toolName == "" {
		toolName = "permission"
	}

	s.permMu.Lock()
	s.permByID[reqKey] = permState{RPCID: id, Options: p.Options}
	s.permMu.Unlock()

	rawTool := map[string]any{}
	_ = json.Unmarshal(params, &rawTool)

	// OpenCode ACP bug (#7370): rawInput in request_permission is always {},
	// but tool_call_update (which arrives right after) has the real input.
	// Emit in a goroutine so we don't block the read loop, and wait briefly
	// for tool_call_update to populate the cache.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for i := 0; i < 10; i++ {
			s.toolInputMu.Lock()
			toolInput := s.toolInputByID[p.ToolCall.ToolCallID]
			s.toolInputMu.Unlock()
			if toolInput != "" {
				break
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		s.toolInputMu.Lock()
		toolInput := s.toolInputByID[p.ToolCall.ToolCallID]
		s.toolInputMu.Unlock()
		if toolInput == "" {
			toolInput = summarizeACPToolInput(p.ToolCall.Kind, p.ToolCall.RawInput)
		}
		if toolInput == "" {
			toolInput = p.ToolCall.Title
		}
		if toolInput == "" {
			toolInput = p.ToolCall.ToolCallID
		}

		slog.Info("acp: permission request", "request_id", reqKey, "tool", toolName, "input_bytes", len(toolInput))
		s.emit(core.Event{
			Type:         core.EventPermissionRequest,
			RequestID:    reqKey,
			ToolName:     toolName,
			ToolInput:    toolInput,
			ToolInputRaw: rawTool,
			SessionID:    s.currentACPSessionID(),
		})
	}()
}

// handleElicitationRequest bridges ACP elicitation/create (form mode) into
// the engine's AskUserQuestion wizard: the form schema becomes
// []core.UserQuestion and the request id is cached so RespondPermission can
// translate the collected answers back into a CreateElicitationResponse.
func (s *acpSession) handleElicitationRequest(id json.RawMessage, params json.RawMessage) {
	st, err := parseElicitationCreateParams(params)
	if err != nil {
		slog.Warn("acp: elicitation/create rejected", "error", err)
		// A JSON-RPC error lets agents like kimi acp fall back to the
		// request_permission question bridge.
		_ = s.tr.respondError(id, -32602, err.Error())
		return
	}
	reqKey := jsonIDKey(id)
	s.permMu.Lock()
	s.permByID[reqKey] = permState{RPCID: id, Elicitation: st}
	s.permMu.Unlock()

	questions := make([]core.UserQuestion, 0, len(st.Questions))
	for _, q := range st.Questions {
		questions = append(questions, q.Question)
	}
	var rawParams map[string]any
	_ = json.Unmarshal(params, &rawParams)
	slog.Info("acp: elicitation request", "request_id", reqKey, "questions", len(questions))
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    reqKey,
		ToolName:     "AskUserQuestion",
		ToolInput:    questions[0].Question,
		ToolInputRaw: rawParams,
		Questions:    questions,
		SessionID:    s.currentACPSessionID(),
	})
}

func (s *acpSession) emit(ev core.Event) {
	if ev.SessionID == "" {
		ev.SessionID = s.currentACPSessionID()
	}
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

func (s *acpSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	return s.SendWithMeta(prompt, messageID, images, files, core.PromptMeta{})
}

// SendWithMeta delivers a prompt together with structured sender/attachment
// metadata in params._meta.cc_connect (see the generic ACP↔AG-UI bridge
// contract §3). The prompt text tail reference is kept for ACP agents that do
// not understand _meta; cc-connect never derives metadata from prompt text.
func (s *acpSession) SendWithMeta(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment, meta core.PromptMeta) error {
	if !s.alive.Load() {
		return fmt.Errorf("acp: session closed")
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	sender := meta.Sender
	if sender.MessageID == "" && messageID != "" {
		sender.MessageID = messageID
	}
	owner := sender.UnionID
	if owner == "" {
		owner = sender.SenderID
	}

	attachments := make([]core.AttachmentMeta, 0, len(files)+len(images))
	savedFiles := core.SaveAttachments(s.workDir, owner, messageID, files)
	filePaths := make([]string, 0, len(savedFiles))
	for i, saved := range savedFiles {
		filePaths = append(filePaths, saved.Path)
		attachments = append(attachments, core.AttachmentMeta{
			ID:        attachmentID(messageID, "file", i),
			Path:      saved.Path,
			Filename:  saved.Filename,
			MimeType:  saved.MimeType,
			Size:      saved.Size,
			MessageID: messageID,
			Kind:      "file",
		})
	}
	prompt = core.AppendFileRefs(prompt, filePaths)
	if len(images) > 0 {
		var imgAtts []core.AttachmentMeta
		prompt, imgAtts = s.saveImagesForPrompt(prompt, messageID, owner, images)
		attachments = append(attachments, imgAtts...)
	}

	sid := s.currentACPSessionID()
	if sid == "" {
		return fmt.Errorf("acp: no agent session id")
	}

	promptBlocks := []any{
		map[string]any{"type": "text", "text": prompt},
	}
	params := map[string]any{
		"sessionId": sid,
		"prompt":    promptBlocks,
	}
	if block := buildCCConnectMeta(sender, attachments); block != nil {
		params["_meta"] = map[string]any{"cc_connect": block}
	}

	slog.Debug("acp: sending session/prompt", "session_id", sid, "prompt_len", len(prompt), "has_meta", params["_meta"] != nil, "attachments", len(attachments))
	s.promptInFlight.Add(1)
	res, err := s.tr.call(s.ctx, "session/prompt", params)
	if err != nil {
		s.promptInFlight.Add(-1)
		s.emit(core.Event{Type: core.EventError, Error: err})
		return fmt.Errorf("acp: session/prompt: %w", err)
	}
	slog.Debug("acp: session/prompt response", "session_id", sid, "response_len", len(res), "response", string(res))

	// Absorb per-turn usage (esp. cachedReadTokens) into the context snapshot.
	var pr struct {
		Usage struct {
			InputTokens      int `json:"inputTokens"`
			OutputTokens     int `json:"outputTokens"`
			TotalTokens      int `json:"totalTokens"`
			CachedReadTokens int `json:"cachedReadTokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(res, &pr) == nil && (pr.Usage.InputTokens > 0 || pr.Usage.TotalTokens > 0) {
		s.usageMu.Lock()
		if pr.Usage.CachedReadTokens > 0 {
			s.lastUsage.CachedInputTokens = pr.Usage.CachedReadTokens
		}
		s.lastUsage.InputTokens = pr.Usage.InputTokens
		s.lastUsage.OutputTokens = pr.Usage.OutputTokens
		s.lastUsage.TotalTokens = pr.Usage.TotalTokens
		s.haveUsage = true
		s.usageMu.Unlock()
	}

	// Text was streamed via session/update; engine aggregates EventText.
	// Keep the in-flight mark until after EventResult is queued so a text
	// chunk racing in from the read loop is not mistaken for out-of-turn
	// background output.
	s.emit(core.Event{
		Type:      core.EventResult,
		SessionID: sid,
		Done:      true,
	})
	s.promptInFlight.Add(-1)
	return nil
}

// attachmentID gives each structured attachment a stable id for the lifetime
// of its message (the contract requires id to be optional but unique per
// signal when present).
func attachmentID(messageID, kind string, index int) string {
	if messageID == "" {
		return fmt.Sprintf("att_%d_%s_%d", time.Now().UnixNano(), kind, index)
	}
	return fmt.Sprintf("%s:%s:%d", messageID, kind, index)
}

// saveImagesForPrompt writes inbound images to the same owner/message-scoped
// attachment directory as files and returns them as structured attachment
// signals. The text tail is kept for ACP agents that read prompt text only.
func (s *acpSession) saveImagesForPrompt(prompt, messageID, owner string, images []core.ImageAttachment) (string, []core.AttachmentMeta) {
	now := time.Now().UnixMilli()
	files := make([]core.FileAttachment, 0, len(images))
	for i, img := range images {
		ext := ".bin"
		switch img.MimeType {
		case "image/jpeg":
			ext = ".jpg"
		case "image/gif":
			ext = ".gif"
		case "image/webp":
			ext = ".webp"
		case "image/png", "":
			ext = ".png"
		}
		name := img.FileName
		if name == "" {
			name = fmt.Sprintf("img_%d_%d%s", now, i, ext)
		}
		files = append(files, core.FileAttachment{
			MimeType: img.MimeType,
			Data:     img.Data,
			FileName: name,
		})
	}
	saved := core.SaveAttachments(s.workDir, owner, messageID, files)
	if len(saved) == 0 {
		return prompt, nil
	}
	paths := make([]string, 0, len(saved))
	atts := make([]core.AttachmentMeta, 0, len(saved))
	for i, f := range saved {
		paths = append(paths, f.Path)
		atts = append(atts, core.AttachmentMeta{
			ID:        attachmentID(messageID, "image", i),
			Path:      f.Path,
			Filename:  f.Filename,
			MimeType:  f.MimeType,
			Size:      f.Size,
			MessageID: messageID,
			Kind:      "image",
		})
	}
	if prompt == "" {
		prompt = "User sent image(s)."
	}
	prompt = prompt + "\n\n(Image files saved locally: " + strings.Join(paths, ", ") + ")"
	return prompt, atts
}

// buildCCConnectMeta builds params._meta.cc_connect for one prompt. Returns
// nil when there is neither sender identity nor an attachment to signal.
func buildCCConnectMeta(sender core.SenderMeta, attachments []core.AttachmentMeta) map[string]any {
	block := map[string]any{}
	if sender.Platform != "" {
		sm := map[string]any{"platform": sender.Platform}
		if sender.SenderID != "" {
			sm["sender_id"] = sender.SenderID
		}
		if sender.UnionID != "" {
			sm["union_id"] = sender.UnionID
		}
		if sender.SenderName != "" {
			sm["sender_name"] = sender.SenderName
		}
		if sender.ChatID != "" {
			sm["chat_id"] = sender.ChatID
		}
		if sender.ThreadID != "" {
			sm["thread_id"] = sender.ThreadID
		}
		if sender.RootID != "" {
			sm["root_id"] = sender.RootID
		}
		if sender.MessageID != "" {
			sm["message_id"] = sender.MessageID
		}
		if len(sender.Mentions) > 0 {
			mentions := make([]map[string]any, 0, len(sender.Mentions))
			for _, m := range sender.Mentions {
				item := map[string]any{}
				if m.ID != "" {
					item["id"] = m.ID
				}
				if m.UnionID != "" {
					item["union_id"] = m.UnionID
				}
				if m.Name != "" {
					item["name"] = m.Name
				}
				if len(item) > 0 {
					mentions = append(mentions, item)
				}
			}
			if len(mentions) > 0 {
				sm["mentions"] = mentions
			}
		}
		block["sender"] = sm
	}
	if len(attachments) > 0 {
		list := make([]map[string]any, 0, len(attachments))
		for _, a := range attachments {
			item := map[string]any{"path": a.Path, "size": a.Size}
			if a.ID != "" {
				item["id"] = a.ID
			}
			if a.Filename != "" {
				item["filename"] = a.Filename
			}
			if a.MimeType != "" {
				item["mime_type"] = a.MimeType
			}
			if a.MessageID != "" {
				item["message_id"] = a.MessageID
			}
			if a.Kind != "" {
				item["kind"] = a.Kind
			}
			list = append(list, item)
		}
		block["attachments"] = list
	}
	if len(block) == 0 {
		return nil
	}
	return block
}

func (s *acpSession) RespondPermission(requestID string, result core.PermissionResult) error {
	if !s.alive.Load() {
		return fmt.Errorf("acp: session closed")
	}

	s.permMu.Lock()
	st, ok := s.permByID[requestID]
	if ok {
		delete(s.permByID, requestID)
	}
	s.permMu.Unlock()
	if !ok {
		return fmt.Errorf("acp: unknown permission request %q", requestID)
	}

	if st.Elicitation != nil {
		res := buildElicitationResponse(st.Elicitation, result)
		slog.Debug("acp: elicitation response", "request_id", requestID, "action", res["action"])
		return s.tr.respondSuccess(st.RPCID, res)
	}

	allow := strings.EqualFold(result.Behavior, "allow")
	optID := pickPermissionOptionID(allow, st.Options)
	if allow && optID == "" {
		slog.Warn("acp: allow requested but agent sent no options", "request_id", requestID)
		return s.tr.respondError(st.RPCID, -32603, "no permission options from agent")
	}
	res := buildPermissionResult(allow, optID)

	slog.Debug("acp: permission response", "request_id", requestID, "allow", allow, "option_id", optID)
	return s.tr.respondSuccess(st.RPCID, res)
}

func (s *acpSession) Events() <-chan core.Event {
	return s.events
}

func (s *acpSession) CurrentSessionID() string {
	return s.currentACPSessionID()
}

// CancelTurn sends an ACP session/cancel notification to abort the current
// turn while keeping the session alive. The agent should cancel the active
// LLM request and persist state, then wait for the next user message on the
// same connection. This is used by /stop instead of Close().
func (s *acpSession) CancelTurn() error {
	sid := s.currentACPSessionID()
	if sid == "" {
		return fmt.Errorf("acp: no active session to cancel")
	}
	if s.tr == nil {
		return fmt.Errorf("acp: transport not available")
	}
	slog.Debug("acp: cancelling current turn", "session_id", sid)
	return s.tr.sendNotification("session/cancel", map[string]any{
		"sessionId": sid,
	})
}

func (s *acpSession) Alive() bool {
	return s.alive.Load()
}

func (s *acpSession) Close() error {
	s.alive.Store(false)
	s.cancel()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		close(s.events)
	case <-time.After(8 * time.Second):
		slog.Warn("acp: close timed out waiting for I/O loop")
	}
	return nil
}

// summarizeACPToolInput extracts a human-readable summary from ACP tool rawInput.
func summarizeACPToolInput(kind string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	if len(m) == 0 {
		return ""
	}
	switch strings.ToLower(kind) {
	case "bash", "shell", "terminal", "execute":
		if cmd, ok := m["command"].(string); ok {
			if desc, ok := m["description"].(string); ok && desc != "" {
				return "# " + desc + "\n" + cmd
			}
			return cmd
		}
	case "read", "write", "edit":
		if fp, ok := m["file_path"].(string); ok {
			return fp
		}
		if fp, ok := m["path"].(string); ok {
			return fp
		}
	}
	// Fallback: try extracting command with description before formatting JSON.
	if cmd, ok := m["command"].(string); ok {
		if desc, ok := m["description"].(string); ok && desc != "" {
			return "# " + desc + "\n" + cmd
		}
		return cmd
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return string(b)
}
