package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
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
	core.RegisterAgent("gemini", New)
}

// Agent drives the Gemini CLI in headless mode using -p --output-format stream-json.
//
// Modes (maps to Gemini CLI approval flags):
//   - "default":   standard approval mode (prompt for each tool use)
//   - "auto_edit": auto-approve edit tools, ask for others
//   - "yolo":      auto-approve all tools (-y / --approval-mode yolo)
//   - "plan":      read-only plan mode (--approval-mode plan)
type Agent struct {
	workDir      string
	model        string
	mode         string
	cmd          string   // CLI binary name, default "gemini"
	cliExtraArgs []string // extra args from cmd after the binary name
	configEnv    []string // env vars from [projects.agent.options.env]
	timeout      time.Duration
	providers    []core.ProviderConfig
	activeIdx    int
	sessionEnv   []string
	mu           sync.RWMutex
}

func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	model, _ := opts["model"].(string)
	mode, _ := opts["mode"].(string)
	mode = normalizeMode(mode)
	cmd, extraArgs := core.ParseCmdOpts(opts, "gemini")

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
			slog.Debug("gemini: timeout_mins has unexpected type", "type", fmt.Sprintf("%T", v))
		}
	}
	var timeout time.Duration
	if timeoutMins > 0 {
		timeout = time.Duration(timeoutMins) * time.Minute
	}

	if _, err := exec.LookPath(cmd); err != nil {
		return nil, fmt.Errorf("gemini: %q CLI not found in PATH, install with: npm i -g @google/gemini-cli", cmd)
	}

	return &Agent{
		workDir:      workDir,
		model:        model,
		mode:         mode,
		cmd:          cmd,
		cliExtraArgs: extraArgs,
		configEnv:    core.ParseConfigEnv(opts),
		timeout:      timeout,
		activeIdx:    -1,
	}, nil
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yolo", "auto", "force", "bypasspermissions":
		return "yolo"
	case "auto_edit", "autoedit", "edit", "acceptedits":
		return "auto_edit"
	case "plan":
		return "plan"
	default:
		return "default"
	}
}

func (a *Agent) Name() string { return "gemini" }

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workDir = dir
	slog.Info("gemini: work_dir changed", "work_dir", dir)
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
	slog.Info("gemini: model changed", "model", model)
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

func (a *Agent) AvailableModels(ctx context.Context) []core.ModelOption {
	if models := a.configuredModels(); len(models) > 0 {
		return models
	}
	if models := a.fetchModelsFromAPI(ctx); len(models) > 0 {
		return models
	}
	// Matches Gemini CLI's own "Select Model" list.
	return []core.ModelOption{
		{Name: "gemini-3.1-pro-preview", Desc: "Gemini 3.1 Pro Preview"},
		{Name: "gemini-3-flash-preview", Desc: "Gemini 3 Flash Preview"},
		{Name: "gemini-2.5-pro", Desc: "Gemini 2.5 Pro"},
		{Name: "gemini-2.5-flash", Desc: "Gemini 2.5 Flash"},
		{Name: "gemini-2.5-flash-lite", Desc: "Gemini 2.5 Flash Lite"},
	}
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
		slog.Debug("gemini: failed to fetch models", "error", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var result struct {
		Models []struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
			Description string `json:"description"`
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
	model := a.model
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

	return newGeminiSession(ctx, cmd, extraArgs, workDir, model, mode, sessionID, extraEnv, timeout)
}

// ListSessions reads sessions from ~/.gemini/tmp/<project_hash>/chats/.
func (a *Agent) ListSessions(_ context.Context) ([]core.AgentSessionInfo, error) {
	return listGeminiSessions(a.workDir)
}

func (a *Agent) DeleteSession(_ context.Context, sessionID string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("gemini: cannot determine home dir: %w", err)
	}
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", geminiProjectSlug(a.workDir), "chats")
	// Session files are named session-<timestamp>-<uuid_prefix>.(json|jsonl), not <uuid>.json.
	// Scan the directory to find the file containing the matching sessionId.
	entries, err := os.ReadDir(chatsDir)
	if err != nil {
		return fmt.Errorf("session file not found: %s", sessionID)
	}
	for _, entry := range entries {
		if entry.IsDir() || !isGeminiSessionFile(entry.Name()) {
			continue
		}
		fpath := filepath.Join(chatsDir, entry.Name())
		sf, err := readGeminiSessionFile(fpath)
		if err == nil && sf.SessionID == sessionID {
			return os.Remove(fpath)
		}
	}
	return fmt.Errorf("session file not found: %s", sessionID)
}

func (a *Agent) Stop() error { return nil }

// ── ModeSwitcher ────────────────────────────────────────────────

func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizeMode(mode)
	slog.Info("gemini: mode changed", "mode", a.mode)
}

