// Package codebuddy implements the cc-connect Agent adapter for the
// CodeBuddy CLI (https://codebuddy.ai). It speaks CodeBuddy's stream-json
// wire protocol (same shape as Claude Code's) and maps it onto core.Event.
//
// Wire protocol notes (verified against CodeBuddy 2.172.1):
//   - Sessions are long-running processes started with
//     `codebuddy --print --input-format stream-json --output-format stream-json --verbose`.
//   - Permission decisions use a control_request/control_response protocol
//     whose response shape DIFFERS from Claude Code: the allow path reads
//     `response.response.allowed` (bool), not `behavior`. Sending the CC
//     shape results in "Permission denied by SDK" (spike-verified
//     2026-10-24). This adapter therefore hardcodes the CB-native shape:
//     allow  = {"allowed": true,  "updatedInput": ...}
//     deny   = {"allowed": false, "reason": "..."}
//     and never re-sends a decision with an alternate shape at runtime:
//     once CB has recorded a denial for a request_id, re-sending does not
//     revive the tool call. CB_NATIVE_INTEGRATION=1 probes guard against
//     a future CLI release changing the contract.
package codebuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("codebuddy", New)
}

// Agent implements core.Agent for the CodeBuddy CLI.
type Agent struct {
	workDir             string
	cmd                 string
	cliExtraArgs        []string
	cmdArgsFlag         string
	model               string
	reasoningEffort     string // "minimal" | "low" | "medium" | "high" | "xhigh" | "max"
	mode                string
	allowedTools        []string
	disallowedTools     []string
	maxContextTokens    int
	contextWindowTokens int
	pluginDirs          []string
	systemPrompt        string
	appendSystemPrompt  string
	platformPrompt      string
	configEnv           []string
	sessionEnv          []string
	spawnOpts           core.SpawnOptions
	lang                core.Language

	mu sync.RWMutex
}

// New builds a codebuddy Agent from [projects.agent.options] entries.
func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	if _, err := os.Stat(workDir); os.IsNotExist(err) {
		return nil, fmt.Errorf("codebuddy: work_dir %q does not exist", workDir)
	}
	cmd, cliExtraArgs := core.ParseCmdOpts(opts, "codebuddy")
	cmdArgsFlag, _ := opts["cmd_args_flag"].(string)
	model, _ := opts["model"].(string)
	reasoningEffort, _ := opts["reasoning_effort"].(string)
	mode, _ := opts["mode"].(string)
	mode = normalizePermissionMode(mode)
	systemPrompt, _ := opts["system_prompt"].(string)
	appendSystemPrompt, _ := opts["append_system_prompt"].(string)
	langRaw, _ := opts["language"].(string)
	lang := core.NormalizeLanguageString(langRaw)

	var pluginDirs []string
	if dir, ok := opts["plugin_dir"].(string); ok && dir != "" {
		pluginDirs = []string{dir}
	} else if dirs, ok := opts["plugin_dir"].([]any); ok {
		for _, d := range dirs {
			if s, ok := d.(string); ok && s != "" {
				pluginDirs = append(pluginDirs, s)
			}
		}
	}

	allowedTools := stringSliceFromOpts(opts, "allowed_tools")
	disallowedTools := stringSliceFromOpts(opts, "disallowed_tools")
	maxContextTokens := intFromOpts(opts, "max_context_tokens")
	contextWindowTokens := intFromOpts(opts, "context_window_tokens")

	spawnOpts := core.SpawnOptions{}
	spawnOpts.RunAsUser, _ = opts["run_as_user"].(string)
	if env, ok := opts["run_as_env"].([]any); ok {
		for _, v := range env {
			if s, ok := v.(string); ok {
				spawnOpts.EnvAllowlist = append(spawnOpts.EnvAllowlist, s)
			}
		}
	} else if env, ok := opts["run_as_env"].([]string); ok {
		spawnOpts.EnvAllowlist = append(spawnOpts.EnvAllowlist, env...)
	}

	if !spawnOpts.IsolationMode() {
		if _, err := exec.LookPath(cmd); err != nil {
			return nil, fmt.Errorf("codebuddy: %q CLI not found in PATH, please install it first", cmd)
		}
	}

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
		workDir:             workDir,
		cmd:                 cmd,
		cliExtraArgs:        cliExtraArgs,
		cmdArgsFlag:         cmdArgsFlag,
		model:               model,
		reasoningEffort:     normalizeEffort(reasoningEffort),
		mode:                mode,
		systemPrompt:        systemPrompt,
		appendSystemPrompt:  appendSystemPrompt,
		pluginDirs:          pluginDirs,
		allowedTools:        allowedTools,
		disallowedTools:     disallowedTools,
		maxContextTokens:    maxContextTokens,
		contextWindowTokens: contextWindowTokens,
		configEnv:           configEnv,
		spawnOpts:           spawnOpts,
		lang:                lang,
	}, nil
}

