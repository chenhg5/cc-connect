package codex

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/chenhg5/cc-connect/core"
)

// Shared app-server mode (codex_shared_app_server): sessions of one agent whose
// app-server would be spawned identically share one process, each session
// being one thread of it. The thread carries what used to differ per process:
// its cwd, and the per-session env through shell_environment_policy.set.

const (
	// sharedThreadMarkerEnv tags every tool process of a thread so it can be
	// attributed to its session (activity, kill on close).
	sharedThreadMarkerEnv = "CC_CONNECT_CODEX_THREAD"

	sharedActivityTimeout = 2 * time.Second
	sharedScanMaxAge      = time.Second
	sharedDetachTimeout   = 3 * time.Second
	sharedShutdownGrace   = 3 * time.Second
	sharedResumeParallel  = 8
	sharedCrashWindow     = 5 * time.Minute
	sharedCrashLimit      = 3
)

// sharedBaselineExecutables run under the shared process for all threads and
// are not work of any single thread.
var sharedBaselineExecutables = map[string]bool{"codex-code-mode-host": true}

var sharedLostWaitTimeout = 10 * time.Second

var errProcessAttribution = errors.New("process attribution is only supported on linux")

var errSharedRetired = errors.New("codex shared app-server is shutting down")

// sharedAppServers is the process-wide pool, keyed by spawn spec.
var sharedAppServers = &sharedAppServerPool{servers: make(map[string]*sharedAppServer)}

// sharedAppServerSpec is everything that shapes the app-server process:
// sessions share a process only when all of it matches.
type sharedAppServerSpec struct {
	Bin  string
	Args []string
	Dir  string
	Env  []string // merged over os.Environ at spawn; session env is not here
}

func (s sharedAppServerSpec) key() string {
	s.Env = canonicalEnv(s.Env)
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// canonicalEnv normalizes an env slice so key ordering and overwritten keys do
// not split sessions that spawn the same app-server environment.
func canonicalEnv(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	byKey := make(map[string]string, len(env))
	var bare []string
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			byKey[k] = kv
		} else if kv != "" {
			bare = append(bare, kv)
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sort.Strings(bare)
	out := make([]string, 0, len(keys)+len(bare))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	out = append(out, bare...)
	return out
}

type sharedAppServerPool struct {
	mu      sync.Mutex
	servers map[string]*sharedAppServer
}

var sharedSystemConfigCheck = defaultSharedSystemConfigCheck

func defaultSharedSystemConfigCheck(mergedEnv []string) (string, bool) {
	return sharedSystemConfigCheckForOS(runtime.GOOS, mergedEnv)
}

func sharedSystemConfigCheckForOS(goos string, mergedEnv []string) (string, bool) {
	if goos == "windows" {
		// Windows Codex prioritizes HKLM\SOFTWARE\Policies\OpenAI\Codex\RequirementsPath
		// and Known Folder ProgramData, which cannot be reliably verified from process env.
		return "windows_policy_unverified", true
	}
	paths, ok := defaultSharedSystemConfigPathsForOS(goos, mergedEnv)
	if !ok {
		return "external_config", true
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil || !os.IsNotExist(err) {
			if strings.EqualFold(filepath.Base(p), "requirements.toml") {
				return "requirements_config", true
			}
			return "external_config", true
		}
	}
	return "", false
}

func defaultSharedSystemConfigPathsForOS(goos string, mergedEnv []string) ([]string, bool) {
	paths := []string{
		"/etc/codex/config.toml",
		"/etc/codex/managed_config.toml",
		"/etc/codex/requirements.toml",
	}
	if goos == "darwin" {
		u, err := user.Current()
		if err != nil || strings.TrimSpace(u.Username) == "" {
			return nil, false
		}
		paths = append(paths,
			"/Library/Managed Preferences/com.openai.codex.plist",
			"/Library/Preferences/com.openai.codex.plist",
			filepath.Join("/Library/Managed Preferences", strings.TrimSpace(u.Username), "com.openai.codex.plist"),
		)
	}
	var managedPath, systemPath, requirementsPath, systemRequirementsPath string
	for _, kv := range mergedEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "CODEX_MANAGED_CONFIG_PATH":
			managedPath = strings.TrimSpace(v)
		case "CODEX_SYSTEM_CONFIG_PATH":
			systemPath = strings.TrimSpace(v)
		case "CODEX_REQUIREMENTS_PATH":
			requirementsPath = strings.TrimSpace(v)
		case "CODEX_SYSTEM_REQUIREMENTS_PATH":
			systemRequirementsPath = strings.TrimSpace(v)
		}
	}
	for _, p := range []string{managedPath, systemPath, requirementsPath, systemRequirementsPath} {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, true
}

func resolveSharedCodexHome(workDir string, mergedEnv []string) (home string, explicit bool) {
	var envCodexHome, envHome string
	for _, kv := range mergedEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "CODEX_HOME":
			envCodexHome = strings.TrimSpace(v)
		case "HOME":
			envHome = strings.TrimSpace(v)
		}
	}
	if envCodexHome != "" {
		home, explicit = envCodexHome, true
	} else if envHome != "" {
		home = filepath.Join(envHome, ".codex")
	} else if u, err := user.Current(); err == nil && strings.TrimSpace(u.HomeDir) != "" {
		home = filepath.Join(strings.TrimSpace(u.HomeDir), ".codex")
	} else {
		return "", false
	}
	if !filepath.IsAbs(home) {
		w := strings.TrimSpace(workDir)
		if w == "" {
			return "", false
		}
		absWork, err := filepath.Abs(w)
		if err != nil {
			return "", false
		}
		home = filepath.Join(absWork, home)
	}
	return filepath.Clean(home), explicit
}

func hasUnverifiedCLIArg(cliExtraArgs []string) (string, bool) {
	for _, arg := range cliExtraArgs {
		switch {
		case strings.HasPrefix(arg, "-c"):
			return "-c", true
		case arg == "--config", strings.HasPrefix(arg, "--config="):
			return "--config", true
		case arg == "--config-file", strings.HasPrefix(arg, "--config-file="):
			return "--config-file", true
		case strings.HasPrefix(arg, "-p"):
			return "-p", true
		case arg == "--profile", strings.HasPrefix(arg, "--profile="):
			return "--profile", true
		case arg == "--oss":
			return "--oss", true
		case arg == "--local-provider", strings.HasPrefix(arg, "--local-provider="):
			return "--local-provider", true
		case strings.HasPrefix(arg, "-C"):
			return "-C", true
		case arg == "--cd", strings.HasPrefix(arg, "--cd="):
			return "--cd", true
		case arg == "--worktree":
			return "--worktree", true
		}
	}
	return "", false
}

type sharedBuiltInEnvCheck struct {
	envKey string
	reason string
}

