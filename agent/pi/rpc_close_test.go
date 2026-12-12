package pi

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// recordingWriteCloser captures Close calls so tests can assert that
// Close() tears down pi's RPC stdin.
type recordingWriteCloser struct {
	closed chan struct{}
}

func (w *recordingWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (w *recordingWriteCloser) Close() error {
	select {
	case <-w.closed:
	default:
		close(w.closed)
	}
	return nil
}

// TestPiRPCClose_ClosesStdinBeforeKill asserts the RPC teardown order:
// pi's stdin must be closed before killRPC so pi's RPC loop observes EOF
// and runs its graceful shutdown (process.stdin "end" -> shutdown() ->
// process.exit()). Relying on killRPC alone is unreliable on Windows,
// where TerminateProcess may fail or leave grandchildren holding the
// inherited stdout write handle — readLoopRPC then blocks on stdout and
// Close() is stuck until the engine's 130s close ceiling, making every
// session teardown (e.g. /new) take ~2 minutes and leaking zombie pi
// processes.
//
// s.rpcCmd is left nil so killRPC is a no-op: the stdin close under test
// is the only teardown action that can run.
func TestPiRPCClose_ClosesStdinBeforeKill(t *testing.T) {
	s := newTestSession(true)
	rec := &recordingWriteCloser{closed: make(chan struct{})}
	s.rpcStdin = rec

	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case <-rec.closed:
	default:
		t.Fatal("Close() did not close pi's RPC stdin")
	}
	if s.rpcStdin != nil {
		t.Fatal("Close() left s.rpcStdin set; a concurrent writeRPCCommand could write to a half-closed pipe")
	}
}

// TestPiRPCClose_CompletesPromptly guards prompt completion of the full
// teardown with a live fake RPC child: Close() must never hang on the
// kill/wait path.
func TestPiRPCClose_CompletesPromptly(t *testing.T) {
	s := newFakeRPCSession(t, "close-eof", "", t.TempDir())

	done := make(chan error, 1)
	go func() { done <- s.Close() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Close() did not complete within 15s — teardown is stuck on the kill/wait path")
	}
}

// newDetachedRPCSession is like newFakeRPCSession, but the fake child is
// bound to an independent context so that cancelling the session context
// does NOT kill it — the child can only die by being force-killed or by
// exiting on its own after observing stdin EOF. That is what makes the
// graceful-shutdown test below actually test the graceful path: the
// context kill cannot accidentally do the work that stdin EOF is supposed
// to do.
//
// The child mimics pi's graceful shutdown: on stdin EOF it does ~150ms of
// shutdown work, writes a marker file, and only then exits. A hard kill
// during that window means no marker — that is how the test tells
// "exited via the graceful path" apart from "was killed".
func newDetachedRPCSession(t *testing.T, markerPath string) *piSession {
	t.Helper()
	// No platform skip: exec.Command("sh", ...) resolves sh.exe under Git
	// Bash on Windows too, same as newFakeRPCSession's default child.
	script := `echo '{"type":"session","id":"detached-eof"}'` + "\n" +
		`while IFS= read -r _; do :; done` + "\n" +
		`sleep 0.15; echo eof > "$CC_RPC_EOF_MARKER"` + "\n"

	t.Setenv("CC_RPC_EOF_MARKER", markerPath)

	// Independent lifecycle: this context is never cancelled during the
	// test, so exec.CommandContext cannot kill the child for us.
	detached, detach := context.WithCancel(context.Background())
	t.Cleanup(detach)

	s := &piSession{
		cmd:           "sh",
		workDir:       t.TempDir(),
		events:        make(chan core.Event, 64),
		rpcReady:      make(chan struct{}),
		rpcExited:     make(chan struct{}),
		rpc:           true,
		extPending:    make(map[string]string),
		extPendingRev: make(map[string]string),
		extMethod:     make(map[string]string),
	}
	s.alive.Store(true)
	s.ctx, s.cancel = context.WithCancel(context.Background())

	execCmd := exec.CommandContext(detached, "sh", "-c", script)
	execCmd.Dir = s.workDir
	execCmd.WaitDelay = rpcWaitDelay
	prepareCmdForKill(execCmd)

	stdinPipe, err := execCmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	s.rpcStdin = stdinPipe
	s.rpcCmd = execCmd

	stdout, err := execCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	execCmd.Stderr = &s.stderrBuf

	if err := execCmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	s.wg.Add(1)
	go s.readLoopRPC(stdout)

	select {
	case <-s.rpcReady:
	case <-time.After(5 * time.Second):
		t.Fatal("detached fake RPC did not become ready within 5s")
	}

	return s
}

