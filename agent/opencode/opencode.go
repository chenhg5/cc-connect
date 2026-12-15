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

	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("opencode", New)
}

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
	cmd                  string   // CLI binary name, default "opencode"
	cliExtraArgs         []string // extra args from cmd after the binary name
	configEnv            []string // env vars from [projects.agent.options.env]
	agentName            string   // passed as --agent to opencode (for plugin-defined agents)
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
	extraEnv    []string
	isolated    bool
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
	variant = normalizeVariant(variant)
	mode, _ := opts["mode"].(string)
	mode = normalizeMode(mode)
	cmd, extraArgs := core.ParseCmdOpts(opts, "opencode")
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
		cmd:                  cmd,
		cliExtraArgs:         extraArgs,
		configEnv:            core.ParseConfigEnv(opts),
		agentName:            agentName,
		activeIdx:            -1,
		modelCachePath:       modelCachePath,
		persistentModelCache: persistentModelCache,
	}, nil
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

// opencodeVariants are the reasoning levels offered by /reasoning. OpenCode
// variants are provider/model-specific; these cover the common ones
// (OpenAI minimal..xhigh, Anthropic high/max). Any other value can still be
// set with the `variant` option.
var opencodeVariants = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// normalizeVariant trims the value and maps common aliases to OpenCode's
// variant names. Unknown values are kept as given, because variants are
// provider-specific.
func normalizeVariant(raw string) string {
	v := strings.TrimSpace(raw)
	switch strings.ToLower(v) {
	case "min":
		return "minimal"
	case "med":
		return "medium"
	case "x-high":
		return "xhigh"
	case "maximum":
		return "max"
	case "minimal", "low", "medium", "high", "xhigh", "max":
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

func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{
		"mode": a.mode,
	}
	if a.model != "" {
		opts["model"] = a.model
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
	return a.modelDiscoverySnapshotForEnv(nil)
}

func (a *Agent) modelDiscoverySnapshotForEnv(sessionEnv []string) opencodeModelDiscoverySnapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()
	activeSessionEnv := a.effectiveSessionEnvLocked(sessionEnv)
	return opencodeModelDiscoverySnapshot{
		cmd:         a.cmd,
		workDir:     a.workDir,
		providerEnv: append([]string(nil), a.providerEnvLocked()...),
		extraEnv:    a.effectiveEnvLocked(sessionEnv),
		isolated:    len(activeSessionEnv) > 0,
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
	env := snapshot.extraEnv
	if len(env) == 0 {
		env = snapshot.providerEnv
	}
	if len(env) > 0 {
		c.Env = core.MergeEnv(os.Environ(), env)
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
	return a.AvailableModelsWithEnv(ctx, nil)
}

// AvailableModelsWithEnv discovers available models using optional per-session
// env overrides without reading from or polluting the shared persistent cache
// when session-scoped overrides are present.
func (a *Agent) AvailableModelsWithEnv(ctx context.Context, sessionEnv []string) []core.ModelOption {
	a.mu.RLock()
	minimaxModels := core.GetMiniMaxProviderModels(a.providers, a.activeIdx)
	a.mu.RUnlock()
	if len(minimaxModels) > 0 {
		return minimaxModels
	}
	snapshot := a.modelDiscoverySnapshotForEnv(sessionEnv)
	if !snapshot.isolated {
		if models := a.persistentModelsForSnapshot(snapshot); len(models) > 0 {
			a.startPersistentModelRefresh(snapshot, false)
			return models
		}
	}
	if models := a.discoverModelsWithSnapshot(ctx, snapshot); len(models) > 0 {
		if !snapshot.isolated {
			if err := a.storePersistentModelCache(snapshot, models); err != nil {
				slog.Warn("opencode: persist discovered model cache failed", "path", a.modelCachePath, "err", err)
			}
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

func (a *Agent) effectiveSessionEnvLocked(sessionEnv []string) []string {
	if sessionEnv != nil {
		return append([]string(nil), sessionEnv...)
	}
	return append([]string(nil), a.sessionEnv...)
}

func (a *Agent) effectiveEnvLocked(sessionEnv []string) []string {
	env := append([]string(nil), a.configEnv...)
	env = append(env, a.providerEnvLocked()...)
	env = append(env, a.effectiveSessionEnvLocked(sessionEnv)...)
	return env
}

func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = env
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, "", "", nil)
}

// StartSessionWithModel starts or resumes a session with a per-session model
// override (model_scope = "session") without changing the agent default.
// When the model belongs to a configured provider, that provider's env is
// used for this session only; the shared active provider is unchanged.
func (a *Agent) StartSessionWithModel(ctx context.Context, sessionID, model string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), "", nil)
}

// StartSessionWithReasoningEffort starts or resumes a session with a
// per-session model and reasoning effort (passed as --variant) without
// changing the agent defaults. An empty model or effort uses the default.
func (a *Agent) StartSessionWithReasoningEffort(ctx context.Context, sessionID, model, effort string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), normalizeVariant(effort), nil)
}