var (
	sharedBuiltInOSSEnvs = []sharedBuiltInEnvCheck{
		{envKey: "CODEX_OSS_PORT", reason: "base_url"},
		{envKey: "CODEX_OSS_BASE_URL", reason: "base_url"},
	}
	sharedBuiltInBedrockEnvs = []sharedBuiltInEnvCheck{
		{envKey: "AWS_ACCESS_KEY_ID", reason: "auth"},
		{envKey: "AWS_SECRET_ACCESS_KEY", reason: "auth"},
		{envKey: "AWS_SESSION_TOKEN", reason: "auth"},
		{envKey: "AWS_PROFILE", reason: "auth"},
		{envKey: "AWS_REGION", reason: "auth"},
		{envKey: "AWS_DEFAULT_REGION", reason: "auth"},
		{envKey: "AWS_BEARER_TOKEN_BEDROCK", reason: "auth"},
		{envKey: "AWS_SHARED_CREDENTIALS_FILE", reason: "auth"},
		{envKey: "AWS_CONFIG_FILE", reason: "auth"},
		{envKey: "AWS_WEB_IDENTITY_TOKEN_FILE", reason: "auth"},
		{envKey: "AWS_ROLE_ARN", reason: "auth"},
	}
	sharedBuiltInProviderEnvs = map[string][]sharedBuiltInEnvCheck{
		"openai": {
			{envKey: "OPENAI_API_KEY", reason: "env_key"},
			{envKey: "CODEX_API_KEY", reason: "env_key"},
			{envKey: "OPENAI_ORGANIZATION", reason: "OpenAI-Organization"},
			{envKey: "OPENAI_PROJECT", reason: "OpenAI-Project"},
			{envKey: "OPENAI_BASE_URL", reason: "base_url"},
		},
		"ollama":                 sharedBuiltInOSSEnvs,
		"lmstudio":               sharedBuiltInOSSEnvs,
		"amazon-bedrock":         sharedBuiltInBedrockEnvs,
		"amazon-bedrock-runtime": sharedBuiltInBedrockEnvs,
		"gcp": {
			{envKey: "GOOGLE_APPLICATION_CREDENTIALS", reason: "auth"},
			{envKey: "GOOGLE_CLOUD_PROJECT", reason: "auth"},
			{envKey: "GOOGLE_CLOUD_LOCATION", reason: "auth"},
			{envKey: "CLOUDSDK_CORE_PROJECT", reason: "auth"},
		},
	}
)

func sharedBuiltInProviderEnvConflict(provider string, sessionKeys map[string]bool) (reason, envKey string, ok bool) {
	for _, item := range sharedBuiltInProviderEnvs[provider] {
		if sessionKeys[item.envKey] {
			return item.reason, item.envKey, true
		}
	}
	return "", "", false
}

func sameCleanPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && filepath.Clean(ra) == filepath.Clean(rb)
}

func hasProjectCodexConfig(workDir, codexHome string) (string, bool) {
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		return "", false
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return workDir, true
	}
	var absHome string
	if h := strings.TrimSpace(codexHome); h != "" {
		if resolved, err := filepath.Abs(h); err == nil {
			absHome = resolved
		} else {
			return codexHome, true
		}
	}
	var dirs []string
	cur := absWork
	for {
		dirs = append(dirs, cur)
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			dirs = dirs[:1]
			break
		}
		cur = parent
	}
	for _, dir := range dirs {
		dotCodex := filepath.Join(dir, ".codex")
		if absHome != "" && sameCleanPath(dotCodex, absHome) {
			continue
		}
		cfgPath := filepath.Join(dotCodex, "config.toml")
		if _, err := os.Stat(cfgPath); err == nil || !os.IsNotExist(err) {
			return cfgPath, true
		}
	}
	return "", false
}

// sharedIncompatibleEnvHeader reports when the active Codex model_provider uses
// env_key, auth env vars, or env_http_headers referencing a per-session env
// variable (such as CC_SESSION_KEY or OPENAI_ORGANIZATION), or when effective
// configuration cannot be verified solely from $CODEX_HOME/config.toml (CLI
// overrides, system/managed/requirements/MDM/project layers, profiles, or
// parse errors -> conservative fail-closed dedicated mode).
func sharedIncompatibleEnvHeader(workDir, codexHome string, processEnv, sessionEnv, cliExtraArgs []string, explicitProvider string) (provider, reason, envKey string, ok bool) {
	childEnv := append([]string(nil), processEnv...)
	if h := strings.TrimSpace(codexHome); h != "" {
		childEnv = append(childEnv, "CODEX_HOME="+h)
	}
	mergedEnv := core.MergeEnv(os.Environ(), childEnv)
	if reason, blocked := sharedSystemConfigCheck(mergedEnv); blocked {
		return "external-config", reason, "", true
	}
	home, codexHomeExplicit := resolveSharedCodexHome(workDir, mergedEnv)
	if home == "" {
		return "unresolved-codex-home", "unresolved_codex_home", "", true
	}
	if flag, blocked := hasUnverifiedCLIArg(cliExtraArgs); blocked {
		return "cli-override", flag, "", true
	}

	externalPaths := []string{
		filepath.Join(home, "managed_config.toml"),
		filepath.Join(home, "requirements.toml"),
	}
	for _, p := range externalPaths {
		if _, err := os.Stat(p); err == nil || !os.IsNotExist(err) {
			if strings.EqualFold(filepath.Base(p), "requirements.toml") {
				return "external-config", "requirements_config", "", true
			}
			return "external-config", "external_config", "", true
		}
	}
	if _, found := hasProjectCodexConfig(workDir, home); found {
		return "project-config", "project_config", "", true
	}

	cfg := map[string]any{}
	if _, err := toml.DecodeFile(filepath.Join(home, "config.toml"), &cfg); err != nil && !os.IsNotExist(err) {
		return "invalid-config", "invalid_config", "", true
	}
	if rawProf, hasProf := cfg["profile"]; hasProf {
		s, isStr := rawProf.(string)
		if !isStr || strings.TrimSpace(s) != "" {
			return "profile", "profile", "", true
		}
	}

	provider = "openai"
	if rawMP, hasMP := cfg["model_provider"]; hasMP {
		s, isStr := rawMP.(string)
		if !isStr {
			return "invalid-config", "invalid_config", "", true
		}
		if p := strings.TrimSpace(s); p != "" {
			provider = p
		}
	}
	if p := strings.TrimSpace(explicitProvider); p != "" {
		provider = p
	}

	sessionKeys := make(map[string]bool, len(sessionEnv)+1)
	sessionKeys["CC_SESSION_KEY"] = true
	for _, kv := range sessionEnv {
		if k, _, cut := strings.Cut(kv, "="); cut && k != "" {
			sessionKeys[k] = true
		}
	}
	if sessionKeys["CODEX_HOME"] {
		return "session-codex-home", "session_codex_home", "CODEX_HOME", true
	}
	if !codexHomeExplicit && sessionKeys["HOME"] {
		return "session-codex-home", "session_codex_home", "HOME", true
	}

	if rawProviders, hasProviders := cfg["model_providers"]; hasProviders {
		providersMap, isMap := rawProviders.(map[string]any)
		if !isMap {
			return "invalid-config", "invalid_config", "", true
		}
		if rawEntry, exists := providersMap[provider]; exists {
			entryMap, isMap := rawEntry.(map[string]any)
			if !isMap {
				return "invalid-config", "invalid_config", "", true
			}
			if rawEnvKey, hasEnvKey := entryMap["env_key"]; hasEnvKey {
				s, isStr := rawEnvKey.(string)
				if !isStr {
					return "invalid-config", "invalid_config", "", true
				}
				if ek := strings.TrimSpace(s); sessionKeys[ek] {
					return provider, "env_key", ek, true
				}
			}
			if rawReqAuth, hasReqAuth := entryMap["requires_openai_auth"]; hasReqAuth {
				reqAuth, isBool := rawReqAuth.(bool)
				if !isBool {
					return "invalid-config", "invalid_config", "", true
				}
				if reqAuth {
					for _, ek := range []string{"OPENAI_API_KEY", "CODEX_API_KEY"} {
						if sessionKeys[ek] {
							return provider, "env_key", ek, true
						}
					}
				}
			}
			if rawHeaders, hasHeaders := entryMap["env_http_headers"]; hasHeaders {
				hdrsMap, isMap := rawHeaders.(map[string]any)
				if !isMap {
					return "invalid-config", "invalid_config", "", true
				}
				headers := make([]string, 0, len(hdrsMap))
				for h := range hdrsMap {
					headers = append(headers, h)
				}
				sort.Strings(headers)
				for _, h := range headers {
					rawEnvName := hdrsMap[h]
					s, isStr := rawEnvName.(string)
					if !isStr {
						return "invalid-config", "invalid_config", "", true
					}
					if ek := strings.TrimSpace(s); sessionKeys[ek] {
						return provider, h, ek, true
					}
				}
			}
		}
	}

	if reason, ek, bad := sharedBuiltInProviderEnvConflict(provider, sessionKeys); bad {
		return provider, reason, ek, true
	}
	return "", "", "", false
}

