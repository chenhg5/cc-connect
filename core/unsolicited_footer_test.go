package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func newUnsolicitedFooterTestEngine(t *testing.T, footerEnabled bool) (*Engine, *stubPlatformEngine, *controllableAgentSession, *Session) {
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
	p := &stubPlatformEngine{n: "test"}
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

	return e, p, sess, session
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
