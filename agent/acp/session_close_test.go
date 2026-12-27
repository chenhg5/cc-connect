//go:build unix

package acp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Many ACP CLIs are installed as a launcher that spawns the real agent and
// shares its stdio with it (npm shims, wrapper scripts). Close used to kill
// only the launcher: the agent kept running, Close gave up after 8 seconds,
// and the next session/resume could fail because the old agent still held the
// conversation.
func TestClose_StopsAgentBehindLauncher(t *testing.T) {
	dir := t.TempDir()
	agent := filepath.Join(dir, "agent.sh")
	launcher := filepath.Join(dir, "launcher.sh")
	writeScript(t, agent, `#!/bin/sh
while read -r line; do
  case "$line" in
    *'"method":"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}' ;;
    *'"method":"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sess-1"}}' ;;
  esac
done
`)
	// Not `exec`: the agent must be a child of the launcher.
	writeScript(t, launcher, "#!/bin/sh\n/bin/sh '"+agent+"'\nexit $?\n")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := newACPSession(ctx, acpSessionConfig{command: launcher, workDir: dir})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	started := time.Now()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("Close took %v; the agent behind the launcher kept its stdout open", elapsed)
	}

	// Close closes the events channel only after the read loop has seen EOF,
	// i.e. after every process holding the agent's stdout has exited.
	for {
		select {
		case _, ok := <-s.Events():
			if !ok {
				return
			}
		default:
			t.Fatal("events channel still open after Close: the agent was left running")
		}
	}
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}
