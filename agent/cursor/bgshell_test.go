//go:build unix

package cursor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	echoInit      = `echo '{"type":"system","subtype":"init","session_id":"chat-bg"}'`
	echoAssistant = `echo '{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}'`
	echoToolStart = `echo '{"type":"tool_call","subtype":"started","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"sleep 300"}}}}'`
	echoToolDone  = `echo '{"type":"tool_call","subtype":"completed","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"sleep 300"}}}}'`
	echoResult    = `echo '{"type":"result","result":"done","session_id":"chat-bg"}'`
)

// fakeCursorAgent writes a shell script standing in for the Cursor Agent CLI
// and returns its path. The script ignores its arguments and runs lines.
func fakeCursorAgent(t *testing.T, lines ...string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "agent")
	body := "#!/bin/sh\n" + strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// startBgShellTurn runs one turn against script with the silent-finish
// threshold shortened to silentAfter.
func startBgShellTurn(t *testing.T, script string, silentAfter time.Duration) *cursorSession {
	t.Helper()
	return startBgShellTurnInMode(t, script, "", silentAfter)
}

// startBgShellTurnInMode is startBgShellTurn with an explicit permission mode.
func startBgShellTurnInMode(t *testing.T, script, mode string, silentAfter time.Duration) *cursorSession {
	t.Helper()
	oldAfter, oldGrace := cursorSilentFinishAfter, cursorKillGrace
	cursorSilentFinishAfter, cursorKillGrace = silentAfter, 500*time.Millisecond
	t.Cleanup(func() { cursorSilentFinishAfter, cursorKillGrace = oldAfter, oldGrace })

	cs, err := newCursorSession(context.Background(), script, nil, t.TempDir(), "", mode, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	if err := cs.Send("hi", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	return cs
}

// collectEvents gathers every event emitted within d.
func collectEvents(cs *cursorSession, d time.Duration) []core.Event {
	var events []core.Event
	deadline := time.After(d)
	for {
		select {
		case evt := <-cs.Events():
			events = append(events, evt)
		case <-deadline:
			return events
		}
	}
}

func countType(events []core.Event, typ core.EventType) int {
	n := 0
	for _, evt := range events {
		if evt.Type == typ {
			n++
		}
	}
	return n
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func waitProcessGone(t *testing.T, name string, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("%s (pid %d) is still alive", name, pid)
}

func TestSilentFinish_AnswersAndKillsGroupWhenBackgroundShellKeepsAgentAlive(t *testing.T) {
	pidDir := t.TempDir()
	agentPid, shellPid := filepath.Join(pidDir, "agent.pid"), filepath.Join(pidDir, "shell.pid")
	script := fakeCursorAgent(t,
		"echo $$ > '"+agentPid+"'",
		"sleep 300 &",
		"echo $! > '"+shellPid+"'",
		echoInit,
		echoAssistant,
		"wait",
	)
	cs := startBgShellTurn(t, script, time.Second)

	var result *core.Event
	deadline := time.After(10 * time.Second)
	for result == nil {
		select {
		case evt := <-cs.Events():
			if evt.Type == core.EventError {
				t.Fatalf("unexpected error event: %v", evt.Error)
			}
			if evt.Type == core.EventResult {
				result = &evt
			}
		case <-deadline:
			_ = syscall.Kill(readPid(t, shellPid), syscall.SIGKILL)
			t.Fatal("turn never finished while the background shell was still running")
		}
	}
	if result.Content != "done" || !result.Done || result.SessionID != "chat-bg" {
		t.Fatalf("want a terminal result carrying the assistant text, got %+v", *result)
	}

	waitProcessGone(t, "fake agent", readPid(t, agentPid))
	waitProcessGone(t, "background shell", readPid(t, shellPid))

	// Being killed must not surface as an error or a second result.
	if extra := collectEvents(cs, time.Second); len(extra) != 0 {
		t.Fatalf("want nothing after the synthesized result, got %+v", extra)
	}
}

func TestSilentFinish_IgnoresRealResultArrivingAfterSynthesizedOne(t *testing.T) {
	script := fakeCursorAgent(t,
		"trap '"+strings.ReplaceAll(echoResult, "'", `'\''`)+"; exit 0' TERM",
		"sleep 300 &",
		echoInit,
		echoAssistant,
		"wait",
	)
	cs := startBgShellTurn(t, script, 300*time.Millisecond)

	events := collectEvents(cs, 3*time.Second)
	if got := countType(events, core.EventResult); got != 1 {
		t.Fatalf("want exactly one result, got %d: %+v", got, events)
	}
}

func TestSilentFinish_DoesNotFireWhileToolCallIsRunning(t *testing.T) {
	script := fakeCursorAgent(t,
		echoInit,
		echoAssistant,
		echoToolStart,
		"exec sleep 300",
	)
	cs := startBgShellTurn(t, script, 300*time.Millisecond)

	events := collectEvents(cs, 2*time.Second)
	if n := countType(events, core.EventResult) + countType(events, core.EventError); n != 0 {
		t.Fatalf("a running tool call must not be cut short, got %+v", events)
	}
	if countType(events, core.EventToolUse) != 1 {
		t.Fatalf("want the tool call to have been observed, got %+v", events)
	}
}

func TestSilentFinish_FiresAgainOnceToolCallCompleted(t *testing.T) {
	script := fakeCursorAgent(t,
		echoInit,
		echoToolStart,
		echoToolDone,
		echoAssistant,
		"exec sleep 300",
	)
	cs := startBgShellTurn(t, script, 300*time.Millisecond)

	events := collectEvents(cs, 2*time.Second)
	if got := countType(events, core.EventResult); got != 1 {
		t.Fatalf("want the turn finished once the tool call completed, got %+v", events)
	}
}

func TestSilentFinish_NormalTurnEmitsSingleResult(t *testing.T) {
	script := fakeCursorAgent(t,
		echoInit,
		echoAssistant,
		echoResult,
		"sleep 1", // lingers past the threshold after the real result
		"exit 0",
	)
	cs := startBgShellTurn(t, script, 200*time.Millisecond)

	events := collectEvents(cs, 2500*time.Millisecond)
	if got := countType(events, core.EventResult); got != 1 {
		t.Fatalf("want exactly one result, got %d: %+v", got, events)
	}
	if got := countType(events, core.EventError); got != 0 {
		t.Fatalf("want no error, got %+v", events)
	}
	if last := events[len(events)-1]; last.Type != core.EventResult || last.Content != "done" {
		t.Fatalf("want the real result last, got %+v", last)
	}
}

// After backgrounding a command the agent can end its step on `thinking
// completed` with no final text and idle until the command reports back. A
// command that never ends must not hold the turn.
func TestSilentFinish_StalledWithoutFinalTextFinishesAfterLongerLimit(t *testing.T) {
	const echoThinkingDone = `echo '{"type":"thinking","subtype":"completed"}'`
	script := fakeCursorAgent(t,
		echoInit,
		echoAssistant,
		echoToolStart,
		echoToolDone,
		echoThinkingDone,
		"exec sleep 300",
	)

	oldStalled := cursorStalledFinishAfter
	cursorStalledFinishAfter = 1200 * time.Millisecond
	t.Cleanup(func() { cursorStalledFinishAfter = oldStalled })
	cs := startBgShellTurn(t, script, 300*time.Millisecond)

	// The short limit must not apply: the turn did not end on assistant text.
	if early := collectEvents(cs, 800*time.Millisecond); countType(early, core.EventResult) != 0 {
		t.Fatalf("stalled turn finished before the longer limit: %+v", early)
	}
	events := collectEvents(cs, 2*time.Second)
	if got := countType(events, core.EventResult); got != 1 {
		t.Fatalf("want the stalled turn finished once, got %+v", events)
	}
	for _, evt := range events {
		if evt.Type != core.EventResult {
			continue
		}
		if !strings.HasPrefix(evt.Content, "done\n\n") || !strings.HasSuffix(evt.Content, cursorStalledNotice(cursorStalledFinishAfter)) {
			t.Fatalf("stalled result should carry the assistant text and the notice, got %q", evt.Content)
		}
	}
}

func TestCursorStalledNotice_StatesTheConfiguredLimit(t *testing.T) {
	if got := cursorStalledNotice(cursorStalledFinishAfter); !strings.Contains(got, "after 15 minutes;") {
		t.Fatalf("default notice should state the 15 minute limit, got %q", got)
	}
	if got := cursorStalledNotice(90 * time.Second); !strings.Contains(got, "after 1m30s;") {
		t.Fatalf("notice should state a non-minute limit as a duration, got %q", got)
	}
}

func TestClose_KillsBackgroundShellAlongWithAgent(t *testing.T) {
	pidDir := t.TempDir()
	agentPid, shellPid := filepath.Join(pidDir, "agent.pid"), filepath.Join(pidDir, "shell.pid")
	script := fakeCursorAgent(t,
		"echo $$ > '"+agentPid+"'",
		"sleep 300 &",
		"echo $! > '"+shellPid+"'",
		echoInit,
		echoToolStart, // keeps the watchdog out of the way
		"wait",
	)
	cs, err := newCursorSession(context.Background(), script, nil, t.TempDir(), "", "", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Send("hi", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(5 * time.Second)
	for sawTool := false; !sawTool; {
		select {
		case evt := <-cs.Events():
			sawTool = evt.Type == core.EventToolUse
		case <-deadline:
			t.Fatal("fake agent never reported its tool call")
		}
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}

	waitProcessGone(t, "fake agent", readPid(t, agentPid))
	waitProcessGone(t, "background shell", readPid(t, shellPid))
}

// A permission request waits on the user, not on the agent: however long the
// answer takes, the silence must not be mistaken for a stuck background shell.
func TestSilentFinish_DoesNotFireWhilePermissionRequestIsPending(t *testing.T) {
	const echoPermission = `echo '{"type":"interaction_query","subtype":"request","query_type":"shellRequestQuery","query":{"id":7,"shellRequestQuery":{"args":{"command":"rm -rf build"}}}}'`
	script := fakeCursorAgent(t,
		echoInit,
		echoAssistant,
		echoPermission,
		"exec sleep 300",
	)

	oldStalled := cursorStalledFinishAfter
	cursorStalledFinishAfter = 600 * time.Millisecond
	t.Cleanup(func() { cursorStalledFinishAfter = oldStalled })
	cs := startBgShellTurnInMode(t, script, "default", 300*time.Millisecond)

	// Well past both limits.
	events := collectEvents(cs, 2*time.Second)
	if countType(events, core.EventPermissionRequest) != 1 {
		t.Fatalf("want the permission request to have been observed, got %+v", events)
	}
	if n := countType(events, core.EventResult) + countType(events, core.EventError); n != 0 {
		t.Fatalf("a turn waiting for approval must not be finished, got %+v", events)
	}

	// Once answered, the silence is measured from the answer onwards.
	if err := cs.RespondPermission("shellRequestQuery:7", core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	if early := collectEvents(cs, 300*time.Millisecond); countType(early, core.EventResult) != 0 {
		t.Fatalf("turn finished right after the approval: %+v", early)
	}
	if got := countType(collectEvents(cs, 2*time.Second), core.EventResult); got != 1 {
		t.Fatalf("want the watchdog to apply again after the approval, got %d results", got)
	}
}
