package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/chenhg5/cc-connect/agent/internal/skillroots"
	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("codex", New)
}

// Agent drives OpenAI Codex CLI through exec or app-server.
//
// `codex exec` has no approval IPC, so approvals are not interactive on the
// exec backend. To get interactive approvals, switch to backend="app_server".
//
// Modes on the exec backend (maps to codex exec flags):
//   - "suggest":   --sandbox read-only       + approval_policy=never (no prompts)
//   - "auto-edit": --sandbox workspace-write + approval_policy=never (alias of full-auto)
//   - "full-auto": --sandbox workspace-write + approval_policy=never
//   - "yolo":      --dangerously-bypass-approvals-and-sandbox
var _ core.SessionModelStarter = (*Agent)(nil)

type Agent struct {
	workDir                string
	model                  string
	reasoningEffort        string
	mode                   string // "suggest" | "auto-edit" | "full-auto" | "yolo"
	backend                string // "exec" | "app_server"
	appServerURL           string
	permissionProfile      string
	codexHome              string
	systemPrompt           string
	goalAutoContinue       bool
	goalContinuationPrompt string
	goalContinuationLimit  int
	appendPrompt           string
	cmd                    string   // explicit CLI command; empty enables discovery
	cliExtraArgs           []string // extra args parsed from cmd after the binary
	providers              []core.ProviderConfig
	discoveredModels       []core.ModelOption // runtime API catalog for active custom provider; never persisted
	discoveryGen           uint64
	activeIdx              int      // -1 = no provider set
	configEnv              []string // env vars from [projects.agent.options.env] — persists across SetSessionEnv calls
	sessionEnv             []string
	mu                     sync.RWMutex
	ignoreSessionPrefixes  []string

	// requestUserInputTimeout is the app_server AskUserQuestion wait
	// (request_user_input_timeout_mins); always > 0 after New.
	requestUserInputTimeout time.Duration
	workspaceDependencies   workspaceDependenciesConfig
}

// New validates the Codex adapter options and resolves its CLI.
func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	model, _ := opts["model"].(string)
	reasoningEffort, _ := opts["reasoning_effort"].(string)
	mode, _ := opts["mode"].(string)
	backend, _ := opts["backend"].(string)
	appServerURL, _ := opts["app_server_url"].(string)
	codexHome, _ := opts["codex_home"].(string)
	systemPrompt, _ := opts["system_prompt"].(string)
	appendPrompt, _ := opts["append_system_prompt"].(string)
	goalAutoContinue, _ := opts["goal_auto_continue"].(bool)
	goalContinuationPrompt, _ := opts["goal_continuation_prompt"].(string)
	// Zero means unlimited; a positive value enables an explicit safety cap.
	goalContinuationLimit, err := parseGoalContinuationLimit(opts["goal_max_continuations"])
	if err != nil {
		return nil, err
	}
	if goalAutoContinue && goalContinuationLimit == 0 {
		slog.Warn("codex goal: unlimited automatic continuation enabled; set goal_max_continuations to a positive value to cap turns")
	}
	mode = normalizeMode(mode)
	backend = normalizeBackend(backend)
	appServerURL = normalizeAppServerURL(appServerURL)

	workspaceDependencies, _ := opts["workspace_dependencies"].(bool)
	workspaceRuntime, _ := opts["workspace_dependencies_runtime"].(string)
	if workspaceDependencies && (backend != "app_server" || appServerListenURL(appServerURL) != "") {
		return nil, fmt.Errorf("codex: workspace_dependencies requires backend=app_server with local stdio")
	}

	var permissionProfile string
	if raw, exists := opts["permission_profile"]; exists {
		var ok bool
		permissionProfile, ok = raw.(string)
		if !ok || strings.TrimSpace(permissionProfile) == "" {
			return nil, fmt.Errorf("codex: permission_profile must be a non-empty string")
		}
		permissionProfile = strings.TrimSpace(permissionProfile)
		if backend != "app_server" {
			return nil, fmt.Errorf("codex: permission_profile requires backend=app_server")
		}
	}

	requestUserInputTimeout := parseRequestUserInputTimeoutMins(opts["request_user_input_timeout_mins"])

	cmd, cliExtraArgs := core.ParseCmdOpts(opts, "")

	if cmd == "" {
		cmd = strings.TrimSpace(os.Getenv("CODEX_CLI_PATH"))
	}
	if _, err := resolveCodexExecutable(cmd); err != nil {
		return nil, fmt.Errorf("codex: CLI lookup failed (set cmd or install with npm install -g @openai/codex): %w", err)
	}

	// Parse project-level env from opts["env"] (set via [projects.agent.options.env] in config.toml).
	// Stored separately from runtime sessionEnv so SetSessionEnv calls cannot overwrite it.
	// MergeEnv semantics ensure these override any same-named keys inherited from os.Environ()
	// when the codex subprocess is spawned (e.g. user-scoped HTTPS_PROXY leaking into the agent).
	var configEnv []string
	if envMap, ok := opts["env"].(map[string]string); ok {
		for k, v := range envMap {
			configEnv = append(configEnv, k+"="+v)
		}
	} else if envMap, ok := opts["env"].(map[string]any); ok {
		for k, v := range envMap {
			if s, ok := v.(string); ok {
				configEnv = append(configEnv, k+"="+s)
			}
		}
	}

	return &Agent{
		goalAutoContinue:        goalAutoContinue,
		goalContinuationPrompt:  strings.TrimSpace(goalContinuationPrompt),
		goalContinuationLimit:   goalContinuationLimit,
		workDir:                 workDir,
		model:                   model,
		reasoningEffort:         normalizeReasoningEffort(reasoningEffort),
		mode:                    mode,
		backend:                 backend,
		appServerURL:            appServerURL,
		permissionProfile:       permissionProfile,
		codexHome:               strings.TrimSpace(codexHome),
		systemPrompt:            strings.TrimSpace(systemPrompt),
		appendPrompt:            strings.TrimSpace(appendPrompt),
		requestUserInputTimeout: requestUserInputTimeout,
		cmd:                     cmd,
		cliExtraArgs:            cliExtraArgs,
		configEnv:               configEnv,
		ignoreSessionPrefixes:   parseSessionFilterPrefixes(opts["session_filter"]),
		activeIdx:               -1,
		workspaceDependencies: workspaceDependenciesConfig{
			Enabled:     workspaceDependencies,
			RuntimeRoot: strings.TrimSpace(workspaceRuntime),
		},
	}, nil
}

