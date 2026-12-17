package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func newUnsolicitedFooterTestEngine(t *testing.T, footerEnabled bool) (*Engine, *stubPlatformEngine, *controllableAgentSession, *Session) {
	t.Helper()
	p := &stubPlatformEngine{n: "test"}
	e, sess, session := startUnsolicitedFooterTestEngine(t, p, footerEnabled)
	return e, p, sess, session
}

func startUnsolicitedFooterTestEngine(t *testing.T, p Platform, footerEnabled bool) (*Engine, *controllableAgentSession, *Session) {
	t.Helper()

	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	workDir := filepath.Join(homeDir, "codes", "cc-connect")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	agent := &stubReplyFooterAgent{
		stubModelModeAgent: stubModelModeAgent{
			model:           "gpt-5.4",
			reasoningEffort: "xhigh",
		},
		workDir: workDir,
		report: &UsageReport{
			Buckets: []UsageBucket{{
				Name: "Rate limit",
				Windows: []UsageWindow{{
					Name:          "Primary",
					UsedPercent:   0,
					WindowSeconds: 18000,
				}},
			}},
		},
	}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetShowContextIndicator(true)
	e.SetShowWorkdirIndicator(true)
	e.SetReplyFooterEnabled(footerEnabled)
	t.Cleanup(func() { _ = e.Stop() })

	sessionKey := "test:unsolicited-footer:u1"
	session := e.sessions.GetOrCreateActive(sessionKey)
	sess := newControllableSession("unsolicited-footer")

	state := &interactiveState{
		agentSession: sess,
		platform:     p,
		replyCtx:     "ctx",
	}
	e.startUnsolicitedReader(state, session, e.sessions, sessionKey, workDir)
	t.Cleanup(func() { e.stopUnsolicitedReader(state) })

	return e, sess, session
}

func TestUnsolicitedFooter_EventResultIncludesFooter(t *testing.T) {
	e, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)

	sess.events <- Event{Type: EventResult, Content: "background task finished", Done: true}

	sent := waitForPlatformSend(p, 1, 5*time.Second)
	if len(sent) != 1 {
		t.Fatalf("sent = %#v, want one final reply", sent)
	}
	want := "background task finished\n\n*gpt-5.4 · xhigh · 100% left · ~/codes/cc-connect*"
	if sent[0] != want {
		t.Fatalf("final reply = %q, want %q", sent[0], want)
	}
	e.replyFooterMu.Lock()
	footerCached := !e.replyFooterUsage.fetchedAt.IsZero()
	e.replyFooterMu.Unlock()
	if !footerCached {
		t.Fatal("expected footer usage lookup to populate the shared cache")
	}
}

func TestUnsolicitedFooter_MissingTurnTokensUsesSessionUsage(t *testing.T) {
	_, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)
	sess.contextUsage = &ContextUsage{UsedTokens: 50_000, ContextWindow: 200_000}

	sess.events <- Event{Type: EventResult, Content: "background task finished", Done: true}

	sent := waitForPlatformSend(p, 1, 5*time.Second)
	if len(sent) != 1 {
		t.Fatalf("sent = %#v, want one final reply", sent)
	}
	want := "background task finished\n\n*gpt-5.4 · xhigh · 75% left · ~/codes/cc-connect*"
	if sent[0] != want {
		t.Fatalf("final reply = %q, want session context fallback %q", sent[0], want)
	}
}

func TestUnsolicitedFooter_StripsAgentMetadataBeforeAppending(t *testing.T) {
	e, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)
	e.SetDisplayConfig(DisplayCfg{HideAgentFooter: true})

	response := "background task finished\n\n" +
		"*claude-opus-4-8[1m] · out 788 · in 442 cw 0 cr 395.1k · ctx 40%*\n" +
		"[ctx: ~42%]"
	sess.events <- Event{Type: EventResult, Content: response, Done: true}

	sent := waitForPlatformSend(p, 1, 5*time.Second)
	if len(sent) != 1 {
		t.Fatalf("sent = %#v, want one final reply", sent)
	}
	want := "background task finished\n\n*[ctx: ~42%] · gpt-5.4 · xhigh · ~/codes/cc-connect*"
	if sent[0] != want {
		t.Fatalf("final reply = %q, want agent metadata replaced by %q", sent[0], want)
	}
}

