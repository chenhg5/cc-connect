package helper

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	bbplatform "github.com/chenhg5/cc-connect/tests/blackbox/platform"
)

// Binary backend
//
// With CC_BLACKBOX_BACKEND=binary every blackbox Env starts a real cc-connect
// process instead of an in-process core.Engine:
//
//	test ──bridge WebSocket──▶ cc-connect binary ──▶ real agent CLI
//
// The test reaches the binary through its bridge server (docs/bridge-protocol.md),
// so config loading, startup, the bridge transport and the agent subprocess are
// all exercised exactly as in a deployment. Replies are recorded on the same
// MockPlatform, so the scenarios and assertions are unchanged.
//
// CC_BLACKBOX_BINARY points at a prebuilt binary (for example the release
// candidate in dist/); otherwise the current tree is built once per test
// process with -tags no_web.

const binaryProject = "blackbox"

var (
	buildOnce sync.Once
	builtPath string
	buildErr  error
)

// binaryStartTimeout bounds how long the process may take to come up.
const binaryStartTimeout = 60 * time.Second

const binaryPortAttempts = 5

func binaryPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("CC_BLACKBOX_BINARY"); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			t.Fatalf("blackbox: CC_BLACKBOX_BINARY: %v", err)
		}
		if _, err := os.Stat(abs); err != nil {
			t.Fatalf("blackbox: CC_BLACKBOX_BINARY %s: %v", abs, err)
		}
		return abs
	}
	buildOnce.Do(func() {
		root, err := moduleRoot()
		if err != nil {
			buildErr = err
			return
		}
		dir, err := os.MkdirTemp("", "cc-connect-blackbox-bin-")
		if err != nil {
			buildErr = err
			return
		}
		out := filepath.Join(dir, "cc-connect")
		cmd := exec.Command("go", "build", "-tags", "no_web", "-o", out, "./cmd/cc-connect")
		cmd.Dir = root
		if msg, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("go build ./cmd/cc-connect: %v\n%s", err, msg)
			return
		}
		builtPath = out
	})
	if buildErr != nil {
		t.Fatalf("blackbox: building cc-connect binary: %v", buildErr)
	}
	return builtPath
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == os.DevNull {
		return "", fmt.Errorf("go env GOMOD: not inside a module")
	}
	return filepath.Dir(mod), nil
}

// freePortPair keeps both listeners open while selecting ports so the bridge
// and gateway in one binary test cannot receive the same ephemeral port.
func freePortPair(t *testing.T) (int, int) {
	t.Helper()
	bridge, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("blackbox: free bridge port: %v", err)
	}
	defer func() { _ = bridge.Close() }()
	gateway, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("blackbox: free gateway port: %v", err)
	}
	defer func() { _ = gateway.Close() }()
	return bridge.Addr().(*net.TCPAddr).Port, gateway.Addr().(*net.TCPAddr).Port
}

// binaryConfig is the config.toml written for one Env. Only the fields the
// harness needs are modelled; everything else keeps cc-connect's defaults.
type binaryConfig struct {
	DataDir  string                 `toml:"data_dir"`
	Language string                 `toml:"language"`
	Log      map[string]any         `toml:"log"`
	Bridge   map[string]any         `toml:"bridge"`
	Projects []binaryProjectSection `toml:"projects"`
}

type binaryProjectSection struct {
	Name      string                  `toml:"name"`
	Agent     binaryAgentSection      `toml:"agent"`
	Platforms []binaryPlatformSection `toml:"platforms"`
}

type binaryAgentSection struct {
	Type      string           `toml:"type"`
	Options   map[string]any   `toml:"options"`
	Providers []map[string]any `toml:"providers,omitempty"`
}

type binaryPlatformSection struct {
	Type    string         `toml:"type"`
	Options map[string]any `toml:"options"`
}

// binaryProcess is a running cc-connect started for one Env.
type binaryProcess struct {
	cmd      *exec.Cmd
	logPath  string
	logStart int64 // ignore earlier attempts when diagnosing a restart
	exited   chan struct{}
	exitErr  error
}

