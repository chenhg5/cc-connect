//go:build windows

package claudecode

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var (
	kernel32DLL               = syscall.NewLazyDLL("kernel32.dll")
	user32DLL                 = syscall.NewLazyDLL("user32.dll")
	procGetConsoleWindow      = kernel32DLL.NewProc("GetConsoleWindow")
	procGetConsoleProcessList = kernel32DLL.NewProc("GetConsoleProcessList")
	procIsWindowVisible       = user32DLL.NewProc("IsWindowVisible")
)

func TestPrepareCmdForKillDoesNotShareConsole(t *testing.T) {
	prepareCmdForKill(nil)

	command := exec.Command("synthetic-claude.exe")
	prepareCmdForKill(command)
	if command.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil after prepareCmdForKill")
	}
	required := uint32(syscall.CREATE_NEW_PROCESS_GROUP | 0x08000000)
	if !command.SysProcAttr.HideWindow || command.SysProcAttr.CreationFlags&required != required {
		t.Fatalf("console flags not set after prepareCmdForKill: %+v", command.SysProcAttr)
	}

	// Existing CreationFlags (such as CREATE_UNICODE_ENVIRONMENT) must survive.
	command = exec.Command("synthetic-claude.exe")
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_UNICODE_ENVIRONMENT}
	prepareCmdForKill(command)
	want := uint32(syscall.CREATE_NEW_PROCESS_GROUP | 0x08000000 | syscall.CREATE_UNICODE_ENVIRONMENT)
	if !command.SysProcAttr.HideWindow || command.SysProcAttr.CreationFlags&want != want {
		t.Fatalf("pre-existing flags not preserved: %+v", command.SysProcAttr)
	}
}

// TestClaudeConsoleHelperProcess is re-executed as a child process by
// TestPrepareCmdForKillDetachesChildFromConsole; do not run its body in-process.
func TestClaudeConsoleHelperProcess(t *testing.T) {
	if os.Getenv("CC_CONNECT_CLAUDE_CONSOLE_HELPER") != "1" {
		return
	}

	hwnd, _, _ := procGetConsoleWindow.Call()
	visible := 0
	if hwnd != 0 {
		if v, _, _ := procIsWindowVisible.Call(hwnd); v != 0 {
			visible = 1
		}
	}

	// A process sharing its parent's console sees the parent's PID in the
	// console's attached-process list. A console-less or separately-consoled
	// child never lists its parent there.
	sharedParent := 0
	pids := make([]uint32, 64)
	count, _, _ := procGetConsoleProcessList.Call(
		uintptr(unsafe.Pointer(&pids[0])),
		uintptr(len(pids)),
	)
	if count > uintptr(len(pids)) {
		count = uintptr(len(pids))
	}
	parentPID := uint32(os.Getppid())
	for i := uintptr(0); i < count; i++ {
		if pids[i] == parentPID {
			sharedParent = 1
			break
		}
	}

	if os.Getenv("CC_CONNECT_CLAUDE_CONSOLE_HELPER") == "block" {
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}

	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil {
		os.Exit(3)
	}
	fmt.Printf("RESULT visible=%d shared_parent=%d\n", visible, sharedParent)
	fmt.Printf("ECHO=%s\n", strings.TrimSpace(line))
	os.Exit(0)
}

func TestPrepareCmdForKillDetachesChildFromConsole(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestClaudeConsoleHelperProcess$")
	cmd.Env = append(os.Environ(),
		"CC_CONNECT_CLAUDE_CONSOLE_HELPER=1",
		"GORACE=atexit_sleep_ms=0",
	)
	prepareCmdForKill(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Write the stdin line before draining stdout: the helper echoes after
	// reading one line, so reading to EOF first would deadlock both ends.
	if _, err := io.WriteString(stdin, "ping-from-parent\n"); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	_ = stdin.Close()

	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		data, readErr := io.ReadAll(stdout)
		waitErr := cmd.Wait()
		if readErr == nil {
			readErr = waitErr
		}
		done <- result{out: string(data), err: readErr}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("helper process failed: %v\noutput:\n%s", res.err, res.out)
		}
		// shared_parent=0 is the hard invariant (independent of whether the
		// test runner itself has a visible console window): a child sharing
		// cc-connect's console lists the parent's PID in GetConsoleProcessList.
		if !strings.Contains(res.out, "shared_parent=0") {
			t.Fatalf("child still shares the parent console and receives its Ctrl+C broadcasts:\n%s", res.out)
		}
		if !strings.Contains(res.out, "visible=0") {
			t.Fatalf("child has a visible console window:\n%s", res.out)
		}
		if !strings.Contains(res.out, "ECHO=ping-from-parent") {
			t.Fatalf("stdin/stdout pipes did not round-trip through helper:\n%s", res.out)
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("helper process timed out")
	}
}

func TestTaskkillCommandDoesNotCreateConsole(t *testing.T) {
	for _, tc := range []struct {
		force    bool
		wantArgs []string
	}{
		{force: false, wantArgs: []string{"taskkill", "/T", "/PID", "123"}},
		{force: true, wantArgs: []string{"taskkill", "/T", "/F", "/PID", "123"}},
	} {
		command := taskkillCommand(123, tc.force)
		if command.SysProcAttr == nil || !command.SysProcAttr.HideWindow || command.SysProcAttr.CreationFlags&createNoWindow == 0 {
			t.Fatalf("taskkill (force=%v) must run without a console window: %+v", tc.force, command.SysProcAttr)
		}
		if strings.Join(command.Args, "\x00") != strings.Join(tc.wantArgs, "\x00") {
			t.Fatalf("taskkill (force=%v) argv = %v, want %v", tc.force, command.Args, tc.wantArgs)
		}
	}
}

func TestForceKillCmdTerminatesWindowlessChild(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestClaudeConsoleHelperProcess$")
	cmd.Env = append(os.Environ(),
		"CC_CONNECT_CLAUDE_CONSOLE_HELPER=block",
		"GORACE=atexit_sleep_ms=0",
	)
	prepareCmdForKill(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			_ = cmd.Process.Kill()
		}
	})

	if err := forceKillCmd(cmd); err != nil {
		t.Fatalf("forceKillCmd failed on windowless child: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		// Non-nil ExitError from being killed is expected; returning at all is the point.
	case <-time.After(10 * time.Second):
		t.Fatal("windowless child did not exit after forceKillCmd")
	}
}
