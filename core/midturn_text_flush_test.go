package core

import (
	"strings"
	"testing"
	"time"
)

func waitSentCount(t *testing.T, p *stubPlatformEngine, want int) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := p.getSent(); len(got) >= want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d sent messages, got %#v", want, p.getSent())
	return nil
}

func startInteractiveTurn(t *testing.T, e *Engine, p Platform, key string) (*controllableAgentSession, <-chan struct{}) {
	t.Helper()
	session := e.sessions.GetOrCreateActive(key)
	s := newControllableSession("midturn-" + key)
	s.events = make(chan Event, 32)
	state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m1", time.Now(), nil, nil, "ctx", 0)
		close(done)
	}()
	return s, done
}

func waitTurnDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not complete")
	}
}

func TestMidTurnTextIdleFlush_DeliversWaitingTextOnNonPreviewPlatform(t *testing.T) {
	for _, mode := range []string{"quiet", "compact"} {
		t.Run(mode, func(t *testing.T) {
			p := &stubPlatformEngine{n: "plain"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.SetDisplayConfig(DisplayCfg{Mode: mode, CardMode: "legacy"})
			e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
			e.SetMidTurnTextIdleFlush(35 * time.Millisecond)

			s, done := startInteractiveTurn(t, e, p, "plain:"+mode)
			s.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "auth"}
			s.events <- Event{Type: EventText, Content: "Please authorize via link"}

			msgs := waitSentCount(t, p, 1)
			if msgs[0] != "Please authorize via link" {
				t.Fatalf("first message = %q, want %q", msgs[0], "Please authorize via link")
			}

			s.events <- Event{Type: EventToolResult, ToolName: "run_command", ToolStatus: "completed"}
			s.events <- Event{Type: EventText, Content: "\n\nLink expired."}
			s.events <- Event{Type: EventResult, Done: true}
			waitTurnDone(t, done)

			all := p.getSent()
			if len(all) != 2 || all[1] != "Link expired." {
				t.Fatalf("sent = %#v, want [Please authorize via link, Link expired.]", all)
			}
		})
	}
}

func TestMidTurnTextIdleFlush_QuietModeDoesNotSplitBeforeForegroundTool(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
	e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
	e.SetMidTurnTextIdleFlush(150 * time.Millisecond)

	s, done := startInteractiveTurn(t, e, p, "plain:quiet-tool")
	s.events <- Event{Type: EventText, Content: "Checking "}
	time.Sleep(15 * time.Millisecond)
	s.events <- Event{Type: EventToolUse, ToolName: "read_file", ToolInput: "a.txt"}
	time.Sleep(220 * time.Millisecond)

	if got := p.getSent(); len(got) != 0 {
		t.Fatalf("quiet mode flushed pre-tool text during foreground tool: %#v", got)
	}

	s.events <- Event{Type: EventToolResult, ToolName: "read_file", ToolStatus: "completed"}
	s.events <- Event{Type: EventText, Content: "done."}
	s.events <- Event{Type: EventResult, Done: true}
	waitTurnDone(t, done)

	got := p.getSent()
	if len(got) != 1 || got[0] != "Checking done." {
		t.Fatalf("sent = %#v, want single merged message %q", got, "Checking done.")
	}
}

func TestMidTurnTextIdleFlush_DoesNotDuplicateWhenNoTrailingText(t *testing.T) {
	for _, withTool := range []bool{false, true} {
		name := "no_tool"
		if withTool {
			name = "with_tool"
		}
		t.Run(name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "plain"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
			e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
			e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

			s, done := startInteractiveTurn(t, e, p, "plain:"+name)
			if withTool {
				s.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "wait"}
			}
			s.events <- Event{Type: EventText, Content: "Only once"}
			waitSentCount(t, p, 1)

			if withTool {
				s.events <- Event{Type: EventToolResult, ToolName: "run_command", ToolStatus: "completed"}
			}
			s.events <- Event{Type: EventResult, Content: "Only once", Done: true}
			waitTurnDone(t, done)

			got := p.getSent()
			if len(got) != 1 || got[0] != "Only once" {
				t.Fatalf("sent = %#v, want exactly 1 message", got)
			}
		})
	}
}

