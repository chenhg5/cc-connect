package core

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrLastProject is returned when attempting to delete the only remaining project.
var ErrLastProject = errors.New("cannot delete the last project; add another project first")

// ProjectSettingsUpdate is passed to SetSaveProjectSettings to persist management API PATCH fields.
// The implementation (typically in cmd/cc-connect) maps this to config.ProjectSettingsUpdate.
type ProjectSettingsUpdate struct {
	Language             *string
	AdminFrom            *string
	DisabledCommands     []string
	WorkDir              *string
	Mode                 *string
	AgentType            *string
	ShowContextIndicator *bool
	ShowWorkdirIndicator *bool
	ReplyFooter          *bool
	InjectSender         *bool
	PlatformAllowFrom    map[string]string
	WorkspaceMode        *string
	WorkspaceBaseDir     *string
}

// ManagementServer provides an HTTP REST API for external management tools
// (web dashboards, TUI clients, GUI desktop apps, Mac tray apps, etc.).
type ManagementServer struct {
	port        int
	token       string
	corsOrigins []string
	server      *http.Server
	startedAt   time.Time

	mu      sync.RWMutex
	engines map[string]*Engine // project name → engine

	cronScheduler      *CronScheduler
	timerScheduler     *TimerScheduler
	heartbeatScheduler *HeartbeatScheduler
	bridgeServer       *BridgeServer

	setupFeishuSave      func(req FeishuSetupSaveRequest) error
	setupWeixinSave      func(req WeixinSetupSaveRequest) error
	addPlatformToProject func(projectName, platType string, opts map[string]any, workDir, agentType string) error
	removeProject        func(projectName string) error
	saveProjectSettings  func(projectName string, update ProjectSettingsUpdate) error
	getProjectConfig     func(projectName string) map[string]any
	saveProviderRefs     func(projectName string, refs []string) error
	configFilePath       string
	configView           func(string) (string, error)
	getGlobalSettings    func() map[string]any
	saveGlobalSettings   func(map[string]any) error

	// Global provider callbacks (set by cmd/cc-connect)
	listGlobalProviders  func() ([]GlobalProviderInfo, error)
	addGlobalProvider    func(GlobalProviderInfo) error
	updateGlobalProvider func(name string, info GlobalProviderInfo, presence ProviderUpdatePresence) error
	removeGlobalProvider func(name string) error
	fetchPresets         func() (*ProviderPresetsResponse, error)
	fetchSkillPresets    func() (*SkillPresetsResponse, error)

	// cc-switch migration callback
	listCCSwitchProviders func() ([]CCSwitchProviderInfo, error)
}

// NewManagementServer creates a new management API server.
func NewManagementServer(port int, token string, corsOrigins []string) *ManagementServer {
	return &ManagementServer{
		port:        port,
		token:       token,
		corsOrigins: corsOrigins,
		engines:     make(map[string]*Engine),
		startedAt:   time.Now(),
	}
}

func (m *ManagementServer) RegisterEngine(name string, e *Engine) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.engines[name] = e
}

func (m *ManagementServer) SetCronScheduler(cs *CronScheduler)           { m.cronScheduler = cs }
func (m *ManagementServer) SetTimerScheduler(ts *TimerScheduler)         { m.timerScheduler = ts }
func (m *ManagementServer) SetHeartbeatScheduler(hs *HeartbeatScheduler) { m.heartbeatScheduler = hs }
func (m *ManagementServer) SetBridgeServer(bs *BridgeServer)             { m.bridgeServer = bs }
func (m *ManagementServer) SetSetupFeishuSave(fn func(FeishuSetupSaveRequest) error) {
	m.setupFeishuSave = fn
}
func (m *ManagementServer) SetSetupWeixinSave(fn func(WeixinSetupSaveRequest) error) {
	m.setupWeixinSave = fn
}

func (m *ManagementServer) SetAddPlatformToProject(fn func(string, string, map[string]any, string, string) error) {
	m.addPlatformToProject = fn
}

func (m *ManagementServer) SetRemoveProject(fn func(string) error) {
	m.removeProject = fn
}

func (m *ManagementServer) SetConfigFilePath(path string) {
	m.configFilePath = path
}

func (m *ManagementServer) SetRedactedConfigView(fn func(string) (string, error)) {
	m.configView = fn
}

func (m *ManagementServer) SetSaveProjectSettings(fn func(string, ProjectSettingsUpdate) error) {
	m.saveProjectSettings = fn
}

func (m *ManagementServer) SetGetProjectConfig(fn func(string) map[string]any) {
	m.getProjectConfig = fn
}

func (m *ManagementServer) SetSaveProviderRefs(fn func(string, []string) error) {
	m.saveProviderRefs = fn
}

func (m *ManagementServer) SetGetGlobalSettings(fn func() map[string]any) {
	m.getGlobalSettings = fn
}

func (m *ManagementServer) SetSaveGlobalSettings(fn func(map[string]any) error) {
	m.saveGlobalSettings = fn
}

