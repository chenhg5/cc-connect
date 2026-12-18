package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("antigravity", New)
}

// Agent drives the Antigravity CLI (agy) in headless mode.
//
// Modes (maps to agy approval and sandbox flags):
//   - "default":   ask for each tool through the cc-connect permission bridge
//   - "yolo":      auto-approve all tools (--dangerously-skip-permissions)
//   - "plan":      read-only plan mode with terminal sandbox constraints (--sandbox)
type Agent struct {
	workDir        string
	model          string
	effort         string // passed as agy --effort
	mode           string
	cmd            string   // CLI binary name, default "agy"
	cliExtraArgs   []string // extra args from cmd after the binary name
	configEnv      []string // env vars from [projects.agent.options.env]
	timeout        time.Duration
	providers      []core.ProviderConfig
	activeIdx      int
	sessionEnv     []string
	warmStandby    bool
	warmStandbyTTL time.Duration
	standby        *agyACPStandbyPool
	mu             sync.RWMutex
}

func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	model, _ := opts["model"].(string)
	effort, _ := opts["reasoning_effort"].(string)
	mode, _ := opts["mode"].(string)
	mode = normalizeMode(mode)
	cmd, extraArgs := core.ParseCmdOpts(opts, "agy")

	var timeoutMins int64
	switch v := opts["timeout_mins"].(type) {
	case int64:
		timeoutMins = v
	case int:
		timeoutMins = int64(v)
	case float64:
		timeoutMins = int64(v)
	default:
		if v != nil {
			slog.Debug("antigravity: timeout_mins has unexpected type", "type", fmt.Sprintf("%T", v))
		}
	}
	var timeout time.Duration
	if timeoutMins > 0 {
		timeout = time.Duration(timeoutMins) * time.Minute
	}

	warmStandby, err := parseWarmStandbyOption(opts)
	if err != nil {
		return nil, err
	}
	warmStandbyTTL := parseWarmStandbyTTL(opts["agy_warm_standby_ttl_secs"])
	var standby *agyACPStandbyPool
	if warmStandby {
		standby = newAgyACPStandbyPool(warmStandbyTTL)
	}

	if _, err := exec.LookPath(cmd); err != nil {
		return nil, fmt.Errorf("antigravity: %q CLI not found in PATH, install from: https://antigravity.google/docs/cli-overview", cmd)
	}

	return &Agent{
		workDir:        workDir,
		model:          model,
		effort:         normalizeEffort(effort),
		mode:           mode,
		cmd:            cmd,
		cliExtraArgs:   extraArgs,
		configEnv:      core.ParseConfigEnv(opts),
		timeout:        timeout,
		activeIdx:      -1,
		warmStandby:    warmStandby,
		warmStandbyTTL: warmStandbyTTL,
		standby:        standby,
	}, nil
}

func parseWarmStandbyOption(opts map[string]any) (bool, error) {
	raw, ok := opts["agy_warm_standby"]
	if !ok || raw == nil {
		return false, nil
	}
	switch v := raw.(type) {
	case bool:
		return v, nil
	case string:
		enabled, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return false, fmt.Errorf("antigravity: agy_warm_standby must be a boolean")
		}
		return enabled, nil
	default:
		return false, fmt.Errorf("antigravity: agy_warm_standby must be a boolean")
	}
}

func parseWarmStandbyTTL(raw any) time.Duration {
	if raw == nil {
		return defaultAgyWarmStandbyTTL
	}
	var secs int64
	ok := true
	switch v := raw.(type) {
	case int:
		secs = int64(v)
	case int64:
		secs = v
	case float64:
		secs = int64(v)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		secs, ok = n, err == nil
	default:
		ok = false
	}
	if !ok || secs <= 0 {
		slog.Warn("antigravity: invalid agy_warm_standby_ttl_secs, using default",
			"value_type", fmt.Sprintf("%T", raw), "default_secs", int(defaultAgyWarmStandbyTTL/time.Second))
		return defaultAgyWarmStandbyTTL
	}
	ttl := time.Duration(secs) * time.Second
	if ttl < minAgyWarmStandbyTTL {
		ttl = minAgyWarmStandbyTTL
	} else if ttl > maxAgyWarmStandbyTTL {
		ttl = maxAgyWarmStandbyTTL
	}
	return ttl
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yolo", "auto", "force", "bypasspermissions":
		return "yolo"
	case "plan", "sandbox":
		return "plan"
	default:
		return "default"
	}
}

