//go:build !windows

package codex

import (
	"context"
	"os/exec"
)

func supportsEarlyResume(context.Context, string, []string, string, string, []string) bool {
	return false
}

func startTurnWait(cmd *exec.Cmd, _ bool) (<-chan error, chan<- struct{}) {
	return waitForTurnProcess(cmd), nil
}
