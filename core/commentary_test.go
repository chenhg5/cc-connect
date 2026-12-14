package core

import (
	"strings"
	"testing"
	"time"
)

func TestProcessInteractiveEvents_CommentaryBypassesProgressCards(t *testing.T) {
	for _, cardMode := range []string{"default", "rich", "streaming"} {
		for _, thinking := range []bool{true, false} {
			t.Run(cardMode+"/thinking="+map[bool]string{true: "shown", false: "hidden"}[thinking], func(t *testing.T) {
				base := &stubCompactProgressPlatform{
					stubPlatformEngine: stubPlatformEngine{n: "test"}, style: "card", supportPayload: true,
				}
				var p Platform = base
				getSent := base.getSent
				if cardMode == "streaming" {
					stream := &recordingStreamCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, card: &recordingStreamCard{}}
					p, getSent = stream, stream.getSent
				}
				e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
				enabled := true
				e.SetDisplayConfig(DisplayCfg{
					Mode:               "full",
					CardMode:           cardMode,
					ThinkingMessages:   thinking,
					CommentaryMessages: &enabled,
					ToolMessages:       true,
				})
				session := e.sessions.GetOrCreateActive("test:commentary")
				s := newControllableSession("commentary")
				state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
				done := make(chan struct{})
				go func() {
					e.processInteractiveEvents(state, session, e.sessions, "test:commentary", "m", time.Now(), nil, nil, "ctx", 0)
					close(done)
				}()
				t.Cleanup(func() {
					e.cancel()
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("event processor did not stop")
					}
				})
				s.events <- Event{Type: EventThinking, Content: "internal planning"}
				s.events <- Event{Type: EventCommentary, Content: "Progress requested via /ps"}
				deadline := time.Now().Add(time.Second)
				for !strings.Contains(strings.Join(getSent(), "\n"), "Progress requested via /ps") {
					if time.Now().After(deadline) {
						t.Fatalf("no standalone progress before turn completion; sent=%v", getSent())
					}
					time.Sleep(time.Millisecond)
				}
				s.events <- Event{Type: EventCommentary, Content: "NO_REPLY"}
				s.events <- Event{Type: EventCommentary, Content: "   "}
				s.events <- Event{Type: EventText, Content: "Final answer"}
				s.events <- Event{Type: EventResult, Done: true}
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("turn did not complete")
				}
				sent := strings.Join(getSent(), "\n")
				if strings.Count(sent, "Progress requested via /ps") != 1 || strings.Contains(sent, "internal planning") || strings.Contains(sent, "NO_REPLY") {
					t.Fatalf("standalone messages duplicated progress or exposed reasoning/marker: %q", sent)
				}
				history := session.GetHistory(0)
				if len(history) == 0 || history[len(history)-1].Content != "Final answer" {
					t.Fatalf("final history contains progress: %+v", history)
				}
			})
		}
	}
}

func TestUnsolicitedReader_RelaysCommentaryBeforeCompletion(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	s := newControllableSession("commentary")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	enabled := true
	e.SetDisplayConfig(DisplayCfg{CommentaryMessages: &enabled})
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:background-commentary"
	session := e.sessions.GetOrCreateActive(key)
	state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state
	e.startUnsolicitedReader(state, session, e.sessions, key, "")
	defer e.stopUnsolicitedReader(state)

	s.events <- Event{Type: EventThinking, Content: "internal planning"}
	s.events <- Event{Type: EventCommentary, Content: "Background progress"}
	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) != 1 || sent[0] != "Background progress" {
		t.Fatalf("progress must arrive without a terminal result: %v", sent)
	}
}

func TestUnsolicitedReader_CommentaryDisabledSuppressesStandalone(t *testing.T) {
	disabled := false
	for _, tc := range []struct {
		name    string
		setting *bool
	}{
		{name: "default_nil", setting: nil},
		{name: "explicit_false", setting: &disabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			s := newControllableSession("commentary-disabled")
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			e.SetDisplayConfig(DisplayCfg{CommentaryMessages: tc.setting})
			t.Cleanup(func() { _ = e.Stop() })
			const key = "test:background-commentary-disabled"
			session := e.sessions.GetOrCreateActive(key)
			state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
			e.interactiveStates[key] = state
			e.startUnsolicitedReader(state, session, e.sessions, key, "")
			defer e.stopUnsolicitedReader(state)

			s.events <- Event{Type: EventCommentary, Content: "Background progress"}
			s.events <- Event{Type: EventResult, Content: "Final answer", Done: true}
			sent := waitForPlatformSend(p, 1, 2*time.Second)
			if len(sent) != 1 || sent[0] != "Final answer" {
				t.Fatalf("got sent=%v, want only [\"Final answer\"]", sent)
			}
		})
	}
}

