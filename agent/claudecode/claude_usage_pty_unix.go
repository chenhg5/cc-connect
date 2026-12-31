//go:build unix

package claudecode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

type unixClaudeUsagePTY struct {
	*os.File
	raw syscall.RawConn
	cmd *exec.Cmd

	// reapMu orders a forced group kill from cleanup before the waiter's
	// reap, so the group signal never reaches a recycled process group ID.
	reapMu  sync.Mutex
	reaping bool
}

func startClaudeUsagePTY(cmd *exec.Cmd) (claudeUsagePTY, error) {
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: claudeUsageRows, Cols: claudeUsageCols})
	if err != nil {
		return nil, err
	}
	raw, err := ptmx.SyscallConn()
	if err == nil {
		var nonblockErr error
		err = raw.Control(func(fd uintptr) { nonblockErr = syscall.SetNonblock(int(fd), true) })
		if err == nil {
			err = nonblockErr
		}
	}
	if err != nil {
		stopClaudeUsageProcess(cmd)
		_ = ptmx.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("configure pseudo-terminal: %w", err)
	}
	return &unixClaudeUsagePTY{File: ptmx, raw: raw, cmd: cmd}, nil
}

func (p *unixClaudeUsagePTY) wait(ctx context.Context) error {
	return waitClaudeUsageProcess(ctx, p.cmd, stopClaudeUsageProcess, p.beginReap)
}

func (p *unixClaudeUsagePTY) beginReap() {
	p.reapMu.Lock()
	p.reaping = true
	p.reapMu.Unlock()
}

// kill force-stops the probe's process group when cleanup gives up waiting.
// Once the waiter has started reaping it has already signaled the group, and
// signaling again could hit a recycled process group ID.
func (p *unixClaudeUsagePTY) kill() {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if !p.reaping {
		stopClaudeUsageProcess(p.cmd)
	}
}

func waitClaudeUsageProcess(ctx context.Context, cmd *exec.Cmd, stop func(*exec.Cmd), beginReap func()) error {
	// StartWithSize makes the child the leader of a new session and process
	// group. Observe exit without reaping so its PID cannot be reused before
	// the group signal. This is the only waiter after successful PTY setup.
	err := observeClaudeUsageExit(ctx, cmd.Process.Pid)
	if errors.Is(err, syscall.ECHILD) {
		// No unreaped child is left to pin the process group ID.
		beginReap()
		return cmd.Wait()
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("claudecode: observe usage probe exit", "error", err)
		// Fall back to the PTY reader or deadline driving cancellation.
		<-ctx.Done()
	}
	stop(cmd)
	beginReap()
	return cmd.Wait()
}

func stopClaudeUsageProcess(cmd *exec.Cmd) {
	if err := forceKillCmd(cmd); err != nil {
		slog.Warn("claudecode: stop usage probe process group", "error", err)
		_ = cmd.Process.Kill()
	}
}

func pollClaudeUsageExit(ctx context.Context, exited func() (bool, error)) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		done, err := exited()
		if done || err != nil {
			return err
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *unixClaudeUsagePTY) read(ctx context.Context, dst []byte) (int, error) {
	n, err := p.transfer(ctx, dst, syscall.Read)
	if n == 0 && err == nil {
		err = io.EOF
	}
	return n, err
}

func (p *unixClaudeUsagePTY) write(ctx context.Context, src []byte) error {
	for len(src) > 0 {
		n, err := p.transfer(ctx, src, syscall.Write)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		src = src[n:]
	}
	return nil
}

func (p *unixClaudeUsagePTY) transfer(ctx context.Context, buf []byte, op func(int, []byte) (int, error)) (int, error) {
	// A PTY opened by os.NewFile on Darwin has no Go poller attached.
	// Use nonblocking syscalls and a cancellable retry on every Unix target,
	// rather than relying on the way creack/pty opened this descriptor.
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var n int
		var err error
		if controlErr := p.raw.Control(func(fd uintptr) { n, err = op(int(fd), buf) }); controlErr != nil {
			return 0, controlErr
		}
		// EAGAIN and EWOULDBLOCK are the same value on most, but not all, Unix
		// targets, so a tagged switch listing both would not compile everywhere.
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EWOULDBLOCK):
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return 0, ctx.Err()
			}
		default:
			return n, err
		}
	}
}
