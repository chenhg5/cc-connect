package core

import (
	"path"
	"strings"
)

// SessionProcessInfo describes one OS process belonging to a session tree.
type SessionProcessInfo struct {
	PID         int    `json:"pid"`
	PPID        int    `json:"ppid"`
	PGID        int    `json:"pgid"`
	StartTime   string `json:"start_time"`
	Command     string `json:"command"`
	State       string `json:"state"`
	AnonBytes   uint64 `json:"anon_bytes"`
	KernelBytes uint64 `json:"kernel_bytes"`
	Role        string `json:"role"`
}

// formatDiagnosticCommand returns a fail-closed process name (binary basename
// or kernel comm) for diagnostic APIs, never exposing raw CLI flags, flag
// values, env assignments, or script bodies.
func formatDiagnosticCommand(comm string, argv []string) string {
	cmd := ""
	if len(argv) > 0 {
		tok := strings.TrimSpace(argv[0])
		if tok != "" && !strings.ContainsAny(tok, " \t\r\n\x00=") {
			base := path.Base(strings.ReplaceAll(tok, "\\", "/"))
			if base != "" && base != "." && base != "/" {
				cmd = base
			}
		}
	}
	if cmd == "" {
		cmd = strings.TrimSpace(comm)
	}
	if cmd == "" {
		cmd = "process"
	}
	if len(cmd) > 240 {
		cmd = cmd[:237] + "..."
	}
	return cmd
}

func classifyProcessRoleFromArgv(pid, harnessPid int, comm string, argv []string) string {
	if pid == harnessPid && harnessPid > 0 {
		return "harness"
	}
	if strings.Contains(strings.ToLower(comm), "mcp") {
		return "mcp"
	}
	prevWasFlag := false
	for i, raw := range argv {
		tok := strings.TrimSpace(raw)
		if tok == "" || strings.ContainsAny(tok, "\r\n\x00") {
			prevWasFlag = false
			continue
		}
		if i > 0 && strings.HasPrefix(tok, "-") {
			// Skip "--flag=value" in-place; wait out the following value only for "--flag value".
			prevWasFlag = !strings.ContainsRune(tok, '=')
			continue
		}
		if prevWasFlag {
			prevWasFlag = false
			continue
		}
		if strings.ContainsAny(tok, " \t=:") {
			continue
		}
		norm := strings.ReplaceAll(tok, "\\", "/")
		base := strings.ToLower(path.Base(norm))
		if strings.Contains(base, "mcp") {
			return "mcp"
		}
		if strings.Contains(norm, "/") && strings.Contains(strings.ToLower(path.Base(path.Dir(norm))), "mcp") {
			return "mcp"
		}
	}
	return "child"
}