// StartSessionWithEnv starts an opencode session using explicit per-session env
// overrides without mutating shared Agent state.
func (a *Agent) StartSessionWithEnv(ctx context.Context, sessionID string, sessionEnv []string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, "", "", sessionEnv)
}

// StartSessionWithModelAndEnv starts or resumes a session with both a
// per-session model override and explicit per-session env overrides without
// mutating shared Agent state.
func (a *Agent) StartSessionWithModelAndEnv(ctx context.Context, sessionID, model string, sessionEnv []string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), "", sessionEnv)
}

// StartSessionWithReasoningEffortAndEnv starts or resumes a session with
// per-session model, reasoning effort, and env overrides without mutating
// shared Agent state.
func (a *Agent) StartSessionWithReasoningEffortAndEnv(ctx context.Context, sessionID, model, effort string, sessionEnv []string) (core.AgentSession, error) {
	return a.startSession(ctx, sessionID, strings.TrimSpace(model), normalizeVariant(effort), sessionEnv)
}

func (a *Agent) startSession(ctx context.Context, sessionID, modelOverride, variantOverride string, sessionEnv []string) (core.AgentSession, error) {
	a.mu.Lock()
	model := a.model
	variant := a.variant
	if variantOverride != "" {
		variant = variantOverride
	}
	mode := a.mode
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
	extraEnv = append(extraEnv, a.effectiveSessionEnvLocked(sessionEnv)...)
	extraEnv = withHeadlessQuestionDenied(extraEnv)
	if modelOverride == "" && a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		model, _ = core.ResolveModelForProvider(a.providers, a.activeIdx, model)
	}
	a.mu.Unlock()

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
func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	return a.ListSessionsWithEnv(ctx, nil)
}

// ListSessionsWithEnv runs `opencode session list` with optional per-session
// env overrides without mutating shared Agent state.
func (a *Agent) ListSessionsWithEnv(_ context.Context, sessionEnv []string) ([]core.AgentSessionInfo, error) {
	a.mu.RLock()
	cmd := a.cmd
	workDir := a.workDir
	extraEnv := a.effectiveEnvLocked(sessionEnv)
	a.mu.RUnlock()
	return listOpencodeSessionsWithEnv(cmd, workDir, extraEnv)
}

// Stop closes refresh admission and joins background model-cache refreshes.
// They write the persistent cache file, so returning before they finish would
// let a late refresh race the caller's data-dir teardown (and a daemon
// shutdown/restart).
func (a *Agent) Stop() error {
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
	a.refreshWg.Wait()
	return nil
}

// DeleteSession implements core.SessionDeleter via `opencode session delete <id>`.
const deleteSessionTimeout = 30 * time.Second
const deleteSessionWaitDelay = time.Second

func (a *Agent) DeleteSession(ctx context.Context, sessionID string) error {
	return a.DeleteSessionWithEnv(ctx, sessionID, nil)
}

// DeleteSessionWithEnv removes an OpenCode session using optional per-session
// env overrides without mutating shared Agent state.
func (a *Agent) DeleteSessionWithEnv(ctx context.Context, sessionID string, sessionEnv []string) error {
	a.mu.RLock()
	cmd := a.cmd
	workDir := a.workDir
	extraEnv := a.effectiveEnvLocked(sessionEnv)
	a.mu.RUnlock()

	ctx, cancel := context.WithTimeout(ctx, deleteSessionTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, cmd, "session", "delete", sessionID)
	c.Dir = workDir
	if len(extraEnv) > 0 {
		c.Env = core.MergeEnv(os.Environ(), extraEnv)
	}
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

// -- ReasoningEffortSwitcher --

// SetReasoningEffort sets the OpenCode model variant passed as --variant to
// sessions started afterwards. An empty effort drops the flag, so OpenCode
// uses the model's default variant.
func (a *Agent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.variant = normalizeVariant(effort)
	slog.Info("opencode: variant changed", "variant", a.variant)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.variant
}

func (a *Agent) AvailableReasoningEfforts() []string {
	return append([]string(nil), opencodeVariants...)
}

// -- ContextCompressor --

func (a *Agent) CompressCommand() string { return "/compact" }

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
	return a.SkillDirsWithEnv(nil)
}