// parseRequestUserInputTimeoutMins converts request_user_input_timeout_mins
// into a duration. Unset, non-positive, or unparseable values fall back to
// defaultRequestUserInputTimeout so existing configs keep the 5-minute wait.
func parseRequestUserInputTimeoutMins(raw any) time.Duration {
	if raw == nil {
		return defaultRequestUserInputTimeout
	}
	var mins int64
	ok := true
	switch v := raw.(type) {
	case int:
		mins = int64(v)
	case int64:
		mins = v
	case float64:
		mins = int64(v)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		mins, ok = n, err == nil
	default:
		ok = false
	}
	if !ok || mins <= 0 || mins > int64(math.MaxInt64/time.Minute) {
		slog.Warn("codex: invalid request_user_input_timeout_mins, using default",
			"value_type", fmt.Sprintf("%T", raw), "default_mins", int64(defaultRequestUserInputTimeout/time.Minute))
		return defaultRequestUserInputTimeout
	}
	return time.Duration(mins) * time.Minute
}

func parseGoalContinuationLimit(value any) (int, error) {
	var n int
	switch v := value.(type) {
	case nil:
		return 0, nil
	case int:
		n = v
	case int64:
		n = int(v)
	case uint64:
		n = int(v)
	case float64:
		n = int(v)
		if float64(n) != v {
			return 0, fmt.Errorf("codex: goal_max_continuations must be a non-negative integer")
		}
	default:
		return 0, fmt.Errorf("codex: goal_max_continuations must be a non-negative integer")
	}
	if n < 0 {
		return 0, fmt.Errorf("codex: goal_max_continuations must be a non-negative integer")
	}
	return n, nil
}

func normalizeBackend(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "app-server", "app_server", "appserver", "ws":
		return "app_server"
	default:
		return "exec"
	}
}

func normalizeAppServerURL(raw string) string {
	url := strings.TrimSpace(raw)
	if url == "" {
		// Default to the stdio transport: cc-connect's app_server backend
		// speaks JSON-RPC over the stdio pipes, and on codex 0.152+ a ws://
		// --listen value leaves stdio unresponsive (see #1781). Users who
		// need a WebSocket listener can still set app_server_url explicitly.
		return "stdio://"
	}
	if strings.EqualFold(url, "stdio") {
		return "stdio://"
	}
	return url
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto-edit", "autoedit", "auto_edit", "edit":
		return "auto-edit"
	case "full-auto", "fullauto", "full_auto", "auto":
		return "full-auto"
	case "yolo", "bypass", "dangerously-bypass":
		return "yolo"
	default:
		return "suggest"
	}
}

func normalizeReasoningEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "none", "off", "disabled", "disable":
		return "none"
	case "minimal", "min":
		return "minimal"
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "x-high", "extra-high", "extra_high", "very-high":
		return "xhigh"
	case "max", "maximum":
		return "max"
	case "ultra":
		return "ultra"
	default:
		return ""
	}
}

func (a *Agent) Name() string { return "codex" }

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workDir = dir
	slog.Info("codex: work_dir changed", "work_dir", dir)
}

func (a *Agent) GetWorkDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.workDir
}

func (a *Agent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
	slog.Info("codex: model changed", "model", model)
}

func (a *Agent) GetModel() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.resolvedModelLocked()
}

// resolvedModelLocked resolves the effective model for the active provider.
// For custom endpoints without a static model list, it lets workspace overrides
// validate against the active key's discovered catalog without mutating config.
func (a *Agent) resolvedModelLocked() string {
	providers, idx := a.providers, a.activeIdx
	if len(a.discoveredModels) > 0 && idx >= 0 && idx < len(providers) {
		p := providers[idx]
		if isCustomCodexEndpoint(p.BaseURL) && len(p.Models) == 0 {
			p.Models = a.discoveredModels
			providers, idx = []core.ProviderConfig{p}, 0
		}
	}
	model, _ := core.ResolveModelForProvider(providers, idx, a.model)
	return model
}

