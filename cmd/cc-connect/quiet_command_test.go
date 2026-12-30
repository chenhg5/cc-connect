package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type quietReloadPlatform struct {
	sent chan string
}

func (p *quietReloadPlatform) Name() string                    { return "test" }
func (p *quietReloadPlatform) Start(core.MessageHandler) error { return nil }
func (p *quietReloadPlatform) Stop() error                     { return nil }
func (p *quietReloadPlatform) Send(_ context.Context, _ any, text string) error {
	p.sent <- text
	return nil
}
func (p *quietReloadPlatform) Reply(ctx context.Context, replyCtx any, text string) error {
	return p.Send(ctx, replyCtx, text)
}

func TestReloadConfig_WiresQuietExecCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	raw := `
[[commands]]
name = "quietprobe"
exec = "true"
quiet = true

[[projects]]
name = "test"
admin_from = "owner"
[projects.agent]
type = "stub-main"
[[projects.platforms]]
type = "test"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	p := &quietReloadPlatform{sent: make(chan string, 4)}
	e := core.NewEngine("test", &stubMainAgent{}, []core.Platform{p}, "", core.LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetAdminFrom("owner")

	res, err := reloadConfig(cfgPath, "test", e)
	if err != nil {
		t.Fatalf("reloadConfig: %v", err)
	}
	if res.CommandsUpdated != 1 {
		t.Fatalf("CommandsUpdated = %d, want 1", res.CommandsUpdated)
	}
	e.ReceiveMessage(p, &core.Message{SessionKey: "test:owner", Platform: "test", UserID: "owner", Content: "/quietprobe", ReplyCtx: "ctx"})
	select {
	case msg := <-p.sent:
		t.Fatalf("quiet command from config.toml unexpectedly sent %q", msg)
	case <-time.After(400 * time.Millisecond):
	}
}

func TestReloadConfig_AppliesBackgroundSettings(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	write := func(background string) {
		raw := background + `
[[projects]]
name = "test"
[projects.agent]
type = "stub-main"
[[projects.platforms]]
type = "test"
`
		if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hasBackground := func(commands []core.BotCommandInfo) bool {
		for _, c := range commands {
			if c.Command == "background" {
				return true
			}
		}
		return false
	}

	p := &quietReloadPlatform{sent: make(chan string, 4)}
	e := core.NewEngine("test", &stubMainAgent{}, []core.Platform{p}, "", core.LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	write("")
	if _, err := reloadConfig(cfgPath, "test", e); err != nil {
		t.Fatalf("reloadConfig(unset): %v", err)
	}
	if hasBackground(e.GetAllCommands()) {
		t.Fatal("unset background config must keep background lanes disabled")
	}

	write("[background]\nmax_tasks = 2\n")
	if _, err := reloadConfig(cfgPath, "test", e); err != nil {
		t.Fatalf("reloadConfig(max_tasks only): %v", err)
	}
	if hasBackground(e.GetAllCommands()) {
		t.Fatal("max_tasks without enabled must keep background lanes disabled")
	}

	write("[background]\nenabled = true\nmax_tasks = 2\n")
	if _, err := reloadConfig(cfgPath, "test", e); err != nil {
		t.Fatalf("reloadConfig(enabled): %v", err)
	}
	if !hasBackground(e.GetAllCommands()) {
		t.Fatal("reload did not enable background lanes")
	}

	write("[background]\nenabled = false\nmax_tasks = 1\n")
	if _, err := reloadConfig(cfgPath, "test", e); err != nil {
		t.Fatalf("reloadConfig(disabled): %v", err)
	}
	if hasBackground(e.GetAllCommands()) {
		t.Fatal("reload did not disable background lanes")
	}
}