func (a *Agent) GetMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()

	opts := map[string]any{
		"model":        a.model,
		"mode":         a.mode,
		"timeout_mins": int64(a.timeout / time.Minute),
	}
	if a.cmd != "" {
		opts["cmd"] = append([]string{a.cmd}, a.cliExtraArgs...)
	}
	if len(a.configEnv) > 0 {
		env := make(map[string]string, len(a.configEnv))
		for _, entry := range a.configEnv {
			if key, value, ok := strings.Cut(entry, "="); ok {
				env[key] = value
			}
		}
		opts["env"] = env
	}
	return opts
}

func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "default", Name: "Default", NameZh: "默认", Desc: "Prompt for approval on each tool use", DescZh: "每次工具调用都需要确认"},
		{Key: "auto_edit", Name: "Auto Edit", NameZh: "自动编辑", Desc: "Auto-approve edit tools, ask for others", DescZh: "编辑工具自动通过，其他仍需确认"},
		{Key: "yolo", Name: "YOLO", NameZh: "全自动", Desc: "Auto-approve all tool calls", DescZh: "自动批准所有工具调用"},
		{Key: "plan", Name: "Plan", NameZh: "规划模式", Desc: "Read-only plan mode, no execution", DescZh: "只读规划模式，不做修改"},
	}
}

// ── CommandProvider implementation ────────────────────────────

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

// ── SkillProvider implementation ──────────────────────────────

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

// ── ContextCompressor implementation ──────────────────────────
// Gemini CLI has no interactive compress/compact command.
// Return "" so engine reports "not supported" instead of sending
// a bogus "/compress" prompt to the model.

func (a *Agent) CompressCommand() string { return "" }

// ── MemoryFileProvider implementation ─────────────────────────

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

