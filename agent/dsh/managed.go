package dsh

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	defaultManagedCmd            = "dsh"
	defaultManagedStartupTimeout = 60 * time.Second
	managedLogTailMaxBytes       = 4096
	managedGracefulStopTimeout   = 5 * time.Second
	managedForceKillWait         = 2 * time.Second
	managedControlIdleTimeout    = 60 * time.Second
)

var (
	launchURLPattern    = regexp.MustCompile(`https?://127\.0\.0\.1:\d+/?\?token=[^\s'"<>]+`)
	tokenQueryPattern   = regexp.MustCompile(`([?&]token=)[^\s'"&<>]+`)
	posixEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	scrubbedEnvPattern  = regexp.MustCompile(`(?i)KEY|PASSWORD|SECRET|TOKEN`)
)

type managedConfig struct {
	enabled             bool
	cmd                 string
	patch               string
	dshHome             string
	env                 map[string]string
	shellEnvPassthrough []string
	startupTimeout      time.Duration
}

func parseManagedConfig(opts map[string]any) (managedConfig, error) {
	enabled, err := optsBool(opts, "managed")
	if err != nil {
		return managedConfig{}, err
	}
	if !enabled {
		return managedConfig{}, nil
	}

	if optsString(opts, "base_url") != "" || optsString(opts, "token") != "" {
		return managedConfig{}, fmt.Errorf("dsh: managed mode cannot be combined with base_url or token")
	}

	cmd := strings.TrimSpace(optsString(opts, "cmd"))
	if cmd == "" {
		cmd = defaultManagedCmd
	}
	patch := strings.TrimSpace(optsString(opts, "patch"))
	dshHome := strings.TrimSpace(optsString(opts, "dsh_home"))

	envMap, err := optsStringMap(opts, "env")
	if err != nil {
		return managedConfig{}, err
	}
	shellPassthrough, err := optsStringSlice(opts, "shell_env_passthrough")
	if err != nil {
		return managedConfig{}, err
	}
	for _, name := range shellPassthrough {
		if !posixEnvNamePattern.MatchString(name) {
			return managedConfig{}, fmt.Errorf("dsh: shell_env_passthrough contains invalid environment variable name %q", name)
		}
	}

	startupTimeout := defaultManagedStartupTimeout
	if secs, ok, err := optsPositiveSeconds(opts, "startup_timeout_secs"); err != nil {
		return managedConfig{}, err
	} else if ok {
		startupTimeout = secs
	}

	return managedConfig{
		enabled:             true,
		cmd:                 cmd,
		patch:               patch,
		dshHome:             dshHome,
		env:                 envMap,
		shellEnvPassthrough: shellPassthrough,
		startupTimeout:      startupTimeout,
	}, nil
}

func optsBool(opts map[string]any, key string) (bool, error) {
	raw, exists := opts[key]
	if !exists || raw == nil {
		return false, nil
	}
	switch v := raw.(type) {
	case bool:
		return v, nil
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return false, fmt.Errorf("dsh: invalid %s: %w", key, err)
		}
		return b, nil
	default:
		return false, fmt.Errorf("dsh: option %s must be a boolean", key)
	}
}