func stringSliceFromOpts(opts map[string]any, key string) []string {
	raw, ok := opts[key].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func intFromOpts(opts map[string]any, key string) int {
	switch v := opts[key].(type) {
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return int(v)
		}
	case float64:
		if v > 0 {
			return int(v)
		}
	}
	return 0
}

// normalizeEffort maps aliases to CodeBuddy --effort values. CB 2.172.1
// accepts minimal/low/medium/high/xhigh/max (verified via --help).
func normalizeEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "x-high":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

// normalizePermissionMode maps user-friendly aliases to CB --permission-mode values.
func normalizePermissionMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "acceptedits", "accept-edits", "accept_edits", "edit":
		return "acceptEdits"
	case "plan":
		return "plan"
	case "auto":
		return "auto"
	case "bypasspermissions", "bypass-permissions", "bypass_permissions",
		"yolo":
		return "bypassPermissions"
	case "dontask", "dont-ask", "dont_ask":
		return "dontAsk"
	default:
		return "default"
	}
}

func (a *Agent) Name() string           { return "codebuddy" }
func (a *Agent) CLIBinaryName() string  { return a.cmd }
func (a *Agent) CLIDisplayName() string { return "CodeBuddy" }

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workDir = dir
}

func (a *Agent) GetWorkDir() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workDir
}

func (a *Agent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
}

func (a *Agent) GetModel() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.model
}

func (a *Agent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reasoningEffort = normalizeEffort(effort)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.reasoningEffort
}

func (a *Agent) AvailableReasoningEfforts() []string {
	return []string{"minimal", "low", "medium", "high", "xhigh", "max"}
}

func (a *Agent) AvailableModels(_ context.Context) []core.ModelOption {
	return nil
}

func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = env
}

func (a *Agent) SetPlatformPrompt(prompt string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.platformPrompt = prompt
}

func (a *Agent) ValidateSessionID(_ context.Context, sessionID string) bool {
	if sessionID == "" || sessionID == core.ContinueSession {
		return false
	}
	a.mu.RLock()
	homeDir := a.configHome()
	workDir := a.workDir
	a.mu.RUnlock()
	return validateSessionIDInProject(homeDir, workDir, sessionID)
}

// validateSessionIDInProject reports whether sessionID has a .jsonl file
// under the per-project directory CodeBuddy derives from workDir.
func validateSessionIDInProject(configHome, workDir, sessionID string) bool {
	if sessionID == "" || configHome == "" || workDir == "" {
		return false
	}
	// Reject anything that could escape the projects directory.
	if strings.ContainsAny(sessionID, "/\\") || strings.Contains(sessionID, "..") {
		return false
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return false
	}
	projectDir := findProjectDir(configHome, absWorkDir)
	if projectDir == "" {
		return false
	}
	_, err = os.Stat(filepath.Join(projectDir, sessionID+".jsonl"))
	return err == nil
}

