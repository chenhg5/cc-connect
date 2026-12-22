// Package rovo runs Atlassian's Rovo CLI through the shared ACP adapter.
package rovo

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/chenhg5/cc-connect/agent/acp"
	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("rovo", New)
}

// Agent keeps Rovo's identity when the engine creates per-workspace agents.
type Agent struct {
	*acp.Agent
	cmd []string
}

func (a *Agent) Name() string { return "rovo" }

// The ACP snapshot only retains the executable. Keep the entire command,
// including any wrapper arguments, when starting another workspace.
func (a *Agent) WorkspaceAgentOptions() map[string]any {
	opts := a.Agent.WorkspaceAgentOptions()
	opts["cmd"] = slices.Clone(a.cmd)
	if _, ok := opts["args"]; !ok {
		opts["args"] = []string{}
	}
	return opts
}

// New defaults to rovo acp and leaves authentication to the local CLI.
func New(opts map[string]any) (core.Agent, error) {
	bin, prefix := core.ParseCmdOpts(opts, "rovo")
	cmd := append([]string{bin}, prefix...)
	cfg := make(map[string]any, len(opts)+3)
	maps.Copy(cfg, opts)
	cfg["cmd"] = cmd
	if _, ok := cfg["args"]; !ok && !slices.Contains(prefix, "acp") {
		cfg["args"] = []string{"acp"}
	}
	if name, _ := cfg["display_name"].(string); strings.TrimSpace(name) == "" {
		cfg["display_name"] = "Rovo"
	}

	agent, err := acp.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("rovo: %w", err)
	}
	base, ok := agent.(*acp.Agent)
	if !ok {
		return nil, fmt.Errorf("rovo: unexpected ACP agent type %T", agent)
	}
	return &Agent{Agent: base, cmd: cmd}, nil
}