func TestUnsolicitedFooter_Disabled(t *testing.T) {
	_, p, sess, _ := newUnsolicitedFooterTestEngine(t, false)

	sess.events <- Event{Type: EventResult, Content: "background task finished", Done: true}

	sent := waitForPlatformSend(p, 1, 5*time.Second)
	if len(sent) != 1 {
		t.Fatalf("sent = %#v, want one final reply", sent)
	}
	if sent[0] != "background task finished" {
		t.Fatalf("final reply = %q, want no footer", sent[0])
	}
}

func TestUnsolicitedFooter_DisabledPreservesMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    string
		hide    bool
	}{
		{name: "context marker", content: "background task finished\n\n[ctx: ~42%]", want: "background task finished\n\n[ctx: ~42%]"},
		{name: "context marker with hide enabled", content: "background task finished\n\n[ctx: ~42%]", want: "background task finished\n\n[ctx: ~42%]", hide: true},
		{name: "context marker only", content: "[ctx: ~42%]", want: "[ctx: ~42%]"},
		{name: "agent status line", content: "background task finished\n\n*claude-opus-4-8[1m] · out 788 · in 442 cw 0 cr 395.1k · ctx 40%*", want: "background task finished\n\n*claude-opus-4-8[1m] · out 788 · in 442 cw 0 cr 395.1k · ctx 40%*", hide: true},
		{name: "trailing whitespace", content: "background task finished  \n", want: "background task finished  \n"},
		{name: "trailing NO_REPLY", content: "background task finished\n[ctx: ~42%]\nNO_REPLY", want: "background task finished\n[ctx: ~42%]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, p, sess, _ := newUnsolicitedFooterTestEngine(t, false)
			e.SetDisplayConfig(DisplayCfg{HideAgentFooter: tc.hide})
			sess.events <- Event{Type: EventResult, Content: tc.content, Done: true}
			sent := waitForPlatformSend(p, 1, 5*time.Second)
			if len(sent) != 1 || sent[0] != tc.want {
				t.Fatalf("sent = %#v, want %q", sent, tc.want)
			}
		})
	}
}

func TestUnsolicitedFooter_EmptyFooterPreservesMetadata(t *testing.T) {
	e, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)
	e.SetShowContextIndicator(false)
	e.SetShowWorkdirIndicator(false)
	e.SetDisplayConfig(DisplayCfg{HideAgentFooter: true})
	body := "background task finished\n\n*claude-opus-4-8[1m] · out 788 · in 442 cw 0 cr 395.1k · ctx 40%*\n[ctx: ~42%]"
	sess.events <- Event{Type: EventResult, Content: body, Done: true}
	sent := waitForPlatformSend(p, 1, 5*time.Second)
	if len(sent) != 1 || sent[0] != body {
		t.Fatalf("sent = %#v, want %q", sent, body)
	}
}

func TestUnsolicitedFooter_NonTerminalResultPreservesText(t *testing.T) {
	_, p, sess, session := newUnsolicitedFooterTestEngine(t, true)
	sess.events <- Event{Type: EventText, Content: "partial report"}
	sess.events <- Event{Type: EventResult, Done: false, Content: "not a final response"}
	// This event is a barrier: the reader has finished handling the previous event
	// before it consumes this one, and the tool event itself never sends anything.
	sess.events <- Event{Type: EventToolUse, ToolName: "barrier"}
	deadline := time.Now().Add(5 * time.Second)
	for len(sess.events) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(sess.events) != 0 {
		t.Fatal("reader did not consume non-terminal event")
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("non-terminal event sent %q", sent)
	}
	if history := session.GetHistory(0); len(history) != 0 {
		t.Fatalf("non-terminal event recorded history: %+v", history)
	}
	sess.events <- Event{Type: EventText, Content: " and final report"}
	sess.events <- Event{Type: EventResult, Done: true, Content: "final report"}
	sent := waitForPlatformSend(p, 1, 5*time.Second)
	want := "partial report and final report\n\n*gpt-5.4 · xhigh · 100% left · ~/codes/cc-connect*"
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent = %#v, want %q", sent, want)
	}
	if history := session.GetHistory(0); len(history) != 1 || history[0].Content != "partial report and final report" {
		t.Fatalf("history = %+v, want the complete background reply only", history)
	}
}