// GlobalProviderInfo is the wire type for global provider CRUD in the management API.
type GlobalProviderInfo struct {
	Name       string            `json:"name"`
	APIKey     string            `json:"api_key,omitempty"`
	APIKeySet  bool              `json:"api_key_set"`
	BaseURL    string            `json:"base_url,omitempty"`
	Model      string            `json:"model,omitempty"`
	Thinking   string            `json:"thinking,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	EnvKeys    []string          `json:"env_keys,omitempty"`
	AgentTypes []string          `json:"agent_types,omitempty"`
	Models     []struct {
		Model string `json:"model"`
		Alias string `json:"alias,omitempty"`
	} `json:"models,omitempty"`
	Endpoints       map[string]string             `json:"endpoints,omitempty"`
	AgentModels     map[string]string             `json:"agent_models,omitempty"`
	AgentModelLists map[string][]GlobalModelEntry `json:"agent_model_lists,omitempty"`
	Codex           *GlobalCodexConfig            `json:"codex,omitempty"`
}

// GlobalModelEntry is a model entry inside AgentModelLists.
type GlobalModelEntry struct {
	Model string `json:"model"`
	Alias string `json:"alias,omitempty"`
}

// GlobalCodexConfig holds Codex-specific provider settings for the management API.
type GlobalCodexConfig struct {
	EnvKey         string            `json:"env_key,omitempty"`
	WireAPI        string            `json:"wire_api,omitempty"`
	HTTPHeaders    map[string]string `json:"http_headers,omitempty"`
	HTTPHeaderKeys []string          `json:"http_header_keys,omitempty"`
}

func (m *ManagementServer) SetListGlobalProviders(fn func() ([]GlobalProviderInfo, error)) {
	m.listGlobalProviders = fn
}
func (m *ManagementServer) SetAddGlobalProvider(fn func(GlobalProviderInfo) error) {
	m.addGlobalProvider = fn
}

// ProviderUpdatePresence distinguishes an omitted write-only field from an
// explicit replacement or clear. The storage callback merges under its lock.
type ProviderUpdatePresence struct {
	APIKey, Env, BaseURL, Endpoints      bool
	Codex, CodexHTTPHeaders, CodexEnvKey bool
}

func (m *ManagementServer) SetUpdateGlobalProvider(fn func(string, GlobalProviderInfo, ProviderUpdatePresence) error) {
	m.updateGlobalProvider = fn
}
func (m *ManagementServer) SetRemoveGlobalProvider(fn func(string) error) {
	m.removeGlobalProvider = fn
}
func (m *ManagementServer) SetFetchPresets(fn func() (*ProviderPresetsResponse, error)) {
	m.fetchPresets = fn
}
func (m *ManagementServer) SetFetchSkillPresets(fn func() (*SkillPresetsResponse, error)) {
	m.fetchSkillPresets = fn
}
func (m *ManagementServer) SetListCCSwitchProviders(fn func() ([]CCSwitchProviderInfo, error)) {
	m.listCCSwitchProviders = fn
}

// CCSwitchProviderInfo represents a provider read from the cc-switch database.
type CCSwitchProviderInfo struct {
	ID         string `json:"id,omitempty"`
	Name       string `json:"name"`
	ImportName string `json:"import_name,omitempty"`
	AppType    string `json:"app_type"`
	APIKey     string `json:"api_key,omitempty"`
	APIKeySet  bool   `json:"api_key_set"`
	BaseURL    string `json:"base_url,omitempty"`
	Model      string `json:"model,omitempty"`
	IsCurrent  bool   `json:"is_current"`
}

// nameCCSwitchImports gives same-named source providers stable distinct
// destination names while leaving unique names unchanged.
func nameCCSwitchImports(providers []CCSwitchProviderInfo) []CCSwitchProviderInfo {
	nameCounts := make(map[string]int, len(providers))
	for _, p := range providers {
		nameCounts[p.Name]++
	}
	result := make([]CCSwitchProviderInfo, len(providers))
	copy(result, providers)
	baseCounts := make(map[string]int, len(result))
	for i := range result {
		result[i].ImportName = result[i].Name
		if nameCounts[result[i].Name] > 1 {
			result[i].ImportName = fmt.Sprintf("%s (%s)", result[i].Name, result[i].AppType)
		}
		baseCounts[result[i].ImportName]++
	}
	for i := range result {
		if baseCounts[result[i].ImportName] > 1 {
			result[i].ImportName += " [" + result[i].ID + "]"
		}
	}
	return result
}

func (m *ManagementServer) Start() {
	if webAssetsError != nil {
		slog.Warn("web: embedded dist assets unavailable; web admin disabled", "error", webAssetsError)
	}
	mux := http.NewServeMux()
	handler := m.buildHandler(mux)

	m.server = &http.Server{
		Addr:    fmt.Sprintf(":%d", m.port),
		Handler: handler,
	}
	go func() {
		if err := m.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("management api server error", "error", err)
		}
	}()
	slog.Info("management api started", "port", m.port)
}

func (m *ManagementServer) buildHandler(mux *http.ServeMux) http.Handler {
	prefix := "/api/v1"

	// System
	mux.HandleFunc(prefix+"/status", m.wrap(m.handleStatus))
	mux.HandleFunc(prefix+"/restart", m.wrap(m.handleRestart))
	mux.HandleFunc(prefix+"/reload", m.wrap(m.handleReload))
	mux.HandleFunc(prefix+"/config", m.wrap(m.handleConfig))
	mux.HandleFunc(prefix+"/settings", m.wrap(m.handleGlobalSettings))

	// Agents & Platforms (registry)
	mux.HandleFunc(prefix+"/agents", m.wrap(m.handleAgents))

	// Projects
	mux.HandleFunc(prefix+"/projects", m.wrap(m.handleProjects))
	mux.HandleFunc(prefix+"/projects/", m.wrap(m.handleProjectRoutes))

	// Cron (global)
	mux.HandleFunc(prefix+"/cron", m.wrap(m.handleCron))
	mux.HandleFunc(prefix+"/cron/", m.wrap(m.handleCronByID))

	// Setup (QR onboarding for feishu/weixin)
	mux.HandleFunc(prefix+"/setup/feishu/begin", m.wrap(m.handleSetupFeishuBegin))
	mux.HandleFunc(prefix+"/setup/feishu/poll", m.wrap(m.handleSetupFeishuPoll))
	mux.HandleFunc(prefix+"/setup/feishu/save", m.wrap(m.handleSetupFeishuSave))
	mux.HandleFunc(prefix+"/setup/weixin/begin", m.wrap(m.handleSetupWeixinBegin))
	mux.HandleFunc(prefix+"/setup/weixin/poll", m.wrap(m.handleSetupWeixinPoll))
	mux.HandleFunc(prefix+"/setup/weixin/save", m.wrap(m.handleSetupWeixinSave))

	// Global Providers
	mux.HandleFunc(prefix+"/providers", m.wrap(m.handleGlobalProviders))
	mux.HandleFunc(prefix+"/providers/", m.wrap(m.handleGlobalProviderRoutes))

	// Skills
	mux.HandleFunc(prefix+"/skills", m.wrap(m.handleSkills))
	mux.HandleFunc(prefix+"/skills/presets", m.wrap(m.handleSkillPresets))

	// Bridge
	mux.HandleFunc(prefix+"/bridge/adapters", m.wrap(m.handleBridgeAdapters))
	mux.HandleFunc(prefix+"/bridge-ticket", m.wrap(m.handleBridgeTicket))

	// Static file serving for cc-connect-web (SPA)
	return m.withStaticFallback(mux)
}

func (m *ManagementServer) Stop() {
	if m.server != nil {
		m.server.Close()
	}
}

// withStaticFallback wraps the API mux with a file server for the web UI.
// API requests (/api/) go to the mux; everything else tries embedded static
// files, falling back to index.html for SPA routing.
func (m *ManagementServer) withStaticFallback(apiMux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiMux.ServeHTTP(w, r)
			return
		}
		if m.bridgeServer != nil && r.URL.Path == m.bridgeServer.path {
			m.bridgeServer.handleWS(w, r)
			return
		}
		assets := GetWebAssets()
		if assets == nil {
			apiMux.ServeHTTP(w, r)
			return
		}
		m.setCORS(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Try to serve the exact file from the embedded FS.
		urlPath := strings.TrimPrefix(r.URL.Path, "/")
		if urlPath == "" {
			urlPath = "index.html"
		}
		if f, err := assets.Open(urlPath); err == nil {
			f.Close()
			http.FileServer(http.FS(assets)).ServeHTTP(w, r)
			return
		}
		// SPA fallback: serve index.html for any non-file route.
		indexData, err := fs.ReadFile(assets, "index.html")
		if err != nil {
			apiMux.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexData)
	})
}

// ── Auth & Middleware ──────────────────────────────────────────

func (m *ManagementServer) wrap(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m.setCORS(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !m.authenticate(r) {
			mgmtError(w, http.StatusUnauthorized, "unauthorized: missing or invalid token")
			return
		}
		handler(w, r)
	}
}

func (m *ManagementServer) authenticate(r *http.Request) bool {
	if m.token == "" {
		return true
	}
	// Bearer token
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, "Bearer ")), []byte(m.token)) == 1
	}
	// Query param
	if t := r.URL.Query().Get("token"); t != "" {
		return subtle.ConstantTimeCompare([]byte(t), []byte(m.token)) == 1
	}
	return false
}

func (m *ManagementServer) setCORS(w http.ResponseWriter, r *http.Request) {
	if len(m.corsOrigins) == 0 {
		return
	}
	origin := r.Header.Get("Origin")
	for _, o := range m.corsOrigins {
		if o == "*" || o == origin {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "86400")
			break
		}
	}
}

// ── Response helpers ──────────────────────────────────────────

func mgmtJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data}); err != nil {
		slog.Error("management api: write JSON failed", "error", err)
	}
}

func splitSessionKey(key string) []string {
	return strings.SplitN(key, ":", 3)
}

// chatTypeFromSessionKey maps the chat-type token platforms put in the session
// key to the values the web UI renders. Unknown or untyped keys return "".
func chatTypeFromSessionKey(key string) string {
	parts := splitSessionKey(key)
	if len(parts) < 2 {
		return ""
	}
	switch parts[1] {
	case "g", "group", "room":
		return "group"
	case "d", "direct", "p", "private", "u", "user", "dm":
		return "direct"
	default:
		return ""
	}
}

// chatScopeFromSessionKey distinguishes a group-wide session from a per-user
// session inside a group, as well as thread-root sessions from shared ones.
// Direct chats and unknown formats return "".
func chatScopeFromSessionKey(key string) string {
	parts := splitSessionKey(key)
	if len(parts) < 2 {
		return ""
	}
	switch chatTypeFromSessionKey(key) {
	case "group":
		if len(strings.SplitN(key, ":", 4)) >= 4 {
			return "user"
		}
		return "group"
	case "direct":
		return ""
	}

	// Platforms such as Feishu do not put a chat-type token in the session
	// key; the second segment is the chat ID itself. Classify the tail:
	//   {platform}:{chatID}                     shared chat-wide session
	//   {platform}:{chatID}:root|thread:{id}    thread-root session
	//   {platform}:{chatID}:{userID}            per-user session
	if len(parts) == 2 || parts[2] == "" {
		return "group"
	}
	tail := parts[2]
	if strings.HasPrefix(tail, "root:") || strings.HasPrefix(tail, "thread:") || strings.HasPrefix(tail, "topic:") {
		return "thread"
	}
	return "user"
}

func mgmtError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg}); err != nil {
		slog.Error("management api: write error JSON failed", "error", err)
	}
}

func mgmtOK(w http.ResponseWriter, msg string) {
	mgmtJSON(w, http.StatusOK, map[string]string{"message": msg})
}

// ── System endpoints ──────────────────────────────────────────

func (m *ManagementServer) handleAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	mgmtJSON(w, http.StatusOK, map[string]any{
		"agents":    ListRegisteredAgents(),
		"platforms": ListRegisteredPlatforms(),
	})
}

func (m *ManagementServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	platformSet := make(map[string]bool)
	var degradedEntries []map[string]any
	for _, e := range m.engines {
		for _, p := range e.platformSnapshot() {
			platformSet[p.Name()] = true
			// Issue #1618: surface per-platform degraded state in the
			// management API so external monitors can alert on it.
			if ph, ok := p.(PlatformHealth); ok {
				info := ph.PlatformHealth()
				if info.Degraded {
					entry := map[string]any{
						"name":   info.Name,
						"reason": info.DegradedReason,
						"since":  info.DegradedSince,
					}
					degradedEntries = append(degradedEntries, entry)
				}
			}
		}
	}
	platforms := make([]string, 0, len(platformSet))
	for p := range platformSet {
		platforms = append(platforms, p)
	}

	var adapters []map[string]any
	if m.bridgeServer != nil {
		adapters = m.listBridgeAdapters()
	}

	resp := map[string]any{
		"version":             CurrentVersion,
		"uptime_seconds":      int(time.Since(m.startedAt).Seconds()),
		"connected_platforms": platforms,
		"projects_count":      len(m.engines),
		"bridge_adapters":     adapters,
		"degraded_platforms":  degradedEntries,
	}
	bridgeStatus := map[string]any{"enabled": false, "listening": false, "last_error": ""}
	if m.bridgeServer != nil {
		bridgeStatus["enabled"] = true
		bridgeStatus["listening"] = m.bridgeServer.Listening()
		bridgeStatus["last_error"] = m.bridgeServer.LastError()
		bridgeStatus["port"] = m.bridgeServer.port
		bridgeStatus["path"] = m.bridgeServer.path
		bridgeStatus["token_set"] = m.bridgeServer.token != ""
	}
	resp["bridge"] = bridgeStatus
	mgmtJSON(w, http.StatusOK, resp)
}

func (m *ManagementServer) handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body struct {
		SessionKey string `json:"session_key"`
		Platform   string `json:"platform"`
	}
	// Body is optional; ignore decode errors from empty body
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	select {
	case RestartCh <- RestartRequest{SessionKey: body.SessionKey, Platform: body.Platform}:
		mgmtOK(w, "restart initiated")
	default:
		mgmtError(w, http.StatusConflict, "restart already in progress")
	}
}

func (m *ManagementServer) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var updated []string
	for name, e := range m.engines {
		if e.configReloadFunc != nil {
			if _, err := e.configReloadFunc(); err != nil {
				mgmtError(w, http.StatusInternalServerError, fmt.Sprintf("reload %s: %v", name, err))
				return
			}
			updated = append(updated, name)
		}
	}

	mgmtJSON(w, http.StatusOK, map[string]any{
		"message":          "config reloaded",
		"projects_updated": updated,
	})
}

func (m *ManagementServer) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}

	if m.configFilePath == "" {
		mgmtError(w, http.StatusNotFound, "config file path not set")
		return
	}
	data, err := os.ReadFile(m.configFilePath)
	if err != nil {
		mgmtError(w, http.StatusInternalServerError, "read config: "+err.Error())
		return
	}

	view := redactedConfigView(data)
	if m.configView != nil {
		view, err = m.configView(m.configFilePath)
		if err != nil {
			mgmtError(w, http.StatusInternalServerError, "parse config view failed")
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(view))
}

// The fallback never reflects source bytes: even comments, table names, and
// multi-line string contents may contain secrets. Production supplies a parsed
// view with non-secret counts via SetRedactedConfigView.
func redactedConfigView(data []byte) string {
	_ = data
	return "# Configuration is loaded. Values are hidden; edit the local file to change them.\n"
}

func (m *ManagementServer) handleGlobalSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if m.getGlobalSettings == nil {
			mgmtError(w, http.StatusServiceUnavailable, "global settings not available")
			return
		}
		mgmtJSON(w, http.StatusOK, m.getGlobalSettings())

	case http.MethodPatch:
		if m.saveGlobalSettings == nil {
			mgmtError(w, http.StatusServiceUnavailable, "global settings save not available")
			return
		}
		var updates map[string]any
		if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if err := m.saveGlobalSettings(updates); err != nil {
			mgmtError(w, http.StatusInternalServerError, "save: "+err.Error())
			return
		}
		if m.getGlobalSettings != nil {
			mgmtJSON(w, http.StatusOK, m.getGlobalSettings())
		} else {
			mgmtOK(w, "settings saved")
		}

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or PATCH only")
	}
}

// ── Project endpoints ─────────────────────────────────────────

func (m *ManagementServer) handleProjects(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	projects := make([]map[string]any, 0, len(m.engines))
	for name, e := range m.engines {
		platforms := e.platformSnapshot()
		platNames := make([]string, len(platforms))
		for i, p := range platforms {
			platNames[i] = p.Name()
		}

		sessCount := len(e.sessions.AllSessions())

		hbEnabled := false
		if m.heartbeatScheduler != nil {
			if st := m.heartbeatScheduler.Status(name); st != nil {
				hbEnabled = st.Enabled
			}
		}

		projects = append(projects, map[string]any{
			"name":              name,
			"agent_type":        e.agent.Name(),
			"platforms":         platNames,
			"sessions_count":    sessCount,
			"heartbeat_enabled": hbEnabled,
		})
	}
	mgmtJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

// handleProjectRoutes dispatches /api/v1/projects/{name}/...
func (m *ManagementServer) handleProjectRoutes(w http.ResponseWriter, r *http.Request) {
	// Parse: /api/v1/projects/{name}[/sub[/subsub]]
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
	parts := strings.SplitN(path, "/", 3)
	if len(parts) == 0 || parts[0] == "" {
		mgmtError(w, http.StatusBadRequest, "project name required")
		return
	}

	projName := parts[0]

	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	rest := ""
	if len(parts) > 2 {
		rest = parts[2]
	}

	// add-platform writes config only; it does not need a running engine
	// and must work for brand-new projects that have no engine yet.
	if sub == "add-platform" {
		m.handleProjectAddPlatform(w, r, projName)
		return
	}

	m.mu.RLock()
	engine, ok := m.engines[projName]
	m.mu.RUnlock()
	if !ok {
		mgmtError(w, http.StatusNotFound, fmt.Sprintf("project not found: %s", projName))
		return
	}

	switch sub {
	case "":
		m.handleProjectDetail(w, r, projName, engine)
	case "sessions":
		m.handleProjectSessions(w, r, projName, engine, rest)
	case "send":
		m.handleProjectSend(w, r, engine)
	case "providers":
		m.handleProjectProviders(w, r, engine, rest)
	case "provider-refs":
		m.handleProjectProviderRefs(w, r, projName, engine)
	case "models":
		m.handleProjectModels(w, r, engine)
	case "model":
		m.handleProjectModel(w, r, engine)
	case "heartbeat":
		m.handleProjectHeartbeat(w, r, projName, rest)
	case "users":
		m.handleProjectUsers(w, r, engine)
	case "workspaces":
		m.handleProjectWorkspaces(w, r, projName, engine, rest)
	default:
		mgmtError(w, http.StatusNotFound, "not found")
	}
}

func (m *ManagementServer) handleProjectDetail(w http.ResponseWriter, r *http.Request, name string, e *Engine) {
	if r.Method == http.MethodGet {
		platforms := e.platformSnapshot()
		platInfos := make([]map[string]any, len(platforms))
		for i, p := range platforms {
			entry := map[string]any{
				"type":      p.Name(),
				"connected": true,
			}
			// Issue #1618: surface per-platform degraded state instead
			// of a hardcoded "connected": true.
			if ph, ok := p.(PlatformHealth); ok {
				info := ph.PlatformHealth()
				if info.Degraded {
					entry["connected"] = false
					entry["degraded"] = true
					entry["degraded_reason"] = info.DegradedReason
					if !info.DegradedSince.IsZero() {
						entry["degraded_since"] = info.DegradedSince
					}
				}
			}
			platInfos[i] = entry
		}

		allSessions := e.sessions.AllSessions()
		sessCount := len(allSessions)

		e.interactiveMu.Lock()
		keys := make([]string, 0, len(e.interactiveStates))
		for k := range e.interactiveStates {
			keys = append(keys, k)
		}
		e.interactiveMu.Unlock()

		data := map[string]any{
			"name":                name,
			"agent_type":          e.agent.Name(),
			"platforms":           platInfos,
			"sessions_count":      sessCount,
			"active_session_keys": keys,
		}

		if m.heartbeatScheduler != nil {
			if st := m.heartbeatScheduler.Status(name); st != nil {
				data["heartbeat"] = map[string]any{
					"enabled":       st.Enabled,
					"paused":        st.Paused,
					"interval_mins": st.IntervalMins,
					"session_key":   st.SessionKey,
				}
			}
		}

		e.userRolesMu.RLock()
		adminFrom := e.adminFrom
		e.userRolesMu.RUnlock()

		data["settings"] = map[string]any{
			"language":          string(e.i18n.CurrentLang()),
			"admin_from":        adminFrom,
			"disabled_commands": e.GetDisabledCommands(),
		}

		var workDir string
		if wd, ok := e.agent.(interface{ GetWorkDir() string }); ok {
			workDir = wd.GetWorkDir()
		}
		var agentMode string
		if am, ok := e.agent.(interface{ GetMode() string }); ok {
			agentMode = am.GetMode()
		}
		data["work_dir"] = workDir
		data["agent_mode"] = agentMode

		if m.getProjectConfig != nil {
			if extra := m.getProjectConfig(name); extra != nil {
				for k, v := range extra {
					data[k] = v
				}
			}
		}

		mgmtJSON(w, http.StatusOK, data)
		return
	}

	if r.Method == http.MethodPatch {
		var body struct {
			Language             *string           `json:"language"`
			AdminFrom            *string           `json:"admin_from"`
			DisabledCommands     []string          `json:"disabled_commands"`
			WorkDir              *string           `json:"work_dir"`
			Mode                 *string           `json:"mode"`
			AgentType            *string           `json:"agent_type"`
			ShowContextIndicator *bool             `json:"show_context_indicator"`
			ShowWorkdirIndicator *bool             `json:"show_workdir_indicator"`
			ReplyFooter          *bool             `json:"reply_footer"`
			InjectSender         *bool             `json:"inject_sender"`
			PlatformAllowFrom    map[string]string `json:"platform_allow_from"`
			WorkspaceMode        *string           `json:"workspace_mode"`
			WorkspaceBaseDir     *string           `json:"workspace_base_dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if body.WorkDir != nil {
			workDir, err := validateProjectWorkDir(*body.WorkDir)
			if err != nil {
				mgmtError(w, http.StatusBadRequest, err.Error())
				return
			}
			*body.WorkDir = workDir
		}
		if body.WorkspaceBaseDir != nil {
			baseDir, err := validateProjectWorkDir(*body.WorkspaceBaseDir)
			if err != nil {
				mgmtError(w, http.StatusBadRequest, err.Error())
				return
			}
			*body.WorkspaceBaseDir = baseDir
		}
		if body.WorkspaceMode != nil {
			wm := strings.TrimSpace(*body.WorkspaceMode)
			if wm != "" && wm != "single" && wm != "multi-workspace" {
				mgmtError(w, http.StatusBadRequest, fmt.Sprintf("invalid workspace_mode %q", wm))
				return
			}
			if wm == "multi-workspace" {
				effectiveBaseDir := ""
				if body.WorkspaceBaseDir != nil {
					effectiveBaseDir = *body.WorkspaceBaseDir
				} else if m.getProjectConfig != nil {
					if extra := m.getProjectConfig(name); extra != nil {
						if bd, ok := extra["workspace_base_dir"].(string); ok {
							effectiveBaseDir = bd
						}
					}
				}
				if strings.TrimSpace(effectiveBaseDir) == "" {
					mgmtError(w, http.StatusBadRequest, "workspace_base_dir is required to enable multi-workspace mode")
					return
				}
			}
		}

		if body.Language != nil {
			switch *body.Language {
			case "en":
				e.i18n.SetLang(LangEnglish)
			case "zh":
				e.i18n.SetLang(LangChinese)
			case "zh-TW":
				e.i18n.SetLang(LangTraditionalChinese)
			case "ja":
				e.i18n.SetLang(LangJapanese)
			case "es":
				e.i18n.SetLang(LangSpanish)
			}
		}
		if body.AdminFrom != nil {
			e.SetAdminFrom(*body.AdminFrom)
		}
		if body.DisabledCommands != nil {
			e.SetDisabledCommands(body.DisabledCommands)
		}
		if body.WorkDir != nil {
			if switcher, ok := e.agent.(WorkDirSwitcher); ok {
				switcher.SetWorkDir(*body.WorkDir)
			}
		}
		if body.Mode != nil {
			if switcher, ok := e.agent.(ModeSwitcher); ok {
				switcher.SetMode(*body.Mode)
			}
		}
		if body.ShowContextIndicator != nil {
			e.SetShowContextIndicator(*body.ShowContextIndicator)
		}
		if body.ShowWorkdirIndicator != nil {
			e.SetShowWorkdirIndicator(*body.ShowWorkdirIndicator)
		}
		if body.ReplyFooter != nil {
			e.SetReplyFooterEnabled(*body.ReplyFooter)
		}
		if body.InjectSender != nil {
			e.SetInjectSender(*body.InjectSender)
		}

		restartRequired := false
		if body.AgentType != nil && *body.AgentType != e.agent.Name() {
			registered := ListRegisteredAgents()
			found := false
			for _, a := range registered {
				if a == *body.AgentType {
					found = true
					break
				}
			}
			if !found {
				mgmtError(w, http.StatusBadRequest, fmt.Sprintf("unknown agent type %q", *body.AgentType))
				return
			}
			restartRequired = true
		}
		if body.WorkspaceMode != nil || body.WorkspaceBaseDir != nil {
			restartRequired = true
		}

		if m.saveProjectSettings != nil {
			patch := ProjectSettingsUpdate{
				Language:             body.Language,
				AdminFrom:            body.AdminFrom,
				DisabledCommands:     body.DisabledCommands,
				WorkDir:              body.WorkDir,
				Mode:                 body.Mode,
				AgentType:            body.AgentType,
				ShowContextIndicator: body.ShowContextIndicator,
				ShowWorkdirIndicator: body.ShowWorkdirIndicator,
				ReplyFooter:          body.ReplyFooter,
				InjectSender:         body.InjectSender,
				PlatformAllowFrom:    body.PlatformAllowFrom,
				WorkspaceMode:        body.WorkspaceMode,
				WorkspaceBaseDir:     body.WorkspaceBaseDir,
			}
			if err := m.saveProjectSettings(name, patch); err != nil {
				slog.Warn("management: failed to persist project settings", "project", name, "error", err)
			}
		}

		resp := map[string]any{"message": "settings updated"}
		if restartRequired {
			resp["restart_required"] = true
		}
		mgmtJSON(w, http.StatusOK, resp)
		return
	}

	if r.Method == http.MethodDelete {
		if m.removeProject == nil {
			mgmtError(w, http.StatusNotImplemented, "project removal not configured")
			return
		}
		if err := m.removeProject(name); err != nil {
			switch {
			case errors.Is(err, ErrLastProject) || strings.Contains(err.Error(), "last project"):
				mgmtError(w, http.StatusBadRequest, err.Error())
			case strings.Contains(err.Error(), "not found"):
				mgmtError(w, http.StatusNotFound, err.Error())
			default:
				mgmtError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		mgmtJSON(w, http.StatusOK, map[string]any{
			"message":          fmt.Sprintf("project %q removed from config", name),
			"restart_required": true,
		})
		return
	}

	mgmtError(w, http.StatusMethodNotAllowed, "GET, PATCH or DELETE only")
}

// ── Users endpoints ──────────────────────────────────────────

func (m *ManagementServer) handleProjectUsers(w http.ResponseWriter, r *http.Request, e *Engine) {
	switch r.Method {
	case http.MethodGet:
		e.userRolesMu.RLock()
		urm := e.userRoles
		e.userRolesMu.RUnlock()
		mgmtJSON(w, http.StatusOK, urm.Snapshot())

	case http.MethodPatch:
		var body struct {
			DefaultRole string                     `json:"default_role"`
			Roles       map[string]json.RawMessage `json:"roles"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}

		var roles []RoleInput
		for name, raw := range body.Roles {
			var rc struct {
				UserIDs          []string `json:"user_ids"`
				DisabledCommands []string `json:"disabled_commands"`
				RateLimit        *struct {
					MaxMessages int `json:"max_messages"`
					WindowSecs  int `json:"window_secs"`
				} `json:"rate_limit"`
			}
			if err := json.Unmarshal(raw, &rc); err != nil {
				mgmtError(w, http.StatusBadRequest, fmt.Sprintf("invalid role %q: %s", name, err))
				return
			}
			ri := RoleInput{
				Name:             name,
				UserIDs:          rc.UserIDs,
				DisabledCommands: rc.DisabledCommands,
			}
			if rc.RateLimit != nil {
				ri.RateLimit = &RateLimitCfg{
					MaxMessages: rc.RateLimit.MaxMessages,
					Window:      time.Duration(rc.RateLimit.WindowSecs) * time.Second,
				}
			}
			roles = append(roles, ri)
		}

		defaultRole := body.DefaultRole
		if defaultRole == "" {
			defaultRole = "member"
		}

		if err := ValidateRoleInputs(defaultRole, roles); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid users config: "+err.Error())
			return
		}

		urm := NewUserRoleManager()
		urm.Configure(defaultRole, roles)
		e.SetUserRoles(urm)

		mgmtOK(w, "users config updated")

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or PATCH only")
	}
}

// ── Workspace endpoints ───────────────────────────────────────

// handleProjectWorkspaces manages channel↔workspace bindings for a project
// running in multi-workspace mode (see Engine.SetMultiWorkspace).
func (m *ManagementServer) handleProjectWorkspaces(w http.ResponseWriter, r *http.Request, projName string, e *Engine, rest string) {
	if !e.multiWorkspace || e.workspaceBindings == nil {
		mgmtError(w, http.StatusBadRequest, fmt.Sprintf("project %q is not in multi-workspace mode", projName))
		return
	}
	projectKey := "project:" + projName

	if rest != "" {
		if r.Method != http.MethodDelete {
			mgmtError(w, http.StatusMethodNotAllowed, "DELETE only")
			return
		}
		e.workspaceBindings.Unbind(projectKey, rest)
		mgmtOK(w, "workspace binding removed")
		return
	}

	switch r.Method {
	case http.MethodGet:
		bindings := e.workspaceBindings.ListByProject(projectKey)
		bound := make(map[string]bool, len(bindings))
		list := make([]map[string]any, 0, len(bindings))
		for channelKey, b := range bindings {
			entry := map[string]any{
				"channel_key":         channelKey,
				"channel_name":        b.ChannelName,
				"workspace":           b.Workspace,
				"previous_workspaces": b.PreviousWorkspaces,
				"bound_at":            b.BoundAt.Time,
			}
			if ws := e.workspacePool.Get(b.Workspace); ws != nil {
				entry["active"] = ws.HasActiveTurn()
				entry["last_activity"] = ws.LastActivity()
			}
			list = append(list, entry)
			bound[normalizeWorkspacePath(b.Workspace)] = true
		}

		var suggestions []string
		if e.baseDir != "" {
			if entries, err := os.ReadDir(e.baseDir); err == nil {
				for _, ent := range entries {
					if !ent.IsDir() {
						continue
					}
					candidate := filepath.Join(e.baseDir, ent.Name())
					if bound[normalizeWorkspacePath(candidate)] {
						continue
					}
					suggestions = append(suggestions, candidate)
				}
			}
		}

		mgmtJSON(w, http.StatusOK, map[string]any{
			"base_dir":    e.baseDir,
			"bindings":    list,
			"suggestions": suggestions,
		})

	case http.MethodPost:
		var body struct {
			ChannelKey  string `json:"channel_key"`
			ChannelName string `json:"channel_name"`
			Workspace   string `json:"workspace"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		channelKey := strings.TrimSpace(body.ChannelKey)
		if channelKey == "" {
			mgmtError(w, http.StatusBadRequest, "channel_key is required")
			return
		}
		workspace, err := validateWorkspacePath(e.baseDir, body.Workspace)
		if err != nil {
			mgmtError(w, http.StatusBadRequest, err.Error())
			return
		}
		channelName := strings.TrimSpace(body.ChannelName)
		if channelName == "" {
			channelName = channelKey
		}
		e.workspaceBindings.Bind(projectKey, channelKey, channelName, workspace)
		mgmtJSON(w, http.StatusCreated, map[string]any{"message": "workspace bound", "workspace": workspace})

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

// validateWorkspacePath ensures a workspace path is an existing directory
// located under baseDir, rejecting traversal outside it.
func validateWorkspacePath(baseDir, target string) (string, error) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return "", fmt.Errorf("workspace path is required")
	}
	if baseDir == "" {
		return "", fmt.Errorf("project has no base_dir configured")
	}
	if !filepath.IsAbs(trimmed) {
		trimmed = filepath.Join(baseDir, trimmed)
	}
	cleaned := filepath.Clean(trimmed)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("workspace does not exist: %s", cleaned)
		}
		return "", fmt.Errorf("workspace is not accessible: %s: %w", cleaned, err)
	}
	cleanBase := filepath.Clean(baseDir)
	if evalBase, err := filepath.EvalSymlinks(cleanBase); err == nil {
		cleanBase = evalBase
	}
	if resolved != cleanBase && !strings.HasPrefix(resolved, cleanBase+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace path escapes base_dir")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("workspace is not accessible: %s: %w", resolved, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace is not a directory: %s", resolved)
	}
	return resolved, nil
}