func (a *Agent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reasoningEffort = normalizeReasoningEffort(effort)
	slog.Info("codex: reasoning effort changed", "reasoning_effort", a.reasoningEffort)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	model := a.resolvedModelLocked()
	return core.EffectiveMiniMaxEffort(a.providers, a.activeIdx, model, a.reasoningEffort)
}

func (a *Agent) AvailableReasoningEfforts() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	model := a.resolvedModelLocked()
	if levels := core.MiniMaxM4ReasoningEfforts(a.providers, a.activeIdx, model); levels != nil {
		return levels
	}
	return []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}
}

func (a *Agent) configuredModels() []core.ModelOption {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return core.GetProviderModels(a.providers, a.activeIdx)
}

// isCustomCodexEndpoint reports whether baseURL points to a non-OpenAI endpoint.
func isCustomCodexEndpoint(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return false
	}
	return !strings.EqualFold(u.Hostname(), "api.openai.com")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func isRemoteCustomCodexEndpoint(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	return !strings.EqualFold(host, "api.openai.com") && !isLoopbackHost(host)
}

func providerExplicitAPIKey(p core.ProviderConfig) string {
	if k := strings.TrimSpace(p.APIKey); k != "" {
		return k
	}
	if p.Env != nil {
		if k := strings.TrimSpace(p.Env["OPENAI_API_KEY"]); k != "" {
			return k
		}
	}
	return ""
}

// discoverCustomProviderModels fetches /v1/models for an active custom-endpoint
// provider that has no explicit static model list. For picker calls it always
// refreshes so key-group changes are reflected; at session startup it only runs
// when a restored model override is not yet known.
func newCodexModelsHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (a *Agent) discoverCustomProviderModels(ctx context.Context, forSession bool) ([]core.ModelOption, bool) {
	a.mu.Lock()
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		a.mu.Unlock()
		return nil, false
	}
	p := a.providers[a.activeIdx]
	if !isCustomCodexEndpoint(p.BaseURL) || len(p.Models) > 0 {
		a.mu.Unlock()
		return nil, false
	}
	if len(core.GetMiniMaxProviderModels(a.providers, a.activeIdx, core.MiniMaxM4)) > 0 {
		a.mu.Unlock()
		return nil, false
	}
	if forSession {
		_, dropped := core.ResolveModelForProvider(a.providers, a.activeIdx, a.model)
		if !dropped || len(a.discoveredModels) > 0 {
			a.mu.Unlock()
			return nil, true
		}
	}
	apiKey := providerExplicitAPIKey(p)
	allowNoKey := !isRemoteCustomCodexEndpoint(p.BaseURL)
	a.discoveryGen++
	generation := a.discoveryGen
	a.mu.Unlock()

	if apiKey == "" && !allowNoKey {
		a.mu.Lock()
		if generation == a.discoveryGen {
			a.discoveredModels = nil
		}
		a.mu.Unlock()
		return nil, true
	}

	models := requestCodexModels(ctx, newCodexModelsHTTPClient(), p.BaseURL, apiKey, allowNoKey)
	a.mu.Lock()
	defer a.mu.Unlock()
	if generation != a.discoveryGen {
		// A provider change, key rotation or newer lookup superseded this one.
		return nil, true
	}
	a.discoveredModels = slices.Clone(models)
	return models, true
}

func (a *Agent) AvailableModels(ctx context.Context) []core.ModelOption {
	return a.AvailableModelsWithEnv(ctx, nil)
}

// AvailableModelsWithEnv lists available Codex models using optional
// per-session env overrides without mutating shared Agent state.
func (a *Agent) AvailableModelsWithEnv(ctx context.Context, sessionEnv []string) []core.ModelOption {
	a.mu.RLock()
	minimaxModels := core.GetMiniMaxProviderModels(a.providers, a.activeIdx, core.MiniMaxM4)
	codexHome := a.effectiveCodexHomeLocked(sessionEnv)
	a.mu.RUnlock()
	if len(minimaxModels) > 0 {
		return minimaxModels
	}
	if models := a.configuredModels(); len(models) > 0 {
		return models
	}
	// Custom remote endpoints with no static list must query their own catalog
	// rather than leaking unrelated models from a local CLI account or cache.
	if models, handled := a.discoverCustomProviderModels(ctx, false); handled {
		return models
	}
	if models, err := a.loadModelsFromCLIWithEnv(ctx, sessionEnv); err == nil && len(models) > 0 {
		return models
	} else if err != nil {
		slog.Debug("codex: native model discovery failed; using fallback", "error", err)
	}
	if models := readCodexModelCatalogForHome(codexHome); len(models) > 0 {
		return models
	}
	if models := a.fetchModelsFromAPIWithEnv(ctx, sessionEnv); len(models) > 0 {
		return models
	}
	if models := readCodexCachedModelsForHome(codexHome); len(models) > 0 {
		return models
	}
	return defaultCodexModels()
}

