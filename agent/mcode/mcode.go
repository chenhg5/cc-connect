// Package mcode integrates MiniMax Code CLI (mcode) as a first-class cc-connect agent.
//
// MiniMax Code speaks the Agent Client Protocol (ACP) over stdio via its
// `mcode acp` subcommand, so transport, session lifecycle, model/reasoning
// switching, and tool-call plumbing are shared with agent/acp.
package mcode

import (
	"maps"
	"strings"

	"github.com/chenhg5/cc-connect/agent/acp"
	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("mcode", New)
}

// Agent embeds *acp.Agent so it inherits StartSession, ListSessions,
// ModeSwitcher, ModelSwitcher, ReasoningEffortSwitcher, and AgentDoctorInfo,
// overriding only Name() so sessions and diagnostics identify as "mcode".
type Agent struct {
	*acp.Agent
}

// Name returns the stable agent type identifier used in config and logs.
func (a *Agent) Name() string { return "mcode" }

// New builds a MiniMax Code agent from project options.
//
// Defaults:
//   - "cmd": "mcode" (when none of cmd, cli_path, or command is configured)
//   - "args": ["acp"]
//   - "display_name": "MiniMax Code"
//
// All other ACP options (work_dir, mode, reasoning_effort, auth_method, env)
// pass through to agent/acp unchanged.
func New(opts map[string]any) (core.Agent, error) {
	a, err := acp.New(applyDefaults(opts))
	if err != nil {
		return nil, err
	}
	base, ok := a.(*acp.Agent)
	if !ok {
		return a, nil
	}
	return &Agent{Agent: base}, nil
}

func applyDefaults(opts map[string]any) map[string]any {
	out := make(map[string]any, len(opts)+3)
	maps.Copy(out, opts)

	if cmd, _ := core.ParseCmdOpts(out, ""); cmd == "" {
		out["cmd"] = "mcode"
	}
	if _, ok := out["args"]; !ok {
		out["args"] = []string{"acp"}
	}
	if existing, _ := out["display_name"].(string); strings.TrimSpace(existing) == "" {
		out["display_name"] = "MiniMax Code"
	}
	return out
}