// StartSession creates or resumes a persistent CodeBuddy session.
func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	a.mu.Lock()
	tools := make([]string, len(a.allowedTools))
	copy(tools, a.allowedTools)
	disTools := make([]string, len(a.disallowedTools))
	copy(disTools, a.disallowedTools)
	maxTok := a.maxContextTokens
	ctxWin := a.contextWindowTokens
	model := a.model
	effort := a.reasoningEffort
	workDir := a.workDir
	mode := a.mode
	pluginDirs := make([]string, len(a.pluginDirs))
	copy(pluginDirs, a.pluginDirs)
	systemPrompt := a.systemPrompt
	appendSystemPrompt := a.appendSystemPrompt
	platformPrompt := a.platformPrompt
	lang := a.lang

	extraEnv := append([]string{}, a.configEnv...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	a.mu.Unlock()

	return newSession(ctx, sessionOpts{
		workDir:            workDir,
		cliBin:             a.cmd,
		cliExtraArgs:       a.cliExtraArgs,
		cmdArgsFlag:        a.cmdArgsFlag,
		model:              model,
		effort:             effort,
		sessionID:          sessionID,
		mode:               mode,
		systemPrompt:       systemPrompt,
		appendSystemPrompt: appendSystemPrompt,
		platformPrompt:     platformPrompt,
		allowedTools:       tools,
		disallowedTools:    disTools,
		pluginDirs:         pluginDirs,
		extraEnv:           extraEnv,
		spawnOpts:          a.spawnOpts,
		maxContextTokens:   maxTok,
		ctxWindowTokens:    ctxWin,
		lang:               lang,
	})
}

func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	return listSessions(a.configHomeLocked(), a.workDirLocked())
}

func (a *Agent) configHomeLocked() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.configHome()
}

func (a *Agent) workDirLocked() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workDir
}

func (a *Agent) GetSessionHistory(_ context.Context, sessionID string, limit int) ([]core.HistoryEntry, error) {
	configHome := a.configHomeLocked()
	if configHome == "" {
		return nil, fmt.Errorf("codebuddy: cannot determine config home")
	}
	return getSessionHistory(configHome, a.workDirLocked(), sessionID, limit)
}

func (a *Agent) DeleteSession(_ context.Context, sessionID string) error {
	configHome := a.configHomeLocked()
	if configHome == "" {
		return fmt.Errorf("codebuddy: cannot determine config home")
	}
	return deleteSession(configHome, a.workDirLocked(), sessionID)
}

func (a *Agent) Stop() error { return nil }

// configHome resolves the CodeBuddy config directory: CODEBUDDY_CONFIG_DIR
// from the configured env wins, else ~/.codebuddy.
func (a *Agent) configHome() string {
	a.mu.RLock()
	env := append(append([]string{}, a.configEnv...), a.sessionEnv...)
	a.mu.RUnlock()
	if ch := configHomeFromEnv(env); ch != "" {
		return ch
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codebuddy")
}

func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizePermissionMode(mode)
	slog.Info("codebuddy: permission mode changed", "mode", a.mode)
}

func (a *Agent) GetMode() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.mode
}

func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "default", Name: "Default", NameZh: "默认", Desc: "Ask permission for every tool call", DescZh: "每次工具调用都需确认"},
		{Key: "acceptEdits", Name: "Accept Edits", NameZh: "接受编辑", Desc: "Auto-approve file edits, ask for others", DescZh: "自动允许文件编辑，其他需确认"},
		{Key: "plan", Name: "Plan Mode", NameZh: "计划模式", Desc: "Plan only, no execution until approved", DescZh: "只做规划不执行，审批后再执行"},
		{Key: "auto", Name: "Auto", NameZh: "自动模式", Desc: "CodeBuddy decides when to ask for permission", DescZh: "由 CodeBuddy 自动判断何时需要确认"},
		{Key: "bypassPermissions", Name: "YOLO", NameZh: "YOLO 模式", Desc: "Auto-approve everything (CodeBuddy may still ask for high-risk tools)", DescZh: "全部自动通过（CodeBuddy 对高危操作仍可能询问）"},
		{Key: "dontAsk", Name: "Don't Ask", NameZh: "静默拒绝", Desc: "Auto-deny tools unless pre-approved via allowed_tools", DescZh: "未预授权的工具自动拒绝，不弹确认"},
	}
}