// acquire registers s as a member of the server for spec, creating it if needed.
func (p *sharedAppServerPool) acquire(spec sharedAppServerSpec, s *appServerSession) *sharedAppServer {
	key := spec.key()
	p.mu.Lock()
	defer p.mu.Unlock()
	srv := p.servers[key]
	if srv == nil {
		srv = &sharedAppServer{
			pool:       p,
			key:        key,
			spec:       spec,
			members:    make(map[*appServerSession]struct{}),
			threads:    make(map[string]*appServerSession),
			requests:   make(map[int64]sharedPendingRequest),
			serverReqs: make(map[sharedServerReqKey]sharedPendingServerReq),
		}
		p.servers[key] = srv
	}
	srv.mu.Lock()
	srv.members[s] = struct{}{}
	srv.mu.Unlock()
	return srv
}

// sharedAppServer owns one app-server process and routes its traffic to the
// member sessions: responses by request id, everything else by thread id.
type sharedAppServer struct {
	pool *sharedAppServerPool
	key  string
	spec sharedAppServerSpec

	nextID  atomic.Int64 // unique across restarts
	writeMu sync.Mutex

	mu          sync.Mutex
	members     map[*appServerSession]struct{}
	threads     map[string]*appServerSession // root and subagent threads
	requests    map[int64]sharedPendingRequest
	serverReqs  map[sharedServerReqKey]sharedPendingServerReq // (procGen, server request id) -> pending server request
	proc        *sharedProc
	procGen     uint64
	starting    *sharedStart
	retired     bool
	recoveryGen uint64
	crashes     []time.Time

	scanMu    sync.Mutex
	scan      *sharedProcSnapshot
	listProcs func() ([]sharedProcInfo, error) // nil uses listProcesses
}

type sharedServerReqKey struct {
	procGen uint64
	idKey   string
}

type sharedPendingRequest struct {
	owner  *appServerSession // nil: the server's own request
	method string
	ch     chan rpcResponseEnvelope
}

type sharedPendingServerReq struct {
	owner   *appServerSession
	procGen uint64
	rawID   json.RawMessage
	method  string
}

type sharedStart struct {
	done chan struct{}
	err  error
}

type sharedProc struct {
	gen    uint64
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	exited chan struct{}
}

func (p *sharedProc) pid() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// ensureRunning starts the process unless it runs; concurrent callers share
// one start attempt.
func (srv *sharedAppServer) ensureRunning(timeout time.Duration) error {
	srv.mu.Lock()
	if srv.retired {
		srv.mu.Unlock()
		return errSharedRetired
	}
	if srv.proc != nil && srv.starting == nil {
		srv.mu.Unlock()
		return nil
	}
	st := srv.starting
	if st == nil {
		st = &sharedStart{done: make(chan struct{})}
		srv.starting = st
		go srv.start(st)
	}
	srv.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-st.done:
		return st.err
	case <-timer.C:
		return fmt.Errorf("codex shared app-server start timed out")
	}
}

func (srv *sharedAppServer) start(st *sharedStart) {
	proc, err := srv.spawn()
	if err == nil {
		srv.mu.Lock()
		if srv.retired {
			err = errSharedRetired
		} else {
			srv.proc = proc
		}
		srv.mu.Unlock()
		if err == nil {
			err = srv.initialize(proc)
		}
		if err != nil {
			srv.mu.Lock()
			if srv.proc == proc {
				srv.proc = nil
			}
			srv.mu.Unlock()
			_ = proc.stop()
		}
	}
	srv.mu.Lock()
	srv.starting = nil
	srv.mu.Unlock()
	st.err = err
	close(st.done)
}

func (srv *sharedAppServer) spawn() (*sharedProc, error) {
	cmd := exec.Command(srv.spec.Bin, srv.spec.Args...)
	prepareAppServerCmd(cmd)
	cmd.Dir = srv.spec.Dir
	// The process belongs to no thread: never let it carry a thread marker.
	cmd.Env = withoutEnv(core.MergeEnv(os.Environ(), srv.spec.Env), sharedThreadMarkerEnv)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex shared app-server stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("codex shared app-server stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("codex shared app-server stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("codex shared app-server start: %w", err)
	}
	srv.mu.Lock()
	srv.procGen++
	gen := srv.procGen
	srv.mu.Unlock()
	proc := &sharedProc{gen: gen, cmd: cmd, stdin: stdin, exited: make(chan struct{})}
	slog.Info("codex shared app-server started", "pid", cmd.Process.Pid, "work_dir", srv.spec.Dir)

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		if err := readJSONLines(stdout, func(data []byte) error {
			srv.dispatch(proc, data)
			return nil
		}); err != nil {
			slog.Debug("codex shared app-server read failed", "error", err)
		}
	}()
	go drainAppServerStderr(stderr, "codex shared app-server stderr")
	go func() {
		<-readDone // drain stdout before Wait closes its pipe
		err := cmd.Wait()
		if err == nil {
			err = io.EOF
		}
		close(proc.exited)
		srv.onExit(proc, err)
	}()
	return proc, nil
}

func (srv *sharedAppServer) initialize(proc *sharedProc) error {
	var resp initResponse
	// Allow agentMessage deltas on the shared process; sessions that did not
	// opt into card previews drop them because previewItem stays empty.
	if err := srv.request(proc, "initialize", appServerInitializeParams(optOutNotificationMethods(true)), &resp); err != nil {
		return fmt.Errorf("codex shared app-server initialize: %w", err)
	}
	if err := srv.writeTo(proc, map[string]any{"jsonrpc": "2.0", "method": "initialized"}); err != nil {
		return fmt.Errorf("codex shared app-server initialized notify: %w", err)
	}
	return nil
}

// request is the server's own request, answered on its private channel.
func (srv *sharedAppServer) request(proc *sharedProc, method string, params any, out any) error {
	id := srv.nextID.Add(1)
	ch := make(chan rpcResponseEnvelope, 1)
	srv.mu.Lock()
	srv.requests[id] = sharedPendingRequest{method: method, ch: ch}
	srv.mu.Unlock()
	forget := func() {
		srv.mu.Lock()
		delete(srv.requests, id)
		srv.mu.Unlock()
	}
	if err := srv.writeTo(proc, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		forget()
		return err
	}
	timer := time.NewTimer(appServerRequestTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("%s", strings.TrimSpace(resp.Error.Message))
		}
		if out != nil {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode %s response: %w", method, err)
			}
		}
		return nil
	case <-proc.exited:
		forget()
		return fmt.Errorf("%s: codex shared app-server exited", method)
	case <-timer.C:
		forget()
		return fmt.Errorf("%s timed out", method)
	}
}

func (srv *sharedAppServer) writeTo(proc *sharedProc, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("codex shared app-server encode: %w", err)
	}
	if proc == nil || proc.stdin == nil {
		return fmt.Errorf("codex shared app-server connection is closed")
	}
	srv.writeMu.Lock()
	defer srv.writeMu.Unlock()
	if _, err := proc.stdin.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("codex shared app-server write: %w", err)
	}
	return nil
}

