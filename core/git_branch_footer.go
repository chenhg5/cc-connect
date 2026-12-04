package core

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// replyFooterGitBranch resolves the current git branch for the reply footer
// WITHOUT spawning a subprocess (no timeout/process-tree hazard). It reads
// .git/HEAD directly, following the linked-worktree indirection where .git is
// a file containing "gitdir: <path>". Returns a parenthesized, truncated label
// such as "(main)" or "(@abc1234)", or "" when the directory is not a git repo
// or the HEAD cannot be read.
//
// readFile is injected so tests can simulate the filesystem without touching
// disk; production passes os.ReadFile.
func replyFooterGitBranch(workDir string, readFile func(string) ([]byte, error)) string {
	if workDir == "" {
		return ""
	}
	headPath := filepath.Join(workDir, ".git", "HEAD")
	head, err := readFile(headPath)
	if err != nil {
		// Linked worktree: .git is a file "gitdir: <path>"; HEAD lives there.
		gitFile, err := readFile(filepath.Join(workDir, ".git"))
		if err != nil {
			return ""
		}
		line := strings.TrimSpace(string(gitFile))
		if !strings.HasPrefix(line, "gitdir: ") {
			return ""
		}
		gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir: "))
		if gitDir == "" {
			return ""
		}
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(workDir, gitDir)
		}
		head, err = readFile(filepath.Join(gitDir, "HEAD"))
		if err != nil {
			return ""
		}
	}
	return formatGitHeadLabel(string(head))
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