// ── Session endpoints ─────────────────────────────────────────

// managementAgentSessionsTTL bounds how stale the native session listing used
// for display names may be. Agent-side listing can be a full transcript scan,
// and the web console hits the session list and detail endpoints together, so
// the listing is shared across requests for a short window.
const managementAgentSessionsTTL = 15 * time.Second

// compactSessionDisplayName collapses newlines and repeated whitespace in an
// agent-provided session summary so it fits on one line.
func compactSessionDisplayName(name string) string {
	return strings.Join(strings.Fields(name), " ")
}

// managementAgentSessionsScanTimeout bounds one native session listing. A
// request never waits longer than this (or its own deadline) for titles; when
// the listing is not ready it falls back to the local session names.
const managementAgentSessionsScanTimeout = 3 * time.Second

// mgmtAgentSessionsScan is one in-flight native session listing shared by
// the requests that arrive while it runs.
type mgmtAgentSessionsScan struct {
	done     chan struct{}
	sessions []AgentSessionInfo
}

// managementAgentSessions returns the agent's native session listing, cached
// per engine for managementAgentSessionsTTL. Concurrent requests share one
// listing. The listing runs under the starting request's context, bounded by
// managementAgentSessionsScanTimeout, so it is cancelled when that request
// goes away or times out; each caller also stops waiting at its own deadline
// or the timeout and then gets nil. Errors are not cached. Callers must not
// modify the returned slice.
func (e *Engine) managementAgentSessions(ctx context.Context) []AgentSessionInfo {
	if e == nil || e.agent == nil {
		return nil
	}
	e.mgmtAgentSessionsMu.Lock()
	if !e.mgmtAgentSessionsAt.IsZero() && time.Since(e.mgmtAgentSessionsAt) < managementAgentSessionsTTL {
		cached := e.mgmtAgentSessions
		e.mgmtAgentSessionsMu.Unlock()
		return cached
	}
	scan := e.mgmtAgentSessionsScan
	if scan == nil {
		scan = &mgmtAgentSessionsScan{done: make(chan struct{})}
		e.mgmtAgentSessionsScan = scan
		scanCtx, cancel := context.WithTimeout(ctx, managementAgentSessionsScanTimeout)
		go func() {
			defer cancel()
			agentSessions, err := e.agent.ListSessions(scanCtx)
			if err == nil && scanCtx.Err() != nil {
				err = scanCtx.Err() // a listing that ignored cancellation is not trusted
			}
			e.mgmtAgentSessionsMu.Lock()
			if err == nil {
				scan.sessions = agentSessions
				e.mgmtAgentSessions = agentSessions
				e.mgmtAgentSessionsAt = time.Now()
			}
			e.mgmtAgentSessionsScan = nil
			e.mgmtAgentSessionsMu.Unlock()
			close(scan.done)
		}()
	}
	e.mgmtAgentSessionsMu.Unlock()

	wait := time.NewTimer(managementAgentSessionsScanTimeout)
	defer wait.Stop()
	select {
	case <-scan.done:
		return scan.sessions
	case <-ctx.Done():
		return nil
	case <-wait.C:
		return nil
	}
}

