//go:build blackbox

package helper

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bbplatform "github.com/chenhg5/cc-connect/tests/blackbox/platform"
)

func occupiedPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().(*net.TCPAddr).Port
}

// Hold a selected port until after the child has tried to bind, rather than
// depending on scheduler timing or exhausting the machine's ephemeral range.
func TestBinaryStartupPortCollisionRecovery(t *testing.T) {
	requireAgentBinary(t, "codex")
	for _, target := range []string{"bridge", "gateway"} {
		t.Run(target, func(t *testing.T) {
			busy := occupiedPort(t)
			allocations := 0
			ports := func(t *testing.T) (int, int) {
				bridge, gateway := freePortPair(t)
				allocations++
				if allocations == 1 {
					if target == "bridge" {
						bridge = busy
					} else {
						gateway = busy
					}
				}
				return bridge, gateway
			}
			env := newBinaryEnvWithPorts(t, "codex", map[string]any{"work_dir": t.TempDir()}, bbplatform.ProfileText, nil, ports)
			if env.run.attempts != 2 || allocations != 2 {
				t.Fatalf("attempts=%d allocations=%d want exactly two", env.run.attempts, allocations)
			}
			env.SendNoWait("/help")
			reply := env.Platform.WaitForReply(0, 5*time.Second)
			if reply == nil || !strings.Contains(reply.Content, "/new") {
				t.Fatalf("fresh authenticated bridge did not deliver /help: %s", env.Platform.AllText())
			}
			env.Restart()
			if env.run.attempts != 3 {
				t.Fatalf("normal restart attempts=%d want three total", env.run.attempts)
			}
			before := env.Platform.MessageCount()
			env.SendNoWait("/version")
			reply = env.Platform.WaitForReply(before, 5*time.Second)
			if reply == nil || !strings.Contains(reply.Content, "cc-connect") {
				t.Fatalf("restart lost command routing: %s", env.Platform.AllText())
			}
		})
	}
}

// Startup errors use Fatal, so run the expected failure in a subprocess. Its
// cleanup must finish and it must not silently turn unrelated failures into
// successful retries.
func TestBinaryStartupFailureIsBounded(t *testing.T) {
	if scenario := os.Getenv("I109_STARTUP_CHILD"); scenario != "" {
		busy := occupiedPort(t)
		allocations := 0
		t.Cleanup(func() { fmt.Printf("I109_ALLOCATIONS=%d\n", allocations) })
		ports := func(t *testing.T) (int, int) {
			bridge, gateway := freePortPair(t)
			allocations++
			if scenario == "collision" {
				bridge = busy
			}
			return bridge, gateway
		}
		agent := "codex"
		if scenario == "config" {
			agent = "i109-unknown-agent"
		}
		newBinaryEnvWithPorts(t, agent, map[string]any{"work_dir": t.TempDir()}, bbplatform.ProfileText, nil, ports)
		t.Fatal("expected startup to fail")
	}
	requireAgentBinary(t, "codex")
	bin := binaryPath(t)
	for _, tc := range []struct {
		scenario string
		attempts int
	}{{"collision", binaryPortAttempts}, {"config", 1}} {
		t.Run(tc.scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), binaryStartTimeout+20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBinaryStartupFailureIsBounded$")
			cmd.Env = append(os.Environ(), "I109_STARTUP_CHILD="+tc.scenario, "CC_BLACKBOX_BINARY="+bin)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatal("expected failed child")
			}
			text := string(out)
			if !strings.Contains(text, fmt.Sprintf("I109_ALLOCATIONS=%d", tc.attempts)) || !strings.Contains(text, fmt.Sprintf("startup attempt %d:", tc.attempts)) {
				t.Fatalf("unexpected startup attempts: %v\n%s", err, text)
			}
			if tc.scenario == "config" && strings.Contains(text, "retrying before any turn") {
				t.Fatalf("retried non-collision startup: %s", text)
			}
		})
	}
}

func TestBinaryProcessLogTailIgnoresEarlierAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	old := "bridge: failed to start server: bind: address already in use\n"
	if err := os.WriteFile(path, []byte(old+"new attempt token-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	proc := &binaryProcess{logPath: path, logStart: int64(len(old))}
	tail := proc.LogTail(60, "token-value")
	if startupPortCollision(tail) || strings.Contains(tail, "token-value") || !strings.Contains(tail, "REDACTED") {
		t.Fatalf("incorrect current/redacted tail: %q", tail)
	}
}