// write sends a session's request or notification. Responses to server
// requests must go through writeServerResponse with an explicit procGen.
func (srv *sharedAppServer) write(s *appServerSession, v any) error {
	if key, ok := serverResponseKey(v); ok {
		slog.Debug("codex shared app-server: dropping un-generational server response", "id", key)
		return nil
	}
	srv.mu.Lock()
	proc := srv.proc
	if srv.starting != nil {
		proc = nil
	}
	srv.mu.Unlock()
	return srv.writeTo(proc, v)
}

// writeServerResponse sends a reply only to the process generation that issued
// the server request, and only from the session the request was routed to, once.
func (srv *sharedAppServer) writeServerResponse(s *appServerSession, procGen uint64, v any) error {
	key, ok := serverResponseKey(v)
	if !ok {
		return srv.write(s, v)
	}
	if procGen == 0 {
		slog.Debug("codex shared app-server: dropping zero-generation server response", "id", key)
		return nil
	}
	sKey := sharedServerReqKey{procGen: procGen, idKey: key}
	srv.mu.Lock()
	proc := srv.proc
	procReady := proc != nil && proc.gen == procGen && srv.starting == nil && !srv.retired
	entry, exists := srv.serverReqs[sKey]
	matched := procReady && exists && entry.owner == s
	if matched {
		delete(srv.serverReqs, sKey)
	}
	srv.mu.Unlock()
	if !matched {
		slog.Debug("codex shared app-server: dropping stale server response", "gen", procGen, "id", key)
		return nil
	}
	return srv.writeTo(proc, v)
}

func serverResponseKey(v any) (string, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", false
	}
	if _, hasMethod := m["method"]; hasMethod {
		return "", false
	}
	id, hasID := m["id"]
	if !hasID {
		return "", false
	}
	return rpcIDKey(id), true
}

func rpcIDKey(id any) string {
	switch v := id.(type) {
	case json.RawMessage:
		return strings.TrimSpace(string(v))
	case string:
		raw, _ := json.Marshal(v)
		return string(raw)
	default:
		raw, _ := json.Marshal(v)
		return string(raw)
	}
}

// registerRequest allocates a process-unique id for a session request.
func (srv *sharedAppServer) registerRequest(s *appServerSession, method string) int64 {
	id := srv.nextID.Add(1)
	srv.mu.Lock()
	srv.requests[id] = sharedPendingRequest{owner: s, method: method}
	srv.mu.Unlock()
	return id
}

func (srv *sharedAppServer) forgetRequest(id int64) {
	srv.mu.Lock()
	delete(srv.requests, id)
	srv.mu.Unlock()
}

func (srv *sharedAppServer) dispatch(proc *sharedProc, data []byte) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		slog.Debug("codex shared app-server: invalid JSON", "error", err)
		return
	}
	_, hasID := probe["id"]
	_, hasMethod := probe["method"]
	switch {
	case hasID && !hasMethod:
		var resp rpcResponseEnvelope
		if err := json.Unmarshal(data, &resp); err != nil {
			slog.Debug("codex shared app-server: bad response envelope", "error", err)
			return
		}
		srv.routeResponse(resp)
	case hasID && hasMethod:
		srv.routeServerRequest(proc, probe)
	default:
		var notif rpcNotificationEnvelope
		if err := json.Unmarshal(data, &notif); err != nil {
			slog.Debug("codex shared app-server: bad notification envelope", "error", err)
			return
		}
		srv.routeNotification(proc, notif.Method, notif.Params)
	}
}

// routeResponse binds a started or resumed thread before handing the
// response over, so notifications right behind it already find their session.
func (srv *sharedAppServer) routeResponse(resp rpcResponseEnvelope) {
	id, ok := rpcIDToInt64(resp.ID)
	if !ok {
		return
	}
	srv.mu.Lock()
	req, found := srv.requests[id]
	delete(srv.requests, id)
	if found && req.owner != nil && resp.Error == nil && (req.method == "thread/start" || req.method == "thread/resume") {
		var result struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if json.Unmarshal(resp.Result, &result) == nil && result.Thread.ID != "" {
			if _, member := srv.members[req.owner]; member {
				srv.threads[result.Thread.ID] = req.owner
			}
		}
	}
	srv.mu.Unlock()
	if !found {
		return
	}
	if req.owner != nil {
		req.owner.handleResponse(resp)
		return
	}
	select {
	case req.ch <- resp:
	default:
	}
}