// LogTail returns the last n lines of the process log, with the bridge token
// redacted.
func (p *binaryProcess) LogTail(n int, token string) string {
	data, err := os.ReadFile(p.logPath)
	if err != nil {
		return fmt.Sprintf("<cannot read %s: %v>", p.logPath, err)
	}
	if p.logStart < int64(len(data)) {
		data = data[p.logStart:]
	} else {
		data = nil
	}
	if token != "" {
		data = bytes.ReplaceAll(data, []byte(token), []byte("REDACTED"))
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// newBinaryEnv starts cc-connect for agentType with agentOpts (and provider,
// when not nil) and connects a bridge adapter with the given capability
// profile.
func newBinaryEnv(t *testing.T, agentType string, agentOpts map[string]any, profile bbplatform.Profile, provider map[string]any) *Env {
	t.Helper()
	return newBinaryEnvWithPorts(t, agentType, agentOpts, profile, provider, freePortPair)
}

// Port selection is injectable only for deterministic startup-race regressions.
func newBinaryEnvWithPorts(t *testing.T, agentType string, agentOpts map[string]any, profile bbplatform.Profile, provider map[string]any, ports func(*testing.T) (int, int)) *Env {
	t.Helper()
	bin := binaryPath(t)
	home := t.TempDir()
	dataDir := filepath.Join(home, ".cc-connect")
	workDir, _ := agentOpts["work_dir"].(string)
	bridgePort, gatewayPort := ports(t)
	token := randomToken(t)

	opts := make(map[string]any, len(agentOpts)+1)
	for k, v := range agentOpts {
		opts[k] = v
	}
	agent := binaryAgentSection{Type: agentType, Options: opts}
	if provider != nil {
		agent.Providers = []map[string]any{provider}
		opts["provider"] = provider["name"]
	}

	cfg := binaryConfig{
		DataDir:  dataDir,
		Language: "en",
		Log:      map[string]any{"level": "debug"},
		Bridge: map[string]any{
			"enabled": true,
			"port":    bridgePort,
			"token":   token,
		},
		Projects: []binaryProjectSection{{
			Name:  binaryProject,
			Agent: agent,
			// A project must declare at least one platform. A cloud_web
			// gateway that listens on loopback and never registers anywhere
			// satisfies that without any outbound traffic; the test talks to
			// the project only through the bridge.
			Platforms: []binaryPlatformSection{{
				Type: "cloud_web",
				Options: map[string]any{
					"transport": "gateway",
					"token":     token,
					"base_url":  "http://127.0.0.1:9",
					"listen":    fmt.Sprintf("127.0.0.1:%d", gatewayPort),
				},
			}},
		}},
	}

	cfgPath := filepath.Join(home, "config.toml")
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		t.Fatalf("blackbox: encode config: %v", err)
	}
	if err := os.WriteFile(cfgPath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("blackbox: write config: %v", err)
	}

	logPath := filepath.Join(home, "cc-connect.log")
	mp := bbplatform.New(agentType + "-mock")
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/bridge/ws", bridgePort)

	env := &Env{
		T:         t,
		Platform:  mp,
		WorkDir:   workDir,
		DataDir:   dataDir,
		Backend:   BackendBinary,
		Profile:   profile,
		agentType: agentType,
		token:     token,
		bridgeURL: wsURL,
		run:       &binaryRun{bin: bin, cfgPath: cfgPath, home: home, workDir: workDir, logPath: logPath, cfg: cfg, ports: ports},
	}
	t.Cleanup(func() {
		env.stopBinary()
		if t.Failed() && env.proc != nil {
			t.Logf("blackbox: cc-connect log tail (%s):\n%s", logPath, env.proc.LogTail(80, token))
		}
	})
	env.startBinary()
	return env
}

// binaryRun is what is needed to (re)start the process of one Env.
type binaryRun struct {
	bin, cfgPath, home, workDir, logPath string
	client                               *bbplatform.BridgeClient
	cfg                                  binaryConfig
	ports                                func(*testing.T) (int, int)
	attempts                             int
}

// startBinary starts cc-connect and connects the bridge adapter. The log is
// appended to, so a restart keeps the earlier output.
func (e *Env) startBinary() {
	t, r := e.T, e.run
	t.Helper()
	deadline := time.Now().Add(binaryStartTimeout)
	for attempt := 1; attempt <= binaryPortAttempts; attempt++ {
		if attempt > 1 {
			bridge, gateway := r.ports(t)
			r.cfg.Bridge["port"] = bridge
			r.cfg.Projects[0].Platforms[0].Options["listen"] = fmt.Sprintf("127.0.0.1:%d", gateway)
			var buf bytes.Buffer
			if err := toml.NewEncoder(&buf).Encode(r.cfg); err != nil {
				t.Fatalf("blackbox: encode retry config: %v", err)
			}
			if err := os.WriteFile(r.cfgPath, buf.Bytes(), 0o600); err != nil {
				t.Fatalf("blackbox: write retry config: %v", err)
			}
			e.bridgeURL = fmt.Sprintf("ws://127.0.0.1:%d/bridge/ws", bridge)
		}
		logFile, err := os.OpenFile(r.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("blackbox: open log: %v", err)
		}
		info, err := logFile.Stat()
		if err != nil {
			_ = logFile.Close()
			t.Fatalf("blackbox: stat log: %v", err)
		}
		cmd := exec.Command(r.bin, "--config", r.cfgPath)
		cmd.Dir = r.workDir
		cmd.Env = append(os.Environ(), "HOME="+r.home)
		cmd.Stdout, cmd.Stderr = logFile, logFile
		setProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			_ = logFile.Close()
			t.Fatalf("blackbox: start %s: %v", r.bin, err)
		}
		proc := &binaryProcess{cmd: cmd, logPath: r.logPath, logStart: info.Size(), exited: make(chan struct{})}
		go func() { proc.exitErr = cmd.Wait(); _ = logFile.Close(); close(proc.exited) }()
		e.proc = proc
		r.attempts++
		client, err := connectWithRetry(t, e.Platform, e.bridgeURL, e.token, e.Profile, proc, deadline)
		if err == nil {
			r.client = client
			return
		}
		stopProcess(proc) // reap the failed process tree before selecting new ports
		tail := proc.LogTail(0, e.token)
		if !startupPortCollision(tail) || attempt == binaryPortAttempts || !time.Now().Before(deadline) {
			t.Fatalf("blackbox: startup attempt %d: %v\n%s", attempt, err, proc.LogTail(60, e.token))
		}
		t.Logf("blackbox: startup port collision; retrying before any turn (attempt %d/%d)", attempt, binaryPortAttempts)
	}
}

