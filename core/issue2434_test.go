package core

import (
	"strings"
	"testing"
	"time"
)

// A standalone marker in the last assistant segment must not attach to the
// previous narration and become visible to the user.
func TestIssue2434_StandaloneNoReplyAfterNarration(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	key := "test:issue2434"
	session := e.sessions.GetOrCreateActive(key)
	agentSession := newControllableSession("issue2434")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state
	agentSession.events <- Event{Type: EventText, Content: "I started the background checks."}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, key, "m-issue2434", time.Now(), nil, nil, state.replyCtx, 0)
	joined := strings.Join(p.getSent(), "\n")
	if !strings.Contains(joined, "I started the background checks.") {
		t.Fatalf("visible narration was lost: %q", joined)
	}
	if strings.Contains(joined, "NO_REPLY") {
		t.Fatalf("standalone silent marker leaked into chat: %q", joined)
	}
}

func TestIssue2434_QuotedNoReplyAcrossTextEvents(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	key := "test:issue2434-quoted"
	session := e.sessions.GetOrCreateActive(key)
	agentSession := newControllableSession("issue2434-quoted")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state
	agentSession.events <- Event{Type: EventText, Content: "The token \""}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventText, Content: "\" is reserved."}
	agentSession.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, key, "m-issue2434-quoted", time.Now(), nil, nil, state.replyCtx, 0)
	if joined := strings.Join(p.getSent(), "\n"); !strings.Contains(joined, "The token \"NO_REPLY\" is reserved.") {
		t.Fatalf("quoted marker was lost: %q", joined)
	}
}
