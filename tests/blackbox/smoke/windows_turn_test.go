//go:build blackbox && windows

package smoke

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/tests/blackbox/helper"
	bbplatform "github.com/chenhg5/cc-connect/tests/blackbox/platform"
)

func TestWindowsCodexHeldPipe(t *testing.T) {
	env := helper.NewEnvWithOptions(t, "codex", helper.Options{
		Backend: helper.BackendBinary, Profile: bbplatform.ProfileText, FakeModel: true,
		AgentOptions: map[string]any{"backend": "exec", "mode": "yolo", "cmd": "codex.cmd"},
	})

	// Seed the conversation so the held-pipe turn appends to an existing
	// rollout and the final recall proves both earlier turns were preserved.
	const seed = "persisted-context-before-held-pipe"
	before := env.Platform.MessageCount()
	env.Platform.InjectMessage(helper.DefaultUser, helper.DefaultChat, "FAKE:reply "+seed)
	env.WaitForMessageContaining(before, seed, 25*time.Second)

	const command = "Start-Process -FilePath powershell -ArgumentList '-NoProfile','-Command','Start-Sleep 40; Set-Content -Path holder-done.txt -Value done' -WindowStyle Hidden -RedirectStandardOutput holder-out.log -RedirectStandardError holder-err.log; Write-Output HELD_PIPE_READY"
	before = env.Platform.MessageCount()
	start := time.Now()
	env.Platform.InjectMessage(helper.DefaultUser, helper.DefaultChat, "FAKE:tool Bash "+command)
	first := env.WaitForMessageContaining(before, "TOOL_DONE:", 25*time.Second)
	if !strings.Contains(first.Content, "HELD_PIPE_READY") {
		t.Fatal("tool response did not contain the launch marker")
	}
	if _, err := os.Stat(filepath.Join(env.WorkDir, "holder-out.log")); err != nil {
		t.Fatalf("tool did not create the redirect file: %v", err)
	}
	t.Logf("held-pipe turn replied after %.2fs", time.Since(start).Seconds())

	before = env.Platform.MessageCount()
	followUpStart := time.Now()
	env.Platform.InjectMessage(helper.DefaultUser, helper.DefaultChat, "FAKE:recall")
	second := env.WaitForMessageContaining(before, "HISTORY:", 55*time.Second)
	if !strings.Contains(second.Content, seed) || !strings.Contains(second.Content, "HELD_PIPE_READY") {
		t.Fatal("follow-up lost the prior rollout or tool result")
	}
	elapsed := time.Since(followUpStart)
	t.Logf("same-thread follow-up replied after %.2fs", elapsed.Seconds())
	marker := filepath.Join(env.WorkDir, "holder-done.txt")
	if _, err := os.Stat(marker); elapsed > 12*time.Second || !os.IsNotExist(err) {
		t.Fatalf("follow-up did not reply promptly while the holder was alive: %v, holder marker status: %v", elapsed, err)
	}

	deadline := start.Add(55 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			t.Logf("background process completed after %.2fs", time.Since(start).Seconds())
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("background process did not write its completion marker")
}