// Only listener collisions from this child qualify. Authentication, config,
// model failures and collisions after registration must remain test failures.
func startupPortCollision(log string) bool {
	collision, gatewayCollision := false, false
	for _, line := range strings.Split(log, "\n") {
		line = strings.ToLower(line)
		// A restarted fixture may have persisted scheduled work. Never replay
		// startup once it has dispatched a message or fired a scheduled job.
		for _, activity := range []string{
			"message received", "session spawned", "processing message",
			"cron: executing job", "timer: executing job", "timer: firing missed job", "timer: new job already due",
			"core.(*engine).handlemessage", "core.(*cronscheduler).runjob", "core.(*timerscheduler).executejob",
		} {
			if strings.Contains(line, activity) {
				return false
			}
		}
		// A bind failure must not hide a separate crash in the same attempt,
		// regardless of which one was logged first.
		if strings.Contains(line, "panic:") || strings.Contains(line, "fatal error:") || strings.Contains(line, "fatal:") || strings.Contains(line, "level=fatal") || strings.Contains(line, "level=panic") {
			return false
		}
		addrInUse := strings.Contains(line, "address already in use") || strings.Contains(line, "only one usage of each socket address")
		gatewayPlain := strings.Contains(line, "cloud_web: gateway listen:") && addrInUse
		bridgePlain := strings.Contains(line, "bridge: failed to start server") && addrInUse
		gatewayCause := strings.Contains(line, "startup_cause=listener_addr_in_use")
		bridgeCause := strings.Contains(line, "startup_cause=bridge_addr_in_use")
		if gatewayPlain || gatewayCause || bridgePlain || bridgeCause {
			collision = true
			gatewayCollision = gatewayCollision || gatewayPlain || gatewayCause
			continue
		}
		// The gateway bind failure causes this one expected ERROR summary.
		// Other ERROR records, or an error before the bind failure, are
		// independent evidence and must retain the original failed attempt.
		// A later nonfatal WARN (e.g. an unavailable optional API socket)
		// does not explain a crash or invalidate the known bind failure.
		errorField := strings.Contains(line, "error=") || strings.Contains(line, `"error":`)
		expectedExit := gatewayCollision &&
			(strings.Contains(line, `msg="all engines failed to start, exiting"`) ||
				strings.Contains(line, "startup_cause=all_engines_failed")) &&
			!errorField
		if !expectedExit && ((!collision && errorField) || strings.Contains(line, "level=error") || strings.HasPrefix(strings.TrimSpace(line), "error:")) {
			return false
		}
	}
	return collision
}

