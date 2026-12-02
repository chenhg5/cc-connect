package codex

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	workspaceDependenciesToolName         = "load_workspace_dependencies"
	workspaceDependenciesToolDescription  = "Locate the configured bundled workspace dependency runtime paths for this local Codex thread, including Node.js, Python, and useful libraries for working with spreadsheets, slide decks, Word documents, and PDFs. This is read-only and takes no arguments."
	workspaceDependenciesManifestMaxBytes = 64 * 1024
	workspaceDependenciesBundleFormat     = 2
)

type workspaceDependenciesConfig struct {
	Enabled     bool
	RuntimeRoot string
}

type workspaceDependenciesManifest struct {
	BundleVersion       string `json:"bundleVersion"`
	ArtifactToolVersion string `json:"artifactToolVersion"`
	BundleFormatVersion int    `json:"bundleFormatVersion"`
	TargetPlatform      string `json:"targetPlatform"`
	TargetArch          string `json:"targetArch"`
}

func workspaceDependenciesDynamicTools() []map[string]any {
	return []map[string]any{{
		"type":        "function",
		"name":        workspaceDependenciesToolName,
		"description": workspaceDependenciesToolDescription,
		"inputSchema": map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	}}
}

func isWorkspaceDependenciesTool(namespace *string, tool string) bool {
	if tool != workspaceDependenciesToolName {
		return false
	}
	if namespace == nil || *namespace == "" {
		return true
	}
	// Desktop-created threads persist this tool in the codex_app namespace.
	return *namespace == "codex_app"
}

func loadWorkspaceDependencies(configuredRoot string) (string, error) {
	root, err := workspaceDependenciesRuntimeRoot(configuredRoot)
	if err != nil {
		return "", err
	}

	manifestPath := filepath.Join(root, "runtime.json")
	manifest, err := readWorkspaceDependenciesManifest(manifestPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", manifestPath, err)
	}

	deps := filepath.Join(root, "dependencies")
	nodePaths := []string{filepath.Join(deps, "node", "bin", "node")}
	pythonPaths := []string{filepath.Join(deps, "python", "bin", "python3"), filepath.Join(deps, "python", "bin", "python")}
	if runtime.GOOS == "windows" {
		nodePaths = []string{filepath.Join(deps, "node", "node.exe")}
		pythonPaths = []string{filepath.Join(deps, "python", "python.exe")}
	}
	node, err := firstWorkspaceExecutable(nodePaths...)
	if err != nil {
		return "", fmt.Errorf("locate bundled Node.js: %w", err)
	}
	nodeModules := filepath.Join(deps, "node", "node_modules")
	if err := requireWorkspaceDirectory(nodeModules); err != nil {
		return "", fmt.Errorf("locate bundled Node.js packages: %w", err)
	}
	if err := requireWorkspaceDirectory(filepath.Join(nodeModules, "@oai", "artifact-tool")); err != nil {
		return "", fmt.Errorf("locate @oai/artifact-tool: %w", err)
	}
	python, err := firstWorkspaceExecutable(pythonPaths...)
	if err != nil {
		return "", fmt.Errorf("locate bundled Python: %w", err)
	}
	pythonPackages := filepath.Join(deps, "python")
	overrideBin := filepath.Join(deps, "bin", "override")
	if err := requireWorkspaceDirectory(overrideBin); err != nil {
		return "", fmt.Errorf("locate override binaries: %w", err)
	}
	fallbackBin := filepath.Join(deps, "bin", "fallback")
	if err := requireWorkspaceDirectory(fallbackBin); err != nil {
		return "", fmt.Errorf("locate fallback binaries: %w", err)
	}
	gitPaths := []string{filepath.Join(fallbackBin, "git")}
	pnpmPaths := []string{filepath.Join(fallbackBin, "pnpm")}
	if runtime.GOOS == "windows" {
		gitPaths = []string{filepath.Join(fallbackBin, "git.exe")}
		pnpmPaths = []string{filepath.Join(fallbackBin, "pnpm.cmd"), filepath.Join(fallbackBin, "pnpm.exe")}
	}
	git, err := firstWorkspaceExecutable(gitPaths...)
	if err != nil {
		return "", fmt.Errorf("locate bundled Git: %w", err)
	}
	pnpm, err := firstWorkspaceExecutable(pnpmPaths...)
	if err != nil {
		return "", fmt.Errorf("locate bundled pnpm: %w", err)
	}

	artifactVersion := strings.TrimSpace(manifest.ArtifactToolVersion)
	if artifactVersion == "" {
		artifactVersion = "unknown"
	}
	return fmt.Sprintf(`Workspace dependencies are available for this cc-connect Codex thread.

### Workspace Dependencies
Use these bundled paths for sheets, slides, documents, PDFs, images, or browser automation:
- Bundle version: %s
- @oai/artifact-tool version: %s
- Runtime validation: manifest and required paths verified
- Git executable: %s
- Node.js executable: %s
- Node.js packages: %s
- pnpm executable: %s
- Python executable: %s
- Python packages: %s
- Override binaries: %s
- Fallback binaries: %s`,
		quotePath(manifest.BundleVersion),
		quotePath(artifactVersion),
		quotePath(git),
		quotePath(node),
		quotePath(nodeModules),
		quotePath(pnpm),
		quotePath(python),
		quotePath(pythonPackages),
		quotePath(overrideBin),
		quotePath(fallbackBin),
	), nil
}