// managementNativeSessionNames maps agent session IDs to the agent's native
// title (summary). Only IDs already recorded on cc-connect sessions are
// included, so sessions created outside cc-connect never surface here.
func (e *Engine) managementNativeSessionNames(ctx context.Context, stored []*Session) map[string]string {
	tracked := make(map[string]struct{}, len(stored))
	for _, s := range stored {
		if id := s.GetAgentSessionID(); id != "" {
			tracked[id] = struct{}{}
		}
	}
	if len(tracked) == 0 {
		return nil
	}
	agentSessions := e.managementAgentSessions(ctx)
	if len(agentSessions) == 0 {
		return nil
	}
	names := make(map[string]string, len(tracked))
	for _, info := range agentSessions {
		if _, ok := tracked[info.ID]; !ok {
			continue
		}
		if summary := compactSessionDisplayName(info.Summary); summary != "" {
			names[info.ID] = summary
		}
	}
	return names
}

// managementSessionDisplayName picks the name shown in the web console: a
// name set with /name first, then a name given explicitly through the
// management API, then the agent's native title from ListSessions, then the
// cc-connect session name. Unlike /current it does
// not ask SessionTitleProvider, because that may run an external lookup per
// session (opencode shells out to sqlite3) and the list covers every session.
func (e *Engine) managementSessionDisplayName(s *Session, nativeNames map[string]string) string {
	if s == nil {
		return ""
	}
	name, fromManagement := s.managementName()
	if agentID := s.GetAgentSessionID(); agentID != "" {
		if custom := e.sessions.GetSessionName(agentID); custom != "" {
			return custom
		}
		if fromManagement && name != "" {
			return name
		}
		if native := nativeNames[agentID]; native != "" {
			return native
		}
	}
	return name
}