func (e *Env) stopBinary() {
	if e.run.client != nil {
		e.run.client.Close()
	}
	if e.proc != nil {
		stopProcess(e.proc)
	}
}

// Restart stops the cc-connect process and starts it again on the same HOME,
// data dir and config, then reconnects the bridge adapter. Messages recorded
// so far stay on e.Platform. Only the binary backend can restart; other
// backends skip the test.
func (e *Env) Restart() {
	e.T.Helper()
	if e.Backend != BackendBinary {
		e.T.Skipf("blackbox skip: Restart needs the binary backend (backend=%s)", e.Backend)
	}
	e.stopBinary()
	e.startBinary()
}

func connectWithRetry(t *testing.T, mp *bbplatform.MockPlatform, wsURL, token string, profile bbplatform.Profile, proc *binaryProcess, deadline time.Time) (*bbplatform.BridgeClient, error) {
	t.Helper()
	var lastErr error
	for time.Now().Before(deadline) {
		tail := proc.LogTail(0, token)
		if startupPortCollision(tail) {
			return nil, fmt.Errorf("child listener address already in use")
		}
		select {
		case <-proc.exited:
			return nil, fmt.Errorf("cc-connect exited before the bridge came up (%v)", proc.exitErr)
		default:
		}
		// Do not dial a port another process may currently own. The child
		// logs this only after its own listener has successfully bound.
		if !strings.Contains(tail, "bridge: server started") && !strings.Contains(tail, "startup_cause=bridge_started") {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		c, err := bbplatform.ConnectBridge(mp, wsURL, token, binaryProject, profile)
		if err == nil {
			return c, nil
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	return nil, fmt.Errorf("bridge not reachable within %v: %v", binaryStartTimeout, lastErr)
}

func stopProcess(p *binaryProcess) {
	select {
	case <-p.exited:
		return
	default:
	}
	terminateProcessGroup(p.cmd)
	select {
	case <-p.exited:
	case <-time.After(10 * time.Second):
		killProcessGroup(p.cmd)
		<-p.exited
	}
}

// providerFromEnv returns a [[projects.agent.providers]] entry when
// CC_BLACKBOX_<AGENT>_API_KEY is set, mirroring wireProviders.
func providerFromEnv(agentType string) map[string]any {
	prefix := "CC_BLACKBOX_" + strings.ToUpper(agentType) + "_"
	apiKey := os.Getenv(prefix + "API_KEY")
	if apiKey == "" {
		return nil
	}
	p := map[string]any{"name": "blackbox-test", "api_key": apiKey}
	if v := os.Getenv(prefix + "BASE_URL"); v != "" {
		p["base_url"] = v
	}
	if v := os.Getenv(prefix + "MODEL"); v != "" {
		p["model"] = v
	}
	if v := os.Getenv(prefix + "WIRE_API"); v != "" {
		p["codex"] = map[string]any{"wire_api": v}
	}
	return p
}

func randomToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("blackbox: random token: %v", err)
	}
	return hex.EncodeToString(b)
}

// BridgeURL returns the bridge WebSocket URL of the binary backend ("" for
// the in-process backend).
func (e *Env) BridgeURL() string { return e.bridgeURL }
