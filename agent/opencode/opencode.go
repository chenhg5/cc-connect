package opencode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("opencode", New)
}

// defaultOpencodeBin is used when a project does not configure its own cmd.
const defaultOpencodeBin = "opencode"

// Agent drives the OpenCode CLI in headless mode using `opencode run --format json`.
//
// Modes:
//   - "default": standard mode
//   - "yolo":    auto mode (uses the permission flag supported by the installed CLI)
type Agent struct {
	workDir              string
	model                string
	variant              string // passed as --variant (model variant / reasoning effort)
	mode                 string
	transport            string        // "run" (default) or "server" — see server_session.go
	stallTimeout         time.Duration // server transport: silence before a turn is aborted (0 = default, negative = off)
	serverIdleTTL        time.Duration // server transport: how long a released server is kept (0 = default, negative = off)
	cmd                  string        // CLI binary name, default "opencode"
	cliExtraArgs         []string      // extra args from cmd after the binary name
	configEnv            []string      // env vars from [projects.agent.options.env]
	agentName            string        // passed as --agent to opencode (for plugin-defined agents)
	providers            []core.ProviderConfig
	activeIdx            int
	sessionEnv           []string
	modelCachePath       string
	persistentModelCache *opencodePersistentModelCache
	refreshingModelCache bool
	stopped              bool           // set by Stop; refuses new background refreshes
	refreshWg            sync.WaitGroup // tracks in-flight background model-cache refresh goroutines
	mu                   sync.RWMutex
}

type opencodePersistentModelCache struct {
	Models      []core.ModelOption `json:"models"`
	UpdatedAt   time.Time          `json:"updated_at"`
	ProviderKey string             `json:"provider_key,omitempty"`
	ContextKey  string             `json:"context_key,omitempty"`
}

type opencodeModelDiscoverySnapshot struct {
	cmd         string
	workDir     string
	providerEnv []string
	providerKey string
	cachePath   string
}

func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	model, _ := opts["model"].(string)
	variant, _ := opts["variant"].(string)
	if strings.TrimSpace(variant) == "" {
		variant, _ = opts["reasoning_effort"].(string)
		variant = normalizeOpencodeReasoningEffort(variant)
	} else {
		variant = normalizeVariant(variant)
	}
	mode, _ := opts["mode"].(string)
	mode = normalizeMode(mode)
	transport, _ := opts["opencode_transport"].(string)
	transport = strings.ToLower(strings.TrimSpace(transport))
	switch transport {
	case "", opencodeTransportRun:
		transport = opencodeTransportRun
	case opencodeTransportServer:
	default:
		return nil, fmt.Errorf("opencode: unknown opencode_transport %q (want %q or %q)", transport, opencodeTransportRun, opencodeTransportServer)
	}
	stallTimeout, err := parseStallTimeout(opts["opencode_stall_timeout"])
	if err != nil {
		return nil, err
	}
	serverIdleTTL, err := parseServerIdleTTL(opts["opencode_server_idle_ttl"])
	if err != nil {
		return nil, err
	}
	cmd, extraArgs := core.ParseCmdOpts(opts, defaultOpencodeBin)
	agentName, _ := opts["agent"].(string) // --agent flag for plugin-defined agents (#1210)
	ccDataDir, _ := opts["cc_data_dir"].(string)
	ccProject, _ := opts["cc_project"].(string)
	modelCachePath := opencodeProjectModelCachePath(ccDataDir, ccProject)
	persistentModelCache, err := loadOpencodePersistentModelCache(modelCachePath)
	if err != nil {
		slog.Warn("opencode: load persistent model cache failed", "path", modelCachePath, "err", err)
	}

	if _, err := exec.LookPath(cmd); err != nil {
		return nil, fmt.Errorf("opencode: %q CLI not found in PATH, install from: https://opencode.ai/download", cmd)
	}

	return &Agent{
		workDir:              workDir,
		model:                model,
		variant:              variant,
		mode:                 mode,
		transport:            transport,
		stallTimeout:         stallTimeout,
		serverIdleTTL:        serverIdleTTL,
		cmd:                  cmd,
		cliExtraArgs:         extraArgs,
		configEnv:            core.ParseConfigEnv(opts),
		agentName:            agentName,
		activeIdx:            -1,
		modelCachePath:       modelCachePath,
		persistentModelCache: persistentModelCache,
	}, nil
}

func (a *Agent) SetReasoningEffort(effort string) {
	if strings.TrimSpace(effort) == "" {
		a.mu.Lock()
		a.variant = ""
		a.mu.Unlock()
		slog.Info("opencode: variant cleared")
		return
	}
	normalized := normalizeOpencodeReasoningEffort(effort)
	if normalized == "" {
		slog.Warn("opencode: ignoring unknown reasoning effort", "reasoning_effort", effort)
		return
	}
	a.mu.Lock()
	a.variant = normalized
	a.mu.Unlock()
	slog.Info("opencode: variant changed", "variant", normalized)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.variant
}

// AvailableReasoningEfforts lists the levels /reasoning may switch to. OpenCode
// only honours a variant on a model it already knows, so an agent that lets
// OpenCode pick its own default model has no variant to switch.
func (a *Agent) AvailableReasoningEfforts() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.hasConfiguredModelLocked() {
		return nil
	}
	return append([]string(nil), opencodeReasoningEfforts...)
}

func opencodeProjectModelCachePath(dataDir, project string) string {
	if dataDir == "" || project == "" {
		return ""
	}
	prefix := sanitizeProjectCacheComponent(project)
	if prefix == "" {
		prefix = "project"
	}
	hash := sha256.Sum256([]byte(project))
	fileName := fmt.Sprintf("%s-%s.opencode-models.json", prefix, hex.EncodeToString(hash[:8]))
	return filepath.Join(dataDir, "projects", fileName)
}

func sanitizeProjectCacheComponent(project string) string {
	project = strings.TrimSpace(strings.ToLower(project))
	if project == "" {
		return ""
	}

	var b strings.Builder
	b.Grow(len(project))
	lastDash := false
	for _, r := range project {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func loadOpencodePersistentModelCache(path string) (*opencodePersistentModelCache, error) {
	if path == "" {
		return nil, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var cache opencodePersistentModelCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}
	cache.Models = normalizeModelOptions(cache.Models)
	if len(cache.Models) == 0 {
		return nil, nil
	}
	return &cache, nil
}

func normalizeModelOptions(models []core.ModelOption) []core.ModelOption {
	if len(models) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(models))
	normalized := make([]core.ModelOption, 0, len(models))
	for _, model := range models {
		model.Name = strings.TrimSpace(model.Name)
		if model.Name == "" {
			continue
		}
		if _, dup := seen[model.Name]; dup {
			continue
		}
		seen[model.Name] = struct{}{}
		normalized = append(normalized, model)
	}
	if len(normalized) == 0 {
		return nil
	}

	sort.Slice(normalized, func(i, j int) bool {
		return normalized[i].Name < normalized[j].Name
	})
	return normalized
}

// normalizeVariant trims the value and maps common aliases to OpenCode's
// variant names. Unknown values are kept as given, because variants are
// provider-specific.
func normalizeVariant(raw string) string {
	v := strings.TrimSpace(raw)
	switch strings.ToLower(v) {
	case "off", "disabled", "disable":
		return "none"
	case "min":
		return "minimal"
	case "med":
		return "medium"
	case "x-high", "extra-high", "extra_high":
		return "xhigh"
	case "maximum":
		return "max"
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(v)
	default:
		return v
	}
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yolo", "auto", "force", "bypasspermissions":
		return "yolo"
	default:
		return "default"
	}
}

func (a *Agent) Name() string { return "opencode" }

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workDir = dir
	slog.Info("opencode: work_dir changed", "work_dir", dir)
}

// opencodeDurationOption renders a parsed duration back into the string form the
// opencode_* options accept. Negative durations are the "off" marker.
func opencodeDurationOption(d time.Duration) string {
	if d < 0 {
		return "off"
	}
	return d.String()
}

