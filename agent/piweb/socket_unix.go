//go:build unix

package piweb

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// validateUnixSocket fails closed unless path is a Unix socket owned by the
// current user, with no group/other permission bits (0600), whose direct
// parent directory is not group/other writable (0700 recommended). A
// permissive socket or directory would let another local user replace the
// socket and impersonate pi-web, receiving prompts and injecting replies.
func validateUnixSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("piweb: stat ACP socket %s: %w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("piweb: refusing ACP socket %s: not a Unix socket (mode %s)", path, info.Mode())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("piweb: refusing ACP socket %s: cannot read owner", path)
	}
	if uid := os.Geteuid(); int(st.Uid) != uid {
		return fmt.Errorf("piweb: refusing ACP socket %s: owner uid %d is not the current user %d", path, st.Uid, uid)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("piweb: refusing ACP socket %s with mode %04o: expected 0600 (no group/other permission bits; run chmod 600 %s)", path, perm, path)
	}
	parent := filepath.Dir(path)
	dirInfo, err := os.Lstat(parent)
	if err != nil {
		return fmt.Errorf("piweb: stat ACP socket directory %s: %w", parent, err)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("piweb: refusing ACP socket %s: parent %s is not a directory", path, parent)
	}
	if perm := dirInfo.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("piweb: refusing ACP socket %s: parent directory %s is writable by group/others (mode %04o); move the socket into a 0700 directory (chmod 700 %s)", path, parent, perm, parent)
	}
	return nil
}
