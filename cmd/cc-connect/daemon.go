package main

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/daemon"
)

func runDaemon(args []string) {
	if len(args) == 0 {
		printDaemonUsage()
		os.Exit(1)
	}

	switch args[0] {
	case "install":
		daemonInstall(args[1:])
	case "uninstall":
		daemonUninstall()
	case "start":
		daemonStart()
	case "stop":
		daemonStop()
	case "restart":
		daemonRestart(args[1:])
	case "status":
		daemonStatus()
	case "doctor":
		daemonDoctor(args[1:])
	case "logs":
		daemonLogs(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "Unknown daemon command: %s\n\n", args[0])
		printDaemonUsage()
		os.Exit(1)
	}
}

// ── install ─────────────────────────────────────────────────

func daemonInstall(args []string) {
	cfg, force, err := parseDaemonInstallArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Fall back to the standard ~/.cc-connect location before resolving,
	// so that daemon.Resolve's env capture (including ${ENV} placeholder
	// scanning of the config file) and the installed service's
	// WorkingDirectory are consistent with the config actually in use.
	// This matches the lookup behavior of other subcommands (see main.go
	// config resolution: ./config.toml first, then ~/.cc-connect/config.toml).
	workDir := cfg.WorkDir
	if workDir == "" {
		if wd, gerr := os.Getwd(); gerr == nil {
			workDir = wd
		}
	}
	configPath := filepath.Join(workDir, "config.toml")
	if _, err := os.Stat(configPath); err != nil {
		if home, herr := os.UserHomeDir(); herr == nil {
			homeConfig := filepath.Join(home, ".cc-connect", "config.toml")
			if _, serr := os.Stat(homeConfig); serr == nil {
				configPath = homeConfig
				if cfg.WorkDir == "" {
					cfg.WorkDir = filepath.Join(home, ".cc-connect")
				}
				fmt.Fprintf(os.Stderr, "Note: using config from %s\n", homeConfig)
			}
		}
		if _, err := os.Stat(configPath); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: config.toml not found in %s\n", workDir)
			fmt.Fprintf(os.Stderr, "  Use --work-dir to specify the config directory or --config to point to the config file\n")
			os.Exit(1)
		}
	}

	if err := daemon.Resolve(&cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	mgr, err := daemon.NewManager()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	st, _ := mgr.Status()
	if st != nil && st.Installed && !force {
		fmt.Fprintf(os.Stderr, "Service already installed. Use --force to reinstall.\n")
		os.Exit(1)
	}

	// Reap any process left over from a previous install before the new task is
	// created and started. mgr.Install stops the old task but the platform's
	// stop does not necessarily kill the child it spawned (see reapLeftover), so
	// without this the freshly started process could fail to take the instance
	// lock. Uses the config path resolved just above rather than the daemon
	// metadata, which at this point may still describe the previous install.
	if reapLeftover(configPath) {
		fmt.Println("Cleaned up a leftover cc-connect process.")
	}

	if err := mgr.Install(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Install failed: %v\n", err)
		os.Exit(1)
	}

	if err := daemon.SaveMeta(&daemon.Meta{
		LogFile:     cfg.LogFile,
		LogMaxSize:  cfg.LogMaxSize,
		WorkDir:     cfg.WorkDir,
		BinaryPath:  cfg.BinaryPath,
		InstalledAt: daemon.NowISO(),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to save metadata: %v\n", err)
	}

	fmt.Println("cc-connect daemon installed and started.")
	fmt.Println()
	fmt.Printf("  Platform:  %s\n", mgr.Platform())
	fmt.Printf("  Binary:    %s\n", cfg.BinaryPath)
	fmt.Printf("  WorkDir:   %s\n", cfg.WorkDir)
	fmt.Printf("  Log:       %s\n", cfg.LogFile)
	fmt.Printf("  LogMax:    %d MB\n", cfg.LogMaxSize/1024/1024)
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  cc-connect daemon status    - Check status")
	fmt.Println("  cc-connect daemon logs -f   - Follow logs")
	fmt.Println("  cc-connect daemon restart   - Restart")
	fmt.Println("  cc-connect daemon stop      - Stop")
	fmt.Println("  cc-connect daemon uninstall - Remove")

	// Check linger for user-mode systemd
	if strings.Contains(mgr.Platform(), "user") {
		enabled, user := daemon.CheckLinger()
		if !enabled {
			fmt.Println()
			fmt.Println("⚠️  Warning: Linger is not enabled for this user.")
			fmt.Println("   cc-connect will stop when your last login session ends (e.g., SSH disconnect).")
			fmt.Println("   To keep it running persistently, run:")
			fmt.Printf("     sudo loginctl enable-linger %s\n", user)
		}
	}
}

func parseDaemonInstallArgs(args []string) (daemon.Config, bool, error) {
	var cfg daemon.Config
	var force bool

	// Env-based opt-out: CC_DAEMON_NO_CAPTURE_SECRETS=1 / true / yes / on
	// triggers --no-capture-secrets without the CLI flag, for CI / container
	// scenarios where the global env is the right configuration surface.
	if isTruthyEnv(os.Getenv("CC_DAEMON_NO_CAPTURE_SECRETS")) {
		cfg.NoCaptureSecrets = true
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--force":
			force = true
		case arg == "--no-capture-secrets":
			cfg.NoCaptureSecrets = true
		case arg == "--log-file":
			value, next, err := daemonInstallFlagValue(args, i, "--log-file")
			if err != nil {
				return daemon.Config{}, false, err
			}
			cfg.LogFile = value
			i = next
		case strings.HasPrefix(arg, "--log-file="):
			cfg.LogFile = strings.TrimPrefix(arg, "--log-file=")
		case arg == "--log-max-size":
			value, next, err := daemonInstallFlagValue(args, i, "--log-max-size")
			if err != nil {
				return daemon.Config{}, false, err
			}
			mb, err := strconv.Atoi(value)
			if err != nil {
				return daemon.Config{}, false, fmt.Errorf("invalid value for --log-max-size: %s", value)
			}
			cfg.LogMaxSize = int64(mb) * 1024 * 1024
			i = next
		case strings.HasPrefix(arg, "--log-max-size="):
			value := strings.TrimPrefix(arg, "--log-max-size=")
			mb, err := strconv.Atoi(value)
			if err != nil {
				return daemon.Config{}, false, fmt.Errorf("invalid value for --log-max-size: %s", value)
			}
			cfg.LogMaxSize = int64(mb) * 1024 * 1024
		case arg == "--work-dir":
			value, next, err := daemonInstallFlagValue(args, i, "--work-dir")
			if err != nil {
				return daemon.Config{}, false, err
			}
			cfg.WorkDir = value
			i = next
		case strings.HasPrefix(arg, "--work-dir="):
			cfg.WorkDir = strings.TrimPrefix(arg, "--work-dir=")
		case arg == "--config" || arg == "-config":
			value, next, err := daemonInstallFlagValue(args, i, arg)
			if err != nil {
				return daemon.Config{}, false, err
			}
			cfg.WorkDir = filepath.Dir(value)
			i = next
		case strings.HasPrefix(arg, "--config="):
			cfg.WorkDir = filepath.Dir(strings.TrimPrefix(arg, "--config="))
		case strings.HasPrefix(arg, "-config="):
			cfg.WorkDir = filepath.Dir(strings.TrimPrefix(arg, "-config="))
		default:
			return daemon.Config{}, false, fmt.Errorf("unknown flag: %s", arg)
		}
	}

	return cfg, force, nil
}