func (a *Agent) Name() string { return "antigravity" }

var _ core.WarmStandbyProvider = (*Agent)(nil)

func (a *Agent) WarmStandbyStats() core.WarmStandbyStats {
	a.mu.RLock()
	standby := a.standby
	a.mu.RUnlock()
	if standby == nil {
		return core.WarmStandbyStats{Enabled: false}
	}
	return standby.stats()
}

func (a *Agent) DrainWarmStandby() {
	a.mu.RLock()
	standby := a.standby
	a.mu.RUnlock()
	if standby != nil {
		standby.drain()
	}
}

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workDir = dir
	slog.Info("antigravity: work_dir changed", "work_dir", dir)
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
	slog.Info("antigravity: model changed", "model", model)
}

// GetModel reports the model turns actually run on. When the installed agy
// cannot take --model (or could not be probed), turns drop the configured
// model and agy uses its own default (see supportedModelAndEffort), so the
// configured value is not reported either.
func (a *Agent) GetModel() string {
	a.mu.RLock()
	model, _ := core.ResolveModelForProvider(a.providers, a.activeIdx, a.model)
	a.mu.RUnlock()
	if strings.TrimSpace(model) != "" && !a.capabilities().model {
		return ""
	}
	return model
}

// normalizeEffort only canonicalizes the spelling. Whether agy accepts the
// value is decided against the CLI's own help text (see capabilities.go).
func normalizeEffort(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if !agyEffortToken.MatchString(raw) {
		return ""
	}
	return raw
}

// capabilities reports what the configured agy CLI accepts (probed once per
// process and cached).
func (a *Agent) capabilities() agyCapabilities {
	a.mu.RLock()
	cmdName := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	env := core.MergeEnv(os.Environ(), append(append([]string(nil), a.configEnv...), a.providerEnvLocked()...))
	a.mu.RUnlock()
	return agyCapabilitiesFor(context.Background(), cmdName, extraArgs, env)
}

func (a *Agent) SetReasoningEffort(effort string) {
	normalized := normalizeEffort(effort)
	if normalized != "" {
		// A failed probe says nothing about the CLI: keep the user's choice
		// and let the per-turn gate decide whether it can be passed.
		if caps := a.capabilities(); caps.probed && !caps.supportsEffort(normalized) {
			slog.Warn("antigravity: reasoning effort not supported by this agy, ignoring",
				"effort", normalized, "supported", caps.supportedEfforts())
			normalized = ""
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.effort = normalized
	slog.Info("antigravity: reasoning effort changed", "effort", a.effort)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.effort
}

// AvailableReasoningEfforts lists the values the installed agy accepts for
// --effort. It is empty when agy has no --effort flag.
func (a *Agent) AvailableReasoningEfforts() []string {
	return a.capabilities().supportedEfforts()
}

func (a *Agent) configuredModels() []core.ModelOption {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return core.GetProviderModels(a.providers, a.activeIdx)
}

func (a *Agent) AvailableModels(ctx context.Context) []core.ModelOption {
	if models := a.configuredModels(); len(models) > 0 {
		return models
	}
	if models := a.fetchModelsFromCLI(ctx); len(models) > 0 {
		return models
	}
	if models := a.fetchModelsFromAPI(ctx); len(models) > 0 {
		return models
	}
	return []core.ModelOption{
		{Name: "gemini-3.1-pro-preview", Desc: "Gemini 3.1 Pro Preview"},
		{Name: "gemini-3-flash-preview", Desc: "Gemini 3 Flash Preview"},
		{Name: "gemini-2.5-pro", Desc: "Gemini 2.5 Pro"},
		{Name: "gemini-2.5-flash", Desc: "Gemini 2.5 Flash"},
	}
}

// fetchModelsFromCLI asks agy for the models available to the signed-in
// account ("agy models" prints "<id>\t<display name>" per line).
func (a *Agent) fetchModelsFromCLI(ctx context.Context) []core.ModelOption {
	a.mu.RLock()
	cmdName := a.cmd
	// Same command line as the capability probe and the turns, so wrappers
	// such as "timeout 3600 agy" list models through the wrapper.
	args := append(append([]string(nil), a.cliExtraArgs...), "models")
	env := core.MergeEnv(os.Environ(), append(append([]string(nil), a.configEnv...), a.providerEnvLocked()...))
	a.mu.RUnlock()

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmdName, args...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		slog.Debug("antigravity: agy models failed", "error", err)
		return nil
	}
	return parseAgyModels(string(out))
}

func parseAgyModels(out string) []core.ModelOption {
	var models []core.ModelOption
	for _, line := range strings.Split(out, "\n") {
		id, desc, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id = strings.TrimSpace(id)
		if !ok || id == "" || strings.ContainsAny(id, " ") {
			continue
		}
		models = append(models, core.ModelOption{Name: id, Desc: strings.TrimSpace(desc)})
	}
	return models
}

func (a *Agent) fetchModelsFromAPI(ctx context.Context) []core.ModelOption {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	if apiKey == "" {
		return nil
	}

	url := "https://generativelanguage.googleapis.com/v1beta/models?key=" + apiKey
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Debug("antigravity: failed to fetch models", "error", err)
		return nil
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var result struct {
		Models []struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil
	}

	var models []core.ModelOption
	for _, m := range result.Models {
		id := strings.TrimPrefix(m.Name, "models/")
		if !strings.HasPrefix(id, "gemini-") {
			continue
		}
		models = append(models, core.ModelOption{Name: id, Desc: m.DisplayName})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name > models[j].Name })
	return models
}

