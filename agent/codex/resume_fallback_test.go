//go:build !windows

package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const resumeFailure = "Error: thread/resume: thread/resume failed: failed to load configuration: Cannot change this thread's model provider from `custom` to `openai` on resume. (code -32600)"

type resumePlatform struct{ sent chan string }

func (*resumePlatform) Name() string                    { return "test" }
func (*resumePlatform) Start(core.MessageHandler) error { return nil }
func (*resumePlatform) Stop() error                     { return nil }
func (p *resumePlatform) Send(_ context.Context, _ any, text string) error {
	p.sent <- text
	return nil
}
func (p *resumePlatform) Reply(ctx context.Context, target any, text string) error {
	return p.Send(ctx, target, text)
}

// Exercise the real exec adapter and engine. StartSession succeeds. Only
// after reading the prompt does the CLI reject the old thread on stderr.
func resumeEngine(t *testing.T, key, id, script string) (*core.Engine, *resumePlatform, string) {
	t.Helper()
	dir := t.TempDir()
	writeFakeCodexScript(t, dir, `#!/bin/sh
set -eu
echo "$*" >> calls
cat > "$2.stdin"
`+script, "")
	p := &resumePlatform{sent: make(chan string, 12)}
	a := &Agent{cmd: filepath.Join(dir, "codex"), workDir: dir, codexHome: dir, activeIdx: -1, systemPrompt: "project rules", model: "test", reasoningEffort: "high"}
	e := core.NewEngine("target", a, []core.Platform{p}, filepath.Join(dir, "sessions.json"), core.LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	e.SetEventIdleTimeout(5 * time.Second)
	e.GetSessions().GetOrCreateActive(key).SetAgentSessionID(id, a.Name())
	e.GetSessions().Save()
	return e, p, dir
}

func readResumeFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const resumeSuccessScript = `
if [ "$2" = resume ]; then
    echo "diagnostic" >&2
    echo "$RESUME_FAILURE" >&2
    exit 1
fi
echo '{"type":"thread.started","thread_id":"new-id"}'
echo '{"type":"turn.started"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"recovered"}}'
echo '{"type":"turn.completed"}'
`

func TestExecResumeFallback(t *testing.T) {
	t.Setenv("RESUME_FAILURE", resumeFailure)
	const source = "test:chat:user"
	for _, path := range []string{"relay", "chat"} {
		t.Run(path, func(t *testing.T) {
			key := source
			if path == "relay" {
				key = "relay:source:test:chat"
			}
			e, p, dir := resumeEngine(t, key, "old-id", resumeSuccessScript)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			var reply string
			if path == "relay" {
				got, err := e.HandleRelay(ctx, "source", source, "hello")
				if err != nil {
					t.Fatal(err)
				}
				reply = got
			} else {
				e.ReceiveMessage(p, &core.Message{SessionKey: source, Platform: "test", UserID: "user", MessageID: "m1", Content: "hello", ReplyCtx: "ctx", Images: []core.ImageAttachment{{MimeType: "image/png", Data: []byte("test")}}})
				for !strings.Contains(reply, "recovered") {
					select {
					case text := <-p.sent:
						if strings.Contains(text, "-32600") {
							t.Fatalf("resume error reached chat: %s", text)
						}
						reply += text + "\n"
					case <-ctx.Done():
						t.Fatalf("waiting for recovered reply, got %q", reply)
					}
				}
			}
			for e.GetSessions().GetOrCreateActive(key).Busy() {
				select {
				case <-ctx.Done():
					t.Fatal("turn still busy after reply")
				case <-time.After(time.Millisecond):
				}
			}
			if strings.Count(reply, "context") != 1 || !strings.Contains(reply, "recovered") || strings.Contains(reply, "-32600") {
				t.Fatalf("reply = %q", reply)
			}
			if got := core.NewSessionManager(e.GetSessions().StorePath()).GetOrCreateActive(key).GetAgentSessionID(); got != "new-id" {
				t.Fatalf("persisted id = %q", got)
			}
			calls := strings.Split(strings.TrimSpace(readResumeFile(t, dir, "calls")), "\n")
			if len(calls) != 2 || !strings.Contains(calls[0], "resume ") || !strings.Contains(calls[0], "old-id") || strings.Contains(calls[1], "resume ") || strings.Contains(calls[1], "old-id") {
				t.Fatalf("calls = %q", calls)
			}
			if path == "chat" {
				images, _ := filepath.Glob(filepath.Join(dir, ".cc-connect", "images", "*"))
				if len(images) != 1 || !strings.Contains(calls[0], images[0]) || !strings.Contains(calls[1], images[0]) {
					t.Fatalf("images = %v, calls = %q", images, calls)
				}
			}
			oldPrompt := readResumeFile(t, dir, "resume.stdin")
			freshPrompt := readResumeFile(t, dir, "--skip-git-repo-check.stdin")
			if !strings.Contains(oldPrompt, "hello") || !strings.Contains(freshPrompt, oldPrompt) || strings.Count(freshPrompt, "project rules") != 1 {
				t.Fatalf("old = %q fresh = %q", oldPrompt, freshPrompt)
			}
		})
	}
}

func TestExecResumeFailureBoundaries(t *testing.T) {
	t.Setenv("RESUME_FAILURE", resumeFailure)
	const fail = "echo \"$RESUME_FAILURE\" >&2\nexit 1\n"
	const key = "relay:source:test:chat"
	for _, tc := range []struct {
		name, id, script, wantErr, wantID string
		attempts                          int
	}{
		{"new thread", "", fail, "thread/resume", "", 1},
		{"same error on retry", "old-id", fail, "thread/resume", "", 2},
		{"different error on retry", "old-id", "if [ \"$2\" != resume ]; then echo 'quota exhausted' >&2; exit 1; fi\n" + fail, "quota exhausted", "", 2},
		{"unrelated invalid request", "old-id", "echo 'Error: invalid request (code -32600)' >&2; exit 1", "invalid request", "old-id", 1},
		{"writer conflict", "old-id", "echo 'Error: thread/resume: thread/resume failed: thread 123 already has an active writer (code -32600)' >&2; exit 1", "active writer", "old-id", 1},
		{"transient", "old-id", "echo 'thread/resume failed: server overloaded' >&2; exit 1", "overloaded", "old-id", 1},
		{"unknown output", "old-id", "echo unexpected\n" + fail, "thread/resume", "old-id", 1},
		{"auth", "old-id", "echo 'unauthorized' >&2; exit 1", "unauthorized", "old-id", 1},
		{"after turn start", "old-id", "echo '{\"type\":\"turn.started\"}'\n" + fail, "thread/resume", "old-id", 1},
		{"after tool start", "old-id", "echo '{\"type\":\"item.started\",\"item\":{\"type\":\"command_execution\"}}'\n" + fail, "thread/resume", "old-id", 1},
		{"after thread start", "old-id", "echo '{\"type\":\"thread.started\",\"thread_id\":\"old-id\"}'\n" + fail, "thread/resume", "old-id", 1},
		{"JSON turn failure", "old-id", `echo '{"type":"turn.failed","error":{"message":"thread/resume failed: unknown thread"}}'`, "unknown thread", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, dir := resumeEngine(t, key, tc.id, tc.script)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := e.HandleRelay(ctx, "source", "test:chat:user", "hello")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v", err)
			}
			if count := strings.Count(readResumeFile(t, dir, "calls"), "\n"); count != tc.attempts {
				t.Fatalf("launched %d times, want %d", count, tc.attempts)
			}
			if got := core.NewSessionManager(e.GetSessions().StorePath()).GetOrCreateActive(key).GetAgentSessionID(); got != tc.wantID {
				t.Fatalf("id = %q, want %q", got, tc.wantID)
			}
		})
	}
}
