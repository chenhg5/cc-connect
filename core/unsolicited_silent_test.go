package core

import (
	"strings"
	"testing"
	"time"
)

// TestResolveUnsolicitedReply_NoReplyMarker covers the NO_REPLY semantics
// applied to background (unsolicited) turns: a bare marker delivers nothing,
// a trailing marker is stripped from otherwise normal content.
func TestResolveUnsolicitedReply_NoReplyMarker(t *testing.T) {
	cases := []struct {
		in         string
		want       string
		wantSilent bool
	}{
		{"NO_REPLY", "", true},
		{"  no_reply\n", "", true},
		{"Done.\nNO_REPLY", "Done.", false},
		{"**NO_REPLY", "", true},
		{"normal reply", "normal reply", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, silent := resolveUnsolicitedReply(tc.in)
		if got != tc.want || silent != tc.wantSilent {
			t.Errorf("resolveUnsolicitedReply(%q) = (%q, %v), want (%q, %v)", tc.in, got, silent, tc.want, tc.wantSilent)
		}
	}
}

// TestUnsolicitedReader_SuppressesBareNoReply is the regression test for
// background turns leaking the literal "NO_REPLY" marker to the platform.
// Before the fix, runUnsolicitedReader forwarded EventResult.Content as-is,
// so a background task notification answered with NO_REPLY was pushed to
// the chat verbatim. A follow-up turn with real content must still be sent,
// and a trailing marker must be stripped from it.
func TestUnsolicitedReader_SuppressesBareNoReply(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newControllableSession("unsol-silent")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	sessions := e.sessions
	session := sessions.GetOrCreateActive("test:ch1:u1")

	state := &interactiveState{
		agentSession:     sess,
		platform:         p,
		replyCtx:         "ctx",
		eventsNeedResync: false,
	}
	iKey := "test:ch1:u1"
	e.interactiveMu.Lock()
	e.interactiveStates[iKey] = state
	e.interactiveMu.Unlock()

	e.startUnsolicitedReader(state, session, sessions, iKey, "")
	defer e.stopUnsolicitedReader(state)

	sess.events <- Event{Type: EventResult, Content: "NO_REPLY", Done: true}
	// Second turn: real content followed by a trailing marker.
	sess.events <- Event{Type: EventResult, Content: "Task finished.\nNO_REPLY", Done: true}

	waitForPlatformSend(p, 1, 5*time.Second)
	// Give the reader a moment to (wrongly) emit anything else.
	time.Sleep(100 * time.Millisecond)
	sent := p.getSent()
	if len(sent) != 1 {
		t.Fatalf("expected exactly 1 delivered message, got %d: %v", len(sent), sent)
	}
	if strings.Contains(sent[0], "NO_REPLY") {
		t.Errorf("NO_REPLY marker leaked to platform: %q", sent[0])
	}
	if !strings.Contains(sent[0], "Task finished.") {
		t.Errorf("real content not delivered, got %q", sent[0])
	}
}

// TestUnsolicitedReader_PartialFlushHonorsNoReply covers the interrupted path:
// a background turn that streamed only the marker and was then cancelled (a
// foreground turn took over the events channel) must deliver nothing, and a
// partial reply with a trailing marker must arrive without it.
func TestUnsolicitedReader_PartialFlushHonorsNoReply(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		wantSent string // "" means nothing may be delivered
	}{
		{name: "bare marker", text: "NO_REPLY"},
		{name: "trailing marker", text: "Task finished.\nNO_REPLY", wantSent: "Task finished."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			sess := newControllableSession("unsol-partial-silent")
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })

			sessions := e.sessions
			session := sessions.GetOrCreateActive("test:ch1:u1")
			state := &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
			e.startUnsolicitedReader(state, session, sessions, "test:ch1:u1", "")

			sess.events <- Event{Type: EventText, Content: tc.text}
			deadline := time.Now().Add(2 * time.Second)
			for len(sess.events) > 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)

			e.stopUnsolicitedReader(state)
			time.Sleep(100 * time.Millisecond)

			sent := p.getSent()
			if tc.wantSent == "" {
				if len(sent) != 0 {
					t.Fatalf("expected nothing delivered, got %v", sent)
				}
				return
			}
			if len(sent) != 1 || !strings.Contains(sent[0], tc.wantSent) || strings.Contains(sent[0], "NO_REPLY") {
				t.Fatalf("expected one message %q without the marker, got %v", tc.wantSent, sent)
			}
		})
	}
}

// TestProcessInteractiveEvents_QuietNonPreviewSeparatesSilentMarkerAcrossToolCalls
// verifies that quiet mode with hidden tool/thinking messages separates text
// segments even on non-preview platforms (such as WeCom), so a trailing
// NO_REPLY segment does not fuse into "...checks.NO_REPLY" and leak to chat.
func TestProcessInteractiveEvents_QuietNonPreviewSeparatesSilentMarkerAcrossToolCalls(t *testing.T) {
	cases := []struct {
		name        string
		segments    []Event
		wantContain string
		forbidSub   string
	}{
		{
			name: "trailing NO_REPLY after hidden tool call is stripped",
			segments: []Event{
				{Type: EventText, Content: "I started the background checks."},
				{Type: EventToolUse, ToolName: "Bash", ToolInput: "echo ok"},
				{Type: EventText, Content: "NO_REPLY"},
				{Type: EventResult, Content: "NO_REPLY", Done: true},
			},
			wantContain: "I started the background checks.",
			forbidSub:   "NO_REPLY",
		},
		{
			name: "chunked trailing NO_REPLY after hidden tool and thinking events is stripped",
			segments: []Event{
				{Type: EventText, Content: "Checking."},
				{Type: EventToolUse, ToolName: "Bash", ToolInput: "echo 1"},
				{Type: EventThinking, Content: "thinking"},
				{Type: EventText, Content: "NO_"},
				{Type: EventText, Content: "REPLY"},
				{Type: EventResult, Content: "NO_REPLY", Done: true},
			},
			wantContain: "Checking.",
			forbidSub:   "NO_REPLY",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "wecom"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.SetDisplayConfig(DisplayCfg{
				Mode:             "quiet",
				CardMode:         "legacy",
				ThinkingMessages: false,
				ToolMessages:     false,
			})

			sessionKey := "wecom:user-quiet-nonpreview-" + tc.name
			session := e.sessions.GetOrCreateActive(sessionKey)
			agentSession := newControllableSession("s-quiet-nonpreview")
			state := &interactiveState{
				agentSession: agentSession,
				platform:     p,
				replyCtx:     "ctx-quiet-nonpreview",
			}
			e.interactiveStates[sessionKey] = state

			for _, ev := range tc.segments {
				agentSession.events <- ev
			}

			e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-quiet", time.Now(), nil, nil, state.replyCtx, 0)

			sent := p.getSent()
			if len(sent) != 1 {
				t.Fatalf("expected 1 sent message, got %d: %v", len(sent), sent)
			}
			if !strings.Contains(sent[0], tc.wantContain) {
				t.Fatalf("sent[0] = %q, want substring %q", sent[0], tc.wantContain)
			}
			if tc.forbidSub != "" && strings.Contains(sent[0], tc.forbidSub) {
				t.Fatalf("sent[0] = %q unexpectedly contained %q", sent[0], tc.forbidSub)
			}
		})
	}
}
