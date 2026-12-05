//go:build unix && !(linux || darwin || dragonfly || freebsd || netbsd || openbsd)

package claudecode

import "context"

func observeClaudeUsageExit(ctx context.Context, _ int) error {
	// PTY closure and the probe deadline still drive cancellation on Unix
	// platforms without an exit observer that leaves the leader unreaped.
	<-ctx.Done()
	return ctx.Err()
}