func TestProcessInteractiveEvents_QuietCommentaryOptOut(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name    string
		setting *bool
		want    int
	}{
		{name: "default_nil", setting: nil, want: 0},
		{name: "disabled", setting: &no, want: 0},
		{name: "enabled", setting: &yes, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer func() { _ = e.Stop() }()
			e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CommentaryMessages: tc.setting})
			session := e.sessions.GetOrCreateActive("test:quiet-commentary")
			s := newControllableSession("quiet-commentary")
			state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
			done := make(chan struct{})
			go func() {
				e.processInteractiveEvents(state, session, e.sessions, "test:quiet-commentary", "m", time.Now(), nil, nil, "ctx", 0)
				close(done)
			}()
			for i := 0; i < 3; i++ {
				s.events <- Event{Type: EventCommentary, Content: "Progress update"}
				s.events <- Event{Type: EventToolUse, ToolName: "shell"}
			}
			s.events <- Event{Type: EventText, Content: "Final answer"}
			s.events <- Event{Type: EventResult, Done: true}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("turn did not complete")
			}
			sent := strings.Join(p.getSent(), "\n")
			if got := strings.Count(sent, "Progress update"); got != tc.want {
				t.Fatalf("progress count = %d, want %d; sent=%q", got, tc.want, sent)
			}
			if strings.Count(sent, "Final answer") != 1 {
				t.Fatalf("final answer missing/duplicated: %q", sent)
			}
		})
	}
}

func TestProcessInteractiveEvents_CommentaryDisabledMatchesLegacyThinking(t *testing.T) {
	disabled := false
	for _, tc := range []struct {
		name    string
		setting *bool
	}{
		{name: "default_nil", setting: nil},
		{name: "explicit_false", setting: &disabled},
	} {
		t.Run(tc.name+"/full_legacy", func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer func() { _ = e.Stop() }()
			e.SetDisplayConfig(DisplayCfg{
				Mode:               "full",
				CardMode:           "legacy",
				ThinkingMessages:   true,
				CommentaryMessages: tc.setting,
				ToolMessages:       true,
			})
			session := e.sessions.GetOrCreateActive("test:legacy-commentary")
			s := newControllableSession("legacy-commentary")
			state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
			s.events <- Event{Type: EventCommentary, Content: "Checking repo"}
			s.events <- Event{Type: EventText, Content: "Final answer"}
			s.events <- Event{Type: EventResult, Done: true}
			e.processInteractiveEvents(state, session, e.sessions, "test:legacy-commentary", "m", time.Now(), nil, nil, "ctx", 0)
			sent := p.getSent()
			if len(sent) < 2 {
				t.Fatalf("expected thinking message and final answer, got %v", sent)
			}
			wantThinking := "💭 Checking repo"
			if sent[0] == "Checking repo" || !strings.Contains(sent[0], wantThinking) {
				t.Fatalf("first message = %q, want formatted thinking %q (not raw commentary)", sent[0], wantThinking)
			}
			if sent[len(sent)-1] != "Final answer" {
				t.Fatalf("last message = %q, want Final answer", sent[len(sent)-1])
			}
			history := session.GetHistory(0)
			if len(history) == 0 || history[len(history)-1].Content != "Final answer" {
				t.Fatalf("history = %+v, want Final answer only", history)
			}
		})

		t.Run(tc.name+"/full_rich", func(t *testing.T) {
			p := &stubRichCardSilentPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer func() { _ = e.Stop() }()
			e.SetDisplayConfig(DisplayCfg{
				Mode:               "full",
				CardMode:           "rich",
				ThinkingMessages:   true,
				CommentaryMessages: tc.setting,
				ToolMessages:       true,
			})
			session := e.sessions.GetOrCreateActive("test:rich-legacy-commentary")
			s := newControllableSession("rich-legacy-commentary")
			state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
			s.events <- Event{Type: EventCommentary, Content: "Checking repo"}
			s.events <- Event{Type: EventText, Content: "Final answer"}
			s.events <- Event{Type: EventResult, Done: true}
			e.processInteractiveEvents(state, session, e.sessions, "test:rich-legacy-commentary", "m", time.Now(), nil, nil, "ctx", 0)
			if len(p.getSent()) != 0 {
				t.Fatalf("disabled commentary sent standalone message(s): %v", p.getSent())
			}
			starts, _, updates, _ := p.snapshot()
			if len(starts) == 0 || !strings.Contains(starts[0], "status=thinking steps=1") {
				t.Fatalf("expected commentary to feed rich thinking card, got starts=%v updates=%v", starts, updates)
			}
		})
	}
}

