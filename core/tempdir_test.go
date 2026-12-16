package core

import (
	"path/filepath"
	"testing"
)

// realTempDir returns t.TempDir() with symlinks resolved. Workspace paths are
// normalized with filepath.EvalSymlinks, so on macOS (where the temp dir lives
// under /var -> /private/var) tests comparing against an unresolved temp dir
// fail even though the code is correct.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}