func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{
		"mode": a.mode,
		// Multi-workspace projects build a per-workspace agent from these
		// options; without the transport here a project configured for the
		// server transport would silently fall back to spawning `opencode run`
		// per turn in every workspace.
		"opencode_transport": a.transport,
	}
	// The server transport's per-project tuning has to travel too: a workspace
	// agent rebuilt without it would silently revert to the defaults, most
	// visibly turning `opencode_stall_timeout = "off"` back into the 5m watchdog.
	if a.stallTimeout != 0 {
		opts["opencode_stall_timeout"] = opencodeDurationOption(a.stallTimeout)
	}
	if a.serverIdleTTL != 0 {
		opts["opencode_server_idle_ttl"] = opencodeDurationOption(a.serverIdleTTL)
	}
	if a.cmd != defaultOpencodeBin || len(a.cliExtraArgs) > 0 {
		opts["cmd"] = append([]string{a.cmd}, a.cliExtraArgs...)
	}
	if a.model != "" {
		opts["model"] = a.model
	}
	if a.variant != "" {
		opts["variant"] = a.variant
		opts["reasoning_effort"] = a.variant
	}
	if a.agentName != "" {
		opts["agent"] = a.agentName
	}
	if len(a.configEnv) > 0 {
		env := make(map[string]string, len(a.configEnv))
		for _, kv := range a.configEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		if len(env) > 0 {
			opts["env"] = env
		}
	}
	return opts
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
	slog.Info("opencode: model changed", "model", model)
}

func (a *Agent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	model, _ := core.ResolveModelForProvider(a.providers, a.activeIdx, a.model)
	return model
}

func (a *Agent) configuredModels() []core.ModelOption {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return core.GetProviderModels(a.providers, a.activeIdx)
}

func (a *Agent) configuredModelsForSnapshot(snapshot opencodeModelDiscoverySnapshot) []core.ModelOption {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if len(a.providers) == 0 {
		return nil
	}
	for i := range a.providers {
		if providerCacheKey(a.providers[i]) != snapshot.providerKey {
			continue
		}
		return core.GetProviderModels(a.providers, i)
	}
	return nil
}

func (a *Agent) activeProviderKeyLocked() string {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return ""
	}
	return providerCacheKey(a.providers[a.activeIdx])
}

func providerCacheKey(p core.ProviderConfig) string {
	h := sha256.New()
	mustWriteProviderSignaturePart(h, "name", p.Name)
	mustWriteProviderSignaturePart(h, "base_url", p.BaseURL)
	mustWriteProviderSignaturePart(h, "model", p.Model)
	mustWriteProviderSignaturePart(h, "api_key", p.APIKey)
	keys := make([]string, 0, len(p.Env))
	for k := range p.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		mustWriteProviderSignaturePart(h, "env:"+k, p.Env[k])
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func mustWriteProviderSignaturePart(w io.Writer, key, value string) {
	if err := writeProviderSignaturePart(w, key, value); err != nil {
		panic(fmt.Sprintf("write provider signature: %v", err))
	}
}

func writeProviderSignaturePart(w io.Writer, key, value string) error {
	if _, err := io.WriteString(w, key); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "\x00"); err != nil {
		return err
	}
	if _, err := io.WriteString(w, value); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "\x00"); err != nil {
		return err
	}
	return nil
}

func (a *Agent) activeProviderKey() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.activeProviderKeyLocked()
}

func (a *Agent) modelDiscoverySnapshot() opencodeModelDiscoverySnapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return opencodeModelDiscoverySnapshot{
		cmd:         a.cmd,
		workDir:     a.workDir,
		providerEnv: append([]string(nil), a.providerEnvLocked()...),
		providerKey: a.activeProviderKeyLocked(),
		cachePath:   a.modelCachePath,
	}
}

