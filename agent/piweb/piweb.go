// Package piweb connects cc-connect directly to a pi-web session as an ACP
// agent over a Unix socket or TCP. pi-web
// (https://www.npmjs.com/package/@aiti-ai/pi-web,
// `npm install -g @aiti-ai/pi-web`) is the Web UI for the pi coding agent;
// this agent type is dedicated to it — any other ACP server should use
// type=acp with a connector instead. Unlike type=acp, no connector subprocess
// is spawned: the pi-web side runs an ACP server in-process and listens on a
// Unix socket; this package dials that socket and delegates the whole ACP
// session machinery (handshake, session/update translation, permission
// handling) to agent/acp.NewSession.
//
// socket also accepts "tcp://host:port" — the transport usable on Windows,
// where the pi-web ACP server serves a named pipe that Go's net.Dial("unix")
// cannot reach (and libuv cannot listen on AF_UNIX in the first place).
//
// On Unix, StartSession fails closed unless the socket is owned by the current
// user, has no group/other permission bits (0600), and its direct parent
// directory is not group/other writable (0700 recommended). This keeps
// another local user from replacing the socket and impersonating pi-web.
//
// pi-web has no authentication concept and does not advertise ACP modes or
// session/list, so there is no auth_method / mode plumbing here — the IM
// /mode picker stays hidden and /ls returns empty for this agent type.
package piweb

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/agent/acp"
	"github.com/chenhg5/cc-connect/core"
)

// dialTimeout bounds how long StartSession waits for the socket (Unix or
// TCP) to accept. The ACP server lives inside the pi-web process; when
// pi-web is down the connect fails fast, but a hung accept would otherwise
// block the engine's session start indefinitely.
const dialTimeout = 5 * time.Second

func init() {
	core.RegisterAgent("piweb", New)
}

type Agent struct {
	mu          sync.RWMutex
	workDir     string
	socket      string
	displayName string
}

// New builds a piweb agent from project options.
// Required: options["socket"] — pi-web ACP socket; either a Unix socket path
// (e.g. ~/.pi/web/data/aiti-channels/cache/acp/default.sock) or
// "tcp://127.0.0.1:<port>" (Windows, where the ACP server serves a named
// pipe; the TCP listener is configured on the pi-web side).
// Required: options["work_dir"] — the agent's working directory. Unlike other
// agent types this has no implicit "." default: the working directory is the
// agent's file scope, so it must be stated explicitly.
// Optional: options["display_name"].
func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		return nil, fmt.Errorf("piweb: agent option \"work_dir\" is required")
	}
	socket, _ := opts["socket"].(string)
	socket = strings.TrimSpace(socket)
	if socket == "" {
		return nil, fmt.Errorf("piweb: agent option \"socket\" is required (pi-web ACP socket: a Unix socket path e.g. ~/.pi/web/data/aiti-channels/cache/acp/default.sock, or tcp://127.0.0.1:<port> on Windows)")
	}
	rawSocket := socket
	socket, err := expandSocketPath(rawSocket)
	if err != nil {
		return nil, fmt.Errorf("piweb: expand socket path %q: %w", rawSocket, err)
	}
	displayName, _ := opts["display_name"].(string)
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = "pi-web"
	}
	return &Agent{
		workDir:     workDir,
		socket:      socket,
		displayName: displayName,
	}, nil
}

// expandSocketPath expands a leading ~ or ~/ in a Unix socket path. The config
// loader expands it too; doing it here as well covers callers that construct
// the agent directly and options copied across workspaces.
func expandSocketPath(socket string) (string, error) {
	if socket != "~" && !strings.HasPrefix(socket, "~/") {
		return socket, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if socket == "~" {
		return home, nil
	}
	return filepath.Join(home, socket[2:]), nil
}

func (a *Agent) Name() string { return "piweb" }

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	a.workDir = dir
	a.mu.Unlock()
}

func (a *Agent) GetWorkDir() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workDir
}

// WorkspaceAgentOptions snapshots the options needed to recreate this agent
// in another workspace; the engine overrides work_dir itself.
func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return map[string]any{
		"socket":       a.socket,
		"display_name": a.displayName,
	}
}

// parseSocket splits the configured socket into a net.Dial network type and
// an address. "tcp://host:port" selects TCP — the transport usable on
// Windows, where the pi-web ACP server serves a named pipe that Go cannot
// dial as a Unix socket. Anything else is a Unix socket path.
func parseSocket(socket string) (network, addr string) {
	if rest, ok := strings.CutPrefix(socket, "tcp://"); ok {
		return "tcp", rest
	}
	return "unix", socket
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	a.mu.RLock()
	socket := a.socket
	workDir := a.workDir
	a.mu.RUnlock()

	network, addr := parseSocket(socket)
	if network == "unix" {
		if err := validateUnixSocket(addr); err != nil {
			return nil, err
		}
	}
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, network, addr)
	if err != nil {
		if network == "tcp" {
			return nil, fmt.Errorf("piweb: dial pi-web ACP socket %s: %w (pi-web not running, or its ACP server TCP listener not up on this address)", socket, err)
		}
		return nil, fmt.Errorf("piweb: dial pi-web ACP socket %s: %w (pi-web not running, or its ACP server is not listening on this socket)", socket, err)
	}
	sess, err := acp.NewSession(ctx, conn, acp.SessionConfig{
		WorkDir:         workDir,
		ResumeSessionID: sessionID,
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return sess, nil
}

// ListSessions returns nil: the pi-web ACP server does not advertise
// sessionCapabilities.list, and cross-process /ls (if ever needed) belongs
// on pi-web's REST API rather than the ACP session surface.
func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}

func (a *Agent) Stop() error { return nil }

// -- AgentDoctorInfo --

func (a *Agent) CLIBinaryName() string { return "pi-web" }

func (a *Agent) CLIDisplayName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.displayName == "" {
		return "pi-web"
	}
	return a.displayName
}