// newWedgedRPCSession creates a piSession whose fake child never exits on
// its own and never observes stdin: it prints the session line and sleeps
// until it is killed. Only the force-kill fallback can tear it down.
func newWedgedRPCSession(t *testing.T) *piSession {
	t.Helper()
	script := `echo '{"type":"session","id":"wedged"}'; sleep 30` + "\n"

	s := &piSession{
		cmd:           "sh",
		workDir:       t.TempDir(),
		events:        make(chan core.Event, 64),
		rpcReady:      make(chan struct{}),
		rpcExited:     make(chan struct{}),
		rpc:           true,
		extPending:    make(map[string]string),
		extPendingRev: make(map[string]string),
		extMethod:     make(map[string]string),
	}
	s.alive.Store(true)
	s.ctx, s.cancel = context.WithCancel(context.Background())

	execCmd := exec.CommandContext(s.ctx, "sh", "-c", script)
	execCmd.Dir = s.workDir
	execCmd.WaitDelay = rpcWaitDelay
	prepareCmdForKill(execCmd)

	stdinPipe, err := execCmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	s.rpcStdin = stdinPipe
	s.rpcCmd = execCmd

	stdout, err := execCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	execCmd.Stderr = &s.stderrBuf

	if err := execCmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	s.wg.Add(1)
	go s.readLoopRPC(stdout)

	select {
	case <-s.rpcReady:
	case <-time.After(5 * time.Second):
		t.Fatal("wedged fake RPC did not become ready within 5s")
	}

	return s
}

// closeWithin15s runs s.Close() on a goroutine and fails the test if it
// does not complete promptly — the engine's close ceiling is 130s, so a
// slow Close() is exactly the /new-hang symptom this fix exists for.
func closeWithin15s(t *testing.T, s *piSession) time.Duration {
	t.Helper()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- s.Close() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Close() did not complete within 15s — teardown is stuck on the kill/wait path")
	}
	return time.Since(start)
}

// TestPiRPCClose_GracefulShutdownRunsBeforeForceKill is the regression test
// for the teardown ordering: Close() must close stdin and give pi a grace
// window to exit on its own BEFORE cancelling the session context and
// force-killing. The fake child ignores the context kill (detached
// context), exits only after observing stdin EOF, and — like real pi —
// does meaningful shutdown work (~150ms) and leaves a marker behind before
// exiting. The marker can only exist if the graceful path ran: any ordering
// that kills the child before/with the stdin close (e.g. cancel() first,
// stdin close after, killRPC immediately) reaps the child mid-shutdown and
// no marker is ever written, failing this test.
func TestPiRPCClose_GracefulShutdownRunsBeforeForceKill(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "eof-marker")
	s := newDetachedRPCSession(t, marker)

	closeWithin15s(t, s)

	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("graceful shutdown marker missing after Close(): %v — the child was force-killed before its shutdown ran", err)
	}
	if got := strings.TrimSpace(string(data)); got != "eof" {
		t.Fatalf("marker content = %q, want %q", got, "eof")
	}
	if s.rpcStdin != nil {
		t.Fatal("Close() left s.rpcStdin set; a concurrent writeRPCCommand could write to a half-closed pipe")
	}
}

