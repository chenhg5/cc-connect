//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package claudecode

import (
	"context"
	"syscall"

	"golang.org/x/sys/unix"
)

func observeClaudeUsageExit(ctx context.Context, pid int) error {
	syscall.ForkLock.RLock()
	fd, err := unix.Kqueue()
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()

	var change [1]unix.Kevent_t
	unix.SetKevent(&change[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	// Register with a zero timeout so this call can never block: the wait
	// below polls with a zero timeout too and checks ctx between polls, so a
	// cancellation always interrupts the exit observer.
	var noWait unix.Timespec
	for {
		_, err = unix.Kevent(fd, change[:], nil, &noWait)
		if err != unix.EINTR {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	// kqueue can reject a registration if the child already exited. Only
	// this goroutine may reap it, so there is no lookup on a recycled PID.
	if err == unix.ESRCH {
		return nil
	}
	if err != nil {
		return err
	}

	var event [1]unix.Kevent_t
	return pollClaudeUsageExit(ctx, func() (bool, error) {
		var timeout unix.Timespec
		n, err := unix.Kevent(fd, nil, event[:], &timeout)
		if err == unix.EINTR {
			return false, nil
		}
		return n > 0, err
	})
}
