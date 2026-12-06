//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package claudecode

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClaudeUsageProcessSignalsBeforeReapingOnNormalExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	ptmx, err := startClaudeUsagePTY(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ptmx.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var signals int
	err = waitClaudeUsageProcess(ctx, cmd, func(cmd *exec.Cmd) {
		signals++
		if cmd.ProcessState != nil {
			t.Error("process group signaled after the leader was reaped")
			return
		}
		stopClaudeUsageProcess(cmd)
	}, func() {})
	if err != nil || ctx.Err() != nil {
		t.Fatalf("expected a normal exit before cancellation, got wait=%v context=%v", err, ctx.Err())
	}
	if signals != 1 || cmd.ProcessState == nil || !cmd.ProcessState.Success() {
		t.Fatalf("expected one group signal followed by a successful reap, got signals=%d state=%v", signals, cmd.ProcessState)
	}
}

func TestRunClaudeUsageProbeStopsDescendantWithInheritedPTY(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("CC_CONNECT_PROBE_TEST_PID_FILE", pidFile)
	setClaudeUsageProbeScript(t, `trap '' HUP
sleep 10 &
printf '%s' "$!" > "$CC_CONNECT_PROBE_TEST_PID_FILE"
exit 7
`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, probeErr := (&Agent{}).GetUsage(ctx)
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil || pid <= 1 {
		t.Fatalf("unexpected descendant PID %q", raw)
	}
	stopped := false
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		// The orphan's adopter owns its wait(), so a zombie counts as stopped.
		output, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
		state := strings.TrimSpace(string(output))
		var exitErr *exec.ExitError
		if (errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && state == "") || (err == nil && strings.HasPrefix(state, "Z")) {
			stopped = true
			break
		}
		if err != nil {
			t.Fatalf("read descendant status: %v", err)
		}
	}
	if !stopped {
		t.Fatalf("descendant %d still running after probe returned (%v)", pid, probeErr)
	}
	if probeErr == nil || !strings.Contains(probeErr.Error(), "exit status 7") {
		t.Fatalf("expected probe exit status, got %v", probeErr)
	}
}

// Start the deadline only after exec has supplied the child PID.
func TestClaudeUsageProcessDeadlineReapsChild(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exec sleep 30")
	ptmx, err := startClaudeUsagePTY(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ptmx.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	err = ptmx.wait(ctx)
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("expected deadline to stop the child, got context=%v wait=%v", ctx.Err(), err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || cmd.ProcessState == nil || cmd.ProcessState.Success() {
		t.Fatalf("expected the terminated child to be reaped, got wait=%v state=%v", err, cmd.ProcessState)
	}
	if err := cmd.Process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("probe process was not reaped: %v", err)
	}
}