func modelDiscoveryContextKey(snapshot opencodeModelDiscoverySnapshot) string {
	h := sha256.New()
	mustWriteProviderSignaturePart(h, "provider_key", snapshot.providerKey)
	mustWriteProviderSignaturePart(h, "work_dir", snapshot.workDir)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (a *Agent) persistentModelsForSnapshot(snapshot opencodeModelDiscoverySnapshot) []core.ModelOption {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.persistentModelCache == nil || len(a.persistentModelCache.Models) == 0 {
		return nil
	}
	if a.persistentModelCache.ProviderKey != snapshot.providerKey {
		return nil
	}
	if a.persistentModelCache.ContextKey != "" && a.persistentModelCache.ContextKey != modelDiscoveryContextKey(snapshot) {
		return nil
	}
	if a.persistentModelCache.ContextKey == "" && snapshot.workDir != "" {
		return nil
	}
	models := make([]core.ModelOption, len(a.persistentModelCache.Models))
	copy(models, a.persistentModelCache.Models)
	return models
}

func (a *Agent) persistentModels() []core.ModelOption {
	return a.persistentModelsForSnapshot(a.modelDiscoverySnapshot())
}

func (a *Agent) startPersistentModelRefresh(snapshot opencodeModelDiscoverySnapshot, allowColdStart bool) {
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return
	}
	hasPersistentModels := a.persistentModelCache != nil && len(a.persistentModelCache.Models) > 0
	if (!allowColdStart && !hasPersistentModels) || a.refreshingModelCache {
		a.mu.Unlock()
		return
	}
	a.refreshingModelCache = true
	a.refreshWg.Add(1)
	a.mu.Unlock()

	go func() {
		defer a.refreshWg.Done()
		defer func() {
			a.mu.Lock()
			a.refreshingModelCache = false
			a.mu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		models := a.discoverModelsWithSnapshot(ctx, snapshot)
		if len(models) == 0 {
			return
		}
		if err := a.storePersistentModelCache(snapshot, models); err != nil {
			slog.Warn("opencode: update persistent model cache failed", "path", snapshot.cachePath, "err", err)
		}
	}()
}

func (a *Agent) StartInitialModelRefresh() {
	a.startPersistentModelRefresh(a.modelDiscoverySnapshot(), true)
}

func (a *Agent) storePersistentModelCache(snapshot opencodeModelDiscoverySnapshot, models []core.ModelOption) error {
	models = normalizeModelOptions(models)
	if len(models) == 0 {
		return nil
	}

	cache := &opencodePersistentModelCache{
		Models:      models,
		UpdatedAt:   time.Now(),
		ProviderKey: snapshot.providerKey,
		ContextKey:  modelDiscoveryContextKey(snapshot),
	}

	if snapshot.cachePath != "" {
		if err := os.MkdirAll(filepath.Dir(snapshot.cachePath), 0o755); err != nil {
			return err
		}
		data, err := json.Marshal(cache)
		if err != nil {
			return err
		}
		if err := core.AtomicWriteFile(snapshot.cachePath, data, 0o644); err != nil {
			return err
		}
	}

	a.mu.Lock()
	a.persistentModelCache = cache
	a.mu.Unlock()
	return nil
}

func (a *Agent) discoverModelsWithSnapshot(ctx context.Context, snapshot opencodeModelDiscoverySnapshot) []core.ModelOption {
	c := exec.CommandContext(ctx, snapshot.cmd, "models")
	c.Dir = snapshot.workDir
	if len(snapshot.providerEnv) > 0 {
		c.Env = append(os.Environ(), snapshot.providerEnv...)
	}
	out, err := c.Output()
	if err != nil {
		slog.Debug("opencode: discoverModels failed", "err", err)
		return nil
	}

	var models []core.ModelOption
	for _, line := range strings.Split(string(out), "\n") {
		models = append(models, core.ModelOption{Name: line})
	}

	models = normalizeModelOptions(models)
	if len(models) == 0 {
		slog.Debug("opencode: discoverModels: no models in output")
		return nil
	}
	return models
}

func (a *Agent) AvailableModels(ctx context.Context) []core.ModelOption {
	a.mu.RLock()
	minimaxModels := core.GetMiniMaxProviderModels(a.providers, a.activeIdx)
	a.mu.RUnlock()
	if len(minimaxModels) > 0 {
		return minimaxModels
	}
	snapshot := a.modelDiscoverySnapshot()
	if models := a.persistentModelsForSnapshot(snapshot); len(models) > 0 {
		a.startPersistentModelRefresh(snapshot, false)
		return models
	}
	if models := a.discoverModelsWithSnapshot(ctx, snapshot); len(models) > 0 {
		if err := a.storePersistentModelCache(snapshot, models); err != nil {
			slog.Warn("opencode: persist discovered model cache failed", "path", a.modelCachePath, "err", err)
		}
		return models
	}
	if models := a.configuredModelsForSnapshot(snapshot); len(models) > 0 {
		return models
	}
	return []core.ModelOption{
		{Name: "anthropic/claude-sonnet-4-20250514", Desc: "Claude Sonnet 4 (default)"},
		{Name: "anthropic/claude-opus-4-20250514", Desc: "Claude Opus 4"},
		{Name: "openai/gpt-4o", Desc: "GPT-4o"},
		{Name: "openai/o3", Desc: "OpenAI o3"},
	}
}

func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = env
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, "", "")
}

