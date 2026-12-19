package core

import (
	"context"
	"errors"
	"fmt"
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
	e.taskStatuses.TransitionForActor(key, "m1", "user", TaskReceived)
	e.taskStatuses.Transition(key, "m1", TaskRunning)
	state := &interactiveState{
		agentSession:          s,
		platform:              p,
		replyCtx:              "ctx",
		currentTaskSessionKey: key,
	}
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

type faultInjectMidTurnPlatform struct {
	stubPlatformEngine
	failErrs   map[int]error
	defaultErr error
	sendCalls  int
	attempted  chan int
}

func newFaultInjectMidTurnPlatform(failErrs map[int]error, defaultErr error) *faultInjectMidTurnPlatform {
	return &faultInjectMidTurnPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "plain"},
		failErrs:           failErrs,
		defaultErr:         defaultErr,
		attempted:          make(chan int, 32),
	}
}

func (p *faultInjectMidTurnPlatform) recordSend(content string) error {
	p.mu.Lock()
	p.sendCalls++
	call := p.sendCalls
	err := p.defaultErr
	if specific, ok := p.failErrs[call]; ok {
		err = specific
	}
	if err == nil {
		p.sent = append(p.sent, content)
	}
	p.mu.Unlock()
	select {
	case p.attempted <- call:
	default:
	}
	return err
}

func (p *faultInjectMidTurnPlatform) Reply(_ context.Context, _ any, content string) error {
	return p.recordSend(content)
}

func (p *faultInjectMidTurnPlatform) Send(_ context.Context, _ any, content string) error {
	return p.recordSend(content)
}

func (p *faultInjectMidTurnPlatform) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sendCalls
}

func (p *faultInjectMidTurnPlatform) waitAttempt(t *testing.T, want int) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		if p.calls() >= want {
			return
		}
		select {
		case <-p.attempted:
		case <-deadline:
			t.Fatalf("timed out waiting for send attempt #%d (got %d)", want, p.calls())
		}
	}
}

func TestMidTurnTextIdleFlush_DefiniteSendFailureKeepsUnsentSegmentForFinalFallback(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string
		toolMessages   bool
		idleAttempt    int
		resultAttempt  int
		failCalls      map[int]error
		wantExactCount int
	}{
		{
			name:           "quiet",
			mode:           "quiet",
			toolMessages:   false,
			idleAttempt:    1,
			failCalls:      map[int]error{1: errors.New("transient send failure")},
			wantExactCount: 1,
		},
		{
			name:          "compact",
			mode:          "compact",
			toolMessages:  false,
			idleAttempt:   1,
			resultAttempt: 2,
			failCalls: map[int]error{
				1: errors.New("transient idle failure"),
				2: errors.New("transient tool-result failure"),
			},
			wantExactCount: 1,
		},
		{
			name:          "full",
			mode:          "full",
			toolMessages:  true,
			idleAttempt:   2, // #1 is EventToolUse progress, #2 is idle flush
			resultAttempt: 3, // #3 is EventToolResult pre-result flush, #4 is tool result, #5 is final reply
			failCalls: map[int]error{
				2: errors.New("transient idle failure"),
				3: errors.New("transient tool-result failure"),
			},
			wantExactCount: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newFaultInjectMidTurnPlatform(tc.failCalls, nil)
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.SetDisplayConfig(DisplayCfg{
				Mode:         tc.mode,
				CardMode:     "legacy",
				ToolMessages: tc.toolMessages,
			})
			e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
			e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

			key := "plain:definite-fail:" + tc.name
			s, done := startInteractiveTurn(t, e, p, key)
			s.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "auth"}
			s.events <- Event{Type: EventText, Content: "Please authorize via link"}

			p.waitAttempt(t, tc.idleAttempt)
			if tc.mode != "full" {
				if got := p.getSent(); len(got) != 0 {
					t.Fatalf("unexpected delivered message on failed flush: %#v", got)
				}
			}

			s.events <- Event{Type: EventToolResult, ToolName: "run_command", ToolStatus: "completed"}
			if tc.resultAttempt > 0 {
				p.waitAttempt(t, tc.resultAttempt)
			}
			s.events <- Event{Type: EventText, Content: "\n\nLink expired."}
			s.events <- Event{Type: EventResult, Content: "Link expired.", Done: true}
			waitTurnDone(t, done)

			got := p.getSent()
			want := "Please authorize via link\n\nLink expired."
			if len(got) != tc.wantExactCount || got[len(got)-1] != want {
				t.Fatalf("sent = %#v, want %d messages ending with %q", got, tc.wantExactCount, want)
			}
			status, ok := e.taskStatuses.Get(key, "m1")
			if !ok || status.Phase != TaskCompleted || status.Delivery != DeliveryDelivered {
				t.Fatalf("task status = %+v (ok=%v), want completed/delivered", status, ok)
			}
		})
	}
}

func TestMidTurnTextIdleFlush_PermanentSendFailureClassifiesDeliveryFailed(t *testing.T) {
	p := newFaultInjectMidTurnPlatform(nil, errors.New("platform down"))
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
	e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
	e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

	const key = "plain:perm-fail"
	s, done := startInteractiveTurn(t, e, p, key)
	s.events <- Event{Type: EventText, Content: "Only message"}

	p.waitAttempt(t, 1)
	s.events <- Event{Type: EventResult, Content: "Only message", Done: true}
	waitTurnDone(t, done)

	if calls := p.calls(); calls != 2 {
		t.Fatalf("sendCalls = %d, want 2 (1 idle attempt + 1 final fallback)", calls)
	}
	status, ok := e.taskStatuses.Get(key, "m1")
	if !ok || status.Delivery != DeliveryFailed {
		t.Fatalf("task status = %+v (ok=%v), want DeliveryFailed", status, ok)
	}
}