func (srv *sharedAppServer) routeServerRequest(proc *sharedProc, probe map[string]json.RawMessage) {
	if proc == nil || proc.gen == 0 {
		return
	}
	var method string
	_ = json.Unmarshal(probe["method"], &method)
	var ids struct {
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(probe["params"], &ids)
	key := rpcIDKey(probe["id"])
	sKey := sharedServerReqKey{procGen: proc.gen, idKey: key}

	srv.mu.Lock()
	if srv.proc != proc || srv.retired {
		srv.mu.Unlock()
		return
	}
	owner := srv.threads[ids.ThreadID]
	if owner != nil {
		srv.serverReqs[sKey] = sharedPendingServerReq{
			owner:   owner,
			procGen: proc.gen,
			rawID:   append(json.RawMessage(nil), probe["id"]...),
			method:  method,
		}
	}
	srv.mu.Unlock()

	if owner != nil && owner.sharedInbox.push(sharedInboxItem{request: probe, procGen: proc.gen}) {
		return
	}
	if owner != nil {
		srv.mu.Lock()
		if cur, exists := srv.serverReqs[sKey]; exists && cur.owner == owner {
			delete(srv.serverReqs, sKey)
		}
		stillCurrent := srv.proc == proc && !srv.retired
		srv.mu.Unlock()
		if !stillCurrent {
			return
		}
	}
	_ = srv.writeTo(proc, sharedUnownedServerResponse(probe["id"], method))
}

// sharedUnownedServerResponse answers a request no live session owns the way
// a session answers a foreign thread's request: decline, nothing granted.
func sharedUnownedServerResponse(rawID json.RawMessage, method string) map[string]any {
	resp := map[string]any{"jsonrpc": "2.0", "id": rawID}
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		resp["result"] = map[string]any{"decision": "decline"}
	case "item/permissions/requestApproval":
		resp["result"] = map[string]any{"permissions": map[string]any{}}
	case "item/tool/requestUserInput":
		resp["result"] = appServerRequestUserInputResponse{Answers: map[string]appServerRequestUserInputAnswer{}}
	case "item/tool/call":
		resp["result"] = map[string]any{
			"success":      false,
			"contentItems": []map[string]any{{"type": "inputText", "text": "tool not available on this client"}},
		}
	default:
		resp["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	return resp
}

func (srv *sharedAppServer) routeNotification(proc *sharedProc, method string, params json.RawMessage) {
	var n struct {
		ThreadID string `json:"threadId"`
		Thread   struct {
			ID, ParentThreadID string
			Source             struct {
				SubAgent struct {
					ThreadSpawn struct {
						ParentID string `json:"parent_thread_id"`
					} `json:"thread_spawn"`
				}
			}
		}
	}
	_ = json.Unmarshal(params, &n)

	var targets []*appServerSession
	srv.mu.Lock()
	if srv.proc != proc || srv.retired {
		srv.mu.Unlock()
		return
	}
	switch {
	case method == "thread/started":
		// A root thread is bound by its start/resume response; a subagent
		// thread belongs to the session owning its parent.
		parent := n.Thread.ParentThreadID
		if parent == "" {
			parent = n.Thread.Source.SubAgent.ThreadSpawn.ParentID
		}
		if owner := srv.threads[parent]; parent != "" && owner != nil && n.Thread.ID != "" {
			srv.threads[n.Thread.ID] = owner
			targets = append(targets, owner)
		}
	case n.ThreadID != "":
		if owner := srv.threads[n.ThreadID]; owner != nil {
			targets = append(targets, owner)
			if method == "thread/closed" && owner.CurrentSessionID() != n.ThreadID {
				delete(srv.threads, n.ThreadID)
			}
		}
	default:
		for m := range srv.members {
			targets = append(targets, m)
		}
	}
	srv.mu.Unlock()
	for _, s := range targets {
		s.sharedInbox.push(sharedInboxItem{method: method, params: params})
	}
}

// onExit handles the process ending. An exit nobody asked for fails every
// member's turn and in-flight requests, then restarts the process and resumes
// all member threads on it.
func (srv *sharedAppServer) onExit(proc *sharedProc, exitErr error) {
	srv.mu.Lock()
	if srv.proc != proc {
		srv.mu.Unlock()
		return // stopped on purpose, or a failed start already handled
	}
	srv.proc = nil
	reqs := srv.requests
	srv.requests = make(map[int64]sharedPendingRequest)
	srv.serverReqs = make(map[sharedServerReqKey]sharedPendingServerReq)
	srv.threads = make(map[string]*appServerSession)
	members := make([]*appServerSession, 0, len(srv.members))
	for m := range srv.members {
		members = append(members, m)
	}
	starting := srv.starting != nil
	now := time.Now()
	recent := srv.crashes[:0]
	for _, at := range srv.crashes {
		if now.Sub(at) < sharedCrashWindow {
			recent = append(recent, at)
		}
	}
	srv.crashes = append(recent, now)
	crashLoop := len(srv.crashes) >= sharedCrashLimit
	retired := srv.retired
	var gen uint64
	if !starting && !retired {
		srv.recoveryGen++
		gen = srv.recoveryGen
	}
	srv.mu.Unlock()

	cause := fmt.Errorf("codex shared app-server exited: %w", exitErr)
	slog.Warn("codex shared app-server exited unexpectedly", "pid", proc.pid(), "error", exitErr, "threads", len(members))
	for id, req := range reqs {
		resp := rpcResponseEnvelope{ID: id, Error: &rpcError{Message: cause.Error()}}
		if req.owner != nil {
			req.owner.handleResponse(resp)
		} else {
			select {
			case req.ch <- resp:
			default:
			}
		}
	}
	if starting || retired {
		return
	}
	lost := make(map[*appServerSession]<-chan struct{}, len(members))
	for _, m := range members {
		lost[m] = m.sharedTransportLost(cause, gen)
	}
	if crashLoop {
		slog.Error("codex shared app-server keeps crashing, not restarting", "crashes", len(srv.crashes), "window", sharedCrashWindow)
		for _, m := range members {
			go m.retireAfterLost(lost[m], gen)
		}
		return
	}
	go srv.recover(gen, members, lost)
}

func (srv *sharedAppServer) isCurrentRecovery(gen uint64) bool {
	if srv == nil || gen == 0 {
		return true
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.recoveryGen == gen && !srv.retired
}

// recover restarts the process and resumes the members' threads in parallel.
// A thread that fails to resume ends and detaches only its own session.
func (srv *sharedAppServer) recover(gen uint64, members []*appServerSession, lost map[*appServerSession]<-chan struct{}) {
	if err := srv.ensureRunning(appServerRequestTimeout); err != nil {
		if !srv.isCurrentRecovery(gen) {
			return
		}
		slog.Error("codex shared app-server restart failed", "error", err)
		for _, m := range members {
			go m.retireAfterLost(lost[m], gen)
		}
		return
	}
	if !srv.isCurrentRecovery(gen) {
		return
	}
	var resumed, failed atomic.Int64
	sem := make(chan struct{}, sharedResumeParallel)
	var wg sync.WaitGroup
	for _, m := range members {
		if !m.alive.Load() {
			m.openSharedGate(gen)
			continue
		}
		wg.Add(1)
		go func(m *appServerSession) {
			defer wg.Done()
			if !m.waitSharedLost(lost[m], gen) {
				failed.Add(1)
				return
			}
			select {
			case sem <- struct{}{}:
			case <-m.contextDone():
				m.openSharedGate(gen)
				failed.Add(1)
				return
			}
			defer func() { <-sem }()
			if m.resumeSharedThread(nil, gen) {
				resumed.Add(1)
			} else {
				failed.Add(1)
			}
		}(m)
	}
	wg.Wait()
	slog.Info("codex shared app-server recovered", "pid", srv.pid(), "resumed", resumed.Load(), "failed", failed.Load())
}

// release removes s; the last member shuts the process down.
func (srv *sharedAppServer) release(s *appServerSession) (stoppedHost bool, stopErr error) {
	p := srv.pool
	if p == nil {
		return false, nil
	}
	p.mu.Lock()
	srv.mu.Lock()
	if _, member := srv.members[s]; !member {
		srv.mu.Unlock()
		p.mu.Unlock()
		return false, nil
	}
	delete(srv.members, s)
	for tid, owner := range srv.threads {
		if owner == s {
			delete(srv.threads, tid)
		}
	}
	for id, req := range srv.requests {
		if req.owner == s {
			delete(srv.requests, id)
		}
	}
	var orphaned []sharedPendingServerReq
	for key, req := range srv.serverReqs {
		if req.owner == s {
			orphaned = append(orphaned, req)
			delete(srv.serverReqs, key)
		}
	}
	var stop *sharedProc
	var aliveProc *sharedProc
	if len(srv.members) == 0 && !srv.retired {
		srv.retired = true
		if p.servers[srv.key] == srv {
			delete(p.servers, srv.key)
		}
		stop = srv.proc
		srv.proc = nil
		stoppedHost = true
	} else if !srv.retired && srv.starting == nil {
		aliveProc = srv.proc
	}
	srv.mu.Unlock()
	p.mu.Unlock()
	if stop != nil {
		slog.Info("codex shared app-server has no threads left, stopping", "pid", stop.pid())
		return true, stop.shutdown()
	}
	if stoppedHost {
		return true, nil
	}
	if aliveProc != nil {
		for _, req := range orphaned {
			if req.procGen == aliveProc.gen {
				_ = srv.writeTo(aliveProc, sharedUnownedServerResponse(req.rawID, req.method))
			}
		}
	}
	return false, nil
}

// abort kills the running process, e.g. after a stuck write; the exit then
// goes through crash recovery.
func (srv *sharedAppServer) abort() {
	srv.mu.Lock()
	proc := srv.proc
	srv.mu.Unlock()
	if proc != nil && proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Kill()
	}
}

func (srv *sharedAppServer) pid() int {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.proc.pid()
}

// shutdown closes stdin, which makes app-server exit, and kills it if it
// does not within the grace period.
func (p *sharedProc) shutdown() error {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	select {
	case <-p.exited:
		return nil
	case <-time.After(sharedShutdownGrace):
	}
	return p.stop()
}

func (p *sharedProc) stop() error {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.exited:
		return nil
	case <-time.After(sharedShutdownGrace):
		return fmt.Errorf("codex shared app-server pid %d did not exit after kill", p.pid())
	}
}

// --- process attribution ---------------------------------------------------

type sharedProcInfo struct {
	pid, ppid, pgid int
	start           string // OS start-time identity from snapshot (e.g. /proc/<pid>/stat field 22)
	comm, marker    string
	owner           string // own marker, else the nearest marked ancestor's
	resolved        bool
}

type sharedProcSnapshot struct {
	root  int
	at    time.Time
	procs map[int]*sharedProcInfo
	// descendants of root, attributed or not
	descendants []int
	err         error
}

// snapshot scans processes at most maxAge ago; concurrent callers share a scan.
func (srv *sharedAppServer) snapshot(maxAge time.Duration) *sharedProcSnapshot {
	root := srv.pid()
	srv.scanMu.Lock()
	defer srv.scanMu.Unlock()
	if s := srv.scan; s != nil && s.root == root && time.Since(s.at) <= maxAge {
		return s
	}
	snap := &sharedProcSnapshot{root: root, at: time.Now(), procs: make(map[int]*sharedProcInfo)}
	list := srv.listProcs
	if list == nil {
		list = listProcesses
	}
	procs, err := list()
	if err != nil {
		snap.err = err
	} else {
		buildSharedSnapshot(snap, procs)
	}
	srv.scan = snap
	return snap
}

func buildSharedSnapshot(snap *sharedProcSnapshot, procs []sharedProcInfo) {
	children := make(map[int][]int)
	for i := range procs {
		p := procs[i]
		snap.procs[p.pid] = &p
		children[p.ppid] = append(children[p.ppid], p.pid)
	}
	// Iterative, cycle-safe owner resolution so arbitrarily deep process trees
	// still attribute to their marked ancestor.
	visiting := make(map[int]bool)
	chain := make([]*sharedProcInfo, 0, 16)
	for pid := range snap.procs {
		start := snap.procs[pid]
		if start == nil || start.resolved {
			continue
		}
		chain = chain[:0]
		cur := start
		owner := ""
		for cur != nil && cur.pid != snap.root {
			if cur.resolved {
				owner = cur.owner
				break
			}
			if visiting[cur.pid] {
				break
			}
			if cur.marker != "" {
				owner = cur.marker
				cur.owner = owner
				cur.resolved = true
				break
			}
			visiting[cur.pid] = true
			chain = append(chain, cur)
			cur = snap.procs[cur.ppid]
		}
		for _, node := range chain {
			delete(visiting, node.pid)
			node.owner = owner
			node.resolved = true
		}
	}
	if snap.root <= 0 {
		return
	}
	queue := append([]int(nil), children[snap.root]...)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		snap.descendants = append(snap.descendants, pid)
		queue = append(queue, children[pid]...)
	}
}