// StartSessionWithModel starts or resumes a session with a per-session model
// override (model_scope = "session") without changing the agent default.
// When the model belongs to a configured provider, that provider's env is
// used for this session only; the shared active provider is unchanged.
func (a *Agent) StartSessionWithModel(ctx context.Context, sessionID, model string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), "")
}

// StartSessionWithReasoningEffort starts or resumes a session with a
// per-session model and reasoning effort (passed as --variant) without
// changing the agent defaults. An empty model or effort uses the default.
func (a *Agent) StartSessionWithReasoningEffort(ctx context.Context, sessionID, model, effort string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), normalizeVariant(effort))
}

func (a *Agent) startSession(ctx context.Context, sessionID, modelOverride, variantOverride string) (core.AgentSession, error) {
	a.mu.Lock()
	model := a.model
	variant := a.variant
	if variantOverride != "" {
		variant = variantOverride
	}
	mode := a.mode
	transport := a.transport
	cmd := a.cmd
	extraArgs := append([]string{}, a.cliExtraArgs...)
	workDir := a.workDir
	agentName := a.agentName
	extraEnv := append([]string(nil), a.configEnv...)
	if modelOverride != "" {
		model = modelOverride
		extraEnv = append(extraEnv, a.providerEnvForModelLocked(modelOverride)...)
	} else {
		extraEnv = append(extraEnv, a.providerEnvLocked()...)
	}
	extraEnv = append(extraEnv, a.sessionEnv...)
	// OpenCode only applies --variant (and the API's model.variant) to models
	// that declare `variants`; a custom openai-compatible model declares none,
	// so annotate the provider config with one variant per level.
	extraEnv = injectReasoningVariants(extraEnv, variant)
	extraEnv = withHeadlessQuestionDenied(extraEnv)
	if modelOverride == "" && a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		model, _ = core.ResolveModelForProvider(a.providers, a.activeIdx, model)
	}
	a.mu.Unlock()

	if transport == opencodeTransportServer {
		// The server transport drives a long-lived `opencode serve` instance over
		// its HTTP API so a mid-turn `/ps` joins the running turn instead of
		// pre-empting it (see server_session.go).
		return newServerSession(ctx, opencodeServeConfig{
			cmd:       cmd,
			extraArgs: extraArgs,
			workDir:   workDir,
			extraEnv:  extraEnv,
			// Credentials travel in the process environment, so servers are shared
			// per provider, not per workspace alone.
			providerScope: a.providerScope(),
			stallTimeout:  a.stallTimeout,
			serverIdleTTL: a.serverIdleTTL,
		}, model, variant, mode, agentName, sessionID)
	}

	s, err := newOpencodeSession(ctx, cmd, extraArgs, workDir, model, mode, agentName, sessionID, extraEnv)
	if err != nil {
		return nil, err
	}
	s.variant = variant
	return s, nil
}

// withHeadlessQuestionDenied returns env with OPENCODE_PERMISSION forcing the
// native `question` tool to "deny".
//
// `opencode run --format json` has no way to forward a question to the user
// or to receive an answer, so a model that calls the tool leaves the process
// waiting forever. Any permissions the user already set through
// OPENCODE_PERMISSION (in env, or inherited from the cc-connect process) are
// preserved; only the "question" key is overridden.
func withHeadlessQuestionDenied(env []string) []string {
	const key = "OPENCODE_PERMISSION"

	raw := os.Getenv(key)
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			raw = value
		}
	}

	permissions := make(map[string]any)
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &permissions); err != nil {
			slog.Warn("opencode: invalid OPENCODE_PERMISSION; keeping only the headless question deny", "err", err)
		}
	}
	if permissions == nil { // JSON "null", or a failed decode
		permissions = make(map[string]any)
	}
	permissions["question"] = "deny"

	encoded, err := json.Marshal(permissions)
	if err != nil {
		// Unreachable in practice: the map holds only decoded JSON values.
		encoded = []byte(`{"question":"deny"}`)
	}
	return core.MergeEnv(env, []string{key + "=" + string(encoded)})
}

// ListSessions runs `opencode session list` and parses the JSON output.
func (a *Agent) ListSessions(_ context.Context) ([]core.AgentSessionInfo, error) {
	a.mu.RLock()
	cmd := a.cmd
	workDir := a.workDir
	a.mu.RUnlock()
	return listOpencodeSessions(cmd, workDir)
}

// Stop shuts down anything the agent owns: it closes refresh admission,
// joins background model-cache refreshes, and stops any `opencode serve`
// processes started for the server transport so a daemon shutdown does not
// leave orphans behind.
func (a *Agent) Stop() error {
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
	a.refreshWg.Wait()
	a.mu.RLock()
	transport := a.transport
	a.mu.RUnlock()
	if transport == opencodeTransportServer {
		stopAllOpencodeServers()
	}
	return nil
}

// DeleteSession implements core.SessionDeleter via `opencode session delete <id>`.
const deleteSessionTimeout = 30 * time.Second
const deleteSessionWaitDelay = time.Second

func (a *Agent) DeleteSession(ctx context.Context, sessionID string) error {
	a.mu.RLock()
	cmd := a.cmd
	workDir := a.workDir
	a.mu.RUnlock()

	ctx, cancel := context.WithTimeout(ctx, deleteSessionTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, cmd, "session", "delete", sessionID)
	c.Dir = workDir
	c.WaitDelay = deleteSessionWaitDelay
	cleanup := configureDeleteProcess(c)
	// Never return from a timeout select while deletion is still running:
	// CombinedOutput waits for the direct process to exit and be reaped.
	out, err := c.CombinedOutput()
	cleanupErr := cleanup()
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) || cleanupErr != nil {
		// The CLI may already have mutated storage. Keep the manager's
		// reservation quarantined until the outcome can be reconciled.
		cause := errors.Join(ctx.Err(), err, cleanupErr)
		return fmt.Errorf("opencode: delete session %s: %w", sessionID, errors.Join(core.ErrSessionDeletionUncertain, cause))
	}
	if err != nil {
		return fmt.Errorf("opencode: delete session %s: %w: %s", sessionID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// -- ModeSwitcher --

func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizeMode(mode)
	slog.Info("opencode: mode changed", "mode", a.mode)
}

func (a *Agent) GetMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "default", Name: "Default", NameZh: "默认", Desc: "Standard mode", DescZh: "标准模式"},
		{Key: "yolo", Name: "YOLO", NameZh: "全自动", Desc: "Auto-approve all tool calls", DescZh: "自动批准所有工具调用"},
	}
}

// -- ContextCompressor --

func (a *Agent) CompressCommand() string { return compactPrompt }

// -- MemoryFileProvider --

func (a *Agent) ProjectMemoryFile() string {
	a.mu.RLock()
	workDir := a.workDir
	a.mu.RUnlock()
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		absDir = workDir
	}
	return filepath.Join(absDir, "AGENTS.md")
}

func (a *Agent) GlobalMemoryFile() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	configDir := filepath.Join(homeDir, ".config")
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		configDir = xdg
	}
	return filepath.Join(configDir, "opencode", "AGENTS.md")
}

// -- SkillProvider --

// SkillDirs returns the directories OpenCode searches for agent skills:
// project-local <.opencode|.claude|.agents>/skills from the working directory
// up to the repository root, plus the global OpenCode/Claude/agents locations.
// See https://opencode.ai/docs/skills/.
func (a *Agent) SkillDirs() []string {
	a.mu.RLock()
	workDir := a.workDir
	extraEnv := append([]string(nil), a.configEnv...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	a.mu.RUnlock()
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		absDir = workDir
	}
	return opencodeSkillDirsFiltered(absDir, opencodeEnvLookup(extraEnv))
}

func opencodeSkillDirs(workDir string) []string {
	homeDir, _ := os.UserHomeDir()
	projectDirs := walkUpOpencodeProjectSkillDirs(workDir, homeDir)
	userDirs := make([]string, 0, 3)
	if homeDir != "" {
		userDirs = append(userDirs,
			filepath.Join(homeDir, ".config", "opencode", "skills"),
			// OpenCode shares the Claude- and agents-format SKILL.md layouts.
			filepath.Join(homeDir, ".claude", "skills"),
			filepath.Join(homeDir, ".agents", "skills"),
		)
	}
	return uniqueOpencodeSkillDirs(append(projectDirs, userDirs...))
}

