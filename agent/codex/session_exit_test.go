package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const exitFixtureThread = "00000000-0000-4000-8000-000000000001"
const exitFixtureRollout = "{\"type\":\"session_meta\",\"payload\":{\"source\":\"exec\",\"originator\":\"codex_exec\"}}\n"

func TestCodexExecTurnExit(t *testing.T) {
	for _, tc := range []struct {
		mode        string
		eventType   core.EventType
		wantError   string
		wantPatched bool
	}{
		{mode: "failed-with-open-pipes", eventType: core.EventError, wantError: "fixture turn failed"},
		{mode: "exit-with-open-pipes", eventType: core.EventError, wantError: "fixture process failed"},
		{mode: "normal-eof", eventType: core.EventResult, wantPatched: true},
		{mode: "slow-eof", eventType: core.EventResult, wantPatched: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cs, workDir, rollout := newExitFixture(t, tc.mode, "0.172.0", true)
			sendExitFixture(t, cs, "first")
			got := waitForTurnExitEvent(t, cs, tc.eventType)
			if tc.wantError != "" && (got.Error == nil || !strings.Contains(got.Error.Error(), tc.wantError)) {
				t.Fatalf("first turn error = %v, want %q", got.Error, tc.wantError)
			}
			sendExitFixture(t, cs, "second")
			// Send waited for the first turn's cleanup, including any rewrite.
			assertExitRollout(t, rollout, tc.wantPatched)
			waitForTurnExitEvent(t, cs, core.EventResult)
			if !tc.wantPatched {
				waitForFileEquals(t, filepath.Join(workDir, "holder-1"), "alive")
				releaseExitFixture(t, workDir)
				waitForFileEquals(t, filepath.Join(workDir, "holder-1"), "done")
			}
		})
	}
}

func TestCodexExecWriterConflictKeepsRolloutAndThread(t *testing.T) {
	cs, workDir, rollout := newExitFixture(t, "writer-conflict", "0.172.0", true)
	sendExitFixture(t, cs, "second")
	got := waitForTurnExitEvent(t, cs, core.EventError)
	if got.Error == nil || !strings.Contains(got.Error.Error(), "already has an active writer") {
		t.Fatalf("writer conflict was lost: %#v", got)
	}
	waitForCodexTurnIdle(t, cs)
	if cs.CurrentSessionID() != exitFixtureThread {
		t.Fatalf("thread changed to %s", cs.CurrentSessionID())
	}
	assertExitRollout(t, rollout, false)
	select {
	case evt := <-cs.Events():
		t.Fatalf("unexpected extra event: %#v", evt)
	default:
	}
	releaseExitFixture(t, workDir)
	sendExitFixture(t, cs, "second")
	waitForTurnExitEvent(t, cs, core.EventResult)
	waitForCodexTurnIdle(t, cs)
	assertExitRollout(t, rollout, true)
}

func TestCodexExecLegacyWindowsWaitIsBounded(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires the Windows writer lock gate")
	}
	for _, tc := range []struct {
		name, version string
		prompt        string
		standard      bool
	}{
		{name: "old", version: "0.171.0", prompt: "both", standard: true},
		{name: "unknown-exited-launcher", version: "undetected", prompt: "stdout", standard: true},
		{name: "custom", version: "0.172.0", prompt: "both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, workDir, rollout := newExitFixture(t, "retained", tc.version, tc.standard)
			sendExitFixture(t, cs, tc.prompt)
			waitForTurnExitEvent(t, cs, core.EventResult)
			start := time.Now()
			err := cs.Send("second", "", nil, nil)
			if !errors.Is(err, core.ErrPreviousTurnFinishing) {
				t.Fatalf("follow-up bypassed the writer gate or lacked a retry hint: %v", err)
			}
			if elapsed := time.Since(start); elapsed < 7*time.Second || elapsed > 12*time.Second {
				t.Fatalf("legacy wait lasted %s", elapsed)
			}
			assertExitRollout(t, rollout, false)
			releaseExitFixture(t, workDir)
			waitForFileEquals(t, filepath.Join(workDir, "holder-"+tc.prompt), "done")
			waitForFileEquals(t, filepath.Join(workDir, "launcher-"+tc.prompt), "done")
			sendExitFixture(t, cs, "second")
			waitForTurnExitEvent(t, cs, core.EventResult)
		})
	}
}