func TestUnsolicitedFooter_ReferenceRendering(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TransformLocalReferences path handling assumes Unix separators")
	}
	for _, tc := range []struct {
		name      string
		footer    bool
		empty     bool
		want      string
		hasFooter bool
	}{
		{name: "disabled", footer: false, want: "See 📄 `src/main.go`"},
		{name: "empty", footer: true, empty: true, want: "See 📄 `src/main.go`"},
		{name: "enabled", footer: true, want: "See 📄 `src/main.go`", hasFooter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "feishu"}
			engine, sess, _ := startUnsolicitedFooterTestEngine(t, p, tc.footer)
			baseAgent := engine.agent.(*stubReplyFooterAgent)
			engine.agent = &namedUnsolicitedFooterAgent{stubReplyFooterAgent: baseAgent, name: "codex"}
			if tc.empty {
				engine.SetShowContextIndicator(false)
				engine.SetShowWorkdirIndicator(false)
			}
			engine.SetReferenceConfig(ReferenceRenderCfg{
				NormalizeAgents: []string{"codex"},
				RenderPlatforms: []string{"feishu"},
				DisplayPath:     "relative",
				MarkerStyle:     "emoji",
				EnclosureStyle:  "code",
			})
			input := "See " + filepath.Join(baseAgent.workDir, "src", "main.go")
			sess.events <- Event{Type: EventResult, Content: input, Done: true}
			sent := waitForPlatformSend(p, 1, 5*time.Second)
			if len(sent) != 1 {
				t.Fatalf("sent = %#v, want one message", sent)
			}
			if !tc.hasFooter {
				if sent[0] != tc.want {
					t.Fatalf("sent = %q, want %q", sent[0], tc.want)
				}
				return
			}
			// sendWithErrorForWorkspace renders the combined inline body+footer
			// (matching foreground delivery), so assert the rendered body prefix
			// and footer segments without pinning how reference rendering treats "gpt-5.4".
			wantPrefix := tc.want + "\n\n*"
			if !strings.HasPrefix(sent[0], wantPrefix) || !strings.HasSuffix(sent[0], "*") ||
				strings.Contains(sent[0], baseAgent.workDir) ||
				!strings.Contains(sent[0], "gpt-5.4") ||
				!strings.Contains(sent[0], "xhigh · 100% left · ~/codes/cc-connect") {
				t.Fatalf("sent = %q, want rendered prefix %q with footer", sent[0], wantPrefix)
			}
		})
	}
}

type namedUnsolicitedFooterAgent struct {
	*stubReplyFooterAgent
	name string
}

func (a *namedUnsolicitedFooterAgent) Name() string { return a.name }

type unsolicitedFailurePlatform struct {
	stubPlatformEngine
	mu      sync.Mutex
	calls   []string
	failAt  int
	failErr error
}

func (p *unsolicitedFailurePlatform) Send(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, content)
	if len(p.calls) == p.failAt {
		return p.failErr
	}
	return nil
}

func (p *unsolicitedFailurePlatform) getCalls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