func daemonInstallFlagValue(args []string, index int, flagName string) (string, int, error) {
	next := index + 1
	if next >= len(args) {
		return "", index, fmt.Errorf("missing value for %s", flagName)
	}
	return args[next], next, nil
}

// isTruthyEnv accepts the conventional opt-in values for boolean env vars.
// Anything else, including "0" / "false" / "" / unset, is treated as false.
func isTruthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ── uninstall ───────────────────────────────────────────────

func daemonUninstall() {
	mgr, err := daemon.NewManager()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	st, _ := mgr.Status()
	if st != nil && !st.Installed {
		fmt.Println("Service is not installed.")
		return
	}

	if err := mgr.Uninstall(); err != nil {
		fmt.Fprintf(os.Stderr, "Uninstall failed: %v\n", err)
		os.Exit(1)
	}

	// Must run before RemoveMeta, which is what reapLeftoverFromMeta resolves the
	// config path from. Uninstalling stops the task but can leave the daemon
	// process itself running (see reapLeftover) — with the task gone there would
	// be nothing left to manage it.
	if reapLeftoverFromMeta() {
		fmt.Println("Cleaned up a leftover cc-connect process.")
	}

	daemon.RemoveMeta()
	fmt.Println("cc-connect daemon uninstalled.")
}

// ── start / stop / restart ──────────────────────────────────

