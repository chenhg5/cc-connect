//go:build windows

package core

import (
	"fmt"
	"os"
)

// applyAPISocketAccess keeps the socket private. Windows has no socket
// groups to hand it to.
func applyAPISocketAccess(path string, opts APISocketOptions) error {
	if opts.Group != "" {
		return fmt.Errorf("api socket group is not supported on Windows")
	}
	if _, err := apiSocketMode(opts); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod socket: %w", err)
	}
	return nil
}
