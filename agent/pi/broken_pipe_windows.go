//go:build windows

package pi

import (
	"errors"
	"io"
	"syscall"
)

// ERROR_NO_DATA is Win32 error 232 (the pipe is being closed). syscall does
// not export this constant, but WriteFile can return it for a closed pipe.
const errorNoData syscall.Errno = 232

func isBrokenPipe(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ERROR_BROKEN_PIPE) ||
		errors.Is(err, errorNoData)
}