// serviceLifecycle is the slice of daemon.Manager that the helpers below drive.
// Narrowed to an interface so tests can substitute a fake and assert the
// ordering those helpers exist to guarantee.
type serviceLifecycle interface {
	Start() error
	Stop() error
}

// reapLeftover terminates a cc-connect process left behind by the service
// manager, using the PID recorded in that config's instance lock file. Reports
// whether a process was actually killed.
//
// Windows' Stop-ScheduledTask only kills the wrapper powershell.exe; the
// cc-connect.exe that wrapper spawned survives as an orphan holding the
// instance lock (config.toml.lock) and the listening ports. The wrapper is
//
//	while ($true) { & cc-connect.exe; if ($exitCode -eq 0) { exit 0 }; Start-Sleep 10 }
//
// so every subsequent start silently fails: the new process cannot take the
// lock, reports it with fmt.Fprintf(os.Stderr, ...) — which never reaches the
// daemon log — and exits 1, while the wrapper relaunches it every 10s forever.
// The visible symptoms are `daemon stop` claiming success while the daemon is
// still listening, and `daemon restart` leaving the old process in place.
//
// This is the same mechanism `--force` and the /restart command already use.
func reapLeftover(configPath string) bool {
	if configPath == "" {
		return false
	}
	return KillExistingInstance(configPath)
}

// reapLeftoverFromMeta applies reapLeftover to the config recorded in the daemon
// metadata — the only config path available to start/stop/restart, which never
// parse one.
func reapLeftoverFromMeta() bool {
	meta, err := daemon.LoadMeta()
	if err != nil || meta.WorkDir == "" {
		return false
	}
	return reapLeftover(filepath.Join(meta.WorkDir, "config.toml"))
}

// stopService stops the service and then reaps. The reap has to come *after*
// Stop: killing the child while the wrapper is still looping just makes the
// wrapper relaunch it ten seconds later.
func stopService(mgr serviceLifecycle, reap func() bool) error {
	err := mgr.Stop()
	if reap != nil && reap() {
		fmt.Println("Cleaned up a leftover cc-connect process.")
	}
	return err
}

// startService reaps before starting, so the new process can take the instance
// lock instead of exiting 1 into the wrapper's retry loop.
func startService(mgr serviceLifecycle, reap func() bool) error {
	if reap != nil && reap() {
		fmt.Println("Cleaned up a leftover cc-connect process.")
	}
	return mgr.Start()
}

// restartService is Stop → reap → Start, expressed once so the ordering cannot
// drift apart. Stop and Start are issued separately rather than via
// mgr.Restart() precisely so the reap fits in between; on Windows that costs
// nothing, since schtasksManager.Restart() is literally stopWindowsTask()
// followed by startWindowsTask(). Reaping before the restart instead would race
// the wrapper's 10s relaunch.
//
// Managers that implement daemon.InPlaceRestarter keep their own restart
// transaction. On launchd, Stop boots out every label (the legacy
// com.cc-connect.retry agent included) and Start fails when only the legacy
// plist exists, so Stop → Start turned a single `daemon restart` on a legacy
// install into a daemon that stays down. There is nothing to reap there either:
// kickstart replaces the running job, and launching a second daemon would only
// lose the instance lock.
func restartService(mgr serviceLifecycle, reap func() bool) error {
	if r, ok := mgr.(daemon.InPlaceRestarter); ok {
		return r.RestartInPlace()
	}
	if err := stopService(mgr, reap); err != nil {
		slog.Warn("daemon: stop before restart failed", "error", err)
	}
	// Not startService: stopService already reaped.
	return mgr.Start()
}

