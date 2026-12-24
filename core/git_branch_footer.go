package core

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// replyFooterGitBranch resolves the current git branch for the reply footer
// WITHOUT spawning a subprocess (no timeout/process-tree hazard). It starts at
// workDir and walks up parent directories until it finds a .git directory or a
// linked-worktree .git file ("gitdir: <path>"), then reads HEAD directly.
// Returns a parenthesized, truncated label such as "(main)" or "(@abc1234)",
// or "" when no repository is found or the HEAD cannot be read.
//
// readFile is injected so tests can simulate the filesystem without touching
// disk; production passes os.ReadFile.
func replyFooterGitBranch(workDir string, readFile func(string) ([]byte, error)) string {
	if workDir == "" {
		return ""
	}
	for dir := workDir; ; {
		if head, err := readFile(filepath.Join(dir, ".git", "HEAD")); err == nil {
			return formatGitHeadLabel(string(head))
		}
		// Linked worktree: .git is a file "gitdir: <path>"; HEAD lives there.
		if gitFile, err := readFile(filepath.Join(dir, ".git")); err == nil {
			line := strings.TrimSpace(string(gitFile))
			if strings.HasPrefix(line, "gitdir: ") {
				gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir: "))
				if gitDir != "" {
					if !filepath.IsAbs(gitDir) {
						gitDir = filepath.Join(dir, gitDir)
					}
					if head, err := readFile(filepath.Join(gitDir, "HEAD")); err == nil {
						return formatGitHeadLabel(string(head))
					}
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// formatGitHeadLabel turns a raw HEAD content into the footer label.
func formatGitHeadLabel(head string) string {
	content := strings.TrimSpace(head)
	if content == "" {
		return ""
	}
	if strings.HasPrefix(content, "ref: ") {
		ref := strings.TrimSpace(strings.TrimPrefix(content, "ref: "))
		const prefix = "refs/heads/"
		if !strings.HasPrefix(ref, prefix) {
			return "" // e.g. refs/tags/... — not a branch
		}
		branch := strings.TrimPrefix(ref, prefix)
		if branch == "" {
			return ""
		}
		if utf8.RuneCountInString(branch) > 30 {
			runes := []rune(branch)
			branch = string(runes[:30]) + "…"
		}
		return "(" + branch + ")"
	}
	// Detached HEAD: raw commit hash. Show a short hash, never "HEAD".
	if len(content) >= 7 && isHex(content) {
		return "(@" + content[:7] + ")"
	}
	return ""
}

func isHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// gitBranchReadFile is the production seam: direct file read, no subprocess.
var gitBranchReadFile = os.ReadFile