func TestUnsolicitedFooter_SendFailureContinuesLaterChunks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failAt    int
		wantCalls int
		footer    bool
	}{
		{name: "first chunk without footer", failAt: 1, wantCalls: 3},
		{name: "first chunk with footer", failAt: 1, wantCalls: 3, footer: true},
		{name: "middle chunk with footer", failAt: 2, wantCalls: 3, footer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &unsolicitedFailurePlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, failAt: tc.failAt, failErr: errors.New("chunk rejected")}
			_, sess, _ := startUnsolicitedFooterTestEngine(t, p, tc.footer)
			body := strings.Repeat("x", maxPlatformMessageLen*2+100)
			sess.events <- Event{Type: EventResult, Content: body, Done: true}
			deadline := time.Now().Add(5 * time.Second)
			for len(p.getCalls()) < tc.wantCalls && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			calls := p.getCalls()
			if len(calls) != tc.wantCalls {
				t.Fatalf("send calls = %d, want %d", len(calls), tc.wantCalls)
			}
			if tc.footer && !strings.Contains(calls[len(calls)-1], "gpt-5.4") {
				t.Fatalf("last chunk did not carry footer: %q", calls[len(calls)-1])
			}
		})
	}
}

func TestUnsolicitedFooter_SendErrors(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	body := strings.Repeat("x", maxPlatformMessageLen*2+100)
	for _, tc := range []struct {
		name        string
		failures    map[int]error
		wantCalls   int
		wantPartial bool
	}{
		{name: "first failure", failures: map[int]error{1: errors.New("first")}, wantCalls: 3, wantPartial: true},
		{name: "all failures", failures: map[int]error{1: errors.New("first"), 2: errors.New("second"), 3: errors.New("third")}, wantCalls: 3},
		{name: "ambiguous failure", failures: map[int]error{2: ErrMaybeDelivered}, wantCalls: 2, wantPartial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := sendUnsolicitedChunksWithStatusFooter(context.Background(), p, "ctx", body, "", func(Platform, any, string) error {
				calls++
				return tc.failures[calls]
			})
			if calls != tc.wantCalls || err == nil || errors.Is(err, ErrMaybeDelivered) != tc.wantPartial {
				t.Fatalf("calls=%d err=%v, want calls=%d ambiguous=%v", calls, err, tc.wantCalls, tc.wantPartial)
			}
			for _, failure := range tc.failures {
				if failure != nil && !errors.Is(err, failure) {
					t.Fatalf("err=%v does not retain %v", err, failure)
				}
			}
		})
	}
}

func TestUnsolicitedFooter_StructuredFooterSendAfterEarlierFailure(t *testing.T) {
	p := &stubFooterSendingPlatform{}
	firstErr := errors.New("first chunk rejected")
	calls := 0
	body := strings.Repeat("x", maxPlatformMessageLen+100)
	err := sendUnsolicitedChunksWithStatusFooter(context.Background(), p, "ctx", body, "footer", func(Platform, any, string) error {
		calls++
		return firstErr
	})
	if calls != 1 || len(p.footerCalls) != 1 || !errors.Is(err, firstErr) || !errors.Is(err, ErrMaybeDelivered) {
		t.Fatalf("calls=%d footer calls=%d err=%v, want one failed body and a successful final footer", calls, len(p.footerCalls), err)
	}

	p = &stubFooterSendingPlatform{maybeSent: true}
	calls = 0
	err = sendUnsolicitedChunksWithStatusFooter(context.Background(), p, "ctx", body, "footer", func(Platform, any, string) error {
		calls++
		return nil
	})
	if calls != 1 || len(p.footerCalls) != 1 || !errors.Is(err, ErrMaybeDelivered) {
		t.Fatalf("calls=%d footer calls=%d err=%v, want no inline retry of ambiguous footer", calls, len(p.footerCalls), err)
	}
}

func TestUnsolicitedFooter_NoReplyStaysSilent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "bare NO_REPLY", content: "NO_REPLY"},
		{name: "empty", content: ""},
		{name: "context metadata only", content: "[ctx: ~42%]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)

			sess.events <- Event{Type: EventResult, Content: tc.content, Done: true}

			time.Sleep(300 * time.Millisecond)
			if sent := p.getSent(); len(sent) != 0 {
				t.Fatalf("expected silent reply to send nothing, got %v", sent)
			}
		})
	}
}