func optsPositiveSeconds(opts map[string]any, key string) (time.Duration, bool, error) {
	raw, exists := opts[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	var secs float64
	switch v := raw.(type) {
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	case float64:
		secs = v
	default:
		return 0, false, fmt.Errorf("dsh: option %s must be a number", key)
	}
	if secs <= 0 {
		return 0, false, nil
	}
	return time.Duration(secs * float64(time.Second)), true, nil
}

func optsStringMap(opts map[string]any, key string) (map[string]string, error) {
	raw, exists := opts[key]
	if !exists || raw == nil {
		return nil, nil
	}
	switch m := raw.(type) {
	case map[string]string:
		if len(m) == 0 {
			return nil, nil
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out, nil
	case map[string]any:
		if len(m) == 0 {
			return nil, nil
		}
		out := make(map[string]string, len(m))
		for k, val := range m {
			s, ok := val.(string)
			if !ok {
				return nil, fmt.Errorf("dsh: env.%s must be a string", k)
			}
			out[k] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("dsh: option %s must be a table of string values", key)
	}
}

func optsStringSlice(opts map[string]any, key string) ([]string, error) {
	raw, exists := opts[key]
	if !exists || raw == nil {
		return nil, nil
	}
	var out []string
	switch items := raw.(type) {
	case []string:
		out = make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, strings.TrimSpace(item))
		}
	case []any:
		out = make([]string, 0, len(items))
		for i, val := range items {
			s, ok := val.(string)
			if !ok {
				return nil, fmt.Errorf("dsh: %s[%d] must be a string", key, i)
			}
			out = append(out, strings.TrimSpace(s))
		}
	default:
		return nil, fmt.Errorf("dsh: option %s must be a list of strings", key)
	}
	return out, nil
}

func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		out[k] = v
	}
	return out
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// prepareShellEnvBridge creates a private BASH_ENV script on POSIX hosts so
// DSH's child `bash -c` subprocesses (whose parent env is scrubbed by
// @deepseek-ai/dsh-subprocess for /KEY|PASSWORD|SECRET|TOKEN/i) regain
// scrubbed sessionEnv variables and explicitly allowlisted variables without
// overriding caller-supplied env or leaking secrets via config files.
func prepareShellEnvBridge(cfg managedConfig, cmdEnv, sessionEnv []string) (string, error) {
	if runtime.GOOS == "windows" {
		return "", nil
	}

	cmdMap := envSliceToMap(cmdEnv)
	selected := make(map[string]struct{})

	for _, entry := range sessionEnv {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || k == "BASH_ENV" || !posixEnvNamePattern.MatchString(k) {
			continue
		}
		if scrubbedEnvPattern.MatchString(k) {
			if _, exists := cmdMap[k]; exists {
				selected[k] = struct{}{}
			}
		}
	}

	for _, k := range cfg.shellEnvPassthrough {
		if k == "BASH_ENV" || !posixEnvNamePattern.MatchString(k) {
			continue
		}
		if _, exists := cmdMap[k]; exists {
			selected[k] = struct{}{}
		}
	}

	if len(selected) == 0 {
		return "", nil
	}

	keys := make([]string, 0, len(selected))
	for k := range selected {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var script strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&script, "if [ -z \"${%s+x}\" ]; then export %s=%s; fi\n", k, k, shellSingleQuote(cmdMap[k]))
	}
	if prev := cmdMap["BASH_ENV"]; prev != "" {
		quotedPrev := shellSingleQuote(prev)
		fmt.Fprintf(&script, "export BASH_ENV=%s\n", quotedPrev)
		fmt.Fprintf(&script, "if [ -r %s ]; then . %s; fi\n", quotedPrev, quotedPrev)
	} else {
		script.WriteString("unset BASH_ENV\n")
	}

	f, err := os.CreateTemp("", "dsh-shell-env-*.sh")
	if err != nil {
		return "", fmt.Errorf("dsh: create shell env bridge: %w", err)
	}
	path := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("dsh: chmod shell env bridge: %w", err)
	}
	if _, err := io.WriteString(f, script.String()); err != nil {
		return "", fmt.Errorf("dsh: write shell env bridge: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("dsh: close shell env bridge: %w", err)
	}
	cleanup = false
	return path, nil
}

func buildManagedArgs(cfg managedConfig) []string {
	// --patch is a root CLI flag and must appear before web app flags.
	args := []string{"--profile", "web"}
	if cfg.patch != "" {
		args = append(args, "--patch", cfg.patch)
	}
	args = append(args, "--host", "127.0.0.1", "--port", "0", "--no-open")
	return args
}

func buildManagedEnv(cfg managedConfig, sessionEnv []string) []string {
	env := os.Environ()

	if len(cfg.env) > 0 {
		keys := make([]string, 0, len(cfg.env))
		for k := range cfg.env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		extras := make([]string, 0, len(keys))
		for _, k := range keys {
			extras = append(extras, k+"="+cfg.env[k])
		}
		env = core.MergeEnv(env, extras)
	}
	if cfg.dshHome != "" {
		env = core.MergeEnv(env, []string{"DSH_HOME=" + cfg.dshHome})
	}
	if len(sessionEnv) > 0 {
		env = core.MergeEnv(env, sessionEnv)
	}
	return env
}