// threadProcesses lists the processes attributed to marker: tagged by it,
// or descending from a tagged process, anywhere on the system.
func (snap *sharedProcSnapshot) threadProcesses(marker string) []*sharedProcInfo {
	if marker == "" {
		return nil
	}
	var out []*sharedProcInfo
	for _, p := range snap.procs {
		if p.owner == marker && p.pid != snap.root {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

// unattributed lists non-baseline descendants of the shared process that no
// thread owns.
func (snap *sharedProcSnapshot) unattributed() []*sharedProcInfo {
	var out []*sharedProcInfo
	for _, pid := range snap.descendants {
		p := snap.procs[pid]
		if p == nil || p.owner != "" {
			continue
		}
		if isSharedBaseline(processExe(pid), p.comm) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// isSharedBaseline matches by argv[0], or by comm, which the kernel cuts to
// 15 bytes.
func isSharedBaseline(exe, comm string) bool {
	if sharedBaselineExecutables[exe] {
		return true
	}
	for name := range sharedBaselineExecutables {
		if comm == name || (len(comm) == 15 && strings.HasPrefix(name, comm)) {
			return true
		}
	}
	return false
}

func newSharedThreadMarker() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

func withoutEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// --- per-session inbox -----------------------------------------------------

// sharedInbox queues a session's notifications and server requests so a slow
// event consumer stalls only its own session, never the shared reader.
type sharedInbox struct {
	mu     sync.Mutex
	items  []sharedInboxItem
	wake   chan struct{}
	closed bool
}

type sharedInboxItem struct {
	method  string
	params  json.RawMessage
	request map[string]json.RawMessage // non-nil for a server request
	procGen uint64                     // sharedProc generation of request
	lost    error                      // non-nil: the process died after the items before it
	done    chan struct{}              // closed once lost is handled
}

func newSharedInbox() *sharedInbox {
	return &sharedInbox{wake: make(chan struct{}, 1)}
}

func (b *sharedInbox) push(item sharedInboxItem) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	b.items = append(b.items, item)
	b.mu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
	return true
}

func (b *sharedInbox) drain() []sharedInboxItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	items := b.items
	b.items = nil
	return items
}

func (b *sharedInbox) close() []sharedInboxItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	items := b.items
	b.items = nil
	return items
}

// drainAppServerStderr logs app-server stderr, truncating over-long lines but
// never stopping to read: a full pipe would block the process.
func drainAppServerStderr(r io.Reader, msg string) {
	reader := bufio.NewReaderSize(r, appServerStderrLineLimit)
	for {
		chunk, err := reader.ReadSlice('\n')
		line := strings.TrimSpace(string(chunk))
		if errors.Is(err, bufio.ErrBufferFull) {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = reader.ReadSlice('\n')
			}
			slog.Debug(msg+" (truncated)", "line", line)
		} else if line != "" {
			slog.Debug(msg, "line", line)
		}
		if err != nil {
			return
		}
	}
}

// --- session side ----------------------------------------------------------

// sharedThreadSession is an app-server session living as a thread of a shared
// process. It adds core.SharedHarnessSession; everything else is the session.
type sharedThreadSession struct {
	*appServerSession
}

var _ core.SharedHarnessSession = sharedThreadSession{}

func (t sharedThreadSession) SharedHarnessPID() int {
	if t.shared == nil {
		return 0
	}
	return t.shared.pid()
}

// ThreadActivity reports within sharedActivityTimeout; anything uncertain is active.
func (t sharedThreadSession) ThreadActivity() core.SharedThreadActivity {
	done := make(chan core.SharedThreadActivity, 1)
	go func() { done <- t.threadActivity() }()
	timer := time.NewTimer(sharedActivityTimeout)
	defer timer.Stop()
	select {
	case a := <-done:
		return a
	case <-timer.C:
		return core.SharedThreadActivity{Active: true, Reasons: []string{"probe_error:timeout"}}
	}
}

func (s *appServerSession) threadActivity() core.SharedThreadActivity {
	var reasons []string
	s.stateMu.Lock()
	turn := s.currentTurn
	s.stateMu.Unlock()
	if turn != "" {
		reasons = append(reasons, "turn:"+turn)
	}
	s.approvalsMu.Lock()
	approvals := len(s.pendingApprovals)
	s.approvalsMu.Unlock()
	if approvals > 0 {
		reasons = append(reasons, fmt.Sprintf("pending_request:%d", approvals))
	}
	if s.sharedRecovering() {
		reasons = append(reasons, "recovering")
	}

	snap := s.shared.snapshot(sharedScanMaxAge)
	var pids []int
	if snap.err != nil {
		reasons = append(reasons, "probe_error:"+snap.err.Error())
	} else {
		for _, p := range snap.threadProcesses(s.threadMarker) {
			pids = append(pids, p.pid)
			reasons = append(reasons, fmt.Sprintf("child:%s pid=%d", p.comm, p.pid))
		}
		for _, p := range snap.unattributed() {
			reasons = append(reasons, fmt.Sprintf("shared_child_unattributed:%s pid=%d", p.comm, p.pid))
		}
	}
	return core.SharedThreadActivity{Active: len(reasons) > 0, Reasons: reasons, Pids: pids}
}

// attachShared joins (or starts) the shared process for this session.
func (s *appServerSession) attachShared(pool *sharedAppServerPool) error {
	bin, args, err := s.appServerCommand()
	if err != nil {
		return err
	}
	env := append([]string(nil), s.extraEnv...)
	if s.codexHome != "" {
		env = append(env, "CODEX_HOME="+s.codexHome)
	}
	spec := sharedAppServerSpec{Bin: bin, Args: args, Dir: s.workDir, Env: env}
	s.sharedInbox = newSharedInbox()
	s.shared = pool.acquire(spec, s)
	s.wg.Add(1)
	go s.runSharedInbox()
	if err := s.shared.ensureRunning(appServerRequestTimeout); err != nil {
		s.cancel()
		_, _ = s.shared.release(s)
		return err
	}
	slog.Info("codex app-server session attached to shared process", "pid", s.shared.pid(), "work_dir", s.workDir)
	return nil
}

func (s *appServerSession) closeEvents() {
	s.closeOnce.Do(func() {
		if s.events == nil {
			return
		}
		s.eventsMu.Lock()
		defer s.eventsMu.Unlock()
		s.eventsClosed = true
		close(s.events)
	})
}

func (s *appServerSession) runSharedInbox() {
	defer s.wg.Done()
	defer s.closeEvents()
	inbox := s.sharedInbox
	for {
		if s.ctx.Err() == nil {
			select {
			case <-inbox.wake:
			case <-s.ctx.Done():
			}
		}
		if s.ctx.Err() != nil {
			// Nobody will answer what is still queued: decline it now.
			for _, item := range inbox.close() {
				if item.done != nil {
					close(item.done)
				}
				if item.request == nil {
					continue
				}
				var method string
				_ = json.Unmarshal(item.request["method"], &method)
				_ = s.writeServerResponse(item.procGen, sharedUnownedServerResponse(item.request["id"], method))
			}
			return
		}
		for _, item := range inbox.drain() {
			if item.lost != nil {
				s.endTransport(item.lost, false)
				close(item.done)
				continue
			}
			if s.ctx.Err() != nil {
				if item.request != nil {
					var method string
					_ = json.Unmarshal(item.request["method"], &method)
					_ = s.writeServerResponse(item.procGen, sharedUnownedServerResponse(item.request["id"], method))
				}
				continue
			}
			if item.request != nil {
				s.handleServerRequestWithGen(item.request, item.procGen)
			} else {
				s.handleNotification(item.method, item.params)
			}
		}
	}
}

// sharedThreadConfig carries the per-session env and the thread marker to
// every tool process of the thread.
func (s *appServerSession) sharedThreadConfig() map[string]any {
	cfg := make(map[string]any, len(s.threadEnv)+1)
	for _, kv := range s.threadEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || k == sharedThreadMarkerEnv {
			continue
		}
		cfg["shell_environment_policy.set."+k] = v
	}
	cfg["shell_environment_policy.set."+sharedThreadMarkerEnv] = s.threadMarker
	return cfg
}