func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = env
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	a.mu.Lock()
	standby := a.standby
	model := a.model
	effort := a.effort
	mode := a.mode
	cmd := a.cmd
	extraArgs := append([]string{}, a.cliExtraArgs...)
	workDir := a.workDir
	timeout := a.timeout
	extraEnv := append([]string(nil), a.configEnv...)
	extraEnv = append(extraEnv, a.providerEnvLocked()...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		model, _ = core.ResolveModelForProvider(a.providers, a.activeIdx, model)
	}
	a.mu.Unlock()

	if supportsAgyACP(ctx, cmd, extraArgs, workDir, extraEnv) {
		return newAgyACPSessionWithStandby(ctx, cmd, extraArgs, workDir, model, effort, mode, sessionID, extraEnv, timeout, 0, standby)
	}
	return newAntigravitySession(ctx, cmd, extraArgs, workDir, model, effort, mode, sessionID, extraEnv, timeout)
}

func (a *Agent) ListSessions(_ context.Context) ([]core.AgentSessionInfo, error) {
	if cliDir, err := agyCLIDir(); err == nil {
		if sessions, found, err := listAgyConversations(cliDir, a.GetWorkDir()); found {
			return sessions, err
		}
	}
	return listAntigravitySessions(a.workDir)
}

func (a *Agent) DeleteSession(_ context.Context, sessionID string) error {
	if found, err := deleteAgyConversation(sessionID); found {
		return err
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("antigravity: cannot determine home dir: %w", err)
	}

	deleted := false

	// Check ~/.gemini/antigravity-cli/brain/<sessionID>
	brainPath := filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain", sessionID)
	if _, err := os.Stat(brainPath); err == nil {
		if err := os.RemoveAll(brainPath); err == nil {
			deleted = true
		}
	}

	// Check ~/.gemini/antigravity-cli/conversations/<sessionID>.*
	convsDir := filepath.Join(homeDir, ".gemini", "antigravity-cli", "conversations")
	if entries, err := os.ReadDir(convsDir); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), sessionID) {
				_ = os.Remove(filepath.Join(convsDir, entry.Name()))
				deleted = true
			}
		}
	}

	// Check legacy ~/.gemini/tmp/<slug>/chats/
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", antigravityProjectSlug(a.workDir), "chats")
	if entries, err := os.ReadDir(chatsDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				continue
			}
			fpath := filepath.Join(chatsDir, entry.Name())
			file, err := os.Open(fpath)
			if err != nil {
				continue
			}
			scanner := bufio.NewScanner(file)
			scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			if scanner.Scan() {
				var sf struct {
					SessionID string `json:"sessionId"`
				}
				if json.Unmarshal([]byte(scanner.Text()), &sf) == nil && sf.SessionID == sessionID {
					_ = file.Close()
					_ = os.Remove(fpath)
					deleted = true
					break
				}
			}
			_ = file.Close()
		}
	}

	if deleted {
		return nil
	}
	return fmt.Errorf("session file not found: %s", sessionID)
}

