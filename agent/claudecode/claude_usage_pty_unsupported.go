//go:build !unix && !windows

package claudecode

import (
	"errors"
	"os/exec"
)

func startClaudeUsagePTY(_ *exec.Cmd) (claudeUsagePTY, error) {
	return nil, errors.New("pseudo-terminals are not supported on this platform")
}
