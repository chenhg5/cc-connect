//go:build windows

package core

import "os/exec"

// preparePromptContextCmd is a no-op on Windows, where prompt_context_command
// is disabled (it runs via sh -c).
func preparePromptContextCmd(_ *exec.Cmd) {}
