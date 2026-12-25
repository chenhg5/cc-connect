//go:build unix

package codex

import "syscall"

// Avoid blocking or following a symlink if the path is replaced between Lstat and open.
const workspaceManifestOpenFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW
