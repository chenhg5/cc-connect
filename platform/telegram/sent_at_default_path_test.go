package telegram

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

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

func TestTelegramDefaultPathCarriesSentAt(t *testing.T) {
	for _, inject := range []bool{true, false} {
		p := &Platform{token: "token"}
		p.bot = newStubTelegramBot()
		p.selfUser = &models.User{ID: 42, Username: "mybot"}
		p.newTypingTicker = func(d time.Duration) typingTicker { return &stdlibTypingTicker{Ticker: time.NewTicker(d)} }
		wrapped := sentAtQuietPlatform{p}
		e, prompts := sentAtEngine(t, wrapped, inject)
		var got *core.Message
		p.handler = func(_ core.Platform, msg *core.Message) { got = msg; e.ReceiveMessage(wrapped, msg) }
		sent := time.Now().Add(-time.Minute).Truncate(time.Second)
		p.handleMessage(context.Background(), &models.Message{
			ID: 7, Date: int(sent.Unix()), Text: "hello",
			From: &models.User{ID: 7, Username: "alice"},
			Chat: models.Chat{ID: 100, Type: models.ChatTypePrivate},
		})
		prompt := sentAtPrompt(t, prompts)
		if got.SentAtMs != sent.UnixMilli() || got.UserMessageTimeMs != 0 {
			t.Fatalf("default path: SentAtMs=%d UserMessageTimeMs=%d, want %d and 0 (strict ordering untouched)", got.SentAtMs, got.UserMessageTimeMs, sent.UnixMilli())
		}
		checkSentAt(t, prompt, inject, sent.UTC().Format("2006-01-02 15:04:05 -0700"))
	}
}