func TestMidTurnTextIdleFlush_RespectsSilentHoldAndNoReply(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
	e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
	e.SetMidTurnTextIdleFlush(25 * time.Millisecond)

	s, done := startInteractiveTurn(t, e, p, "plain:silent")
	s.events <- Event{Type: EventText, Content: "NO_"}
	time.Sleep(55 * time.Millisecond)
	if got := p.getSent(); len(got) != 0 {
		t.Fatalf("flushed partial NO_REPLY prefix: %#v", got)
	}

	s.events <- Event{Type: EventText, Content: "REPLY"}
	time.Sleep(55 * time.Millisecond)
	if got := p.getSent(); len(got) != 0 {
		t.Fatalf("flushed NO_REPLY: %#v", got)
	}

	s.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}
	waitTurnDone(t, done)
	if got := p.getSent(); len(got) != 0 {
		t.Fatalf("sent = %#v, want 0 messages for NO_REPLY", got)
	}
}

func TestMidTurnTextIdleFlush_CompactFlushesOnBackgroundToolResultBeforeIdle(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{Mode: "compact", CardMode: "legacy"})
	e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
	e.SetMidTurnTextIdleFlush(5 * time.Second)

	s, done := startInteractiveTurn(t, e, p, "plain:compact-result")
	s.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "bg"}
	s.events <- Event{Type: EventText, Content: "Waiting..."}
	s.events <- Event{Type: EventToolResult, ToolName: "run_command", ToolStatus: "completed"}

	msgs := waitSentCount(t, p, 1)
	if msgs[0] != "Waiting..." {
		t.Fatalf("first message = %q, want %q", msgs[0], "Waiting...")
	}

	s.events <- Event{Type: EventText, Content: "\n\nDone."}
	s.events <- Event{Type: EventResult, Done: true}
	waitTurnDone(t, done)

	got := p.getSent()
	if len(got) != 2 || got[1] != "Done." {
		t.Fatalf("sent = %#v, want [Waiting..., Done.]", got)
	}
}

func TestMidTurnTextIdleFlush_SkippedWhenPreviewActive(t *testing.T) {
	mp := &mockUpdaterPlatform{stubPlatformEngine: stubPlatformEngine{n: "updater"}}
	e := NewEngine("test", &stubAgent{}, []Platform{mp}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
	e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: true, IntervalMs: 15, MinDeltaChars: 1, MaxChars: 500})
	e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

	s, done := startInteractiveTurn(t, e, mp, "updater:preview")
	s.events <- Event{Type: EventText, Content: "Hello preview"}
	time.Sleep(80 * time.Millisecond)

	if got := mp.getSent(); len(got) != 0 {
		t.Fatalf("preview-capable platform fell back to Send during idle flush: %#v", got)
	}

	s.events <- Event{Type: EventResult, Content: "Hello preview", Done: true}
	waitTurnDone(t, done)

	if got := mp.getSent(); len(got) != 0 {
		t.Fatalf("preview-capable platform sent duplicate bulk message: %#v", got)
	}
	if msgs := mp.getMessages(); len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1], "Hello preview") {
		t.Fatalf("expected preview update/finish, got %#v", msgs)
	}
}

func TestMidTurnTextIdleFlush_NarrationProgressCardsInsteadOfBypassing(t *testing.T) {
	p := newProgressCardPlatform()
	e := newNarrationEngineWith(t, p, DisplayCfg{
		Mode:             "full",
		CardMode:         "legacy",
		ThinkingMessages: true,
		ToolMessages:     true,
		Narration:        "progress",
	})
	e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

	s, done := startInteractiveTurn(t, e, p, "test:narration-idle")
	s.events <- Event{Type: EventText, Content: "Checking..."}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(p.getPreviewStarts())+len(p.getPreviewEdits()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if items := lastProgressItems(t, p); len(infoTexts(items)) != 1 || infoTexts(items)[0] != "Checking..." {
		t.Fatalf("progress card info items = %#v, want [Checking...]", infoTexts(items))
	}
	if got := p.getSent(); len(got) != 0 {
		t.Fatalf("narration=progress bypassed card and sent chat message mid-turn: %#v", got)
	}

	s.events <- Event{Type: EventResult, Done: true}
	waitTurnDone(t, done)

	if got := p.getSent(); len(got) != 1 || got[0] != "Checking..." {
		t.Fatalf("sent = %#v, want [Checking...] as turn answer", got)
	}
}