// TestPiRPCClose_WaitsGraceWindowBeforeForceKill pins the other half of the
// contract: a wedged child (one that ignores stdin EOF entirely) must
// survive at least rpcGracePeriod — so a fast-but-slow-to-die pi is never
// killed mid-shutdown — and must still be reaped promptly afterwards.
func TestPiRPCClose_WaitsGraceWindowBeforeForceKill(t *testing.T) {
	s := newWedgedRPCSession(t)

	elapsed := closeWithin15s(t, s)

	if elapsed < rpcGracePeriod {
		t.Fatalf("Close() force-killed the wedged child after %v; want at least the %v grace window", elapsed, rpcGracePeriod)
	}
	if elapsed > rpcGracePeriod+10*time.Second {
		t.Fatalf("Close() took %v for a wedged child; grace window + kill should be much faster", elapsed)
	}
}

// TestPiRPCClose_WritesAfterCloseReturnErrorsNotPanic is the regression test
// for the teardown race the reviewer flagged: Close() nils s.rpcStdin, so any
// write path that dereferences the field directly would panic — and since
// agent/pi has no recover(), a panic there kills the whole daemon (the user
// sees the bot die instead of a failed permission answer).
//
// Both write paths must degrade to an ordinary error instead: a stale
// sendRPC() from a message that arrives while /new tears the session down, and
// a late RespondPermission() for a request the user answers after teardown.
// Before the fix this test fails with "invalid memory address or nil pointer
// dereference" rather than an error.
func TestPiRPCClose_WritesAfterCloseReturnErrorsNotPanic(t *testing.T) {
	s := newTestSession(true)
	s.rpcStdin = &recordingWriteCloser{closed: make(chan struct{})}
	// Register a pending extension_ui request so RespondPermission takes the
	// write path rather than bailing out on "unknown request".
	s.extPendingMu.Lock()
	s.extPending = map[string]string{"req-1": "ext-1"}
	s.extPendingRev = map[string]string{"req-1": "ext-1"}
	s.extMethod = map[string]string{"req-1": "confirm"}
	s.extPendingMu.Unlock()

	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if err := s.writeRPCCommand(map[string]any{"type": "prompt"}); !errors.Is(err, errRPCStdinClosed) {
		t.Fatalf("writeRPCCommand() after Close() = %v, want %v", err, errRPCStdinClosed)
	}
	if err := s.RespondPermission("req-1", core.PermissionResult{Behavior: "allow"}); !errors.Is(err, errRPCStdinClosed) {
		t.Fatalf("RespondPermission() after Close() = %v, want %v", err, errRPCStdinClosed)
	}
	if err := s.sendRPC("prompt after close", nil, nil); err == nil {
		t.Fatal("sendRPC() after Close() returned nil; want a rejection")
	} else {
		// The correlated-send layer rejects a closed session before it touches
		// the pipe, and it must do so in the form the steering dispatcher can
		// recognise as "nothing was written" — otherwise a stale send would be
		// treated as a possible duplicate and quarantined instead of queued.
		var notAccepted *core.SteerNotAcceptedError
		if !errors.As(err, &notAccepted) && !errors.Is(err, errRPCStdinClosed) {
			t.Fatalf("sendRPC() after Close() = %v, want SteerNotAcceptedError or %v", err, errRPCStdinClosed)
		}
	}
}

// TestPiRPCClose_WritesWithoutStdinReturnError covers the same guard for a
// session whose RPC child was never started (or already reaped): the field is
// nil from the beginning and every write must return the closed error.
func TestPiRPCClose_WritesWithoutStdinReturnError(t *testing.T) {
	s := newTestSession(true)
	if err := s.writeRPCCommand(map[string]any{"type": "get_state"}); !errors.Is(err, errRPCStdinClosed) {
		t.Fatalf("writeRPCCommand() on a nil stdin = %v, want %v", err, errRPCStdinClosed)
	}
}
