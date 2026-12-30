//go:build darwin || linux

package codex

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadWorkspaceDependenciesManifest_RejectsNonRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := readWorkspaceDependenciesManifest(path)
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "must be a regular file") {
			t.Fatalf("readWorkspaceDependenciesManifest() error = %v, want regular-file rejection", err)
		}
	case <-time.After(time.Second):
		t.Fatal("manifest validation blocked on a non-regular file")
	}
}