// SkillDirsWithEnv resolves OpenCode skill directories using optional
// per-session env overrides.
func (a *Agent) SkillDirsWithEnv(sessionEnv []string) []string {
	a.mu.RLock()
	workDir := a.workDir
	extraEnv := append([]string(nil), a.configEnv...)
	extraEnv = append(extraEnv, a.effectiveSessionEnvLocked(sessionEnv)...)
	a.mu.RUnlock()
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		absDir = workDir
	}
	return opencodeSkillDirsFiltered(absDir, opencodeEnvLookup(extraEnv))
}

func opencodeSkillDirs(workDir string) []string {
	return opencodeSkillDirsWithEnv(workDir, "", "")
}

func opencodeSkillDirsWithEnv(workDir, opencodeConfigDir, claudeConfigDir string) []string {
	homeDir, _ := os.UserHomeDir()
	projectDirs := walkUpOpencodeProjectSkillDirs(workDir, homeDir)
	userDirs := make([]string, 0, 3)
	if cfgDir := strings.TrimSpace(opencodeConfigDir); cfgDir != "" {
		userDirs = append(userDirs, filepath.Join(filepath.Clean(cfgDir), "skills"))
	} else if homeDir != "" {
		userDirs = append(userDirs, filepath.Join(homeDir, ".config", "opencode", "skills"))
	}
	if cfgDir := strings.TrimSpace(claudeConfigDir); cfgDir != "" {
		userDirs = append(userDirs, filepath.Join(filepath.Clean(cfgDir), "skills"))
	} else if homeDir != "" {
		// OpenCode shares the Claude- and agents-format SKILL.md layouts.
		userDirs = append(userDirs, filepath.Join(homeDir, ".claude", "skills"))
	}
	if homeDir != "" {
		userDirs = append(userDirs, filepath.Join(homeDir, ".agents", "skills"))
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
	return listOpencodeSessionsWithEnv(cmd, workDir, nil)
}

func listOpencodeSessionsWithEnv(cmd, workDir string, extraEnv []string) ([]core.AgentSessionInfo, error) {
	c := exec.Command(cmd, "session", "list", "--format", "json")
	c.Dir = workDir
	if len(extraEnv) > 0 {
		c.Env = core.MergeEnv(os.Environ(), extraEnv)
	}

	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("opencode: session list: %w", err)
	}

	var entries []opencodeSessionEntry
	if err := json.Unmarshal(out, &entries); err != nil {
		return nil, fmt.Errorf("opencode: parse session list: %w", err)
	}

	msgCounts := querySessionMessageCountsWithEnv(extraEnv)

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
	return querySessionMessageCountsWithEnv(nil)
}

func querySessionMessageCountsWithEnv(extraEnv []string) map[string]int {
	dbPath := opencodeDBPathForEnv(extraEnv)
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
	return opencodeDBPathForEnv(nil)
}

func envLookupValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], prefix); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed, true
			}
			return "", false
		}
	}
	return "", false
}

func opencodeDBPathForEnv(extraEnv []string) string {
	if dbPath, ok := envLookupValue(extraEnv, "OPENCODE_DB"); ok {
		if dbPath == ":memory:" || filepath.IsAbs(dbPath) {
			return dbPath
		}
		return filepath.Join(opencodeDataDirForEnv(extraEnv), dbPath)
	}
	// If the session overrides XDG_DATA_HOME without specifying OPENCODE_DB,
	// keep it isolated from any ambient process-level OPENCODE_DB.
	if _, hasXDGOverride := envLookupValue(extraEnv, "XDG_DATA_HOME"); !hasXDGOverride {
		if dbPath := os.Getenv("OPENCODE_DB"); dbPath != "" {
			if dbPath == ":memory:" || filepath.IsAbs(dbPath) {
				return dbPath
			}
			return filepath.Join(opencodeDataDirForEnv(extraEnv), dbPath)
		}
	}
	return filepath.Join(opencodeDataDirForEnv(extraEnv), "opencode.db")
}

func opencodeDataDir() string {
	return opencodeDataDirForEnv(nil)
}

func opencodeDataDirForEnv(extraEnv []string) string {
	if xdg, ok := envLookupValue(extraEnv, "XDG_DATA_HOME"); ok {
		return filepath.Join(xdg, "opencode")
	}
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