func defaultCodexModels() []core.ModelOption {
	return []core.ModelOption{
		{Name: "gpt-6.1-sol", Desc: "GPT-6.1 Sol (latest Sol model)"},
		{Name: "gpt-6-astra", Desc: "GPT-6 Astra"},
		{Name: "gpt-6-sol", Desc: "GPT-6 Sol"},
		{Name: "gpt-6-luna", Desc: "GPT-6 Luna"},
		{Name: "gpt-5.6-sol", Desc: "GPT-5.6 Sol (previous generation)"},
		{Name: "gpt-5.6-terra", Desc: "GPT-5.6 Terra (balanced everyday Codex work)"},
		{Name: "gpt-5.6-luna", Desc: "GPT-5.6 Luna (fast, efficient GPT-5.6 model)"},
		{Name: "gpt-5.6", Desc: "GPT-5.6 (previous model family)"},
		{Name: "gpt-5.5", Desc: "GPT-5.5 (previous frontier Codex model)"},
		{Name: "gpt-5.4", Desc: "GPT-5.4 (frontier Codex model)"},
		{Name: "gpt-5.4-mini", Desc: "GPT-5.4 Mini (fast Codex model)"},
		{Name: "gpt-5.3-codex-spark", Desc: "GPT-5.3 Codex Spark (fast text-only iteration)"},
		{Name: "o4-mini", Desc: "O4 Mini (fast reasoning)"},
		{Name: "o3", Desc: "O3 (most capable reasoning)"},
		{Name: "gpt-4.1", Desc: "GPT-4.1 (balanced)"},
		{Name: "gpt-4.1-mini", Desc: "GPT-4.1 Mini (fast)"},
		{Name: "gpt-4.1-nano", Desc: "GPT-4.1 Nano (fastest)"},
		{Name: "codex-mini-latest", Desc: "Codex Mini (code-optimized)"},
	}
}

// nonChatSubstrings identifies non chat/completion modalities returned by
// GET /v1/models that must not appear in the codex /model chooser.
var nonChatSubstrings = []string{
	"embedding", "whisper", "tts", "moderation", "dall-e",
	"realtime", "transcribe", "search-preview", "image",
	"audio-preview",
}

// isCodexChatModel reports whether an OpenAI-compatible model ID names a
// chat/completion model that Codex CLI can drive. Used to filter the
// /v1/models response into the /model command suggestion list.
//
// Rules (case-insensitive):
//   - Reject any ID containing a non-chat modality substring (embedding,
//     whisper, tts, dall-e, audio-preview, realtime, transcribe, moderation,
//     image, search-preview).
//   - Accept known chat family prefixes: gpt-*, chatgpt-*, codex-*, o1-*,
//     o3-*, o4-*, o5-*.
//   - Accept bare reasoning family IDs: o1 / o3 / o4 / o5.
//
// Uses pattern matching rather than a static allowlist so new frontier models
// (gpt-5.x, gpt-6, o5-*, codex-*, etc.) are picked up automatically.
func isCodexChatModel(id string) bool {
	if id == "" {
		return false
	}
	lower := strings.ToLower(id)
	for _, s := range nonChatSubstrings {
		if strings.Contains(lower, s) {
			return false
		}
	}
	name := lower
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		name = lower[idx+1:]
	}
	if name == "" {
		return false
	}
	switch {
	case strings.HasPrefix(name, "gpt-"),
		strings.HasPrefix(name, "chatgpt-"),
		strings.HasPrefix(name, "codex-"),
		strings.HasPrefix(name, "o1-"),
		strings.HasPrefix(name, "o3-"),
		strings.HasPrefix(name, "o4-"),
		strings.HasPrefix(name, "o5-"):
		return true
	}
	switch name {
	case "o1", "o3", "o4", "o5":
		return true
	}
	return false
}

func (a *Agent) fetchModelsFromAPI(ctx context.Context) []core.ModelOption {
	return a.fetchModelsFromAPIWithEnv(ctx, nil)
}

func (a *Agent) fetchModelsFromAPIWithEnv(ctx context.Context, sessionEnv []string) []core.ModelOption {
	a.mu.Lock()
	apiKey := ""
	baseURL := ""
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		apiKey = a.providers[a.activeIdx].APIKey
		baseURL = a.providers[a.activeIdx].BaseURL
	}
	env := append([]string(nil), a.configEnv...)
	env = append(env, a.effectiveSessionEnvLocked(sessionEnv)...)
	a.mu.Unlock()

	if apiKey == "" {
		apiKey = getenvFromList(env, "OPENAI_API_KEY")
	}
	if apiKey == "" {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	if apiKey == "" {
		return nil
	}
	if baseURL == "" {
		baseURL = getenvFromList(env, "OPENAI_BASE_URL")
	}
	if baseURL == "" {
		baseURL = os.Getenv("OPENAI_BASE_URL")
	}
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	return requestCodexModels(ctx, newCodexModelsHTTPClient(), baseURL, apiKey, false)
}

func requestCodexModels(ctx context.Context, client *http.Client, baseURL, apiKey string, allowEmptyKey bool) []core.ModelOption {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" && !allowEmptyKey {
		return nil
	}
	baseURL = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(baseURL), "/"), "/v1")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/models", nil)
	if err != nil {
		return nil
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		slog.Debug("codex: failed to fetch models", "error", err)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result); err != nil {
		return nil
	}

	var models []core.ModelOption
	seen := make(map[string]bool)
	for _, m := range result.Data {
		if !seen[m.ID] && isCodexChatModel(m.ID) {
			seen[m.ID] = true
			models = append(models, core.ModelOption{Name: m.ID})
		}
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	return models
}

func readCodexCachedModels() []core.ModelOption {
	return readCodexCachedModelsForHome("")
}

