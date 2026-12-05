//go:build !windows

package core

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
)

// applyAPISocketAccess hands the socket at path to opts.Group, when set, and
// gives it its mode. The group comes first: the socket is never open to a
// group other than the one asked for, not even for a moment.
func applyAPISocketAccess(path string, opts APISocketOptions) error {
	mode, err := apiSocketMode(opts)
	if err != nil {
		return err
	}
	if opts.Group != "" {
		group, err := user.LookupGroup(opts.Group)
		if err != nil {
			return fmt.Errorf("api socket group: %w", err)
		}
		gid, err := strconv.Atoi(group.Gid)
		if err != nil {
			return fmt.Errorf("api socket group %s: gid %q: %w", opts.Group, group.Gid, err)
		}
		if err := os.Lchown(path, -1, gid); err != nil {
			return fmt.Errorf("api socket group %s (is cc-connect a member?): %w", opts.Group, err)
		}
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod socket: %w", err)
	}
	return nil
}