func (s *appServerSession) sharedRecovering() bool {
	s.sharedGateMu.Lock()
	defer s.sharedGateMu.Unlock()
	return s.sharedGate != nil
}

// waitSharedReady blocks a request while the shared process is recovering.
func (s *appServerSession) waitSharedReady(timeout time.Duration) error {
	s.sharedGateMu.Lock()
	gate := s.sharedGate
	s.sharedGateMu.Unlock()
	if gate == nil {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-gate:
		if !s.alive.Load() {
			return fmt.Errorf("session is closed")
		}
		return nil
	case <-s.contextDone():
		return s.contextErr()
	case <-timer.C:
		return fmt.Errorf("codex shared app-server recovery timed out")
	}
}

func (s *appServerSession) openSharedGate(gen uint64) {
	s.sharedGateMu.Lock()
	defer s.sharedGateMu.Unlock()
	if s.sharedGate != nil && (gen == 0 || s.sharedGateGen == gen) {
		close(s.sharedGate)
		s.sharedGate = nil
	}
}

// sharedTransportLost holds new requests until the thread is resumed and ends
// the in-flight turn exactly as a dedicated process death would, but keeps the
// session. The turn ends in order, after the notifications that preceded the
// exit; the returned channel closes once it has.
func (s *appServerSession) sharedTransportLost(err error, gen uint64) <-chan struct{} {
	s.sharedGateMu.Lock()
	if s.sharedGate == nil {
		s.sharedGate = make(chan struct{})
	}
	s.sharedGateGen = gen
	s.sharedGateMu.Unlock()
	done := make(chan struct{})
	if !s.sharedInbox.push(sharedInboxItem{lost: err, done: done}) {
		s.endTransport(err, false)
		close(done)
	}
	return done
}

func (s *appServerSession) sharedRecoveryFailed() {
	s.alive.Store(false)
	if s.cancel != nil {
		s.cancel()
	}
	if s.shared != nil {
		_, _ = s.shared.release(s)
	}
	s.openSharedGate(0)
	err := fmt.Errorf("codex shared app-server recovery failed")
	s.rejectPending(err)
	s.rejectPendingApprovals(err)
}

func (s *appServerSession) waitSharedLost(lost <-chan struct{}, gen uint64) bool {
	if lost == nil {
		return true
	}
	timer := time.NewTimer(sharedLostWaitTimeout)
	defer timer.Stop()
	select {
	case <-lost:
		return true
	case <-s.contextDone():
		s.openSharedGate(gen)
		return false
	case <-timer.C:
		if s.shared != nil && !s.shared.isCurrentRecovery(gen) {
			return false
		}
		slog.Warn("codex shared app-server: retiring stalled session during recovery", "thread_id", s.CurrentSessionID())
		s.sharedRecoveryFailed()
		return false
	}
}

func (s *appServerSession) retireAfterLost(lost <-chan struct{}, gen uint64) {
	if lost != nil {
		timer := time.NewTimer(sharedLostWaitTimeout)
		select {
		case <-lost:
			timer.Stop()
		case <-s.contextDone():
			timer.Stop()
		case <-timer.C:
		}
	}
	if s.shared != nil && !s.shared.isCurrentRecovery(gen) {
		return
	}
	s.sharedRecoveryFailed()
}

// resumeSharedThread resumes this session's thread on a restarted process,
// once the session has retired the turn the exit interrupted.
func (s *appServerSession) resumeSharedThread(lost <-chan struct{}, gen uint64) bool {
	defer s.openSharedGate(gen)
	if !s.waitSharedLost(lost, gen) {
		return false
	}
	if !s.shared.isCurrentRecovery(gen) {
		return false
	}
	threadID := s.CurrentSessionID()
	if threadID == "" {
		s.sharedRecoveryFailed()
		return false
	}
	params := s.threadRequestParams()
	params["threadId"] = threadID
	params["excludeTurns"] = true
	var resp threadResumeResponse
	err := s.requestWithTimeoutGate("thread/resume", params, &resp, appServerRequestTimeout, false)
	if err == nil && resp.Thread.ID != threadID {
		err = fmt.Errorf("resumed thread %q, want %q", resp.Thread.ID, threadID)
	}
	if err == nil {
		err = s.validatePermissionProfile(resp.ActivePermissionProfile)
	}
	if err != nil {
		if !s.shared.isCurrentRecovery(gen) {
			return false
		}
		slog.Warn("codex shared app-server: thread resume after restart failed", "thread_id", threadID, "error", err)
		s.sharedRecoveryFailed()
		return false
	}
	s.applyThreadRuntimeState(resp.Cwd, resp.Model, resp.ReasoningEffort)
	slog.Info("codex shared app-server: thread resumed after restart", "thread_id", threadID)
	return true
}

