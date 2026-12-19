package core

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

type displayModeTestPlatform struct {
	name     string
	override string
	mu       sync.Mutex
	sent     []string
}

func (p *displayModeTestPlatform) Name() string               { return p.name }
func (p *displayModeTestPlatform) Start(MessageHandler) error { return nil }
func (p *displayModeTestPlatform) Stop() error                { return nil }
func (p *displayModeTestPlatform) Reply(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	p.sent = append(p.sent, content)
	p.mu.Unlock()
	return nil
}
func (p *displayModeTestPlatform) Send(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	p.sent = append(p.sent, content)
	p.mu.Unlock()
	return nil
}
func (p *displayModeTestPlatform) DisplayModeOverride() string { return p.override }
func (p *displayModeTestPlatform) messages() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sent...)
}

type displayModePlainPlatform struct {
	name string
	mu   sync.Mutex
	sent []string
}

func (p *displayModePlainPlatform) Name() string               { return p.name }
func (p *displayModePlainPlatform) Start(MessageHandler) error { return nil }
func (p *displayModePlainPlatform) Stop() error                { return nil }
func (p *displayModePlainPlatform) Reply(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	p.sent = append(p.sent, content)
	p.mu.Unlock()
	return nil
}
func (p *displayModePlainPlatform) Send(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	p.sent = append(p.sent, content)
	p.mu.Unlock()
	return nil
}
func (p *displayModePlainPlatform) messages() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sent...)
}

type displayModeMultiTurnSession struct {
	events chan Event
}

func (s *displayModeMultiTurnSession) Send(prompt, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	s.events <- Event{Type: EventThinking, Content: "thinking about " + prompt}
	s.events <- Event{Type: EventToolUse, ToolName: "Read", ToolInput: "a.txt"}
	s.events <- Event{Type: EventToolResult, ToolName: "Read", ToolResult: "ok"}
	s.events <- Event{Type: EventText, Content: "part1 "}
	s.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"}
	s.events <- Event{Type: EventResult, Content: "part2", Done: true}
	return nil
}
func (s *displayModeMultiTurnSession) RespondPermission(string, PermissionResult) error { return nil }
func (s *displayModeMultiTurnSession) Events() <-chan Event                             { return s.events }
func (s *displayModeMultiTurnSession) CurrentSessionID() string                         { return "sess-dm" }
func (s *displayModeMultiTurnSession) Alive() bool                                      { return true }
func (s *displayModeMultiTurnSession) Close() error                                     { return nil }

type displayModeTestAgent struct{}

func (a *displayModeTestAgent) Name() string           { return "dm-mock" }
func (a *displayModeTestAgent) SetWorkDir(string)      {}
func (a *displayModeTestAgent) GetWorkDir() string     { return "" }
func (a *displayModeTestAgent) SetModel(string)        {}
func (a *displayModeTestAgent) GetModel() string       { return "" }
func (a *displayModeTestAgent) Stop() error            { return nil }
func (a *displayModeTestAgent) SetSessionEnv([]string) {}
func (a *displayModeTestAgent) StartSession(context.Context, string) (AgentSession, error) {
	return &displayModeMultiTurnSession{events: make(chan Event, 32)}, nil
}
func (a *displayModeTestAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *displayModeTestAgent) DeleteSession(context.Context, string) error { return nil }

func TestDisplayModeProvider_QuietSuppressesProgressWhileSiblingKeepsFull(t *testing.T) {
	quietPlat := &displayModeTestPlatform{name: "quiet-gw", override: "quiet"}
	fullPlat := &displayModePlainPlatform{name: "full-gw"}
	agent := &displayModeTestAgent{}

	e := NewEngine("display-override", agent, []Platform{quietPlat, fullPlat}, "", LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(DisplayCfg{
		Mode:             "full",
		ThinkingMessages: true,
		ToolMessages:     true,
		ThinkingMaxLen:   300,
		ToolMaxLen:       500,
	})
	t.Cleanup(func() { _ = e.Stop() })

	e.ReceiveMessage(quietPlat, &Message{
		SessionKey: "quiet:user1",
		Platform:   quietPlat.Name(),
		MessageID:  "m1",
		UserID:     "user1",
		Content:    "run quiet",
		ReplyCtx:   "rc1",
	})
	deadline := time.After(3 * time.Second)
	for len(quietPlat.messages()) == 0 {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for quiet platform reply")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	time.Sleep(30 * time.Millisecond)
	qMsgs := quietPlat.messages()
	if len(qMsgs) != 1 {
		t.Fatalf("quiet platform got %d messages, want 1 final reply only: %#v", len(qMsgs), qMsgs)
	}
	if !strings.Contains(qMsgs[0], "part1") {
		t.Fatalf("quiet platform lost earlier text segment: %q", qMsgs[0])
	}

	e.ReceiveMessage(fullPlat, &Message{
		SessionKey: "full:user1",
		Platform:   fullPlat.Name(),
		MessageID:  "m2",
		UserID:     "user1",
		Content:    "run full",
		ReplyCtx:   "rc2",
	})
	deadline = time.After(3 * time.Second)
	for len(fullPlat.messages()) < 3 {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for full platform progress messages, got %#v", fullPlat.messages())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestDisplayModeProvider_QuietDisablesNarrationInProgress(t *testing.T) {
	quietPlat := &displayModeTestPlatform{name: "quiet-gw", override: "quiet"}
	fullPlat := &displayModePlainPlatform{name: "full-gw"}
	agent := &displayModeTestAgent{}

	e := NewEngine("display-narration", agent, []Platform{quietPlat, fullPlat}, "", LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(DisplayCfg{
		Mode:             "full",
		CardMode:         "legacy",
		ThinkingMessages: true,
		ToolMessages:     true,
		ThinkingMaxLen:   300,
		ToolMaxLen:       500,
		Narration:        narrationProgress,
	})
	t.Cleanup(func() { _ = e.Stop() })

	if narrationInProgressFor(e.displayForPlatform(quietPlat)) {
		t.Fatal("quiet override must disable narration=progress for quiet platform")
	}
	if !narrationInProgressFor(e.displayForPlatform(fullPlat)) {
		t.Fatal("sibling platform without quiet override must keep narration=progress")
	}

	e.ReceiveMessage(quietPlat, &Message{
		SessionKey: "quiet:narration1",
		Platform:   quietPlat.Name(),
		MessageID:  "m-narr-1",
		UserID:     "user1",
		Content:    "run quiet",
		ReplyCtx:   "rc-narr-1",
	})
	deadline := time.After(3 * time.Second)
	for len(quietPlat.messages()) == 0 {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for quiet platform reply")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	time.Sleep(30 * time.Millisecond)
	qMsgs := quietPlat.messages()
	if len(qMsgs) != 1 || !strings.Contains(qMsgs[0], "part1") {
		t.Fatalf("quiet platform sent = %#v, want 1 final message containing %q", qMsgs, "part1")
	}
}