// ── ProviderSwitcher ────────────────────────────────────────────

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
		slog.Info("gemini: provider cleared")
		return true
	}
	for i, p := range a.providers {
		if p.Name == name {
			a.activeIdx = i
			slog.Info("gemini: provider switched", "provider", name)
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

// ── Session listing ─────────────────────────────────────────────

// geminiProjectSlug looks up the directory name Gemini CLI uses under ~/.gemini/tmp/
// for a given project path. It reads ~/.gemini/projects.json (the CLI's slug registry)
// and falls back to a slugified basename if the project isn't registered.
func geminiProjectSlug(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return slugify(filepath.Base(abs))
	}

	// Read the Gemini CLI project registry
	data, err := os.ReadFile(filepath.Join(homeDir, ".gemini", "projects.json"))
	if err == nil {
		var registry struct {
			Projects map[string]string `json:"projects"`
		}
		if json.Unmarshal(data, &registry) == nil {
			// Normalize path for lookup (Gemini CLI uses path.normalize)
			normalized := filepath.Clean(abs)
			if slug, ok := registry.Projects[normalized]; ok {
				return slug
			}
		}
	}

	// Fallback: replicate Gemini CLI's slugify logic
	return slugify(filepath.Base(abs))
}

// slugify replicates the Gemini CLI's slug generation:
// lowercase, replace non-alphanumeric with hyphens, collapse consecutive hyphens.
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
	// Collapse consecutive hyphens and trim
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

// sessionFile represents the JSON structure of a Gemini CLI session file.
type sessionFile struct {
	SessionID   string           `json:"sessionId"`
	ProjectHash string           `json:"projectHash"`
	StartTime   time.Time        `json:"startTime"`
	LastUpdated time.Time        `json:"lastUpdated"`
	Messages    []sessionMessage `json:"messages"`
	Kind        string           `json:"kind"`
}

// sessionMessage represents a message in the Gemini session file.
// The Content field is flexible: Gemini CLI can serialize it as either
// a plain string or an array of {text: "..."} parts.
type sessionMessage struct {
	Type       string          `json:"type"`
	RawContent json.RawMessage `json:"content"`
}

// textContent extracts text from the flexible content field.
func (m *sessionMessage) textContent() string {
	if len(m.RawContent) == 0 {
		return ""
	}
	// Try as plain string first
	var s string
	if json.Unmarshal(m.RawContent, &s) == nil {
		return s
	}
	// Try as array of {text: "..."} parts
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(m.RawContent, &parts) == nil {
		var texts []string
		for _, p := range parts {
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return ""
}

func listGeminiSessions(workDir string) ([]core.AgentSessionInfo, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("gemini: cannot determine home dir: %w", err)
	}

	slug := geminiProjectSlug(workDir)
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", slug, "chats")

	entries, err := os.ReadDir(chatsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("gemini: read chats dir: %w", err)
	}

	var sessions []core.AgentSessionInfo
	for _, entry := range entries {
		if entry.IsDir() || !isGeminiSessionFile(entry.Name()) {
			continue
		}

		sf, err := readGeminiSessionFile(filepath.Join(chatsDir, entry.Name()))
		if err != nil || sf.SessionID == "" {
			continue
		}

		// Skip subagent sessions (internal agent-spawned sessions)
		if sf.Kind == "subagent" {
			continue
		}

		// Skip sessions with no user messages
		hasUserMsg := false
		for _, msg := range sf.Messages {
			if msg.Type == "user" {
				hasUserMsg = true
				break
			}
		}
		if !hasUserMsg {
			continue
		}

		summary := extractSessionSummary(sf)
		if utf8.RuneCountInString(summary) > 60 {
			summary = string([]rune(summary)[:60]) + "..."
		}

		msgCount := len(sf.Messages)
		modTime := sf.LastUpdated
		if modTime.IsZero() {
			modTime = sf.StartTime
		}

		sessions = append(sessions, core.AgentSessionInfo{
			ID:           sf.SessionID,
			Summary:      summary,
			MessageCount: msgCount,
			ModifiedAt:   modTime,
		})
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModifiedAt.After(sessions[j].ModifiedAt)
	})

	return sessions, nil
}

func isGeminiSessionFile(name string) bool {
	return strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".jsonl")
}

func readGeminiSessionFile(path string) (*sessionFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".jsonl") {
		return parseGeminiJSONLSession(data)
	}

	var sf sessionFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}

// parseGeminiJSONLSession reads the newer Gemini CLI session format, one JSON
// record per line, the same way Gemini CLI's own loadConversationRecord does
// (packages/core/src/services/chatRecordingService.ts):
//
//   - a metadata record (sessionId, projectHash, ...) may also carry messages;
//   - a message record has a string "id"; a later record with the same id
//     replaces the earlier one in place;
//   - {"$set": {...}} merges metadata; a "messages" array in it is a full
//     checkpoint that replaces all messages read so far;
//   - {"$patch": {...}} updates message content by id ("id"/"content" or
//     "updates"), removes messages ("removeIds") and moves the listed
//     messages to the end in the given order ("orderIds");
//   - {"$rewindTo": "<id>"} drops that message and everything after it, or
//     all messages when the id is unknown.
//
// Lines that do not parse (for example a line still being written) are
// skipped so one bad line does not hide the whole session.
func parseGeminiJSONLSession(data []byte) (*sessionFile, error) {
	var sf sessionFile
	msgs := newGeminiMessageLog()
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			continue
		}

		if rewindRaw, ok := raw["$rewindTo"]; ok {
			var id string
			if json.Unmarshal(rewindRaw, &id) == nil {
				msgs.rewindTo(id)
			}
			continue
		}
		if patchRaw, ok := raw["$patch"]; ok {
			msgs.applyPatch(patchRaw)
			continue
		}
		if id, ok := geminiRecordID(raw); ok {
			var msg sessionMessage
			if json.Unmarshal([]byte(line), &msg) != nil {
				continue
			}
			msgs.set(id, msg)
			if tsRaw, ok := raw["timestamp"]; ok {
				// Parse the timestamp on its own so an empty or odd value
				// only loses the timestamp, not the message.
				var ts time.Time
				if json.Unmarshal(tsRaw, &ts) == nil && ts.After(sf.LastUpdated) {
					sf.LastUpdated = ts
				}
			}
			continue
		}
		if setRaw, ok := raw["$set"]; ok {
			var set map[string]json.RawMessage
			if json.Unmarshal(setRaw, &set) != nil {
				continue
			}
			mergeGeminiMetadata(&sf, set)
			if messagesRaw, ok := set["messages"]; ok {
				var checkpoint []json.RawMessage
				if json.Unmarshal(messagesRaw, &checkpoint) == nil {
					msgs.clear()
					msgs.addAll(checkpoint)
				}
			}
			continue
		}
		if _, ok := raw["sessionId"]; ok {
			mergeGeminiMetadata(&sf, raw)
			if messagesRaw, ok := raw["messages"]; ok {
				var list []json.RawMessage
				if json.Unmarshal(messagesRaw, &list) == nil {
					msgs.addAll(list)
				}
			}
		}
	}
	sf.Messages = msgs.messages()
	return &sf, nil
}

