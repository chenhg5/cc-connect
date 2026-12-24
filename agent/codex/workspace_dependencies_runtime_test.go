package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadWorkspaceDependencies_RuntimeLayout(t *testing.T) {
	root := writeTestWorkspaceDependenciesRuntime(t)
	content, err := loadWorkspaceDependencies(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range testWorkspaceExecutablePaths() {
		if !strings.Contains(content, filepath.Join(root, filepath.FromSlash(path))) {
			t.Errorf("response missing executable path %q", path)
		}
	}
}

func TestLoadWorkspaceDependencies_RejectsIncorrectPathTypes(t *testing.T) {
	paths := testWorkspaceExecutablePaths()
	tests := []struct {
		name      string
		path      string
		wantError string
		isDir     bool
	}{
		{"node directory", paths[0], "locate bundled Node.js", true},
		{"python directory", paths[1], "locate bundled Python", true},
		{"Git directory", paths[2], "locate bundled Git", true},
		{"pnpm directory", paths[3], "locate bundled pnpm", true},
		{"modules file", "dependencies/node/node_modules", "locate bundled Node.js packages", false},
		{"artifact tool file", "dependencies/node/node_modules/@oai/artifact-tool", "locate @oai/artifact-tool", false},
		{"override file", "dependencies/bin/override", "locate override binaries", false},
		{"fallback file", "dependencies/bin/fallback", "locate fallback binaries", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := writeTestWorkspaceDependenciesRuntime(t)
			path := filepath.Join(root, filepath.FromSlash(test.path))
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if test.isDir {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte("test"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := loadWorkspaceDependencies(root); err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("loadWorkspaceDependencies() error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestLoadWorkspaceDependencies_RejectsNonExecutableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not use POSIX executable permission bits")
	}
	root := writeTestWorkspaceDependenciesRuntime(t)
	path := filepath.Join(root, filepath.FromSlash(testWorkspaceExecutablePaths()[0]))
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWorkspaceDependencies(root); err == nil || !strings.Contains(err.Error(), "no executable regular file") {
		t.Fatalf("loadWorkspaceDependencies() error = %v, want non-executable file rejection", err)
	}
}

func TestReadWorkspaceDependenciesManifest_RejectsInvalidMetadata(t *testing.T) {
	tests := []struct {
		name   string
		change func(*workspaceDependenciesManifest)
		want   string
	}{
		{"empty bundle version", func(m *workspaceDependenciesManifest) { m.BundleVersion = "" }, "no bundleVersion"},
		{"unknown format version", func(m *workspaceDependenciesManifest) { m.BundleFormatVersion++ }, "unsupported bundleFormatVersion"},
		{"wrong platform", func(m *workspaceDependenciesManifest) { m.TargetPlatform = "unknown-platform" }, "does not match"},
		{"wrong architecture", func(m *workspaceDependenciesManifest) { m.TargetArch = "unknown-arch" }, "does not match"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runtime.json")
			manifest := testWorkspaceDependenciesManifest()
			test.change(&manifest)
			writeTestWorkspaceManifest(t, path, manifest)
			if _, err := readWorkspaceDependenciesManifest(path); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("readWorkspaceDependenciesManifest() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestReadWorkspaceDependenciesManifest_RejectsOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.WriteFile(path, make([]byte, workspaceDependenciesManifestMaxBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readWorkspaceDependenciesManifest(path); err == nil || !strings.Contains(err.Error(), "manifest exceeds") {
		t.Fatalf("readWorkspaceDependenciesManifest() error = %v, want size limit rejection", err)
	}
}

func TestLoadWorkspaceDependencies_RealRuntime(t *testing.T) {
	root := os.Getenv("CC_CONNECT_CODEX_RUNTIME_SMOKE")
	if root == "" {
		t.Skip("set CC_CONNECT_CODEX_RUNTIME_SMOKE to an installed Codex workspace dependency bundle")
	}
	content, err := loadWorkspaceDependencies(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"Bundle version:", "Node.js executable:", "Python executable:", "@oai/artifact-tool version:"} {
		if !strings.Contains(content, label) {
			t.Errorf("response missing %q", label)
		}
	}
}

func writeTestWorkspaceDependenciesRuntime(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range append(testWorkspaceExecutablePaths(), "dependencies/node/node_modules/@oai/artifact-tool/package.json", "dependencies/bin/override/.keep") {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("test"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestWorkspaceManifest(t, filepath.Join(root, "runtime.json"), testWorkspaceDependenciesManifest())
	return root
}

func testWorkspaceExecutablePaths() []string {
	if runtime.GOOS == "windows" {
		return []string{
			"dependencies/node/node.exe",
			"dependencies/python/python.exe",
			"dependencies/bin/fallback/git.exe",
			"dependencies/bin/fallback/pnpm.cmd",
		}
	}
	return []string{
		"dependencies/node/bin/node",
		"dependencies/python/bin/python3",
		"dependencies/bin/fallback/git",
		"dependencies/bin/fallback/pnpm",
	}
}

func testWorkspaceDependenciesManifest() workspaceDependenciesManifest {
	manifest := workspaceDependenciesManifest{
		BundleVersion:       "test-bundle",
		ArtifactToolVersion: "test-artifact",
		BundleFormatVersion: workspaceDependenciesBundleFormat,
		TargetPlatform:      runtime.GOOS,
		TargetArch:          runtime.GOARCH,
	}
	if runtime.GOOS == "windows" {
		manifest.TargetPlatform = "win32"
	}
	if runtime.GOARCH == "amd64" {
		manifest.TargetArch = "x64"
	}
	return manifest
}

func writeTestWorkspaceManifest(t *testing.T, path string, manifest workspaceDependenciesManifest) {
	t.Helper()
	content, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}
