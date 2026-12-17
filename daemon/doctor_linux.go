//go:build linux

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func readDaemonEnvironment(ctx context.Context, meta *Meta, required []string) (*environmentSnapshot, string) {
	args := []string{"show", systemdServiceName, "--no-page", "--property=MainPID,ActiveState"}
	if os.Getuid() != 0 {
		args = append([]string{"--user"}, args...)
	}

	query := func() ([]byte, error) {
		cmd := exec.CommandContext(ctx, "systemctl", args...)
		cmd.WaitDelay = 250 * time.Millisecond
		return cmd.Output()
	}
	return stableServiceEnvironment(query, func(pid int) (*environmentSnapshot, string) {
		return readProcessEnvironment(filepath.Join("/proc", strconv.Itoa(pid)), meta, required)
	})
}

// A stable process snapshot must also remain the service's main process. A
// service restart can replace MainPID while its old process is still alive.
func stableServiceEnvironment(query func() ([]byte, error), read func(int) (*environmentSnapshot, string)) (*environmentSnapshot, string) {
	out, err := query()
	if err != nil {
		return nil, "service_query_unavailable"
	}
	pid := doctorServicePID(string(out))
	if pid <= 0 {
		return nil, "service_not_running"
	}
	snapshot, reason := read(pid)
	if snapshot == nil {
		return nil, reason
	}
	after, err := query()
	if err != nil || doctorServicePID(string(after)) != pid {
		return nil, "service_identity_changed"
	}
	return snapshot, ""
}

func readProcessEnvironment(root string, meta *Meta, required []string) (*environmentSnapshot, string) {
	return readProcessEnvironmentWith(root, meta, required, os.ReadFile)
}

func readProcessEnvironmentWith(root string, meta *Meta, required []string, readFile func(string) ([]byte, error)) (*environmentSnapshot, string) {
	before, err := readFile(filepath.Join(root, "stat"))
	if err != nil {
		return nil, "process_identity_unavailable"
	}
	start := processStartTime(string(before))
	if start == "" {
		return nil, "process_identity_unavailable"
	}
	exe, e1 := os.Stat(filepath.Join(root, "exe"))
	expected, e2 := os.Stat(meta.BinaryPath)
	if e1 != nil || e2 != nil || !os.SameFile(exe, expected) {
		return nil, "process_identity_mismatch"
	}
	// Reject wrappers/subcommands and custom arguments rather than guessing
	// which config the process loaded. Installed systemd units invoke no args.
	cmd, err := readFile(filepath.Join(root, "cmdline"))
	if err != nil || len(cmd) == 0 || len(strings.Split(strings.TrimSuffix(string(cmd), "\x00"), "\x00")) != 1 {
		return nil, "process_arguments_unverified"
	}
	raw, err := readFile(filepath.Join(root, "environ"))
	if err != nil {
		return nil, "process_environment_unavailable"
	}
	env := map[string]string{}
	requested := map[string]bool{}
	for _, key := range required {
		if doctorEnvName.MatchString(key) {
			requested[key] = true
		}
	}
	for _, item := range strings.Split(string(raw), "\x00") {
		key, value, ok := strings.Cut(item, "=")
		// Capture only path fields and names explicitly requested later. Values
		// stay private and are never returned by the public report API.
		if ok && (key == "HOME" || key == "PATH" || requested[key]) {
			env[key] = value
		}
	}
	cwd, err := os.Readlink(filepath.Join(root, "cwd"))
	if err != nil {
		return nil, "process_configuration_unavailable"
	}
	configPath := filepath.Join(cwd, "config.toml")
	if _, err := os.Stat(configPath); err != nil {
		if env["HOME"] == "" {
			return nil, "process_configuration_unavailable"
		}
		configPath = filepath.Join(env["HOME"], ".cc-connect", "config.toml")
	}
	after, err := readFile(filepath.Join(root, "stat"))
	if err != nil || start != processStartTime(string(after)) {
		return nil, "process_identity_changed"
	}
	return &environmentSnapshot{env: env, configPath: configPath}, ""
}

// /proc/PID/stat's comm field may contain spaces and parentheses.
func processStartTime(stat string) string {
	end := strings.LastIndex(stat, ")")
	if end < 0 {
		return ""
	}
	fields := strings.Fields(stat[end+1:]) // starts at field 3 (state)
	if len(fields) <= 19 {
		return ""
	}
	return fields[19] // field 22: starttime
}

func doctorServicePID(output string) int {
	props := parseKeyValue(output)
	pid, err := strconv.Atoi(props["MainPID"])
	if err != nil || pid <= 0 || props["ActiveState"] != "active" {
		return 0
	}
	return pid
}