func (a *Agent) Stop() error {
	a.mu.RLock()
	standby := a.standby
	a.mu.RUnlock()
	if standby != nil {
		standby.close()
	}
	return nil
}

func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizeMode(mode)
	slog.Info("antigravity: mode changed", "mode", a.mode)
}

func (a *Agent) GetMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

// WorkspaceAgentOptions implements core.WorkspaceAgentOptionSnapshotter so a
// multi-workspace agent keeps the project's timeout_mins. The engine builds
// workspace agents from a fresh opts map and only copies model/mode/run_as
// itself; without this snapshot the ACP turn timeout silently falls back to
// the 15-minute default for every workspace.
func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{}
	if a.timeout > 0 {
		opts["timeout_mins"] = int64(a.timeout / time.Minute)
	}
	if a.cmd != "" {
		opts["cmd"] = append([]string{a.cmd}, a.cliExtraArgs...)
	}
	return opts
}

func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "default", Name: "Default", NameZh: "默认", Desc: "Ask for approval through cc-connect on each tool use", DescZh: "每次工具调用都通过 cc-connect 请求确认"},
		{Key: "yolo", Name: "YOLO", NameZh: "全自动", Desc: "Auto-approve all tool calls", DescZh: "自动批准所有工具调用"},
		{Key: "plan", Name: "Plan", NameZh: "规划模式", Desc: "Read-only plan mode in sandbox", DescZh: "只读沙箱规划模式"},
	}
}

func (a *Agent) CommandDirs() []string {
	absDir, err := filepath.Abs(a.workDir)
	if err != nil {
		absDir = a.workDir
	}
	dirs := []string{filepath.Join(absDir, ".gemini", "commands")}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".gemini", "commands"))
	}
	return dirs
}

func (a *Agent) SkillDirs() []string {
	absDir, err := filepath.Abs(a.workDir)
	if err != nil {
		absDir = a.workDir
	}
	dirs := []string{filepath.Join(absDir, ".gemini", "skills")}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".gemini", "skills"))
	}
	return dirs
}

func (a *Agent) CompressCommand() string { return "" }

func (a *Agent) ProjectMemoryFile() string {
	absDir, err := filepath.Abs(a.workDir)
	if err != nil {
		absDir = a.workDir
	}
	return filepath.Join(absDir, "GEMINI.md")
}

func (a *Agent) GlobalMemoryFile() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(homeDir, ".gemini", "GEMINI.md")
}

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
		slog.Info("antigravity: provider cleared")
		return true
	}
	for i, p := range a.providers {
		if p.Name == name {
			a.activeIdx = i
			slog.Info("antigravity: provider switched", "provider", name)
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
		env = append(env, "GEMINI_API_KEY="+p.APIKey)
	}
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	return env
}

func antigravityProjectSlug(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return slugify(filepath.Base(abs))
	}

	data, err := os.ReadFile(filepath.Join(homeDir, ".gemini", "projects.json"))
	if err == nil {
		var registry struct {
			Projects map[string]string `json:"projects"`
		}
		if json.Unmarshal(data, &registry) == nil {
			normalized := filepath.Clean(abs)
			if slug, ok := registry.Projects[normalized]; ok {
				return slug
			}
		}
	}

	return slugify(filepath.Base(abs))
}

func slugify(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	result := b.String()
	for strings.Contains(result, "--") {
		result = strings.ReplaceAll(result, "--", "-")
	}
	result = strings.Trim(result, "-")
	if result == "" {
		result = "project"
	}
	return result
}

type sessionFile struct {
	SessionID   string    `json:"sessionId"`
	ProjectHash string    `json:"projectHash"`
	StartTime   time.Time `json:"startTime"`
	LastUpdated time.Time `json:"lastUpdated"`
	Kind        string    `json:"kind"`
}

type sessionMessagePart struct {
	Text string `json:"text"`
}

type sessionLine struct {
	Type    string               `json:"type"` // "user", "assistant"
	Content []sessionMessagePart `json:"content"`
	Set     *struct {
		LastUpdated time.Time `json:"lastUpdated"`
	} `json:"$set"`
}