func TestProcessCompressEvents_CommentaryOnlyForManualCompression(t *testing.T) {
	enabled := true
	disabled := false
	for _, tc := range []struct {
		name    string
		setting *bool
		auto    bool
		want    int
	}{
		{name: "manual_enabled", setting: &enabled, auto: false, want: 1},
		{name: "auto_enabled", setting: &enabled, auto: true, want: 0},
		{name: "manual_default_nil", setting: nil, auto: false, want: 0},
		{name: "manual_disabled", setting: &disabled, auto: false, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine()
			defer e.cancel()
			e.SetDisplayConfig(DisplayCfg{CommentaryMessages: tc.setting})
			p := &stubPlatformEngine{n: "test"}
			agentSession := newQueuingSession("compress")
			state := &interactiveState{agentSession: agentSession, platform: p}
			session := e.sessions.GetOrCreateActive("test:compress-commentary")
			lockGen, _ := session.TryLock()
			defer session.Unlock(lockGen)
			agentSession.events <- Event{Type: EventCommentary, Content: "Compressing progress"}
			agentSession.events <- Event{Type: EventResult, Done: true}
			unlocked := false
			e.processCompressEvents(state, session, e.sessions, "test:compress-commentary", p, nil, &unlocked, tc.auto, lockGen)
			got := strings.Count(strings.Join(p.getSent(), "\n"), "Compressing progress")
			if got != tc.want {
				t.Fatalf("progress count = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProcessInteractiveEvents_CommentaryOnlyTurnIsNotEmpty(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name         string
		mode         string
		commentary   *bool
		fallbackType EventType
		wantCount    int
		wantEmpty    bool
	}{
		{name: "default_fallback_thinking_enabled", mode: "full", commentary: &yes, wantCount: 1},
		{name: "fallback_text_absent_full", mode: "full", commentary: nil, fallbackType: EventText, wantCount: 1},
		{name: "fallback_text_disabled_full", mode: "full", commentary: &no, fallbackType: EventText, wantCount: 1},
		{name: "fallback_text_absent_quiet", mode: "quiet", commentary: nil, fallbackType: EventText, wantCount: 1},
		{name: "fallback_text_disabled_quiet", mode: "quiet", commentary: &no, fallbackType: EventText, wantCount: 1},
		{name: "fallback_text_enabled_quiet", mode: "quiet", commentary: &yes, fallbackType: EventText, wantCount: 1},
		{name: "default_disabled_quiet_no_text", mode: "quiet", commentary: &no, wantCount: 0, wantEmpty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			e.SetDisplayConfig(DisplayCfg{
				Mode:               tc.mode,
				ToolMessages:       tc.mode == "full",
				CommentaryMessages: tc.commentary,
			})
			session := e.sessions.GetOrCreateActive("test:commentary-only")
			s := newControllableSession("commentary-only")
			state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
			done := make(chan struct{})
			go func() {
				e.processInteractiveEvents(state, session, e.sessions, "test:commentary-only", "m", time.Now(), nil, nil, "ctx", 0)
				close(done)
			}()
			t.Cleanup(func() {
				e.cancel()
				<-done
			})
			s.events <- Event{Type: EventCommentary, FallbackType: tc.fallbackType, Content: "Working"}
			s.events <- Event{Type: EventResult, Done: true}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("turn did not complete")
			}
			sent := strings.Join(p.getSent(), "\n")
			if strings.Count(sent, "Working") != tc.wantCount {
				t.Fatalf("commentary-only turn sent %q, want %d narration(s)", sent, tc.wantCount)
			}
			hasEmpty := strings.Contains(sent, e.i18n.T(MsgEmptyResponse))
			if hasEmpty != tc.wantEmpty {
				t.Fatalf("commentary-only turn empty-response = %v, want %v; sent=%q", hasEmpty, tc.wantEmpty, sent)
			}
		})
	}
}

func TestProcessInteractiveEvents_CommentaryFallbackTextPreservesRichAndQuietLegacy(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name    string
		setting *bool
	}{
		{name: "absent", setting: nil},
		{name: "false", setting: &no},
	} {
		t.Run(tc.name+"/rich_card", func(t *testing.T) {
			p := &stubRichCardSilentPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer func() { _ = e.Stop() }()
			e.SetDisplayConfig(DisplayCfg{
				Mode:               "full",
				CardMode:           "rich",
				ThinkingMessages:   false,
				CommentaryMessages: tc.setting,
				ToolMessages:       true,
			})
			session := e.sessions.GetOrCreateActive("test:rich-fallback-text")
			s := newControllableSession("rich-fallback-text")
			state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx"}
			s.events <- Event{Type: EventCommentary, FallbackType: EventText, Content: "Working"}
			s.events <- Event{Type: EventToolUse, ToolName: "run_command"}
			s.events <- Event{Type: EventText, Content: "Done"}
			s.events <- Event{Type: EventResult, Done: true}
			e.processInteractiveEvents(state, session, e.sessions, "test:rich-fallback-text", "m", time.Now(), nil, nil, "ctx", 0)
			if len(p.getSent()) != 0 {
				t.Fatalf("disabled commentary sent standalone message(s): %v", p.getSent())
			}
			_, _, updates, _ := p.snapshot()
			if len(updates) == 0 || !strings.Contains(updates[len(updates)-1], "Working") || !strings.Contains(updates[len(updates)-1], "Done") {
				t.Fatalf("expected rich card to preserve pre-tool text and final answer, got updates=%v", updates)
			}
		})
	}
}