// geminiRecordID returns the string "id" of a message record. Records with
// a "$patch" key are patches, not messages, even if they carry an id.
func geminiRecordID(raw map[string]json.RawMessage) (string, bool) {
	if _, isPatch := raw["$patch"]; isPatch {
		return "", false
	}
	idRaw, ok := raw["id"]
	if !ok {
		return "", false
	}
	var id string
	if json.Unmarshal(idRaw, &id) != nil {
		return "", false
	}
	return id, true
}

func mergeGeminiMetadata(sf *sessionFile, fields map[string]json.RawMessage) {
	var meta struct {
		SessionID   string    `json:"sessionId"`
		ProjectHash string    `json:"projectHash"`
		StartTime   time.Time `json:"startTime"`
		LastUpdated time.Time `json:"lastUpdated"`
		Kind        string    `json:"kind"`
	}
	for key, dst := range map[string]any{
		"sessionId":   &meta.SessionID,
		"projectHash": &meta.ProjectHash,
		"startTime":   &meta.StartTime,
		"lastUpdated": &meta.LastUpdated,
		"kind":        &meta.Kind,
	} {
		if v, ok := fields[key]; ok {
			_ = json.Unmarshal(v, dst)
		}
	}
	if meta.SessionID != "" {
		sf.SessionID = meta.SessionID
	}
	if meta.ProjectHash != "" {
		sf.ProjectHash = meta.ProjectHash
	}
	if !meta.StartTime.IsZero() {
		sf.StartTime = meta.StartTime
	}
	if !meta.LastUpdated.IsZero() {
		sf.LastUpdated = meta.LastUpdated
	}
	if meta.Kind != "" {
		sf.Kind = meta.Kind
	}
}

// geminiMessageLog is an insertion-ordered map of messages keyed by id,
// matching the JavaScript Map Gemini CLI uses: re-setting an existing id
// keeps its position, deleting and re-adding moves it to the end.
type geminiMessageLog struct {
	order []string
	byID  map[string]sessionMessage
}

func newGeminiMessageLog() *geminiMessageLog {
	return &geminiMessageLog{byID: map[string]sessionMessage{}}
}

func (l *geminiMessageLog) set(id string, msg sessionMessage) {
	if _, seen := l.byID[id]; !seen {
		l.order = append(l.order, id)
	}
	l.byID[id] = msg
}

func (l *geminiMessageLog) remove(id string) {
	if _, seen := l.byID[id]; !seen {
		return
	}
	delete(l.byID, id)
	for i, v := range l.order {
		if v == id {
			l.order = append(l.order[:i], l.order[i+1:]...)
			return
		}
	}
}

func (l *geminiMessageLog) clear() {
	l.order = nil
	l.byID = map[string]sessionMessage{}
}

// addAll adds message records from a metadata or checkpoint "messages" array.
func (l *geminiMessageLog) addAll(list []json.RawMessage) {
	for _, item := range list {
		var raw map[string]json.RawMessage
		if json.Unmarshal(item, &raw) != nil {
			continue
		}
		id, ok := geminiRecordID(raw)
		if !ok {
			continue
		}
		var msg sessionMessage
		if json.Unmarshal(item, &msg) == nil {
			l.set(id, msg)
		}
	}
}