func walkUpOpencodeProjectSkillDirs(workDir, homeDir string) []string {
	current := filepath.Clean(workDir)
	homeDir = filepath.Clean(homeDir)
	stopAt := findOpencodeProjectRoot(current)

	var dirs []string
	for current != "" && (homeDir == "" || !sameOpencodePath(current, homeDir)) {
		dirs = append(dirs,
			filepath.Join(current, ".opencode", "skills"),
			// Keep project-local Claude- and agents-format skills portable.
			filepath.Join(current, ".claude", "skills"),
			filepath.Join(current, ".agents", "skills"),
		)
		if stopAt != "" && sameOpencodePath(current, stopAt) {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return uniqueOpencodeSkillDirs(dirs)
}

func findOpencodeProjectRoot(start string) string {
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

func sameOpencodePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func uniqueOpencodeSkillDirs(paths []string) []string {
	// filepath.Clean does not normalize case, so on Windows two paths
	// differing only in case are both emitted. Same limitation as the
	// claudecode adapter; kept for consistency.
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

// -- ProviderSwitcher --

func (a *Agent) SetProviders(providers []core.ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = providers
}

func (a *Agent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if name == "" {
		a.activeIdx = -1
		slog.Info("opencode: provider cleared")
		return true
	}
	for i, p := range a.providers {
		if p.Name == name {
			a.activeIdx = i
			slog.Info("opencode: provider switched", "provider", name)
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

// providerScope identifies the credential set the current provider injects into
// a child process (see providerEnvLocked). Two sessions may share one OpenCode
// server only when their scope matches.
// parseStallTimeout reads opencode_stall_timeout ("10m", "90s"; empty keeps the
// default, "0"/"off" disables the watchdog). A long silent tool call is normal
// for some workloads, so the threshold is per project rather than fixed. The
// disabled state needs a value of its own because 0 already means "unset".
func parseStallTimeout(raw any) (time.Duration, error) {
	text, _ := raw.(string)
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return 0, nil
	}
	switch text {
	case "0", "off", "none", "disabled":
		return serverStallTimeoutDisabled, nil
	}
	d, err := time.ParseDuration(text)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("opencode: invalid opencode_stall_timeout (length %d; use a duration such as \"10m\", or \"off\")", utf8.RuneCountInString(text))
	}
	return d, nil
}

// parseServerIdleTTL reads opencode_server_idle_ttl ("10m", "90s"; empty keeps
// the default, "0"/"off" keeps a released server for the life of the daemon).
// The value is per project because it trades memory for restart latency: an
// idle server is a process held only to spare the next turn its startup cost.
func parseServerIdleTTL(raw any) (time.Duration, error) {
	text, _ := raw.(string)
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return 0, nil
	}
	switch text {
	case "0", "off", "none", "disabled":
		return opencodeServerIdleTTLDisabled, nil
	}
	d, err := time.ParseDuration(text)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("opencode: invalid opencode_server_idle_ttl (length %d; use a duration such as \"10m\", or \"off\")", utf8.RuneCountInString(text))
	}
	return d, nil
}

func (a *Agent) providerScope() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.providerScopeLocked()
}

func (a *Agent) providerScopeLocked() string {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return ""
	}
	p := a.providers[a.activeIdx]
	parts := []string{p.Name, p.APIKey, p.BaseURL}
	for k, v := range p.Env {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x00")
}

func (a *Agent) providerEnvLocked() []string {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	return providerEnv(a.providers[a.activeIdx])
}

// ResolvesPinnedModelProvider reports that a pinned session model runs on the
// provider that serves it (see providerEnvForModelLocked), not only on the
// active provider.
func (a *Agent) ResolvesPinnedModelProvider() bool { return true }

// providerEnvForModelLocked returns the env of the provider serving model:
// the active provider when it serves it, otherwise the first provider whose
// model or model list contains it, otherwise the provider named by the
// "<provider>/" prefix, otherwise the active provider.
func (a *Agent) providerEnvForModelLocked(model string) []string {
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) && providerServesModel(a.providers[a.activeIdx], model) {
		return providerEnv(a.providers[a.activeIdx])
	}
	for _, p := range a.providers {
		if providerServesModel(p, model) {
			return providerEnv(p)
		}
	}
	if providerName, _, ok := strings.Cut(model, "/"); ok {
		for _, p := range a.providers {
			if strings.EqualFold(p.Name, providerName) {
				return providerEnv(p)
			}
		}
	}
	return a.providerEnvLocked()
}

func providerServesModel(p core.ProviderConfig, model string) bool {
	if p.Model == model {
		return true
	}
	for _, option := range p.Models {
		if option.Name == model {
			return true
		}
	}
	return false
}

func providerEnv(p core.ProviderConfig) []string {
	var env []string
	if p.APIKey != "" {
		env = append(env, "ANTHROPIC_API_KEY="+p.APIKey)
	}
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	return env
}

// -- Session listing --

// opencodeSessionEntry represents a session from `opencode session list` output.
type opencodeSessionEntry struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Updated   int64  `json:"updated"` // Unix timestamp in milliseconds
	Created   int64  `json:"created"`
	Directory string `json:"directory"`
}