// closeShared closes the session's thread, never the shared process: it
// interrupts the turn, unsubscribes the thread, kills the thread's processes
// and leaves the process to the remaining threads (or stops it if none).
func (s *appServerSession) closeShared() error {
	srv := s.shared
	var rpcErr, killErr error
	if s.alive.Swap(false) {
		rpcErr, killErr = s.detachSharedThread()
	}
	s.cancel()
	stoppedHost, stopErr := srv.release(s)
	s.openSharedGate(0)
	closed := fmt.Errorf("codex app-server session closed")
	s.rejectPending(closed)
	s.rejectPendingApprovals(closed)

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	var waitErr error
	select {
	case <-done:
	case <-time.After(appServerCloseWait):
		waitErr = fmt.Errorf("codex shared app-server session did not stop within %s", appServerCloseWait)
	}
	s.closeEvents()
	if stoppedHost && stopErr == nil {
		return errors.Join(killErr, waitErr)
	}
	return errors.Join(rpcErr, killErr, stopErr, waitErr)
}

func (s *appServerSession) detachSharedThread() (rpcErr, killErr error) {
	threadID := s.CurrentSessionID()
	s.stateMu.Lock()
	turnID := s.currentTurn
	s.stateMu.Unlock()
	if threadID != "" && turnID != "" {
		var resp struct{}
		if err := s.requestWithTimeoutGate("turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID}, &resp, sharedDetachTimeout, false); err != nil {
			slog.Debug("codex shared app-server: interrupt on close failed", "thread_id", threadID, "error", err)
			rpcErr = errors.Join(rpcErr, err)
		}
	}
	if threadID != "" {
		if err := s.requestWithTimeoutGate("thread/unsubscribe", map[string]any{"threadId": threadID}, nil, sharedDetachTimeout, false); err != nil {
			slog.Debug("codex shared app-server: unsubscribe on close failed", "thread_id", threadID, "error", err)
			rpcErr = errors.Join(rpcErr, err)
		}
	}
	killErr = s.killSharedThreadProcesses()
	return rpcErr, killErr
}

var (
	// sharedKillGrace waits briefly after SIGTERM before escalating to SIGKILL passes.
	sharedKillGrace         = 300 * time.Millisecond
	sharedKillRetryInterval = 100 * time.Millisecond
	sharedKillMaxPasses     = 5
)

// threadOwnedPGIDs returns PGIDs that belong exclusively to marker, exclude
// the cc-connect process, the shared app-server root, and PID 1, and whose
// members all pass live start-time identity verification.
func threadOwnedPGIDs(snap *sharedProcSnapshot, marker string, selfPID, selfPGID, rootPGID int) []int {
	if marker == "" || snap == nil {
		return nil
	}
	owned := make(map[int]bool)
	tainted := make(map[int]bool)
	for _, p := range snap.procs {
		if p == nil || p.pgid <= 1 {
			continue
		}
		if p.pgid == selfPGID || p.pgid == rootPGID || p.pgid == selfPID || p.pgid == snap.root {
			tainted[p.pgid] = true
			continue
		}
		if p.pid == selfPID || p.pid == snap.root || p.owner != marker || !verifyProcessStart(p.pid, p.start) {
			tainted[p.pgid] = true
			continue
		}
		owned[p.pgid] = true
	}
	var pgids []int
	for pgid := range owned {
		if !tainted[pgid] {
			pgids = append(pgids, pgid)
		}
	}
	sort.Ints(pgids)
	return pgids
}

func (s *appServerSession) killSharedThreadProcesses() error {
	self := os.Getpid()
	selfPGID := ownProcessGroup()
	collect := func() (*sharedProcSnapshot, []*sharedProcInfo, []*sharedProcInfo, []int, error) {
		snap := s.shared.snapshot(0)
		if snap.err != nil {
			if errors.Is(snap.err, errProcessAttribution) {
				return snap, nil, nil, nil, nil
			}
			return snap, nil, nil, nil, snap.err
		}
		rootPGID := 0
		if rp := snap.procs[snap.root]; rp != nil {
			rootPGID = rp.pgid
		}
		var missingIdentity []*sharedProcInfo
		var liveTargets []*sharedProcInfo
		for _, p := range snap.threadProcesses(s.threadMarker) {
			if p.pid == self || p.pid == snap.root {
				continue
			}
			if p.start == "" {
				missingIdentity = append(missingIdentity, p)
				continue
			}
			if !verifyProcessStart(p.pid, p.start) {
				continue
			}
			liveTargets = append(liveTargets, p)
		}
		pgids := threadOwnedPGIDs(snap, s.threadMarker, self, selfPGID, rootPGID)
		return snap, liveTargets, missingIdentity, pgids, nil
	}

	_, targets, missingIdentity, pgids, err := collect()
	if err != nil {
		return err
	}
	var killErr error
	for _, p := range missingIdentity {
		if err := killProcess(p.pid, p.start); err != nil {
			slog.Debug("codex shared app-server: kill thread process failed", "pid", p.pid, "error", err)
			killErr = errors.Join(killErr, err)
		}
	}
	if len(targets) == 0 {
		return killErr
	}

	pgidSet := make(map[int]bool, len(pgids))
	for _, pgid := range pgids {
		pgidSet[pgid] = true
		if err := termProcessGroup(pgid); err != nil {
			slog.Debug("codex shared app-server: term thread process group failed", "pgid", pgid, "error", err)
			killErr = errors.Join(killErr, err)
		}
	}
	for _, p := range targets {
		if pgidSet[p.pgid] {
			continue
		}
		if err := termProcess(p.pid, p.start); err != nil {
			slog.Debug("codex shared app-server: term thread process failed", "pid", p.pid, "error", err)
			killErr = errors.Join(killErr, err)
		}
	}

	deadline := time.Now().Add(sharedKillGrace)
	for {
		_, targets, _, _, err = collect()
		if err != nil {
			return errors.Join(killErr, err)
		}
		if len(targets) == 0 {
			return killErr
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	for pass := 0; pass < sharedKillMaxPasses; pass++ {
		_, targets, _, pgids, err = collect()
		if err != nil {
			return errors.Join(killErr, err)
		}
		if len(targets) == 0 {
			return killErr
		}
		pgidSet = make(map[int]bool, len(pgids))
		for _, pgid := range pgids {
			pgidSet[pgid] = true
			if err := killProcessGroup(pgid); err != nil {
				slog.Debug("codex shared app-server: kill thread process group failed", "pgid", pgid, "error", err)
				killErr = errors.Join(killErr, err)
			}
		}
		for _, p := range targets {
			if err := killProcess(p.pid, p.start); err != nil {
				slog.Debug("codex shared app-server: kill thread process failed", "pid", p.pid, "error", err)
				killErr = errors.Join(killErr, err)
			}
		}
		time.Sleep(sharedKillRetryInterval)
	}

	_, survivors, _, _, err := collect()
	if err != nil {
		return errors.Join(killErr, err)
	}
	if len(survivors) > 0 {
		pids := make([]string, 0, len(survivors))
		for _, p := range survivors {
			pids = append(pids, strconv.Itoa(p.pid))
		}
		return errors.Join(killErr, fmt.Errorf("codex shared app-server: thread processes survived kill: %s", strings.Join(pids, ",")))
	}
	return killErr
}

// newSharedAppServerSession opens a session as a thread of the shared
// process for its spawn spec. threadEnv is the per-session env.
func newSharedAppServerSession(ctx context.Context, cfg appServerSessionConfig, threadEnv []string) (*sharedThreadSession, error) {
	s := newAppServerSessionState(ctx, cfg)
	if abs, err := filepath.Abs(s.workDir); err == nil {
		s.workDir = abs
	}
	s.threadEnv = append([]string(nil), threadEnv...)
	s.threadMarker = newSharedThreadMarker()
	if err := s.attachShared(sharedAppServers); err != nil {
		return nil, err
	}
	if err := s.openThread(cfg.resumeID); err != nil {
		return nil, err
	}
	return &sharedThreadSession{s}, nil
}