func (l *geminiMessageLog) rewindTo(id string) {
	for i, v := range l.order {
		if v == id {
			for _, dropped := range l.order[i:] {
				delete(l.byID, dropped)
			}
			l.order = l.order[:i]
			return
		}
	}
	l.clear()
}

func (l *geminiMessageLog) applyPatch(patchRaw json.RawMessage) {
	var patch struct {
		ID       *string           `json:"id"`
		Content  json.RawMessage   `json:"content"`
		Updates  []json.RawMessage `json:"updates"`
		RemoveID []json.RawMessage `json:"removeIds"`
		OrderIDs []json.RawMessage `json:"orderIds"`
	}
	if json.Unmarshal(patchRaw, &patch) != nil {
		return
	}
	if patch.ID != nil {
		l.patchContent(*patch.ID, patch.Content)
	}
	for _, updateRaw := range patch.Updates {
		var update struct {
			ID      *string         `json:"id"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(updateRaw, &update) == nil && update.ID != nil {
			l.patchContent(*update.ID, update.Content)
		}
	}
	for _, idRaw := range patch.RemoveID {
		var id string
		if json.Unmarshal(idRaw, &id) == nil {
			l.remove(id)
		}
	}
	if len(patch.OrderIDs) > 0 {
		var ordered []string
		inOrder := map[string]bool{}
		for _, idRaw := range patch.OrderIDs {
			var id string
			if json.Unmarshal(idRaw, &id) != nil || inOrder[id] {
				continue
			}
			if _, seen := l.byID[id]; seen {
				inOrder[id] = true
				ordered = append(ordered, id)
			}
		}
		var reordered []string
		for _, id := range l.order {
			if !inOrder[id] {
				reordered = append(reordered, id)
			}
		}
		l.order = append(reordered, ordered...)
	}
}

func (l *geminiMessageLog) patchContent(id string, content json.RawMessage) {
	msg, seen := l.byID[id]
	if !seen || len(content) == 0 || string(content) == "null" {
		return
	}
	msg.RawContent = content
	l.byID[id] = msg
}

func (l *geminiMessageLog) messages() []sessionMessage {
	out := make([]sessionMessage, 0, len(l.order))
	for _, id := range l.order {
		out = append(out, l.byID[id])
	}
	return out
}

// extractSessionSummary picks the first meaningful user text as the session summary.
func extractSessionSummary(sf *sessionFile) string {
	for _, msg := range sf.Messages {
		if msg.Type != "user" {
			continue
		}
		text := strings.TrimSpace(msg.textContent())
		if text == "" {
			continue
		}
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "{") && strings.HasSuffix(line, "}") {
				continue
			}
			return line
		}
	}
	if len(sf.SessionID) > 12 {
		return sf.SessionID[:12] + "..."
	}
	return sf.SessionID
}

// GetSessionHistory reads the saved Gemini conversation for /history after a switch.
func (a *Agent) GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]core.HistoryEntry, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("gemini: cannot determine home dir: %w", err)
	}
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", geminiProjectSlug(a.GetWorkDir()), "chats")
	files, err := os.ReadDir(chatsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("gemini: read chats dir: %w", err)
	}

	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if file.IsDir() || !isGeminiSessionFile(file.Name()) {
			continue
		}
		path := filepath.Join(chatsDir, file.Name())
		sf, err := readGeminiSessionFile(path)
		if err != nil {
			slog.Debug("gemini: skip unreadable session file", "path", path, "error", err)
			continue
		}
		if sf.SessionID != sessionID || sf.Kind == "subagent" {
			continue
		}
		var history []core.HistoryEntry
		for _, msg := range sf.Messages {
			role := "assistant"
			switch msg.Type {
			case "user":
				role = "user"
			case "gemini", "assistant":
			default:
				continue
			}
			if content := strings.TrimSpace(msg.textContent()); content != "" {
				history = append(history, core.HistoryEntry{Role: role, Content: content})
			}
		}
		if limit > 0 && len(history) > limit {
			history = history[len(history)-limit:]
		}
		return history, nil
	}
	return nil, fmt.Errorf("gemini: session %q not found", sessionID)
}