func (m *ManagementServer) handleProjectSessions(w http.ResponseWriter, r *http.Request, projName string, e *Engine, rest string) {
	// sub-routes like /sessions/switch
	if rest == "switch" {
		m.handleProjectSessionSwitch(w, r, e)
		return
	}
	if rest != "" {
		m.handleProjectSessionDetail(w, r, e, rest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		activeKeys := make(map[string]string) // sessionKey → platform
		e.interactiveMu.Lock()
		for key, state := range e.interactiveStates {
			pName := ""
			if state.platform != nil {
				pName = state.platform.Name()
			}
			activeKeys[key] = pName
		}
		e.interactiveMu.Unlock()

		idToKey, activeIDs := e.sessions.SessionKeyMap()
		stored := e.sessions.AllSessions()
		nativeNames := e.managementNativeSessionNames(r.Context(), stored)
		sessions := make([]map[string]any, 0, len(stored))
		for _, s := range stored {
			displayName := e.managementSessionDisplayName(s, nativeNames)
			s.mu.Lock()
			histCount := len(s.History)
			var lastMsg map[string]any
			if histCount > 0 {
				last := s.History[histCount-1]
				preview := last.Content
				if len(preview) > 200 {
					preview = preview[:200]
				}
				lastMsg = map[string]any{
					"role":      last.Role,
					"content":   preview,
					"timestamp": last.Timestamp,
				}
			}
			info := map[string]any{
				"id":               s.ID,
				"name":             displayName,
				"session_key":      idToKey[s.ID],
				"agent_session_id": s.AgentSessionID,
				"agent_type":       s.AgentType,
				"active":           activeIDs[s.ID],
				"history_count":    histCount,
				"created_at":       s.CreatedAt,
				"updated_at":       s.UpdatedAt,
				"last_message":     lastMsg,
			}
			s.mu.Unlock()

			sessionKey := idToKey[s.ID]
			_, live := activeKeys[sessionKey]
			info["live"] = live
			info["chat_type"] = chatTypeFromSessionKey(sessionKey)
			info["chat_scope"] = chatScopeFromSessionKey(sessionKey)
			if p, ok := activeKeys[sessionKey]; ok {
				info["platform"] = p
			} else if len(sessionKey) > 0 {
				parts := splitSessionKey(sessionKey)
				if len(parts) > 0 {
					info["platform"] = parts[0]
				}
			}

			if meta := e.sessions.GetUserMeta(sessionKey); meta != nil {
				info["user_id"] = meta.UserID
				info["user_name"] = meta.UserName
				info["chat_id"] = meta.ChatID
				info["chat_name"] = meta.ChatName
				if meta.ChatType != "" {
					info["chat_type"] = meta.ChatType
				}
			}
			if info["chat_type"] == "direct" || info["chat_type"] == "single" {
				info["chat_scope"] = ""
			}

			sessions = append(sessions, info)
		}

		mgmtJSON(w, http.StatusOK, map[string]any{
			"sessions":    sessions,
			"active_keys": activeKeys,
		})

	case http.MethodPost:
		var body struct {
			SessionKey string `json:"session_key"`
			Name       string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if body.SessionKey == "" {
			mgmtError(w, http.StatusBadRequest, "session_key is required")
			return
		}

		s := e.sessions.GetOrCreateActive(body.SessionKey)
		if body.Name != "" {
			s.SetManagementName(body.Name)
		}
		e.sessions.Save()

		mgmtJSON(w, http.StatusOK, map[string]any{
			"session_key": body.SessionKey,
			"name":        s.GetName(),
		})

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

func (m *ManagementServer) handleProjectSessionDetail(w http.ResponseWriter, r *http.Request, e *Engine, sessionID string) {
	switch r.Method {
	case http.MethodGet:
		s := e.sessions.FindByID(sessionID)
		if s == nil {
			mgmtError(w, http.StatusNotFound, "session not found")
			return
		}
		histLimit := 50
		if v := r.URL.Query().Get("history_limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				histLimit = n
			}
		}
		hist := s.GetHistory(histLimit)

		histJSON := make([]map[string]any, len(hist))
		for i, h := range hist {
			histJSON[i] = map[string]any{
				"role":      h.Role,
				"content":   h.Content,
				"timestamp": h.Timestamp,
			}
		}

		idToKey, activeIDs := e.sessions.SessionKeyMap()
		sessionKey := idToKey[s.ID]

		e.interactiveMu.Lock()
		_, live := e.interactiveStates[sessionKey]
		e.interactiveMu.Unlock()

		displayName := e.managementSessionDisplayName(s, e.managementNativeSessionNames(r.Context(), []*Session{s}))
		s.mu.Lock()
		data := map[string]any{
			"id":               s.ID,
			"name":             displayName,
			"session_key":      sessionKey,
			"agent_session_id": s.AgentSessionID,
			"agent_type":       s.AgentType,
			"active":           activeIDs[s.ID],
			"live":             live,
			"history_count":    len(s.History),
			"created_at":       s.CreatedAt,
			"updated_at":       s.UpdatedAt,
			"history":          histJSON,
		}
		s.mu.Unlock()

		if len(sessionKey) > 0 {
			parts := splitSessionKey(sessionKey)
			if len(parts) > 0 {
				data["platform"] = parts[0]
			}
			data["chat_type"] = chatTypeFromSessionKey(sessionKey)
			data["chat_scope"] = chatScopeFromSessionKey(sessionKey)
		}
		if meta := e.sessions.GetUserMeta(sessionKey); meta != nil {
			data["user_id"] = meta.UserID
			data["user_name"] = meta.UserName
			data["chat_id"] = meta.ChatID
			data["chat_name"] = meta.ChatName
			if meta.ChatType != "" {
				data["chat_type"] = meta.ChatType
			}
		}
		if data["chat_type"] == "direct" || data["chat_type"] == "single" {
			data["chat_scope"] = ""
		}

		mgmtJSON(w, http.StatusOK, data)

	case http.MethodDelete:
		if e.sessions.DeleteByID(sessionID) {
			mgmtOK(w, "session deleted")
		} else {
			mgmtError(w, http.StatusNotFound, "session not found")
		}

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or DELETE only")
	}
}

func (m *ManagementServer) handleProjectSessionSwitch(w http.ResponseWriter, r *http.Request, e *Engine) {
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body struct {
		SessionKey string `json:"session_key"`
		SessionID  string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.SessionKey == "" || body.SessionID == "" {
		mgmtError(w, http.StatusBadRequest, "session_key and session_id are required")
		return
	}
	s, err := e.sessions.SwitchSession(body.SessionKey, body.SessionID)
	if err != nil {
		mgmtError(w, http.StatusNotFound, err.Error())
		return
	}
	mgmtJSON(w, http.StatusOK, map[string]any{
		"message":           "active session switched",
		"active_session_id": s.ID,
	})
}

func (m *ManagementServer) handleProjectSend(w http.ResponseWriter, r *http.Request, e *Engine) {
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body struct {
		SessionKey string `json:"session_key"`
		Message    string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Message == "" {
		mgmtError(w, http.StatusBadRequest, "message is required")
		return
	}
	if err := e.SendToSession(body.SessionKey, body.Message); err != nil {
		mgmtError(w, http.StatusInternalServerError, err.Error())
		return
	}
	mgmtOK(w, "message sent")
}

// ── Provider endpoints ────────────────────────────────────────

func (m *ManagementServer) handleProjectProviders(w http.ResponseWriter, r *http.Request, e *Engine, rest string) {
	if _, ok := e.agent.(ProviderSwitcher); !ok {
		mgmtError(w, http.StatusBadRequest, "agent does not support provider switching")
		return
	}

	// /providers/{name}/activate
	if rest != "" {
		parts := strings.SplitN(rest, "/", 2)
		provName := parts[0]
		action := ""
		if len(parts) > 1 {
			action = parts[1]
		}
		if action == "activate" && r.Method == http.MethodPost {
			found, err := e.activateProviderFromMgmt(provName)
			if err != nil {
				slog.Error("failed to save active provider", "provider", provName, "error", err)
				mgmtError(w, http.StatusInternalServerError, "failed to persist provider: "+err.Error())
				return
			}
			if !found {
				mgmtError(w, http.StatusNotFound, fmt.Sprintf("provider not found: %s", provName))
				return
			}
			e.resetAllSessions()
			mgmtJSON(w, http.StatusOK, map[string]any{
				"active_provider": provName,
				"message":         "provider activated",
			})
			return
		}
		if r.Method == http.MethodDelete {
			isActive, found, err := e.removeProviderFromMgmt(provName)
			if isActive {
				mgmtError(w, http.StatusBadRequest, "cannot remove active provider; switch to another first")
				return
			}
			if !found {
				mgmtError(w, http.StatusNotFound, fmt.Sprintf("provider not found: %s", provName))
				return
			}
			if err != nil {
				slog.Error("failed to persist provider removal", "provider", provName, "error", err)
				mgmtError(w, http.StatusInternalServerError, "failed to persist provider removal: "+err.Error())
				return
			}
			mgmtOK(w, "provider removed")
			return
		}
		mgmtError(w, http.StatusNotFound, "not found")
		return
	}

	switch r.Method {
	case http.MethodGet:
		providers, current, _ := e.providerSnapshot(e.agent)
		provList := make([]map[string]any, len(providers))
		activeName := ""
		if current != nil {
			activeName = current.Name
		}
		for i, p := range providers {
			baseURL := ""
			if p.BaseURL != "" {
				baseURL = RedactURL(p.BaseURL)
			}
			provList[i] = map[string]any{
				"name":     p.Name,
				"active":   p.Name == activeName,
				"model":    p.Model,
				"base_url": baseURL,
			}
		}
		mgmtJSON(w, http.StatusOK, map[string]any{
			"providers":       provList,
			"active_provider": activeName,
		})

	case http.MethodPost:
		var body struct {
			Name     string            `json:"name"`
			APIKey   string            `json:"api_key"`
			BaseURL  string            `json:"base_url"`
			Model    string            `json:"model"`
			Thinking string            `json:"thinking"`
			Env      map[string]string `json:"env"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if body.Name == "" {
			mgmtError(w, http.StatusBadRequest, "name is required")
			return
		}
		prov := ProviderConfig{
			Name:     body.Name,
			APIKey:   body.APIKey,
			BaseURL:  body.BaseURL,
			Model:    body.Model,
			Thinking: body.Thinking,
			Env:      body.Env,
		}
		if err := e.addProviderFromMgmt(prov); err != nil {
			slog.Error("failed to persist provider", "provider", prov.Name, "error", err)
			mgmtError(w, http.StatusInternalServerError, "failed to persist provider: "+err.Error())
			return
		}
		mgmtJSON(w, http.StatusOK, map[string]any{
			"name":    body.Name,
			"message": "provider added",
		})

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

func (m *ManagementServer) handleProjectProviderRefs(w http.ResponseWriter, r *http.Request, projName string, e *Engine) {
	switch r.Method {
	case http.MethodGet:
		if m.getProjectConfig == nil {
			mgmtJSON(w, http.StatusOK, map[string]any{"provider_refs": []string{}})
			return
		}
		cfg := m.getProjectConfig(projName)
		refs, _ := cfg["provider_refs"].([]string)
		if refs == nil {
			refs = []string{}
		}
		mgmtJSON(w, http.StatusOK, map[string]any{"provider_refs": refs})

	case http.MethodPut:
		if m.saveProviderRefs == nil {
			mgmtError(w, http.StatusNotImplemented, "provider refs saving not available")
			return
		}
		var body struct {
			ProviderRefs []string `json:"provider_refs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if err := m.saveProviderRefs(projName, body.ProviderRefs); err != nil {
			mgmtError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Reload providers into the running engine, resolving per-agent overrides
		if _, ok := e.agent.(ProviderSwitcher); ok && m.listGlobalProviders != nil {
			globals, _ := m.listGlobalProviders()
			globalMap := make(map[string]GlobalProviderInfo, len(globals))
			for _, g := range globals {
				globalMap[g.Name] = g
			}
			e.addProviderFromRefsMgmt(body.ProviderRefs, globalMap)
		}
		mgmtOK(w, "provider refs updated")

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or PUT only")
	}
}

func (m *ManagementServer) handleProjectModels(w http.ResponseWriter, r *http.Request, e *Engine) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	ms, ok := e.agent.(ModelSwitcher)
	if !ok {
		mgmtError(w, http.StatusBadRequest, "agent does not support model switching")
		return
	}
	fetchCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	models := ms.AvailableModels(fetchCtx)
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.Name
	}
	currentModel, _, _ := e.runtimeConfigSnapshot(e.agent)
	mgmtJSON(w, http.StatusOK, map[string]any{
		"models":  names,
		"current": currentModel,
	})
}

func (m *ManagementServer) handleProjectModel(w http.ResponseWriter, r *http.Request, e *Engine) {
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if _, ok := e.agent.(ModelSwitcher); !ok {
		mgmtError(w, http.StatusBadRequest, "agent does not support model switching")
		return
	}
	var body struct {
		Model      string `json:"model"`
		SessionKey string `json:"session_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Model == "" {
		mgmtError(w, http.StatusBadRequest, "model is required")
		return
	}
	// With a session_key the switch follows model_scope = "session" and pins
	// the model to that session only, like /model switch in the chat. Without
	// one the request changes the project's default model (and the config
	// file), which is the model every session without a pin uses.
	if sessionKey := strings.TrimSpace(body.SessionKey); sessionKey != "" {
		if !e.sessionModelScope() {
			mgmtError(w, http.StatusBadRequest, `session_key requires model_scope = "session"`)
			return
		}
		model, deferred, err := e.switchSessionModelForKey(r.Context(), sessionKey, body.Model)
		if errors.Is(err, errNoActiveSessionForKey) {
			mgmtError(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			mgmtError(w, http.StatusBadRequest, err.Error())
			return
		}
		mgmtJSON(w, http.StatusOK, map[string]any{
			"model":       model,
			"scope":       ModelScopeSession,
			"session_key": sessionKey,
			"deferred":    deferred,
			"message":     "session model updated",
		})
		return
	}
	model, err := e.switchModel(body.Model)
	if err != nil {
		mgmtError(w, http.StatusInternalServerError, err.Error())
		return
	}
	mgmtJSON(w, http.StatusOK, map[string]any{
		"model":   model,
		"scope":   ModelScopeGlobal,
		"message": "model updated",
	})
}

// ── Heartbeat endpoints ───────────────────────────────────────

func (m *ManagementServer) handleProjectHeartbeat(w http.ResponseWriter, r *http.Request, projName, rest string) {
	if m.heartbeatScheduler == nil {
		mgmtError(w, http.StatusServiceUnavailable, "heartbeat scheduler not available")
		return
	}

	switch rest {
	case "", "status":
		if r.Method != http.MethodGet {
			mgmtError(w, http.StatusMethodNotAllowed, "GET only")
			return
		}
		st := m.heartbeatScheduler.Status(projName)
		if st == nil {
			mgmtJSON(w, http.StatusOK, map[string]any{"enabled": false})
			return
		}
		data := map[string]any{
			"enabled":        st.Enabled,
			"paused":         st.Paused,
			"interval_mins":  st.IntervalMins,
			"only_when_idle": st.OnlyWhenIdle,
			"session_key":    st.SessionKey,
			"silent":         st.Silent,
			"run_count":      st.RunCount,
			"error_count":    st.ErrorCount,
			"skipped_busy":   st.SkippedBusy,
			"last_error":     st.LastError,
		}
		if !st.LastRun.IsZero() {
			data["last_run"] = st.LastRun.Format(time.RFC3339)
		}
		mgmtJSON(w, http.StatusOK, data)

	case "pause":
		if r.Method != http.MethodPost {
			mgmtError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		if m.heartbeatScheduler.Pause(projName) {
			mgmtOK(w, "heartbeat paused")
		} else {
			mgmtError(w, http.StatusNotFound, "heartbeat not found for project")
		}

	case "resume":
		if r.Method != http.MethodPost {
			mgmtError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		if m.heartbeatScheduler.Resume(projName) {
			mgmtOK(w, "heartbeat resumed")
		} else {
			mgmtError(w, http.StatusNotFound, "heartbeat not found for project")
		}

	case "run":
		if r.Method != http.MethodPost {
			mgmtError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		if m.heartbeatScheduler.TriggerNow(projName) {
			mgmtOK(w, "heartbeat triggered")
		} else {
			mgmtError(w, http.StatusNotFound, "heartbeat not found for project")
		}

	case "interval":
		if r.Method != http.MethodPost {
			mgmtError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var body struct {
			Minutes int `json:"minutes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if body.Minutes < 1 {
			mgmtError(w, http.StatusBadRequest, "minutes must be >= 1")
			return
		}
		if m.heartbeatScheduler.SetInterval(projName, body.Minutes) {
			mgmtJSON(w, http.StatusOK, map[string]any{
				"interval_mins": body.Minutes,
				"message":       "interval updated",
			})
		} else {
			mgmtError(w, http.StatusNotFound, "heartbeat not found for project")
		}

	default:
		mgmtError(w, http.StatusNotFound, "not found")
	}
}

// ── Cron endpoints ────────────────────────────────────────────

func (m *ManagementServer) handleCron(w http.ResponseWriter, r *http.Request) {
	if m.cronScheduler == nil {
		mgmtError(w, http.StatusServiceUnavailable, "cron scheduler not available")
		return
	}

	switch r.Method {
	case http.MethodGet:
		project := r.URL.Query().Get("project")
		var jobs []*CronJob
		if project != "" {
			jobs = m.cronScheduler.Store().ListByProject(project)
		} else {
			jobs = m.cronScheduler.Store().List()
		}
		mgmtJSON(w, http.StatusOK, map[string]any{"jobs": jobs})

	case http.MethodPost:
		var req CronAddRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if req.CronExpr == "" {
			mgmtError(w, http.StatusBadRequest, "cron_expr is required")
			return
		}
		if req.Prompt == "" && req.Exec == "" {
			mgmtError(w, http.StatusBadRequest, "either prompt or exec is required")
			return
		}
		if req.Prompt != "" && req.Exec != "" {
			mgmtError(w, http.StatusBadRequest, "prompt and exec are mutually exclusive")
			return
		}

		project := req.Project
		if project == "" {
			m.mu.RLock()
			if len(m.engines) == 1 {
				for name := range m.engines {
					project = name
				}
			}
			m.mu.RUnlock()
		}
		if project == "" {
			mgmtError(w, http.StatusBadRequest, "project is required (multiple projects configured)")
			return
		}

		job := &CronJob{
			ID:          GenerateCronID(),
			Project:     project,
			SessionKey:  req.SessionKey,
			CronExpr:    req.CronExpr,
			Prompt:      req.Prompt,
			Exec:        req.Exec,
			WorkDir:     req.WorkDir,
			Description: req.Description,
			Enabled:     true,
			Silent:      req.Silent,
			SessionMode: NormalizeCronSessionMode(req.SessionMode),
			Mode:        req.Mode,
			TimeoutMins: req.TimeoutMins,
			CreatedAt:   time.Now(),
		}
		if err := m.cronScheduler.AddJob(job); err != nil {
			mgmtError(w, http.StatusBadRequest, err.Error())
			return
		}
		mgmtJSON(w, http.StatusOK, job)

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

func (m *ManagementServer) handleCronByID(w http.ResponseWriter, r *http.Request) {
	if m.cronScheduler == nil {
		mgmtError(w, http.StatusServiceUnavailable, "cron scheduler not available")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/cron/")
	path = strings.Trim(path, "/")
	if path == "" {
		mgmtError(w, http.StatusBadRequest, "cron job id required")
		return
	}
	parts := strings.Split(path, "/")
	if len(parts) > 2 {
		mgmtError(w, http.StatusNotFound, "unknown cron route")
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch r.Method {
	case http.MethodDelete:
		if action != "" {
			mgmtError(w, http.StatusNotFound, "unknown cron route")
			return
		}
		if m.cronScheduler.RemoveJob(id) {
			mgmtOK(w, "cron job deleted")
		} else {
			mgmtError(w, http.StatusNotFound, fmt.Sprintf("cron job not found: %s", id))
		}

	case http.MethodPatch:
		if action != "" {
			mgmtError(w, http.StatusNotFound, "unknown cron route")
			return
		}
		var updates map[string]any
		if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		for field, value := range updates {
			if err := m.cronScheduler.UpdateJob(id, field, value); err != nil {
				mgmtError(w, http.StatusBadRequest, fmt.Sprintf("update %s: %s", field, err.Error()))
				return
			}
		}
		job := m.cronScheduler.Store().Get(id)
		if job == nil {
			mgmtError(w, http.StatusNotFound, "cron job not found after update")
			return
		}
		mgmtJSON(w, http.StatusOK, job)

	case http.MethodPost:
		if action != "exec" && action != "run" {
			mgmtError(w, http.StatusNotFound, "unknown cron route")
			return
		}
		if err := m.cronScheduler.RunJobNow(id); err != nil {
			if errors.Is(err, ErrCronJobNotFound) {
				mgmtError(w, http.StatusNotFound, err.Error())
				return
			}
			mgmtError(w, http.StatusBadRequest, err.Error())
			return
		}
		mgmtJSON(w, http.StatusAccepted, map[string]string{
			"id":     id,
			"status": "triggered",
		})

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "DELETE, PATCH, or POST only")
	}
}

// ── Bridge endpoints ──────────────────────────────────────────

func (m *ManagementServer) handleBridgeAdapters(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	adapters := m.listBridgeAdapters()
	mgmtJSON(w, http.StatusOK, map[string]any{"adapters": adapters})
}

func (m *ManagementServer) handleBridgeTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if m.bridgeServer == nil {
		mgmtError(w, http.StatusServiceUnavailable, "bridge unavailable")
		return
	}
	ticket, err := m.bridgeServer.issueWebTicket()
	if err != nil {
		mgmtError(w, http.StatusServiceUnavailable, "bridge unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	mgmtJSON(w, http.StatusOK, map[string]string{"ticket": ticket})
}

func redactedGlobalProvider(p GlobalProviderInfo) GlobalProviderInfo {
	p.APIKeySet = p.APIKey != ""
	p.APIKey = ""
	p.EnvKeys = make([]string, 0, len(p.Env))
	for key := range p.Env {
		p.EnvKeys = append(p.EnvKeys, key)
	}
	sort.Strings(p.EnvKeys)
	p.Env = nil
	if p.Codex != nil {
		codex := *p.Codex
		codex.HTTPHeaderKeys = make([]string, 0, len(codex.HTTPHeaders))
		for key := range codex.HTTPHeaders {
			codex.HTTPHeaderKeys = append(codex.HTTPHeaderKeys, key)
		}
		sort.Strings(codex.HTTPHeaderKeys)
		codex.HTTPHeaders = nil
		p.Codex = &codex
	}
	if p.BaseURL != "" {
		p.BaseURL = RedactURL(p.BaseURL)
	}
	if p.Endpoints != nil {
		endpoints := make(map[string]string, len(p.Endpoints))
		for key, value := range p.Endpoints {
			endpoints[key] = RedactURL(value)
		}
		p.Endpoints = endpoints
	}
	return p
}

func (m *ManagementServer) listBridgeAdapters() []map[string]any {
	if m.bridgeServer == nil {
		return nil
	}
	m.bridgeServer.mu.RLock()
	defer m.bridgeServer.mu.RUnlock()

	adapters := make([]map[string]any, 0, len(m.bridgeServer.adapters))
	for name, a := range m.bridgeServer.adapters {
		caps := make([]string, 0, len(a.capabilities))
		for c := range a.capabilities {
			caps = append(caps, c)
		}

		project := ""
		m.bridgeServer.enginesMu.RLock()
		for pName, ref := range m.bridgeServer.engines {
			if ref.platform != nil && ref.platform.Name() == name {
				project = pName
				break
			}
		}
		m.bridgeServer.enginesMu.RUnlock()

		adapters = append(adapters, map[string]any{
			"platform":     name,
			"project":      project,
			"capabilities": caps,
		})
	}
	return adapters
}

// ── Global provider endpoints ─────────────────────────────────

func (m *ManagementServer) handleGlobalProviders(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if m.listGlobalProviders == nil {
			mgmtJSON(w, http.StatusOK, map[string]any{"providers": []any{}})
			return
		}
		providers, err := m.listGlobalProviders()
		if err != nil {
			mgmtError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for i := range providers {
			providers[i] = redactedGlobalProvider(providers[i])
		}
		mgmtJSON(w, http.StatusOK, map[string]any{"providers": providers})

	case http.MethodPost:
		if m.addGlobalProvider == nil {
			mgmtError(w, http.StatusNotImplemented, "not configured")
			return
		}
		var body GlobalProviderInfo
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if body.Name == "" {
			mgmtError(w, http.StatusBadRequest, "name is required")
			return
		}
		if err := m.addGlobalProvider(body); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				mgmtError(w, http.StatusConflict, err.Error())
			} else {
				mgmtError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		mgmtJSON(w, http.StatusOK, map[string]any{"name": body.Name, "message": "provider added"})

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

func (m *ManagementServer) handleGlobalProviderRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/providers/")
	if rest == "" {
		m.handleGlobalProviders(w, r)
		return
	}

	// /providers/presets
	if rest == "presets" {
		m.handleProviderPresets(w, r)
		return
	}

	// /providers/cc-switch — list providers from cc-switch database
	if rest == "cc-switch" {
		m.handleCCSwitchProviders(w, r)
		return
	}

	// /providers/{name} or /providers/{name}/...
	parts := strings.SplitN(rest, "/", 2)
	name := parts[0]

	switch r.Method {
	case http.MethodPut, http.MethodPatch:
		if m.updateGlobalProvider == nil {
			mgmtError(w, http.StatusNotImplemented, "not configured")
			return
		}
		var fields map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || fields == nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		encoded, _ := json.Marshal(fields)
		var body GlobalProviderInfo
		if err := json.Unmarshal(encoded, &body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		// Storage must merge these fields against the latest provider while
		// holding its configuration lock; reading here would race key rotation.
		_, apiKey := fields["api_key"]
		_, env := fields["env"]
		_, baseURL := fields["base_url"]
		_, endpoints := fields["endpoints"]
		rawCodex, codex := fields["codex"]
		var codexFields map[string]json.RawMessage
		if codex && body.Codex != nil {
			_ = json.Unmarshal(rawCodex, &codexFields)
		}
		_, headers := codexFields["http_headers"]
		_, envKey := codexFields["env_key"]
		presence := ProviderUpdatePresence{APIKey: apiKey, Env: env, BaseURL: baseURL, Endpoints: endpoints, Codex: codex, CodexHTTPHeaders: headers, CodexEnvKey: envKey}
		if err := m.updateGlobalProvider(name, body, presence); err != nil {
			if strings.Contains(err.Error(), "not found") {
				mgmtError(w, http.StatusNotFound, err.Error())
			} else {
				mgmtError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		mgmtOK(w, "provider updated")

	case http.MethodDelete:
		if m.removeGlobalProvider == nil {
			mgmtError(w, http.StatusNotImplemented, "not configured")
			return
		}
		if err := m.removeGlobalProvider(name); err != nil {
			if strings.Contains(err.Error(), "not found") {
				mgmtError(w, http.StatusNotFound, err.Error())
			} else {
				mgmtError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		m.purgeProviderFromEngines(name)
		mgmtOK(w, "provider removed")

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "PUT, PATCH or DELETE only")
	}
}

// purgeProviderFromEngines removes a deleted global provider from every
// running engine's ProviderSwitcher so the runtime stays consistent.
func (m *ManagementServer) purgeProviderFromEngines(name string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, e := range m.engines {
		e.purgeProvider(name)
	}
}

func (m *ManagementServer) handleProviderPresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if m.fetchPresets == nil {
		mgmtJSON(w, http.StatusOK, &ProviderPresetsResponse{Version: 1})
		return
	}
	data, err := m.fetchPresets()
	if err != nil {
		mgmtError(w, http.StatusBadGateway, "fetch presets: "+err.Error())
		return
	}
	mgmtJSON(w, http.StatusOK, data)
}

func (m *ManagementServer) handleCCSwitchProviders(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if m.listCCSwitchProviders == nil {
			mgmtJSON(w, http.StatusOK, map[string]any{"providers": []any{}, "available": false})
			return
		}
		providers, err := m.listCCSwitchProviders()
		if err != nil {
			mgmtJSON(w, http.StatusOK, map[string]any{"providers": []any{}, "available": false, "error": err.Error()})
			return
		}
		for i := range providers {
			providers[i].APIKeySet = providers[i].APIKey != ""
			providers[i].APIKey = ""
			if providers[i].BaseURL != "" {
				providers[i].BaseURL = RedactURL(providers[i].BaseURL)
			}
		}
		mgmtJSON(w, http.StatusOK, map[string]any{"providers": nameCCSwitchImports(providers), "available": true})

	case http.MethodPost:
		if m.listCCSwitchProviders == nil || m.addGlobalProvider == nil {
			mgmtError(w, http.StatusNotImplemented, "not configured")
			return
		}
		var body struct {
			Names    []string `json:"names"`
			IDs      []string `json:"ids"`
			Language string   `json:"language,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			mgmtError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if len(body.Names) == 0 && len(body.IDs) == 0 {
			mgmtError(w, http.StatusBadRequest, "names is required")
			return
		}

		all, err := m.listCCSwitchProviders()
		if err != nil {
			mgmtError(w, http.StatusInternalServerError, "read cc-switch: "+err.Error())
			return
		}
		all = nameCCSwitchImports(all)
		byName := make(map[string]CCSwitchProviderInfo, len(all))
		byID := make(map[string]CCSwitchProviderInfo, len(all))
		ambiguous := make(map[string]bool)
		for _, p := range all {
			if _, exists := byName[p.Name]; exists {
				ambiguous[p.Name] = true
			}
			byName[p.Name] = p
			if p.ID != "" {
				byID[p.ID] = p
			}
		}

		// Validate the entire selection before writing any providers. A name
		// alone cannot identify which same-named source provider was selected.
		if len(body.IDs) == 0 {
			for _, name := range body.Names {
				if ambiguous[name] {
					mgmtError(w, http.StatusBadRequest, NewI18n(NormalizeLanguageString(body.Language)).Tf(MsgCCSwitchAmbiguousProvider, name))
					return
				}
			}
		}

		var imported, skipped []string
		selected := body.Names
		useIDs := len(body.IDs) > 0
		if useIDs {
			selected = body.IDs
		}
		for _, selection := range selected {
			src, ok := byName[selection]
			if useIDs {
				src, ok = byID[selection]
			}
			if !ok {
				skipped = append(skipped, selection)
				continue
			}
			importName := src.Name
			if useIDs {
				importName = src.ImportName
			}
			gp := GlobalProviderInfo{
				Name:    importName,
				APIKey:  src.APIKey,
				BaseURL: src.BaseURL,
				Model:   src.Model,
			}
			if src.AppType == "claude" {
				gp.AgentTypes = []string{"claudecode"}
			} else if src.AppType == "codex" {
				gp.AgentTypes = []string{"codex"}
			}
			if err := m.addGlobalProvider(gp); err != nil {
				skipped = append(skipped, importName)
				continue
			}
			imported = append(imported, importName)
		}
		mgmtJSON(w, http.StatusOK, map[string]any{
			"imported": imported,
			"skipped":  skipped,
		})

	default:
		mgmtError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

// resolveGlobalProviderForAgent creates a ProviderConfig from a GlobalProviderInfo,
// applying per-agent-type overrides for base_url, model, and models.
func resolveGlobalProviderForAgent(g GlobalProviderInfo, agentType string) ProviderConfig {
	pc := ProviderConfig{
		Name:    g.Name,
		APIKey:  g.APIKey,
		BaseURL: g.BaseURL,
		Model:   g.Model,
	}
	if ep, ok := g.Endpoints[agentType]; ok && ep != "" {
		pc.BaseURL = ep
	}
	if am, ok := g.AgentModels[agentType]; ok && am != "" {
		pc.Model = am
	}
	if aml, ok := g.AgentModelLists[agentType]; ok && len(aml) > 0 {
		pc.Models = make([]ModelOption, len(aml))
		for i, m := range aml {
			pc.Models[i] = ModelOption{Name: m.Model, Alias: m.Alias}
		}
	} else if len(g.Models) > 0 {
		pc.Models = make([]ModelOption, len(g.Models))
		for i, m := range g.Models {
			pc.Models[i] = ModelOption{Name: m.Model, Alias: m.Alias}
		}
	}
	return pc
}

// ── Skills API ──

type skillInfo struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`
}

type projectSkills struct {
	Project   string      `json:"project"`
	AgentType string      `json:"agent_type"`
	Dirs      []string    `json:"dirs"`
	Skills    []skillInfo `json:"skills"`
}

func (m *ManagementServer) handleSkills(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var result []projectSkills
	for name, e := range m.engines {
		skills := e.ListSkills()
		items := make([]skillInfo, 0, len(skills))
		for _, s := range skills {
			items = append(items, skillInfo{
				Name:        s.Name,
				DisplayName: s.DisplayName,
				Description: s.Description,
				Source:      s.Source,
			})
		}
		result = append(result, projectSkills{
			Project:   name,
			AgentType: e.AgentTypeName(),
			Dirs:      e.SkillDirs(),
			Skills:    items,
		})
	}

	mgmtJSON(w, http.StatusOK, map[string]any{"projects": result})
}

func (m *ManagementServer) handleSkillPresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if m.fetchSkillPresets == nil {
		mgmtJSON(w, http.StatusOK, &SkillPresetsResponse{Version: 1})
		return
	}
	data, err := m.fetchSkillPresets()
	if err != nil {
		mgmtError(w, http.StatusBadGateway, "fetch skill presets: "+err.Error())
		return
	}
	mgmtJSON(w, http.StatusOK, data)
}