func TestMidTurnTextIdleFlush_AmbiguousSendFailureDoesNotRetryAndClassifiesUnknown(t *testing.T) {
	t.Run("no_trailing_text", func(t *testing.T) {
		p := newFaultInjectMidTurnPlatform(map[int]error{
			1: fmt.Errorf("gateway timeout: %w", ErrMaybeDelivered),
		}, nil)
		e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
		t.Cleanup(func() { _ = e.Stop() })
		e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
		e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
		e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

		const key = "plain:ambig-only"
		s, done := startInteractiveTurn(t, e, p, key)
		s.events <- Event{Type: EventText, Content: "Please authorize via link"}

		p.waitAttempt(t, 1)
		s.events <- Event{Type: EventResult, Content: "Please authorize via link", Done: true}
		waitTurnDone(t, done)

		if calls := p.calls(); calls != 1 {
			t.Fatalf("sendCalls = %d, want 1 (must not retry ambiguous delivery)", calls)
		}
		if got := p.getSent(); len(got) != 0 {
			t.Fatalf("sent = %#v, want 0", got)
		}
		status, ok := e.taskStatuses.Get(key, "m1")
		if !ok || status.Delivery != DeliveryUnknown {
			t.Fatalf("task status = %+v (ok=%v), want DeliveryUnknown", status, ok)
		}
	})

	t.Run("with_trailing_text", func(t *testing.T) {
		p := newFaultInjectMidTurnPlatform(map[int]error{
			1: fmt.Errorf("gateway timeout: %w", ErrMaybeDelivered),
		}, nil)
		e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
		t.Cleanup(func() { _ = e.Stop() })
		e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
		e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
		e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

		const key = "plain:ambig-trailing"
		s, done := startInteractiveTurn(t, e, p, key)
		s.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "auth"}
		s.events <- Event{Type: EventText, Content: "Please authorize via link"}

		p.waitAttempt(t, 1)
		s.events <- Event{Type: EventToolResult, ToolName: "run_command", ToolStatus: "completed"}
		s.events <- Event{Type: EventText, Content: "\n\nLink expired."}
		s.events <- Event{Type: EventResult, Done: true}
		waitTurnDone(t, done)

		if calls := p.calls(); calls != 2 {
			t.Fatalf("sendCalls = %d, want 2", calls)
		}
		if got := p.getSent(); len(got) != 1 || got[0] != "Link expired." {
			t.Fatalf("sent = %#v, want [Link expired.]", got)
		}
		status, ok := e.taskStatuses.Get(key, "m1")
		if !ok || status.Delivery != DeliveryUnknown {
			t.Fatalf("task status = %+v (ok=%v), want DeliveryUnknown", status, ok)
		}
	})
}

func TestMidTurnTextIdleFlush_PartialMultiChunkFailureKeepsOnlyUnsentSuffix(t *testing.T) {
	firstChunk := strings.Repeat("A", maxPlatformMessageLen)
	twoChunkBody := firstChunk + "\nSECOND_CHUNK"

	t.Run("second_chunk_definite_failure", func(t *testing.T) {
		p := newFaultInjectMidTurnPlatform(map[int]error{
			2: errors.New("rate limit"),
		}, nil)
		e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
		t.Cleanup(func() { _ = e.Stop() })
		e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
		e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
		e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

		const key = "plain:partial-def"
		s, done := startInteractiveTurn(t, e, p, key)
		s.events <- Event{Type: EventText, Content: twoChunkBody}

		p.waitAttempt(t, 2)
		s.events <- Event{Type: EventText, Content: "\nTAIL"}
		s.events <- Event{Type: EventResult, Done: true}
		waitTurnDone(t, done)

		got := p.getSent()
		if len(got) != 2 || got[0] != firstChunk || got[1] != "SECOND_CHUNK\nTAIL" {
			t.Fatalf("sent = %#v (lens %d), want [firstChunk, SECOND_CHUNK\\nTAIL]", got, len(got))
		}
		status, ok := e.taskStatuses.Get(key, "m1")
		if !ok || status.Delivery != DeliveryUnknown {
			t.Fatalf("task status = %+v (ok=%v), want DeliveryUnknown", status, ok)
		}
	})

	t.Run("first_chunk_ambiguous_failure", func(t *testing.T) {
		p := newFaultInjectMidTurnPlatform(map[int]error{
			1: fmt.Errorf("uncertain: %w", ErrMaybeDelivered),
		}, nil)
		e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
		t.Cleanup(func() { _ = e.Stop() })
		e.SetDisplayConfig(DisplayCfg{Mode: "quiet", CardMode: "legacy"})
		e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: false})
		e.SetMidTurnTextIdleFlush(30 * time.Millisecond)

		const key = "plain:partial-ambig"
		s, done := startInteractiveTurn(t, e, p, key)
		s.events <- Event{Type: EventText, Content: twoChunkBody}

		p.waitAttempt(t, 1)
		s.events <- Event{Type: EventResult, Done: true}
		waitTurnDone(t, done)

		if calls := p.calls(); calls != 2 {
			t.Fatalf("sendCalls = %d, want 2", calls)
		}
		got := p.getSent()
		if len(got) != 1 || got[0] != "SECOND_CHUNK" {
			t.Fatalf("sent = %#v, want [SECOND_CHUNK]", got)
		}
		status, ok := e.taskStatuses.Get(key, "m1")
		if !ok || status.Delivery != DeliveryUnknown {
			t.Fatalf("task status = %+v (ok=%v), want DeliveryUnknown", status, ok)
		}
	})
}
