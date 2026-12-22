package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

type routingReloadPlatform struct {
	last string
}

func (p *routingReloadPlatform) Name() string                    { return "test" }
func (p *routingReloadPlatform) Start(core.MessageHandler) error { return nil }
func (p *routingReloadPlatform) Stop() error                     { return nil }
func (p *routingReloadPlatform) Send(_ context.Context, _ any, text string) error {
	p.last = text
	return nil
}
func (p *routingReloadPlatform) Reply(ctx context.Context, replyCtx any, text string) error {
	return p.Send(ctx, replyCtx, text)
}

// TestReloadConfig_RoutingNeverPartiallyLoaded verifies that messages handled
// during a config reload never see an empty or partially filled alias or custom
// command table, and that a rejected config keeps the last valid one (issue #2777).
func TestReloadConfig_RoutingNeverPartiallyLoaded(t *testing.T) {
	const entries = 300
	var raw strings.Builder
	for i := range entries {
		fmt.Fprintf(&raw, "[[aliases]]\nname = \"a%d\"\ncommand = \"/help\"\n", i)
		fmt.Fprintf(&raw, "[[commands]]\nname = \"c%d\"\nprompt = \"p\"\n", i)
	}
	raw.WriteString(`
[[projects]]
name = "test"
[projects.agent]
type = "stub-main"
[[projects.platforms]]
type = "test"
`)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(raw.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	p := &routingReloadPlatform{}
	e := core.NewEngine("test", &stubMainAgent{}, []core.Platform{p}, "", core.LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	if _, err := reloadConfig(cfgPath, "test", e); err != nil {
		t.Fatalf("reloadConfig: %v", err)
	}
	allCommands := len(e.GetAllCommands())

	check := func() {
		t.Helper()
		e.ReceiveMessage(p, &core.Message{SessionKey: "test:u", Platform: "test", UserID: "u", Content: "/alias list", ReplyCtx: "ctx"})
		header, _, _ := strings.Cut(p.last, "\n")
		if want := fmt.Sprintf("(%d)", entries); !strings.Contains(header, want) {
			t.Fatalf("alias list header = %q, want it to contain %q", header, want)
		}
		if got := len(e.GetAllCommands()); got != allCommands {
			t.Fatalf("commands = %d, want %d", got, allCommands)
		}
	}
	check()

	done := make(chan error, 1)
	go func() {
		for range 50 {
			if _, err := reloadConfig(cfgPath, "test", e); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for reloading := true; reloading; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("reloadConfig: %v", err)
			}
			reloading = false
		default:
		}
		check()
	}

	if err := os.WriteFile(cfgPath, []byte("[[aliases]]\nname = "), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadConfig(cfgPath, "test", e); err == nil {
		t.Fatal("reloadConfig accepted an invalid config")
	}
	check()
}