func redactLaunchLine(line string) string {
	return tokenQueryPattern.ReplaceAllString(line, "${1}[redacted]")
}

func parseLaunchURL(line string) (baseURL, token string, ok bool) {
	match := launchURLPattern.FindString(line)
	if match == "" {
		return "", "", false
	}
	u, err := url.Parse(match)
	if err != nil {
		return "", "", false
	}
	token = u.Query().Get("token")
	if token == "" || u.Host == "" {
		return "", "", false
	}
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), token, true
}

type managedServer struct {
	cmd           *exec.Cmd
	pidNum        int
	launchBase    string
	launchTok     string
	envBridgePath string

	waitDone chan struct{}
	waitErr  error

	drainDone chan struct{}
	pr        *os.File

	tailMu  sync.Mutex
	tailBuf []byte

	roMu     sync.Mutex
	roClient *rpcClient

	stopOnce sync.Once
	stopErr  error
}

func (s *managedServer) appendTail(line string) {
	redacted := redactLaunchLine(line)
	if redacted == "" {
		return
	}
	s.tailMu.Lock()
	defer s.tailMu.Unlock()
	if len(s.tailBuf) > 0 {
		s.tailBuf = append(s.tailBuf, '\n')
	}
	s.tailBuf = append(s.tailBuf, redacted...)
	if len(s.tailBuf) > managedLogTailMaxBytes {
		s.tailBuf = append([]byte(nil), s.tailBuf[len(s.tailBuf)-managedLogTailMaxBytes:]...)
	}
}

func (s *managedServer) tailString() string {
	s.tailMu.Lock()
	defer s.tailMu.Unlock()
	return strings.TrimSpace(string(s.tailBuf))
}

func (s *managedServer) baseURL() string { return s.launchBase }
func (s *managedServer) token() string   { return s.launchTok }
func (s *managedServer) pid() int        { return s.pidNum }

func (s *managedServer) exited() bool {
	if s == nil {
		return true
	}
	select {
	case <-s.waitDone:
		return true
	default:
		return false
	}
}

func (s *managedServer) sessionClient() *rpcClient {
	c := newRPCClient(s.launchBase)
	c.token = s.launchTok
	c.sessionOwned = true
	return c
}

func (s *managedServer) readonlyClient() *rpcClient {
	c := newRPCClient(s.launchBase)
	c.token = s.launchTok
	return c
}

func (s *managedServer) catalogClient() *rpcClient {
	if s == nil {
		return nil
	}
	s.roMu.Lock()
	defer s.roMu.Unlock()
	if s.roClient == nil {
		s.roClient = s.readonlyClient()
	}
	return s.roClient
}

func (s *managedServer) stop() error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		s.roMu.Lock()
		ro := s.roClient
		s.roClient = nil
		s.roMu.Unlock()
		if ro != nil {
			ro.closeRemote()
		}

		terminateCmd(s.cmd)
		if !s.exited() {
			select {
			case <-s.waitDone:
			case <-time.After(managedGracefulStopTimeout):
				forceKillCmd(s.cmd)
				select {
				case <-s.waitDone:
				case <-time.After(managedForceKillWait):
					s.stopErr = fmt.Errorf("dsh: managed server (pid %d) did not exit after SIGKILL", s.pidNum)
					slog.Warn("dsh: managed server did not exit after SIGKILL", "pid", s.pidNum)
				}
			}
		}
		// Give the drain goroutine a moment after exit to observe EOF, then
		// force-kill any stubborn group survivor and close our read fd so a
		// detached orphan outside the pgid cannot leak it.
		select {
		case <-s.drainDone:
		case <-time.After(200 * time.Millisecond):
			forceKillCmd(s.cmd)
			if s.pr != nil {
				_ = s.pr.Close()
			}
			<-s.drainDone
		}
		if s.envBridgePath != "" {
			if err := os.Remove(s.envBridgePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Debug("dsh: remove shell env bridge failed", "path", s.envBridgePath, "error", err)
			}
		}
		slog.Info("dsh: stopped managed server", "pid", s.pidNum)
	})
	return s.stopErr
}

