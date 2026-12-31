//go:build windows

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
	"sync/atomic"
	"syscall"

	"github.com/charmbracelet/x/conpty"
	"golang.org/x/sys/windows"
)

// windowsClaudeUsagePTY runs the /usage probe on a pseudo console (ConPTY).
// github.com/creack/pty cannot start processes on Windows.
type windowsClaudeUsagePTY struct {
	cpty   *conpty.ConPty
	cmd    *exec.Cmd
	closed atomic.Bool

	// handle is the process handle from process creation. While it is open
	// Windows cannot reuse the process ID, so taskkill cannot reach an
	// unrelated process. stopMu orders a kill before the handle is released.
	stopMu   sync.Mutex
	handle   windows.Handle
	stopped  bool
	released bool
}

// startClaudeUsagePTY starts cmd on a new pseudo console.
//
// exec never starts the process, so cmd.Wait cannot be used; wait waits on the
// process instead. cmd.Process is set so the process tree can be killed.
// Stderr is merged into the console output, and cmd.Stdin, cmd.Stdout and
// cmd.Stderr are ignored.
func startClaudeUsagePTY(cmd *exec.Cmd) (claudeUsagePTY, error) {
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cpty, err := conpty.New(claudeUsageCols, claudeUsageRows, 0)
	if err != nil {
		return nil, fmt.Errorf("create pseudo console: %w", err)
	}

	pid, rawHandle, err := cpty.Spawn(cmd.Path, cmd.Args, &syscall.ProcAttr{
		Dir: cmd.Dir,
		Env: cmd.Env,
		Sys: cmd.SysProcAttr,
	})
	if err != nil {
		_ = cpty.Close()
		return nil, fmt.Errorf("spawn on pseudo console: %w", err)
	}
	handle := windows.Handle(rawHandle)
	proc, err := os.FindProcess(pid)
	if err != nil {
		_ = windows.TerminateProcess(handle, 1)
		_ = windows.CloseHandle(handle)
		_ = cpty.Close()
		return nil, fmt.Errorf("find spawned process %d: %w", pid, err)
	}
	cmd.Process = proc
	return &windowsClaudeUsagePTY{cpty: cpty, cmd: cmd, handle: handle}, nil
}

// wait returns when the process has exited. It kills the process tree if ctx
// is canceled first. It is the only waiter.
func (p *windowsClaudeUsagePTY) wait(ctx context.Context) error {
	stopOnCancel := context.AfterFunc(ctx, p.kill)
	state, err := p.cmd.Process.Wait()
	stopOnCancel()
	p.cmd.ProcessState = state

	p.stopMu.Lock()
	p.released = true
	if closeErr := windows.CloseHandle(p.handle); closeErr != nil {
		slog.Warn("claudecode: close usage probe process handle", "error", closeErr)
	}
	p.stopMu.Unlock()

	if err != nil {
		return err
	}
	// os.Process.Wait does not report a non-zero exit code as an error;
	// return the same error type cmd.Wait would.
	if state != nil && !state.Success() {
		return &exec.ExitError{ProcessState: state}
	}
	return nil
}

// kill force-stops the probe's process tree. It does nothing after a kill
// that worked, or once wait has seen the process exit: a tree whose root is
// gone cannot be found by its process ID any more.
func (p *windowsClaudeUsagePTY) kill() {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	if p.stopped || p.released {
		return
	}
	if err := forceKillCmd(p.cmd); err != nil {
		slog.Warn("claudecode: kill usage probe process tree", "error", err)
		return
	}
	p.stopped = true
}

// read maps ConPTY pipe errors to the errors os.File reports, so the probe
// sees io.EOF or os.ErrClosed when the console goes away. A read that is
// already blocked is not interrupted by ctx; Close ends it.
func (p *windowsClaudeUsagePTY) read(ctx context.Context, dst []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p.closed.Load() {
		return 0, os.ErrClosed
	}
	n, err := p.cpty.Read(dst)
	if err != nil {
		if p.closed.Load() {
			return n, os.ErrClosed
		}
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) {
			return n, io.EOF
		}
	}
	return n, err
}

func (p *windowsClaudeUsagePTY) write(ctx context.Context, src []byte) error {
	for len(src) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.closed.Load() {
			return os.ErrClosed
		}
		n, err := p.cpty.Write(src)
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

// Close kills the process tree, like hanging up a Unix PTY, and closes the
// pseudo console, which ends a blocked read: ConPTY keeps the output pipe
// open after the process exits. Killing first matters when claude is an npm
// .cmd shim: the shim (cmd.exe) can exit while node.exe is still shutting
// down in the probe's working directory, and Windows cannot remove a
// directory that a running process uses as its working directory.
func (p *windowsClaudeUsagePTY) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.kill()
	if err := p.cpty.Close(); err != nil {
		return fmt.Errorf("close pseudo console: %w", err)
	}
	return nil
}