func TestUnsolicitedFooter_OnlyLastChunkCarriesFooter(t *testing.T) {
	e, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)

	line := strings.Repeat("x", 120) + "\n"
	body := strings.Repeat(line, 3*maxPlatformMessageLen/len(line)+1)
	sess.events <- Event{Type: EventResult, Content: body, Done: true}

	chunks := SplitMessageCodeFenceAware(body, maxPlatformMessageLen)
	if len(chunks) < 2 {
		t.Fatalf("test body produced %d chunk(s), want multiple", len(chunks))
	}
	sent := waitForPlatformSend(p, len(chunks), 5*time.Second)
	if len(sent) != len(chunks) {
		t.Fatalf("sent %d messages, want %d", len(sent), len(chunks))
	}

	wantFooter := appendReplyFooter("chunk", "gpt-5.4 · xhigh · 100% left · ~/codes/cc-connect")
	wantFooter = wantFooter[strings.Index(wantFooter, "\n\n"):]
	for i, chunk := range sent {
		isLast := i == len(sent)-1
		if got := strings.Contains(chunk, wantFooter); got != isLast {
			t.Errorf("chunk %d footer presence = %v, want %v; chunk=%q", i, got, isLast, chunk)
		}
		if isLast && !strings.HasSuffix(chunk, wantFooter) {
			t.Errorf("final chunk does not end with footer: %q", chunk)
		}
	}
	e.replyFooterMu.Lock()
	footerCached := !e.replyFooterUsage.fetchedAt.IsZero()
	e.replyFooterMu.Unlock()
	if !footerCached {
		t.Fatal("expected footer usage lookup to populate the shared cache")
	}
}

func TestUnsolicitedFooter_InlineFooterStaysWithinMessageLimit(t *testing.T) {
	_, p, sess, _ := newUnsolicitedFooterTestEngine(t, true)

	body := strings.Repeat("界", maxPlatformMessageLen)
	sess.events <- Event{Type: EventResult, Content: body, Done: true}

	sent := waitForPlatformSend(p, 2, 5*time.Second)
	if len(sent) != 2 {
		t.Fatalf("sent %d messages, want two length-bounded messages", len(sent))
	}
	footer := "gpt-5.4 · xhigh · 100% left · ~/codes/cc-connect"
	for i, message := range sent {
		if got := utf8.RuneCountInString(message); got > maxPlatformMessageLen {
			t.Errorf("message %d has %d runes, limit %d", i, got, maxPlatformMessageLen)
		}
		hasFooter := strings.Contains(message, footer)
		if hasFooter != (i == len(sent)-1) {
			t.Errorf("message %d footer presence = %v", i, hasFooter)
		}
	}
	lastBody := strings.TrimSuffix(sent[len(sent)-1], "\n\n*"+footer+"*")
	if got := sent[0] + lastBody; got != body {
		t.Fatal("length-bounded chunks did not preserve the response body")
	}
}

func TestUnsolicitedFooter_InlineSplitSendFailureIsReported(t *testing.T) {
	_, p, _, _ := newUnsolicitedFooterTestEngine(t, true)
	sendErr := errors.New("send failed")
	sends := 0
	send := func(Platform, any, string) error {
		sends++
		if sends == 2 {
			return sendErr
		}
		return nil
	}

	body := strings.Repeat("界", maxPlatformMessageLen)
	footer := "gpt-5.4 · xhigh · 100% left · ~/codes/cc-connect"
	err := sendChunksWithStatusFooterErr(context.Background(), p, "ctx", body, footer, send)
	if !errors.Is(err, ErrMaybeDelivered) {
		t.Fatalf("err = %v, want ErrMaybeDelivered for a partially delivered reply", err)
	}
	if sends != 2 {
		t.Fatalf("send calls = %d, want 2", sends)
	}
}