func readCodexCachedModelsForHome(codexHome string) []core.ModelOption {
	if strings.TrimSpace(codexHome) == "" {
		codexHome, _ = resolveCodexHome(nil)
	}
	if codexHome == "" {
		return nil
	}
	path := filepath.Join(codexHome, "models_cache.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseCodexModelsJSON(b)
}

// parseCodexModelsJSON parses a Codex models JSON file (model_catalog.json
// or models_cache.json) into a deduplicated, filtered slice of ModelOption.
// It is shared by readCodexCachedModels and readCodexModelCatalog.
func parseCodexModelsJSON(data []byte) []core.ModelOption {
	var payload struct {
		Models []struct {
			Slug           string `json:"slug"`
			DisplayName    string `json:"display_name"`
			Description    string `json:"description"`
			Visibility     string `json:"visibility"`
			SupportedInAPI bool   `json:"supported_in_api"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}

	var models []core.ModelOption
	seen := make(map[string]struct{}, len(payload.Models))
	for _, m := range payload.Models {
		name := strings.TrimSpace(m.Slug)
		if name == "" {
			name = strings.TrimSpace(m.DisplayName)
		}
		if name == "" {
			continue
		}
		if m.Visibility != "" && m.Visibility != "list" {
			continue
		}
		if !m.SupportedInAPI {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, core.ModelOption{
			Name: name,
			Desc: strings.TrimSpace(m.Description),
		})
	}
	return models
}

// readCodexModelCatalog reads $CODEX_HOME/config.toml to find the
// model_catalog_json setting, then reads and parses that JSON file.
// This is the authoritative source of model metadata for Codex CLI,
// maintained by the Codex distribution itself.
func readCodexModelCatalog() []core.ModelOption {
	return readCodexModelCatalogForHome("")
}

func readCodexModelCatalogForHome(codexHome string) []core.ModelOption {
	if strings.TrimSpace(codexHome) == "" {
		codexHome, _ = resolveCodexHome(nil)
	}
	if codexHome == "" {
		return nil
	}

	// Parse CODEX_HOME/config.toml to find model_catalog_json path
	cfgPath := filepath.Join(codexHome, "config.toml")
	var cfg struct {
		ModelCatalogJSON string `toml:"model_catalog_json"`
	}
	if _, err := toml.DecodeFile(cfgPath, &cfg); err != nil {
		slog.Debug("codex: failed to read config.toml for model_catalog_json", "error", err)
		return nil
	}
	if cfg.ModelCatalogJSON == "" {
		return nil
	}

	// Expand ~ and resolve relative paths against CODEX_HOME
	catalogPath := cfg.ModelCatalogJSON
	switch {
	case strings.HasPrefix(catalogPath, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			slog.Debug("codex: cannot resolve home dir for model_catalog_json", "error", err)
			return nil
		}
		catalogPath = filepath.Join(home, catalogPath[2:])
	case catalogPath == "~":
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		catalogPath = home
	case !filepath.IsAbs(catalogPath):
		catalogPath = filepath.Join(codexHome, catalogPath)
	}

	b, err := os.ReadFile(catalogPath)
	if err != nil {
		slog.Debug("codex: failed to read model_catalog_json", "path", catalogPath, "error", err)
		return nil
	}

	models := parseCodexModelsJSON(b)
	if models == nil {
		slog.Debug("codex: failed to parse model_catalog_json", "path", catalogPath)
	}
	return models
}
func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = env
}

func (a *Agent) effectiveSessionEnvLocked(sessionEnv []string) []string {
	if sessionEnv != nil {
		return append([]string(nil), sessionEnv...)
	}
	return append([]string(nil), a.sessionEnv...)
}

func (a *Agent) effectiveCodexHomeLocked(sessionEnv []string) string {
	codexHome := resolveEffectiveCodexHome(a.effectiveSessionEnvLocked(sessionEnv), a.codexHome)
	if codexHome == "" {
		codexHome = getenvFromList(a.configEnv, "CODEX_HOME")
	}
	return codexHome
}

func resolveEffectiveCodexHome(sessionEnv []string, configured string) string {
	if override := getenvFromList(sessionEnv, "CODEX_HOME"); override != "" {
		return override
	}
	return strings.TrimSpace(configured)
}

func applyExplicitCodexHome(env []string, codexHome string) []string {
	out := append([]string(nil), env...)
	if home := strings.TrimSpace(codexHome); home != "" {
		return core.MergeEnv(out, []string{"CODEX_HOME=" + home})
	}
	return out
}

// StartSession starts or resumes a session using the configured backend and permissions.
func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, "", nil)
}

// StartSessionWithModel starts or resumes a session with a per-session model
// override (model_scope = "session") without changing the agent default or
// the active provider.
func (a *Agent) StartSessionWithModel(ctx context.Context, sessionID, model string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), nil)
}

// StartSessionWithEnv starts or resumes a session with explicit per-session env
// overrides without mutating shared Agent state.
func (a *Agent) StartSessionWithEnv(ctx context.Context, sessionID string, sessionEnv []string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, "", sessionEnv)
}

// StartSessionWithModelAndEnv starts or resumes a session with both a
// per-session model override and explicit per-session env overrides without
// mutating shared Agent state.
func (a *Agent) StartSessionWithModelAndEnv(ctx context.Context, sessionID, model string, sessionEnv []string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), sessionEnv)
}

func (a *Agent) startSession(ctx context.Context, sessionID, modelOverride string, sessionEnv []string) (core.AgentSession, error) {
	if modelOverride == "" {
		a.discoverCustomProviderModels(ctx, true)
	}
	a.mu.Lock()
	mode := a.mode
	model := a.resolvedModelLocked()
	reasoningEffort := core.EffectiveMiniMaxEffort(a.providers, a.activeIdx, model, a.reasoningEffort)
	backend := a.backend
	appServerURL := a.appServerURL
	permissionProfile := a.permissionProfile
	systemPrompt := a.systemPrompt
	appendPrompt := a.appendPrompt
	goalAutoContinue, goalPrompt, goalLimit := a.goalAutoContinue, a.goalContinuationPrompt, a.goalContinuationLimit
	requestUserInputTimeout := a.requestUserInputTimeout
	workspaceDependencies := a.workspaceDependencies
	cliBin := a.cmd
	cliExtraArgs := a.cliExtraArgs
	workDir := a.workDir
	// Order matters for MergeEnv override semantics (later wins):
	//   1. configEnv — static env from [projects.agent.options.env]
	//   2. providerEnv — per-provider keys (OPENAI_API_KEY etc.)
	//   3. sessionEnv — per-session / runtime overrides
	extraEnv := append([]string(nil), a.configEnv...)
	extraEnv = append(extraEnv, a.providerEnvLocked()...)
	activeSessionEnv := a.effectiveSessionEnvLocked(sessionEnv)
	extraEnv = append(extraEnv, activeSessionEnv...)
	codexHome := a.effectiveCodexHomeLocked(sessionEnv)
	providerCodexHome := codexHome
	if providerCodexHome == "" {
		providerCodexHome = getenvFromList(extraEnv, "CODEX_HOME")
	}
	var activeProvName, baseURL, providerExplicitKey string
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		activeProvName = a.providers[a.activeIdx].Name
		baseURL = a.providers[a.activeIdx].BaseURL
		providerExplicitKey = providerExplicitAPIKey(a.providers[a.activeIdx])
	}
	if modelOverride != "" {
		model = modelOverride
	}
	provName, provAPIKey, provWireAPI, provHeaders := a.activeProviderCodexConfig()
	a.mu.Unlock()

	// Keep existing keyless remote custom-endpoint setups working while logging
	// a clear migration warning; model discovery above still avoids sending
	// ambient host credentials to remote /v1/models endpoints.
	if isRemoteCustomCodexEndpoint(baseURL) && providerExplicitKey == "" {
		label := provName
		if label == "" {
			label = activeProvName
		}
		slog.Warn("codex: remote custom provider has no explicit api_key; relying on ambient OPENAI_API_KEY or auth.json is deprecated — set api_key or env.OPENAI_API_KEY on the provider entry",
			"provider", label, "base_url", core.RedactURL(baseURL))
	}
	if provName != "" {
		if err := ensureCodexProviderConfig(providerCodexHome, provName, baseURL, provWireAPI, provHeaders); err != nil {
			slog.Warn("codex: failed to write provider config", "provider", provName, "error", err)
		}
		if err := ensureCodexAuth(providerCodexHome, provAPIKey); err != nil {
			slog.Warn("codex: failed to write auth.json", "provider", provName, "error", err)
		}
	}

	if backend == "app_server" {
		return newAppServerSession(ctx, cliBin, cliExtraArgs, appServerURL, workDir, model, reasoningEffort, mode, sessionID, baseURL, provName, extraEnv, codexHome, systemPrompt, appendPrompt, permissionProfile, requestUserInputTimeout, workspaceDependencies)
	}
	extraEnv = applyExplicitCodexHome(extraEnv, codexHome)

	return newCodexSession(ctx, cliBin, cliExtraArgs, workDir, model, reasoningEffort, mode, sessionID, baseURL, extraEnv, provName, systemPrompt, appendPrompt, goalContinuationOptions{Enabled: goalAutoContinue, Prompt: goalPrompt, Limit: goalLimit})
}

func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	return a.ListSessionsWithEnv(ctx, nil)
}

// ListSessionsWithEnv lists Codex sessions under the CODEX_HOME resolved from
// optional per-session env overrides.
func (a *Agent) ListSessionsWithEnv(_ context.Context, env []string) ([]core.AgentSessionInfo, error) {
	a.mu.RLock()
	codexHome := a.effectiveCodexHomeLocked(env)
	workDir := a.workDir
	ignorePrefixes := append([]string(nil), a.ignoreSessionPrefixes...)
	a.mu.RUnlock()
	return listCodexSessions(workDir, codexHome, ignorePrefixes)
}

func (a *Agent) GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]core.HistoryEntry, error) {
	return a.GetSessionHistoryWithEnv(ctx, sessionID, limit, nil)
}

// GetSessionHistoryWithEnv reads a Codex session transcript under the
// CODEX_HOME resolved from optional per-session env overrides.
func (a *Agent) GetSessionHistoryWithEnv(_ context.Context, sessionID string, limit int, env []string) ([]core.HistoryEntry, error) {
	a.mu.RLock()
	codexHome := a.effectiveCodexHomeLocked(env)
	ignorePrefixes := append([]string(nil), a.ignoreSessionPrefixes...)
	a.mu.RUnlock()
	return getSessionHistory(sessionID, codexHome, limit, ignorePrefixes)
}

func (a *Agent) DeleteSession(ctx context.Context, sessionID string) error {
	return a.DeleteSessionWithEnv(ctx, sessionID, nil)
}

// DeleteSessionWithEnv removes a Codex session file under the CODEX_HOME
// resolved from optional per-session env overrides.
func (a *Agent) DeleteSessionWithEnv(_ context.Context, sessionID string, env []string) error {
	a.mu.RLock()
	codexHome := a.effectiveCodexHomeLocked(env)
	a.mu.RUnlock()
	path := findSessionFile(sessionID, codexHome)
	if path == "" {
		return fmt.Errorf("session file not found: %s", sessionID)
	}
	return os.Remove(path)
}

func (a *Agent) Stop() error { return nil }

// SetMode changes the approval mode for future sessions.
func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizeMode(mode)
	slog.Info("codex: approval mode changed", "mode", a.mode)
}

func (a *Agent) GetMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

// WorkspaceAgentOptions preserves backend and permission settings for derived workspaces.
func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{
		"mode":    a.mode,
		"backend": a.backend,
	}
	if a.cmd != "" {
		opts["cmd"] = append([]string{a.cmd}, a.cliExtraArgs...)
	}
	if a.model != "" {
		opts["model"] = a.model
	}
	if a.reasoningEffort != "" {
		opts["reasoning_effort"] = a.reasoningEffort
	}
	if a.appServerURL != "" {
		opts["app_server_url"] = a.appServerURL
	}
	if a.permissionProfile != "" {
		opts["permission_profile"] = a.permissionProfile
	}
	if a.codexHome != "" {
		opts["codex_home"] = a.codexHome
	}
	if a.goalAutoContinue {
		opts["goal_auto_continue"] = true
	}
	if a.goalContinuationPrompt != "" {
		opts["goal_continuation_prompt"] = a.goalContinuationPrompt
	}
	if a.goalContinuationLimit > 0 {
		opts["goal_max_continuations"] = a.goalContinuationLimit
	}
	if a.requestUserInputTimeout > 0 && a.requestUserInputTimeout != defaultRequestUserInputTimeout {
		opts["request_user_input_timeout_mins"] = int64(a.requestUserInputTimeout / time.Minute)
	}
	if a.workspaceDependencies.Enabled {
		opts["workspace_dependencies"] = true
	}
	if a.workspaceDependencies.RuntimeRoot != "" {
		opts["workspace_dependencies_runtime"] = a.workspaceDependencies.RuntimeRoot
	}
	return opts
}

// ── SkillProvider implementation ──────────────────────────────

func (a *Agent) SkillDirs() []string {
	return a.SkillDirsWithEnv(nil)
}

// SkillDirsWithEnv resolves Codex skill directories using optional per-session
// env overrides.
func (a *Agent) SkillDirsWithEnv(env []string) []string {
	a.mu.RLock()
	workDir := a.workDir
	codexHome := a.effectiveCodexHomeLocked(env)
	a.mu.RUnlock()
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		absDir = workDir
	}
	return codexSkillDirs(absDir, codexHome)
}

// ── ContextCompressor implementation ──────────────────────────

// CompressCommand returns "" because Codex native slash commands (/compact, /clear)
// are not reliably executed in exec/resume mode — they may be treated as plain text.
// See: https://github.com/chenhg5/cc-connect/issues/378
func (a *Agent) CompressCommand() string { return "" }

func codexSkillDirs(workDir, explicitCodexHome string) []string {
	homeDir, _ := os.UserHomeDir()
	codexHome := strings.TrimSpace(explicitCodexHome)
	if codexHome == "" {
		codexHome = strings.TrimSpace(os.Getenv("CODEX_HOME"))
	}
	if codexHome == "" && homeDir != "" {
		codexHome = filepath.Join(homeDir, ".codex")
	}

	projectDirs := walkUpCodexProjectSkillDirs(workDir, homeDir)
	userDirs := make([]string, 0, 4)
	if codexHome != "" {
		userDirs = append(userDirs,
			filepath.Join(codexHome, "skills"),
			filepath.Join(codexHome, "skills", ".system"),
		)
		userDirs = append(userDirs, skillroots.Find(filepath.Join(codexHome, "plugins"))...)
	}
	if homeDir != "" {
		userDirs = append(userDirs,
			filepath.Join(homeDir, ".agents", "skills"),
		)
	}
	return uniqueCodexSkillDirs(append(projectDirs, userDirs...))
}

func walkUpCodexProjectSkillDirs(workDir, homeDir string) []string {
	current := filepath.Clean(workDir)
	homeDir = filepath.Clean(homeDir)
	stopAt := findCodexProjectRoot(current)

	var dirs []string
	for {
		if homeDir != "" && sameCodexPath(current, homeDir) {
			break
		}
		dirs = append(dirs,
			filepath.Join(current, ".agents", "skills"),
			filepath.Join(current, ".codex", "skills"),
		)
		if stopAt != "" && sameCodexPath(current, stopAt) {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return uniqueCodexSkillDirs(dirs)
}

func findCodexProjectRoot(start string) string {
	current := filepath.Clean(start)
	for {
		for _, marker := range []string{".git", ".jj"} {
			if _, err := os.Stat(filepath.Join(current, marker)); err == nil {
				return current
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func sameCodexPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return normalizeCodexPathForCompare(a) == normalizeCodexPathForCompare(b)
}

// normalizeCodexPathForCompare unifies separators and folds case only for
// Windows paths: on a Windows runtime, or for paths that clearly are Windows
// paths (a drive letter like "D:" or a UNC "\\server\share" prefix). On POSIX a
// backslash is a legal filename character, so other paths are only cleaned
// and compared exactly: /srv/a\b and /srv/a/b, or /srv/Proj and /srv/proj,
// stay different directories.
func normalizeCodexPathForCompare(path string) string {
	if runtime.GOOS != "windows" && !isWindowsStylePath(path) {
		return filepath.Clean(path)
	}
	return strings.ToLower(filepath.ToSlash(filepath.Clean(strings.ReplaceAll(path, "\\", "/"))))
}

func isWindowsStylePath(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	if len(path) >= 2 && path[1] == ':' && (len(path) == 2 || path[2] == '/' || path[2] == '\\') {
		c := path[0]
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	return false
}

func uniqueCodexSkillDirs(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		clean := filepath.Clean(path)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// ── MemoryFileProvider implementation ─────────────────────────

func (a *Agent) ProjectMemoryFile() string {
	absDir, err := filepath.Abs(a.workDir)
	if err != nil {
		absDir = a.workDir
	}
	return filepath.Join(absDir, "AGENTS.md")
}

func (a *Agent) GlobalMemoryFile() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(homeDir, ".codex")
	}
	return filepath.Join(codexHome, "AGENTS.md")
}

// ── ProviderSwitcher implementation ──────────────────────────

func (a *Agent) SetProviders(providers []core.ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = providers
	a.resetDiscoveredModelsLocked()
}

func (a *Agent) resetDiscoveredModelsLocked() {
	a.discoveryGen++
	a.discoveredModels = nil
}

func (a *Agent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if name == "" {
		a.resetDiscoveredModelsLocked()
		a.activeIdx = -1
		slog.Info("codex: provider cleared")
		return true
	}
	for i, p := range a.providers {
		if p.Name == name {
			if i != a.activeIdx {
				a.resetDiscoveredModelsLocked()
			}
			a.activeIdx = i
			slog.Info("codex: provider switched", "provider", name)
			return true
		}
	}
	return false
}

func (a *Agent) GetActiveProvider() *core.ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	p := a.providers[a.activeIdx]
	return &p
}

func (a *Agent) ListProviders() []core.ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := make([]core.ProviderConfig, len(a.providers))
	copy(result, a.providers)
	return result
}

func (a *Agent) providerEnvLocked() []string {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	p := a.providers[a.activeIdx]
	var env []string
	if p.APIKey != "" {
		env = append(env, "OPENAI_API_KEY="+p.APIKey)
	}
	if p.BaseURL != "" {
		env = append(env, "OPENAI_BASE_URL="+p.BaseURL)
	}
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	return env
}

// activeProviderCodexConfig returns Codex-specific config for the active provider.
// Returns non-empty name when the provider has codex config (wire_api, headers)
// OR when it has a BaseURL (third-party provider needing auth.json).
func (a *Agent) activeProviderCodexConfig() (name string, apiKey string, wireAPI string, headers map[string]string) {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return
	}
	p := a.providers[a.activeIdx]
	explicitKey := providerExplicitAPIKey(p)
	hasCodexConfig := p.CodexWireAPI != "" || len(p.CodexHTTPHeaders) > 0
	isThirdParty := p.BaseURL != "" && explicitKey != ""
	if !hasCodexConfig && !isThirdParty {
		return
	}
	return p.Name, explicitKey, p.CodexWireAPI, p.CodexHTTPHeaders
}

// PermissionModes returns the supported codex permission modes.
//
// Behavior depends on backend:
//   - exec backend (default): codex exec has no approval IPC, so all modes run
//     with approval_policy=never. Sandbox tier is what controls access. The
//     "suggest" label refers to the *intent* (read-only safety) — the CLI does
//     not pop interactive approval prompts on this backend.
//   - app_server backend: "suggest" enables real interactive approval requests
//     (execCommandApproval / applyPatchApproval / permissionsApproval).
//
// Note: auto-edit and full-auto produce the same flags on the exec backend
// (codex CLI has no separate "ask for shell only" mode); auto-edit is kept as
// an alias for backward compatibility with existing user configs.
func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "suggest", Name: "Suggest", NameZh: "建议",
			Desc:   "Read-only sandbox; on exec backend no prompts, on app_server backend asks for every tool call",
			DescZh: "只读沙箱；exec 后端不弹审批，app_server 后端每次工具调用都会询问"},
		{Key: "auto-edit", Name: "Auto Edit", NameZh: "自动编辑",
			Desc:   "Workspace-write sandbox, no approval prompts (alias of Full Auto)",
			DescZh: "工作区可写沙箱，不弹审批（等同于全自动）"},
		{Key: "full-auto", Name: "Full Auto", NameZh: "全自动",
			Desc:   "Workspace-write sandbox, no approval prompts",
			DescZh: "工作区可写沙箱，不弹审批"},
		{Key: "yolo", Name: "YOLO", NameZh: "YOLO 模式",
			Desc:   "Bypass all approvals and sandbox (DANGEROUS)",
			DescZh: "跳过所有审批和沙箱（危险）"},
	}
}
