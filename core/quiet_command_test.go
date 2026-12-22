package core

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitSent waits up to d for p to have sent at least n messages.
func waitSent(p *stubPlatformEngine, n int, d time.Duration) []string {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if sent := p.getSent(); len(sent) >= n {
			return sent
		}
		time.Sleep(20 * time.Millisecond)
	}
	return p.getSent()
}

type quietCardStubPlatform struct {
	stubPlatformEngine
	previewStarts atomic.Int32
	updates       atomic.Int32
}

func (p *quietCardStubPlatform) SendPreviewStart(_ context.Context, _ any, _ string) (any, error) {
	p.previewStarts.Add(1)
	return "preview-handle", nil
}

func (p *quietCardStubPlatform) UpdateMessage(_ context.Context, _ any, _ string) error {
	p.updates.Add(1)
	return nil
}

// A regular exec command that prints nothing still answers "(no output)".
func TestEngine_ExecCommand_EmptyOutputStillAnswers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	e := newTestEngine()
	e.SetAdminFrom("owner")
	e.commands.Add("loud", "", "", "true", t.TempDir(), "config")
	p := &stubPlatformEngine{n: "test"}
	e.handleCommand(p, &Message{SessionKey: "test:owner", UserID: "owner", ReplyCtx: "ctx"}, "/loud")
	sent := waitSent(p, 1, 5*time.Second)
	if len(sent) != 1 || !strings.Contains(sent[0], "(no output)") {
		t.Fatalf("expected the (no output) reply, got %q", sent)
	}
}

// A quiet command sends nothing for an empty stdout, no progress message
// while it runs (even on PreviewStarter/MessageUpdater platforms), its stdout
// as plain text, and failures with both stdout and stderr preserved.
func TestEngine_QuietExecCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	e := newTestEngine()
	e.SetAdminFrom("owner")
	dir := t.TempDir()
	// The sleeps outlast quickFinishTimeout, past which a regular exec
	// command would post a progress message.
	e.commands.Add("silent", "", "", "sleep 0.8", dir, "config", true)
	e.commands.Add("answer", "", "", "sleep 0.6; echo opened {{args}}", dir, "config", true)
	e.commands.Add("broken", "", "", "echo OUT; echo ERR >&2; exit 3", dir, "config", true)
	msg := func() *Message {
		return &Message{SessionKey: "test:owner", UserID: "owner", ReplyCtx: "ctx"}
	}

	p := &quietCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e.handleCommand(p, msg(), "/silent")
	time.Sleep(1500 * time.Millisecond)
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("a quiet command with no output sent %q", sent)
	}
	if p.previewStarts.Load() != 0 || p.updates.Load() != 0 {
		t.Fatalf("quiet command emitted progress preview=%d updates=%d", p.previewStarts.Load(), p.updates.Load())
	}

	e.handleCommand(p, msg(), "/answer debug")
	sent := waitSent(&p.stubPlatformEngine, 1, 5*time.Second)
	if len(sent) != 1 || sent[0] != "opened debug" {
		t.Fatalf("expected only the plain answer, got %q", sent)
	}
	if p.previewStarts.Load() != 0 || p.updates.Load() != 0 {
		t.Fatalf("quiet command emitted progress preview=%d updates=%d", p.previewStarts.Load(), p.updates.Load())
	}

	p.clearSent()
	e.handleCommand(p, msg(), "/broken")
	sent = waitSent(&p.stubPlatformEngine, 1, 5*time.Second)
	if len(sent) != 1 || !strings.Contains(sent[0], "exit code 3") || !strings.Contains(sent[0], "OUT") || !strings.Contains(sent[0], "ERR") {
		t.Fatalf("expected failure with both stdout and stderr, got %q", sent)
	}
}

// Regression: a quiet command that exits 0 while a background child still holds
// stdout open must not be reported as "❌ ... (exit code 0)" when WaitDelay expires.
func TestEngine_QuietExecCommand_BackgroundChildExitZeroSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	e := newTestEngine()
	e.SetAdminFrom("owner")
	e.commands.Add("bg", "", "", "echo done; (sleep 5 &)", t.TempDir(), "config", true)
	p := &stubPlatformEngine{n: "test"}
	e.handleCommand(p, &Message{SessionKey: "test:owner", UserID: "owner", ReplyCtx: "ctx"}, "/bg")
	sent := waitSent(p, 1, 5*time.Second)
	if len(sent) != 1 || sent[0] != "done" {
		t.Fatalf("expected plain stdout \"done\" without failure, got %q", sent)
	}
}

// Regression: registering/reloading quiet commands concurrently with execution
// must be race-free and never expose a transient loud window.
func TestEngine_QuietExecCommand_ConcurrentReloadAndExecute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	e := newTestEngine()
	e.SetAdminFrom("owner")
	dir := t.TempDir()
	e.AddCommand("ping", "", "", "true", dir, "config", true)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				e.AddCommand("ping", "", "", "true", dir, "config", true)
			}
		}
	}()

	p := &stubPlatformEngine{n: "test"}
	for i := 0; i < 20; i++ {
		if cmd, ok := e.commands.Resolve("ping"); ok && !cmd.Quiet {
			close(stop)
			wg.Wait()
			t.Fatal("observed quiet command with Quiet=false during concurrent reload")
		}
		e.handleCommand(p, &Message{SessionKey: "test:owner", UserID: "owner", ReplyCtx: "ctx"}, "/ping")
	}
	close(stop)
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
	for _, s := range p.getSent() {
		if strings.Contains(s, "(no output)") {
			t.Fatalf("quiet command ran loud during reload: %q", s)
		}
	}
}

// The quiet execution path must inject the same session environment as the
// normal path, through exec.Cmd.Env rather than shell interpolation.
func TestExecuteShellCommand_QuietInjectsSessionEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	msg := &Message{SessionKey: "feishu:oc_test:ou_test"}
	cmd := &CustomCommand{
		Name:  "quiet-env",
		Exec:  `printf '%s|%s' "$CC_SESSION_KEY" "$CC_PROJECT"`,
		Quiet: true,
	}
	e.executeShellCommand(p, msg, cmd, nil)
	sent := waitSent(p, 1, 3*time.Second)
	if len(sent) != 1 || sent[0] != "feishu:oc_test:ou_test|test" {
		t.Fatalf("quiet command env = %q, want session key and project", sent)
	}
}

// The quiet execution path must honor the per-command timeout and kill the
// shell's descendants, just like the progress path.
func TestExecuteShellCommand_QuietTimeoutKillsDescendants(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	msg := &Message{SessionKey: "feishu:oc_test:ou_test"}
	cmd := &CustomCommand{Name: "quiet-slow", Exec: "sleep 5; true", Timeout: 1, Quiet: true}

	start := time.Now()
	e.executeShellCommand(p, msg, cmd, nil)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("quiet timeout did not reach the shell's descendants; command took %s", elapsed)
	}
	sent := p.getSent()
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "(timeout)") {
		t.Fatalf("expected a timeout notice from quiet command, got %q", sent)
	}
}
