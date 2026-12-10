//go:build windows

package codex

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The fake codex.cmd starts PowerShell, which starts a further PowerShell
// process. The timeout must kill the whole tree before a resume is launched.
func TestIssue2470_WindowsStuckCodexKillsProcessTreeBeforeResume(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	childScript := filepath.Join(workDir, "child.ps1")
	childSurvived := filepath.Join(workDir, "child-survived.txt")
	if err := os.WriteFile(childScript, []byte("Start-Sleep -Seconds 3\n[IO.File]::WriteAllText($env:CODEX_CHILD_SURVIVED, 'survived')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	startsFile := filepath.Join(workDir, "starts.txt")
	childPIDFile := filepath.Join(workDir, "child.pid")
	powershellScript := `
$prompt = [Console]::In.ReadToEnd()
[IO.File]::AppendAllText($env:CODEX_STARTS_FILE, "$prompt` + "`n" + `")
if ($prompt -eq 'first') {
  $child = Start-Process -FilePath 'powershell.exe' -ArgumentList @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $env:CODEX_CHILD_SCRIPT) -NoNewWindow -PassThru
  [IO.File]::WriteAllText($env:CODEX_CHILD_PID_FILE, [string]$child.Id)
}
[Console]::Out.WriteLine('{"type":"turn.completed"}')
if ($prompt -eq 'first') { Start-Sleep -Seconds 30 }
`
	writeFakeCodexScript(t, binDir, "", powershellScript)
	t.Setenv("CODEX_STARTS_FILE", startsFile)
	t.Setenv("CODEX_CHILD_SCRIPT", childScript)
	t.Setenv("CODEX_CHILD_PID_FILE", childPIDFile)
	t.Setenv("CODEX_CHILD_SURVIVED", childSurvived)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	oldGrace, oldWait := codexTurnEOFGrace, codexTurnProcessWaitTimeout
	codexTurnEOFGrace = 100 * time.Millisecond
	codexTurnProcessWaitTimeout = 150 * time.Millisecond
	defer func() { codexTurnEOFGrace, codexTurnProcessWaitTimeout = oldGrace, oldWait }()

	cs, err := newCodexSession(context.Background(), "codex", nil, workDir, "", "", "", "thread-windows-tree", "", nil, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	if err := cs.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitForDoneResult(t, cs.Events())
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pidBytes, err := os.ReadFile(childPIDFile)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(pidBytes)))
			if err == nil {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("fake Codex child PID was not recorded")
	}
	followup := make(chan error, 1)
	go func() { followup <- cs.Send("second", "", nil, nil) }()
	select {
	case err := <-followup:
		if err != nil {
			t.Fatalf("second Send: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Send remained blocked after process tree kill")
	}
	if err := exec.Command("powershell.exe", "-NoProfile", "-Command", "if (Get-Process -Id "+strconv.Itoa(pid)+" -ErrorAction SilentlyContinue) { exit 1 }").Run(); err != nil {
		t.Fatalf("old Codex descendant still alive when next turn started: %v", err)
	}
	waitForFileLines(t, startsFile, 2)
	waitForDoneResult(t, cs.Events())
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(childSurvived); err == nil {
		t.Fatal("old descendant survived process tree kill")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