func (a *Agent) AddAllowedTools(tools ...string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range tools {
		if t == "" {
			continue
		}
		dup := false
		for _, e := range a.allowedTools {
			if strings.EqualFold(e, t) {
				dup = true
				break
			}
		}
		if !dup {
			a.allowedTools = append(a.allowedTools, t)
		}
	}
	return nil
}

func (a *Agent) GetAllowedTools() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]string, len(a.allowedTools))
	copy(out, a.allowedTools)
	return out
}

func (a *Agent) GetDisallowedTools() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]string, len(a.disallowedTools))
	copy(out, a.disallowedTools)
	return out
}

// CompressCommand implements core.ContextCompressor. CodeBuddy exposes the
// same /compact slash command (verified in the init event's slash_commands).
func (a *Agent) CompressCommand() string { return "/compact" }

// HasSystemPromptSupport reports whether the agent accepts a cc-connect
// system prompt. CodeBuddy only offers --append-system-prompt (inline), which
// risks the Windows 8192-char command-line limit; callers may disable it via
// disable_agent_prompt. The capability itself exists, so report true.
func (a *Agent) HasSystemPromptSupport() bool { return true }

// WorkspaceAgentOptions snapshots user-configured options for per-workspace
// agent instances (core.WorkspaceAgentOptionSnapshotter).
func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{
		"mode": a.mode,
	}
	if len(a.configEnv) > 0 {
		envMap := make(map[string]string, len(a.configEnv))
		for _, kv := range a.configEnv {
			k, v, _ := strings.Cut(kv, "=")
			envMap[k] = v
		}
		opts["env"] = envMap
	}
	if a.cmd != "" && a.cmd != "codebuddy" {
		if len(a.cliExtraArgs) == 0 {
			opts["cmd"] = a.cmd
		} else {
			opts["cmd"] = a.cmd + " " + strings.Join(a.cliExtraArgs, " ")
		}
	} else if len(a.cliExtraArgs) > 0 {
		opts["cmd"] = "codebuddy " + strings.Join(a.cliExtraArgs, " ")
	}
	if a.cmdArgsFlag != "" {
		opts["cmd_args_flag"] = a.cmdArgsFlag
	}
	if a.model != "" {
		opts["model"] = a.model
	}
	if a.reasoningEffort != "" {
		opts["reasoning_effort"] = a.reasoningEffort
	}
	if len(a.allowedTools) > 0 {
		opts["allowed_tools"] = stringsToAny(a.allowedTools)
	}
	if len(a.disallowedTools) > 0 {
		opts["disallowed_tools"] = stringsToAny(a.disallowedTools)
	}
	if a.maxContextTokens > 0 {
		opts["max_context_tokens"] = a.maxContextTokens
	}
	if a.contextWindowTokens > 0 {
		opts["context_window_tokens"] = a.contextWindowTokens
	}
	if len(a.pluginDirs) > 0 {
		opts["plugin_dir"] = stringsToAny(a.pluginDirs)
	}
	if a.systemPrompt != "" {
		opts["system_prompt"] = a.systemPrompt
	}
	if a.appendSystemPrompt != "" {
		opts["append_system_prompt"] = a.appendSystemPrompt
	}
	return opts
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// summarizeInput produces a human-readable one-liner for permission cards.
func summarizeInput(tool string, input any) string {
	m, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	switch tool {
	case "Read", "Edit", "Write":
		if fp, ok := m["file_path"].(string); ok {
			return fp
		}
	case "Bash", "PowerShell":
		if cmd, ok := m["command"].(string); ok {
			return cmd
		}
	case "Grep", "Glob":
		if p, ok := m["pattern"].(string); ok {
			return p
		}
		if p, ok := m["glob_pattern"].(string); ok {
			return p
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

// parseUserQuestions extracts structured questions from AskUserQuestion input.
func parseUserQuestions(input map[string]any) []core.UserQuestion {
	questionsRaw, ok := input["questions"].([]any)
	if !ok || len(questionsRaw) == 0 {
		return nil
	}
	var questions []core.UserQuestion
	for _, qRaw := range questionsRaw {
		qMap, ok := qRaw.(map[string]any)
		if !ok {
			continue
		}
		q := core.UserQuestion{
			Question:    strVal(qMap, "question"),
			Header:      strVal(qMap, "header"),
			MultiSelect: boolVal(qMap, "multiSelect"),
		}
		if optsRaw, ok := qMap["options"].([]any); ok {
			for _, oRaw := range optsRaw {
				oMap, ok := oRaw.(map[string]any)
				if !ok {
					continue
				}
				q.Options = append(q.Options, core.UserQuestionOption{
					Label:       strVal(oMap, "label"),
					Description: strVal(oMap, "description"),
				})
			}
		}
		if q.Question != "" {
			questions = append(questions, q)
		}
	}
	return questions
}

func strVal(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func boolVal(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

// encodeProjectKey converts an absolute path to CodeBuddy's project key
// format. CB stores sessions at ~/.codebuddy/projects/<key>/<session>.jsonl
// with the same encoding scheme as Claude Code: separators, punctuation and
// non-ASCII characters become hyphens (spike-verified: identical layout).
func encodeProjectKey(absPath string) string {
	normalized := strings.ReplaceAll(absPath, "\\", "/")
	var result strings.Builder
	for _, r := range normalized {
		if r == '/' || r == ':' || r == '_' || r == ' ' || r == '~' || r == '.' || r == '@' {
			result.WriteRune('-')
		} else if r < 128 {
			result.WriteRune(r)
		} else {
			result.WriteRune('-')
		}
	}
	return result.String()
}

// findProjectDir locates the CodeBuddy session directory for a work dir.
// Tries the CB encoding first, then legacy variants, then falls back to
// scanning the projects directory (mirrors the Claude Code adapter).
func findProjectDir(configHome, absWorkDir string) string {
	projectsBase := filepath.Join(configHome, "projects")

	candidates := []string{
		encodeProjectKey(absWorkDir),
		strings.ReplaceAll(absWorkDir, string(filepath.Separator), "-"),
		strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(absWorkDir),
		strings.NewReplacer("/", "-", "\\", "-", ":", "-", "_", "-").Replace(absWorkDir),
	}
	fwd := strings.ReplaceAll(absWorkDir, "\\", "/")
	candidates = append(candidates, strings.ReplaceAll(fwd, "/", "-"))
	seen := make(map[string]struct{}, len(candidates))
	for _, key := range candidates {
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		dir := filepath.Join(projectsBase, key)
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return dir
		}
	}

	// Fallback: scan for a directory whose session files mention the workDir.
	entries, err := os.ReadDir(projectsBase)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(projectsBase, entry.Name())
		matches, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		if err != nil || len(matches) == 0 {
			continue
		}
		if projectDirMatchesWorkDir(dir, absWorkDir) {
			return dir
		}
	}
	return ""
}

// projectDirMatchesWorkDir reads the cwd field of the first session file in
// dir and reports whether it equals absWorkDir.
func projectDirMatchesWorkDir(dir, absWorkDir string) bool {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	for _, m := range matches {
		cwd := readTranscriptCwd(m)
		if cwd != "" && sameDir(cwd, absWorkDir) {
			return true
		}
	}
	return false
}

// readTranscriptCwd extracts the "cwd" field from the first init-like line.
func readTranscriptCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := newLineScanner(f)
	for sc.Scan() {
		var probe struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(sc.Bytes(), &probe) != nil {
			continue
		}
		if probe.Cwd != "" {
			return probe.Cwd
		}
	}
	return ""
}

func sameDir(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}