func startManagedServer(ctx context.Context, cfg managedConfig, workDir string, sessionEnv []string) (*managedServer, error) {
	if !cfg.enabled {
		return nil, fmt.Errorf("dsh: managed mode is not enabled")
	}
	cmdName := cfg.cmd
	if cmdName == "" {
		cmdName = defaultManagedCmd
	}
	resolved, err := exec.LookPath(cmdName)
	if err != nil {
		return nil, fmt.Errorf("dsh: managed binary %q not found: %w", cmdName, err)
	}

	args := buildManagedArgs(cfg)
	cmd := exec.Command(resolved, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = buildManagedEnv(cfg, sessionEnv)
	bridgePath, err := prepareShellEnvBridge(cfg, cmd.Env, sessionEnv)
	if err != nil {
		return nil, err
	}
	if bridgePath != "" {
		cmd.Env = core.MergeEnv(cmd.Env, []string{"BASH_ENV=" + bridgePath})
	}
	prepareCmdForKill(cmd)
	cmd.WaitDelay = 3 * time.Second

	pr, pw, err := os.Pipe()
	if err != nil {
		if bridgePath != "" {
			_ = os.Remove(bridgePath)
		}
		return nil, fmt.Errorf("dsh: create log pipe: %w", err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		if bridgePath != "" {
			_ = os.Remove(bridgePath)
		}
		return nil, fmt.Errorf("dsh: start %s: %w", cmdName, err)
	}
	_ = pw.Close()

	srv := &managedServer{
		cmd:           cmd,
		pidNum:        cmd.Process.Pid,
		envBridgePath: bridgePath,
		waitDone:      make(chan struct{}),
		drainDone:     make(chan struct{}),
		pr:            pr,
	}

	type launchResult struct {
		baseURL string
		token   string
	}
	readyCh := make(chan launchResult, 1)
	var readyOnce sync.Once

	go func() {
		defer close(srv.drainDone)
		defer func() { _ = pr.Close() }()
		reader := bufio.NewReaderSize(pr, 16*1024)
		for {
			line, err := reader.ReadString('\n')
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed != "" {
				srv.appendTail(trimmed)
				if base, tok, ok := parseLaunchURL(trimmed); ok {
					readyOnce.Do(func() {
						readyCh <- launchResult{baseURL: base, token: tok}
					})
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					slog.Debug("dsh: managed server pipe read ended", "pid", srv.pidNum, "error", err)
				}
				return
			}
		}
	}()

	go func() {
		srv.waitErr = cmd.Wait()
		close(srv.waitDone)
	}()

	startupTimeout := cfg.startupTimeout
	if startupTimeout <= 0 {
		startupTimeout = defaultManagedStartupTimeout
	}
	startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	select {
	case ready := <-readyCh:
		srv.launchBase = ready.baseURL
		srv.launchTok = ready.token
		slog.Info("dsh: started managed server", "pid", srv.pidNum, "base_url", srv.launchBase)
		return srv, nil
	case <-srv.waitDone:
		_ = srv.stop()
		tail := srv.tailString()
		if tail != "" {
			return nil, fmt.Errorf("dsh: managed server exited before ready (%v): %s", srv.waitErr, tail)
		}
		return nil, fmt.Errorf("dsh: managed server exited before ready: %v", srv.waitErr)
	case <-startCtx.Done():
		_ = srv.stop()
		tail := srv.tailString()
		if tail != "" {
			return nil, fmt.Errorf("dsh: timed out waiting for managed server launch URL (%v): %s", startCtx.Err(), tail)
		}
		return nil, fmt.Errorf("dsh: timed out waiting for managed server launch URL: %v", startCtx.Err())
	}
}