func workspaceDependenciesRuntimeRoot(configuredRoot string) (string, error) {
	if root := strings.TrimSpace(configuredRoot); root != "" {
		return filepath.Abs(root)
	}
	if root := strings.TrimSpace(os.Getenv("CODEX_PRIMARY_RUNTIME")); root != "" {
		return filepath.Abs(root)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".cache", "codex-runtimes", "codex-primary-runtime"), nil
}

func readWorkspaceDependenciesManifest(path string) (workspaceDependenciesManifest, error) {
	var manifest workspaceDependenciesManifest
	info, err := os.Lstat(path)
	if err != nil {
		return manifest, err
	}
	if !info.Mode().IsRegular() {
		return manifest, fmt.Errorf("manifest must be a regular file")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|workspaceManifestOpenFlags, 0)
	if err != nil {
		return manifest, err
	}
	defer func() { _ = file.Close() }()

	// Verify the opened file too, in case the path changed after Lstat.
	openedInfo, err := file.Stat()
	if err != nil {
		return manifest, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return manifest, fmt.Errorf("manifest changed while being opened")
	}
	if openedInfo.Size() > workspaceDependenciesManifestMaxBytes {
		return manifest, fmt.Errorf("manifest exceeds %d bytes", workspaceDependenciesManifestMaxBytes)
	}
	content, err := io.ReadAll(io.LimitReader(file, workspaceDependenciesManifestMaxBytes+1))
	if err != nil {
		return manifest, err
	}
	if len(content) > workspaceDependenciesManifestMaxBytes {
		return manifest, fmt.Errorf("manifest exceeds %d bytes", workspaceDependenciesManifestMaxBytes)
	}
	if err := json.Unmarshal(content, &manifest); err != nil {
		return manifest, fmt.Errorf("decode manifest: %w", err)
	}
	if strings.TrimSpace(manifest.BundleVersion) == "" {
		return manifest, fmt.Errorf("manifest has no bundleVersion")
	}
	if manifest.BundleFormatVersion != workspaceDependenciesBundleFormat {
		return manifest, fmt.Errorf("unsupported bundleFormatVersion %d (expected %d)", manifest.BundleFormatVersion, workspaceDependenciesBundleFormat)
	}
	if !workspaceDependenciesTargetMatches(manifest.TargetPlatform, manifest.TargetArch) {
		return manifest, fmt.Errorf("manifest target %q/%q does not match %s/%s", manifest.TargetPlatform, manifest.TargetArch, runtime.GOOS, runtime.GOARCH)
	}
	return manifest, nil
}

func workspaceDependenciesTargetMatches(platform, arch string) bool {
	if platform != runtime.GOOS && !(runtime.GOOS == "windows" && platform == "win32") {
		return false
	}
	// The runtime build can use Node.js architecture names in its manifest.
	return arch == runtime.GOARCH ||
		(runtime.GOARCH == "amd64" && arch == "x64") ||
		(runtime.GOARCH == "386" && arch == "ia32")
}

func firstWorkspaceExecutable(paths ...string) (string, error) {
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if _, err := exec.LookPath(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no executable regular file at %s", strings.Join(paths, ", "))
}

func requireWorkspaceDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}

func quotePath(value string) string {
	return "`" + value + "`"
}