func TestCodexExecTerminalBackpressureAndClose(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires early drain of a live Windows launcher")
	}
	cs, workDir, _ := newExitFixture(t, "backpressure", "0.172.0", true)
	// Keep the terminal result blocked on delivery until after the grace.
	cs.events = make(chan core.Event, 1)
	sendExitFixture(t, cs, "both")
	waitForFileEquals(t, filepath.Join(workDir, "terminal-written"), "yes")
	time.Sleep(codexTurnExitGrace + 250*time.Millisecond)

	followup := make(chan error, 1)
	go func() { followup <- cs.Send("second", "", nil, nil) }()
	select {
	case err := <-followup:
		t.Fatalf("follow-up started before terminal delivery: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	waitForTurnExitEvent(t, cs, core.EventResult)
	select {
	case err := <-followup:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow-up did not start after terminal delivery")
	}
	waitForTurnExitEvent(t, cs, core.EventResult)
	releaseExitFixture(t, workDir)
	waitForFileEquals(t, filepath.Join(workDir, "launcher-both"), "done")
	waitForFileEquals(t, filepath.Join(workDir, "holder-both"), "done")
}

func TestCodexExecExplicitCloseUnblocksWindowsFollowUp(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires the Windows writer lock gate")
	}
	cs, workDir, rollout := newExitFixture(t, "retained", "0.172.0", true)
	sendExitFixture(t, cs, "both")
	waitForTurnExitEvent(t, cs, core.EventResult)
	waitForFileEquals(t, filepath.Join(workDir, "holder-both"), "alive")
	followup := make(chan error, 1)
	go func() { followup <- cs.Send("second", "", nil, nil) }()
	select {
	case err := <-followup:
		t.Fatalf("follow-up did not wait for the active launcher: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	// The descendant still owns the pipes when cancellation runs.
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-followup:
		if err != context.Canceled {
			t.Fatalf("follow-up after Close = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close left the follow-up blocked")
	}
	waitForCodexTurnIdle(t, cs)
	select {
	case _, open := <-cs.Events():
		if open {
			t.Fatal("Close left a late event")
		}
	case <-time.After(time.Second):
		t.Fatal("Close left the event stream open")
	}
	releaseExitFixture(t, workDir)
	waitForFileEquals(t, filepath.Join(workDir, "holder-both"), "done")
	if _, err := os.Stat(filepath.Join(workDir, "launcher-both")); !os.IsNotExist(err) {
		t.Fatalf("explicit Close did not cancel the live launcher: %v", err)
	}
	assertExitRollout(t, rollout, false)
}

// Copying the test binary as codex.exe tests the real discovery and version
// probe in addition to the native pipe handling. A full path is the custom CLI.
func newExitFixture(t *testing.T, mode, version string, standard bool) (*codexSession, string, string) {
	t.Helper()
	exe := codexTestExecutable(t)
	dir := t.TempDir()
	name := "codex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, data, 0o700); err != nil {
		t.Fatal(err)
	}
	command := bin
	if standard {
		command = name
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	rolloutDir := filepath.Join(dir, "sessions", "2026", "01", "01")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(rolloutDir, "rollout-2026-01-01T00-00-00-"+exitFixtureThread+".jsonl")
	if err := os.WriteFile(rollout, []byte(exitFixtureRollout), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, err := newCodexSession(context.Background(), command, nil, dir, "", "", "", exitFixtureThread, "",
		[]string{"CODEX_HOME=" + dir, "CC_CODEX_TURN_TEST=" + mode, "CC_CODEX_TEST_VERSION=" + version, "GORACE=atexit_sleep_ms=0"}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		releaseExitFixture(t, dir)
		_ = cs.Close()
	})
	return cs, dir, rollout
}

func releaseExitFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertExitRollout(t *testing.T, path string, patched bool) {
	t.Helper()
	want := exitFixtureRollout
	if patched {
		want = strings.ReplaceAll(want, `"exec","originator":"codex_exec"`, `"cli","originator":"codex_cli_rs"`)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("rollout = %q (%v), want %q", data, err, want)
	}
}

func sendExitFixture(t *testing.T, cs *codexSession, prompt string) {
	t.Helper()
	if err := cs.Send(prompt, "", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func waitForCodexTurnIdle(t *testing.T, cs *codexSession) {
	t.Helper()
	cs.turnMu.Lock()
	done := cs.turnDone
	cs.turnMu.Unlock()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("turn cleanup did not finish")
	}
}

func waitForTurnExitEvent(t *testing.T, cs *codexSession, want core.EventType) core.Event {
	t.Helper()
	timeout := time.NewTimer(6 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case evt := <-cs.Events():
			if evt.Type == want {
				return evt
			}
			if evt.Type == core.EventResult || evt.Type == core.EventError {
				t.Fatalf("unexpected terminal event: %#v", evt)
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for %v", want)
		}
	}
}

// TestMain dispatches CLI invocations before testing parses Codex's flags.
// The fixture uses inherited handles and no shell or provider.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CC_CODEX_TURN_TEST"); mode != "" {
		os.Exit(runExitFixture(mode))
	}
	os.Exit(m.Run())
}

func runExitFixture(mode string) int {
	if slices.Contains(os.Args, "--version") {
		fmt.Println("codex-cli " + os.Getenv("CC_CODEX_TEST_VERSION"))
		return 0
	}
	if mode == "hold" {
		name := "holder-" + os.Getenv("CC_CODEX_HOLDER")
		if err := os.WriteFile(name, []byte("alive"), 0o600); err != nil {
			return 2
		}
		return waitForExitFixtureRelease(name)
	}

	prompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 2
	}
	if string(prompt) == "second" {
		if !slices.Contains(os.Args, "resume") || !slices.Contains(os.Args, exitFixtureThread) {
			fmt.Fprintln(os.Stderr, "second prompt must resume the same thread")
			return 2
		}
		if mode == "writer-conflict" {
			if _, err := os.Stat("release"); os.IsNotExist(err) {
				fmt.Fprintln(os.Stderr, "thread already has an active writer")
				return 1
			}
		}
		fmt.Println(`{"type":"turn.completed"}`)
		return 0
	}
	if mode == "normal-eof" || mode == "slow-eof" {
		fmt.Print(`{"type":"turn.completed"}`) // Drain a final line without a newline.
		if mode == "slow-eof" {
			time.Sleep(350 * time.Millisecond)
		}
		return 0
	}

	holderID := string(prompt)
	if holderID == "first" {
		holderID = "1"
	}
	holder := exec.Command(os.Args[0])
	holder.Env = append(os.Environ(), "CC_CODEX_TURN_TEST=hold", "CC_CODEX_HOLDER="+holderID)
	if holderID != "stderr" {
		holder.Stdout = os.Stdout
	}
	if holderID != "stdout" {
		holder.Stderr = os.Stderr
	}
	if err := holder.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	_ = holder.Process.Release()

	switch mode {
	case "backpressure":
		fmt.Printf("{\"type\":\"thread.started\",\"thread_id\":%q}\n", exitFixtureThread)
		fmt.Println(`{"type":"turn.completed"}`)
		_ = os.WriteFile("terminal-written", []byte("yes"), 0o600)
		return waitForExitFixtureRelease("launcher-" + holderID)
	case "retained":
		fmt.Println(`{"type":"turn.completed"}`)
		if strings.HasPrefix(holderID, "both") {
			return waitForExitFixtureRelease("launcher-" + holderID)
		}
		// No blocked Wait for the single-pipe cases, with markers for both paths.
		_ = os.WriteFile("launcher-"+holderID, []byte("done"), 0o600)
		return 0
	case "failed-with-open-pipes":
		fmt.Println(`{"type":"turn.failed","error":{"message":"fixture turn failed"}}`)
		fmt.Fprintln(os.Stderr, "late stderr should not become another event")
		return 1
	case "exit-with-open-pipes":
		fmt.Fprintln(os.Stderr, "fixture process failed")
		return 1
	default:
		return 2
	}
}

func waitForExitFixtureRelease(marker string) int {
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		_, err := os.Stat("release")
		if err == nil {
			if err := os.WriteFile(marker, []byte("done"), 0o600); err != nil {
				return 2
			}
			return 0
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 2
}

func TestHasExecWriterLock(t *testing.T) {
	for _, tc := range []struct {
		output string
		want   bool
	}{
		{"codex-cli 0.171.9", false},
		{"codex-cli 0.172.0\r\n", true},
		{"codex-cli 0.172.1", true},
		{"codex-cli 1.0.0", true},
		{"codex-cli 0.172.0-alpha.1", false},
		{"codex-cli 0.0172.0", false},
		{"codex-cli 0.172", false},
		{"wrapper 0.172.0", false},
		{"codex-cli 0.172.0 extra output", false},
		{"", false},
	} {
		if got := hasExecWriterLock(tc.output); got != tc.want {
			t.Errorf("hasExecWriterLock(%q) = %v, want %v", tc.output, got, tc.want)
		}
	}
}