func daemonStart() {
	mgr := mustManager()
	requireInstalled(mgr)
	if err := startService(mgr, reapLeftoverFromMeta); err != nil {
		fmt.Fprintf(os.Stderr, "Start failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("cc-connect daemon started.")
}

func daemonStop() {
	mgr := mustManager()
	requireInstalled(mgr)
	if err := stopService(mgr, reapLeftoverFromMeta); err != nil {
		fmt.Fprintf(os.Stderr, "Stop failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("cc-connect daemon stopped.")
}

func daemonRestart(args []string) {
	// args is kept for backwards compatibility. --force used to be the only way
	// to get the leftover process cleaned up; that cleanup now always runs, so
	// the flag is redundant and is deliberately ignored.
	_ = args

	mgr := mustManager()
	requireInstalled(mgr)

	if err := restartService(mgr, reapLeftoverFromMeta); err != nil {
		fmt.Fprintf(os.Stderr, "Restart failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("cc-connect daemon restarted.")
}

func requireInstalled(mgr daemon.Manager) {
	st, _ := mgr.Status()
	if st == nil || !st.Installed {
		fmt.Fprintln(os.Stderr, "Service is not installed. Run first:")
		fmt.Fprintln(os.Stderr, "  cc-connect daemon install --work-dir /path/to/config-dir")
		os.Exit(1)
	}
}

// ── status ──────────────────────────────────────────────────

func daemonStatus() {
	mgr := mustManager()
	st, err := mgr.Status()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("cc-connect daemon status")
	fmt.Println()

	if !st.Installed {
		fmt.Println("  Status:    Not installed")
		fmt.Printf("  Platform:  %s\n", st.Platform)
		fmt.Println()
		fmt.Println("  Run: cc-connect daemon install")
		return
	}

	statusStr := "Stopped"
	if st.Running {
		statusStr = "Running"
	}
	fmt.Printf("  Status:    %s\n", statusStr)
	fmt.Printf("  Platform:  %s\n", st.Platform)
	if st.PID > 0 {
		fmt.Printf("  PID:       %d\n", st.PID)
	}

	if meta, err := daemon.LoadMeta(); err == nil {
		fmt.Printf("  Log:       %s\n", meta.LogFile)
		fmt.Printf("  WorkDir:   %s\n", meta.WorkDir)
		if t, err := time.Parse(time.RFC3339, meta.InstalledAt); err == nil {
			fmt.Printf("  Installed: %s\n", t.Format("2006-01-02 15:04:05"))
		}
	}
}

// ── logs ────────────────────────────────────────────────────

func daemonLogs(args []string) {
	follow := false
	lines := 100
	logFile := ""

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-f", "--follow":
			follow = true
		case "-n":
			i++
			if i < len(args) {
				if n, err := strconv.Atoi(args[i]); err == nil && n > 0 {
					lines = n
				}
			}
		case "--log-file":
			i++
			if i < len(args) {
				logFile = args[i]
			}
		}
	}

	if logFile == "" {
		if meta, err := daemon.LoadMeta(); err == nil {
			logFile = meta.LogFile
		} else {
			logFile = daemon.DefaultLogFile()
		}
	}

	if _, err := os.Stat(logFile); err != nil {
		fmt.Fprintf(os.Stderr, "Log file not found: %s\n", logFile)
		os.Exit(1)
	}

	if !follow {
		printLastLines(logFile, lines)
		return
	}

	printLastLines(logFile, lines)
	followFile(logFile)
}

func printLastLines(path string, n int) {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading log: %v\n", err)
		return
	}

	allLines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	start := 0
	if len(allLines) > n {
		start = len(allLines) - n
	}
	for _, line := range allLines[start:] {
		fmt.Println(line)
	}
}

func followFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	defer f.Close()

	_, _ = f.Seek(0, io.SeekEnd)
	reader := bufio.NewReader(f)

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			fmt.Print(line)
		}
		if err == io.EOF {
			time.Sleep(300 * time.Millisecond)
			reader.Reset(f)
			continue
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return
		}
	}
}

// ── helpers ─────────────────────────────────────────────────

func mustManager() daemon.Manager {
	mgr, err := daemon.NewManager()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	return mgr
}

func printDaemonUsage() {
	fmt.Println(`Usage: cc-connect daemon <command> [flags]

Commands:
  install     Install and start as system service
  uninstall   Remove system service
  start       Start the service
  stop        Stop the service
  restart     Restart the service
  status      Show service status
  doctor      Compare terminal and daemon start environments (JSON)
  logs        View log output

Install flags:
  --config PATH         Path to config.toml (uses its parent as work dir)
  --log-file PATH       Log file path (default: ~/.cc-connect/logs/cc-connect.log)
  --log-max-size N      Max log file size in MB (default: 10)
  --work-dir DIR        Directory containing config.toml (default: current dir)
  --force               Overwrite existing installation
  --no-capture-secrets  Do not capture config.toml ${ENV} placeholders into
                        the service file. Also enabled by setting
                        CC_DAEMON_NO_CAPTURE_SECRETS=1 in the environment.

Restart flags:
  --force               Kill existing process before restarting

Logs flags:
  -f, --follow          Follow log output (like tail -f)
  -n N                  Number of lines to show (default: 100)
  --log-file PATH       Custom log file path

Supported platforms:
  Linux (root)     - systemd system service (/etc/systemd/system/)
  Linux (non-root) - systemd user service (~/.config/systemd/user/)
  macOS            - launchd LaunchAgent
  Windows          - Task Scheduler task (schtasks)`)
}