func listOpencodeSessions(cmd, workDir string) ([]core.AgentSessionInfo, error) {
	c := exec.Command(cmd, "session", "list", "--format", "json")
	c.Dir = workDir

	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("opencode: session list: %w", err)
	}

	var entries []opencodeSessionEntry
	if err := json.Unmarshal(out, &entries); err != nil {
		return nil, fmt.Errorf("opencode: parse session list: %w", err)
	}

	msgCounts := querySessionMessageCounts()

	var sessions []core.AgentSessionInfo
	for _, e := range entries {
		if !opencodeSessionMatchesWorkDir(e.Directory, workDir) {
			continue
		}
		sessions = append(sessions, core.AgentSessionInfo{
			ID:           e.ID,
			Summary:      e.Title,
			MessageCount: msgCounts[e.ID],
			ModifiedAt:   time.UnixMilli(e.Updated),
		})
	}

	return sessions, nil
}

func opencodeSessionMatchesWorkDir(sessionDir, workDir string) bool {
	sessionDir = strings.TrimSpace(sessionDir)
	if sessionDir == "" || strings.TrimSpace(workDir) == "" {
		return true
	}
	return sameResolvedOpencodeDir(sessionDir, workDir)
}

func sameResolvedOpencodeDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil {
		a = absA
	}
	if errB == nil {
		b = absB
	}
	if cleanA, err := filepath.EvalSymlinks(a); err == nil {
		a = cleanA
	}
	if cleanB, err := filepath.EvalSymlinks(b); err == nil {
		b = cleanB
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// querySessionMessageCounts uses the sqlite3 CLI to read message counts from
// OpenCode's local database. Returns an empty map on any failure.
func querySessionMessageCounts() map[string]int {
	dbPath := opencodeDBPath()
	if dbPath == "" {
		return nil
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		slog.Warn("opencode: sqlite3 CLI not found, message counts unavailable", "err", err)
		return nil
	}

	out, err := exec.Command(sqlite3, dbPath,
		"SELECT session_id, COUNT(*) FROM message GROUP BY session_id").Output()
	if err != nil {
		slog.Warn("opencode: sqlite3 query failed", "db_path", dbPath, "err", err)
		return nil
	}

	counts := make(map[string]int)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(parts[1], "%d", &n); err == nil {
			counts[parts[0]] = n
		}
	}
	return counts
}

func opencodeDBPath() string {
	if dbPath := os.Getenv("OPENCODE_DB"); dbPath != "" {
		if dbPath == ":memory:" || filepath.IsAbs(dbPath) {
			return dbPath
		}
		return filepath.Join(opencodeDataDir(), dbPath)
	}
	return filepath.Join(opencodeDataDir(), "opencode.db")
}

func opencodeDataDir() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "opencode")
}

func (a *Agent) GetSessionTitle(sessionID string) string {
	return querySessionTitle(sessionID)
}

func querySessionTitle(sessionID string) string {
	dbPath := opencodeDBPath()
	if dbPath == "" {
		return ""
	}
	if _, err := os.Stat(dbPath); err != nil {
		return ""
	}
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		return ""
	}
	escaped := strings.ReplaceAll(sessionID, "'", "''")
	query := fmt.Sprintf("SELECT title FROM session WHERE id = '%s' LIMIT 1", escaped)
	out, err := exec.Command(sqlite3, dbPath, query).Output()
	if err != nil {
		return ""
	}
	title := strings.TrimSpace(string(out))
	return title
}