func listAntigravitySessions(workDir string) ([]core.AgentSessionInfo, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("antigravity: cannot determine home dir: %w", err)
	}

	sessionMap := make(map[string]core.AgentSessionInfo)

	// 1. Read ~/.gemini/antigravity-cli/cache/conversation_metadata.json
	metaPath := filepath.Join(homeDir, ".gemini", "antigravity-cli", "cache", "conversation_metadata.json")
	if data, err := os.ReadFile(metaPath); err == nil {
		var meta struct {
			Conversations map[string]struct {
				Summary struct {
					ID        string    `json:"ID"`
					Title     string    `json:"Title"`
					Preview   string    `json:"Preview"`
					NumSteps  int       `json:"NumSteps"`
					UpdatedAt time.Time `json:"UpdatedAt"`
				} `json:"summary"`
				IsInternal       bool      `json:"is_internal"`
				LastModifiedTime time.Time `json:"last_modified_time"`
			} `json:"conversations"`
		}
		if json.Unmarshal(data, &meta) == nil {
			for id, conv := range meta.Conversations {
				if conv.IsInternal || id == "" {
					continue
				}
				summary := conv.Summary.Preview
				if summary == "" {
					summary = conv.Summary.Title
				}
				if summary == "" {
					summary = id
				}
				if utf8.RuneCountInString(summary) > 60 {
					summary = string([]rune(summary)[:60]) + "..."
				}
				modTime := conv.LastModifiedTime
				if modTime.IsZero() {
					modTime = conv.Summary.UpdatedAt
				}
				sessionMap[id] = core.AgentSessionInfo{
					ID:           id,
					Summary:      summary,
					MessageCount: conv.Summary.NumSteps,
					ModifiedAt:   modTime,
				}
			}
		}
	}

	// 2. Scan ~/.gemini/antigravity-cli/brain/ for session directories
	brainDir := filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain")
	if entries, err := os.ReadDir(brainDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			id := entry.Name()
			if _, exists := sessionMap[id]; exists {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			sessionMap[id] = core.AgentSessionInfo{
				ID:           id,
				Summary:      id,
				MessageCount: 1,
				ModifiedAt:   info.ModTime(),
			}
		}
	}

	// 3. Scan legacy ~/.gemini/tmp/<slug>/chats/
	slug := antigravityProjectSlug(workDir)
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", slug, "chats")
	if entries, err := os.ReadDir(chatsDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				continue
			}

			fpath := filepath.Join(chatsDir, entry.Name())
			file, err := os.Open(fpath)
			if err != nil {
				continue
			}

			var sf sessionFile
			var summary string
			msgCount := 0
			hasUserMsg := false

			scanner := bufio.NewScanner(file)
			scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			lineNum := 0
			for scanner.Scan() {
				line := scanner.Text()
				if line == "" {
					continue
				}

				if lineNum == 0 {
					if err := json.Unmarshal([]byte(line), &sf); err != nil || sf.SessionID == "" {
						break
					}
					lineNum++
					continue
				}

				var sl sessionLine
				if json.Unmarshal([]byte(line), &sl) == nil {
					if sl.Set != nil && !sl.Set.LastUpdated.IsZero() {
						sf.LastUpdated = sl.Set.LastUpdated
					} else if sl.Type != "" {
						msgCount++
						if sl.Type == "user" {
							hasUserMsg = true
							if summary == "" && len(sl.Content) > 0 {
								text := strings.TrimSpace(sl.Content[0].Text)
								for _, chunk := range strings.Split(text, "\n") {
									chunk = strings.TrimSpace(chunk)
									if chunk != "" {
										summary = chunk
										break
									}
								}
							}
						}
					}
				}
				lineNum++
			}
			_ = file.Close()

			if sf.SessionID == "" || sf.Kind == "subagent" || !hasUserMsg {
				continue
			}

			if summary == "" {
				summary = sf.SessionID
			}
			if utf8.RuneCountInString(summary) > 60 {
				summary = string([]rune(summary)[:60]) + "..."
			}

			modTime := sf.LastUpdated
			if modTime.IsZero() {
				modTime = sf.StartTime
			}

			sessionMap[sf.SessionID] = core.AgentSessionInfo{
				ID:           sf.SessionID,
				Summary:      summary,
				MessageCount: msgCount,
				ModifiedAt:   modTime,
			}
		}
	}

	var sessions []core.AgentSessionInfo
	for _, info := range sessionMap {
		sessions = append(sessions, info)
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModifiedAt.After(sessions[j].ModifiedAt)
	})

	return sessions, nil
}
