package pi

import (
	"testing"
	"time"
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
