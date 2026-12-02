package codex

import (
	"os/exec"
	"strconv"
	"strings"
)

// Only stable codex-cli releases at or above the verified floor can guard
// resuming a thread before the previous launcher exits.
func hasExecWriterLock(output string) bool {
	fields := strings.Fields(output)
	if len(fields) != 2 || fields[0] != "codex-cli" {
		return false
	}
	parts := strings.Split(fields[1], ".")
	if len(parts) != 3 {
		return false
	}
	var version [3]uint64
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil || strconv.FormatUint(number, 10) != part {
			return false
		}
		version[i] = number
	}
	return version[0] > 0 || version[1] >= 172
}

func waitForTurnProcess(cmd *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done
}
