//go:build !windows

package pi

import (
	"errors"
	"io"
	"syscall"
)

func isBrokenPipe(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.EPIPE)
}
