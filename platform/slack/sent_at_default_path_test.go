package slack

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type sentAtPromptAgent struct{ prompts chan string }

func (*sentAtPromptAgent) Name() string { return "sent-at-test" }
func (a *sentAtPromptAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &sentAtPromptSession{prompts: a.prompts, events: make(chan core.Event, 1)}, nil
}
func (*sentAtPromptAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*sentAtPromptAgent) Stop() error { return nil }

type sentAtPromptSession struct {
	prompts chan string
	events  chan core.Event
}

func (s *sentAtPromptSession) Send(prompt string, _ string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.prompts <- prompt
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*sentAtPromptSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *sentAtPromptSession) Events() <-chan core.Event                           { return s.events }
func (*sentAtPromptSession) CurrentSessionID() string                              { return "sent-at-test" }
func (*sentAtPromptSession) Alive() bool                                           { return true }
func (*sentAtPromptSession) Close() error                                          { return nil }

type sentAtQuietPlatform struct{ core.Platform }

func (sentAtQuietPlatform) Reply(context.Context, any, string) error { return nil }
func (sentAtQuietPlatform) Send(context.Context, any, string) error  { return nil }

// sentAtEngine wires a default-path (non-strict) engine with sender injection
// on and sent_at toggled by inject.
func sentAtEngine(t *testing.T, p core.Platform, inject bool) (*core.Engine, chan string) {
	t.Helper()
	a := &sentAtPromptAgent{prompts: make(chan string, 4)}
	e := core.NewEngine("sent-at", a, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	e.SetInjectSender(true)
	e.SetInjectSentAt(inject, time.UTC)
	t.Cleanup(func() { _ = e.Stop() })
	return e, a.prompts
}

func sentAtPrompt(t *testing.T, prompts chan string) string {
	t.Helper()
	select {
	case got := <-prompts:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("agent never received the prompt")
		return ""
	}
}

func checkSentAt(t *testing.T, prompt string, inject bool, want string) {
	t.Helper()
	has := strings.Contains(prompt, `sent_at="`+want+`"`)
	if inject && !has {
		t.Fatalf("sent_at on: want sent_at=%q in %q", want, prompt)
	}
	if !inject && strings.Contains(prompt, "sent_at") {
		t.Fatalf("sent_at off: header must not carry sent_at, got %q", prompt)
	}
}

func TestSlackDefaultPathCarriesSentAt(t *testing.T) {
	for _, inject := range []bool{true, false} {
		p := &Platform{sessionScope: "channel"}
		wrapped := sentAtQuietPlatform{p}
		e, prompts := sentAtEngine(t, wrapped, inject)
		var got *core.Message
		p.handler = func(_ core.Platform, msg *core.Message) { got = msg; e.ReceiveMessage(wrapped, msg) }
		sent := time.Date(2026, 12, 17, 9, 30, 5, 0, time.UTC)
		ts := "1797499805.000100"
		if ms, ok := slackMessageTimeMs(ts); !ok || ms != sent.UnixMilli() {
			t.Fatalf("fixture ts %s parses to %d, want %d", ts, ms, sent.UnixMilli())
		}
		if !p.deliverSlackMessage(&core.Message{Platform: "slack", SessionKey: "slack:C1", UserID: "U1", MessageID: ts, Content: "hello"}, nil, 0, "C1") {
			t.Fatal("default delivery reported failure")
		}
		prompt := sentAtPrompt(t, prompts)
		if got.SentAtMs != sent.UnixMilli() || got.UserMessageTimeMs != 0 {
			t.Fatalf("default path: SentAtMs=%d UserMessageTimeMs=%d, want %d and 0 (strict ordering untouched)", got.SentAtMs, got.UserMessageTimeMs, sent.UnixMilli())
		}
		checkSentAt(t, prompt, inject, "2026-12-17 09:30:05 +0000")
	}
}
