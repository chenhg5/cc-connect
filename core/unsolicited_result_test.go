package core

import (
	"slices"
	"testing"
	"time"
)

func TestInteractiveEventsDoesNotSettleWithUnsolicitedResult(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()
	e.SetDisplayConfig(DisplayCfg{Mode: "quiet"})

	key := "test:channel:user"
	session := e.sessions.GetOrCreateActive(key)
	as := newControllableSession("session")
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state

	as.events <- Event{Type: EventResult, Done: true, Content: "background answer",
		Metadata: map[string]any{"unsolicited_result": true}}
	as.events <- Event{Type: EventResult, Done: true, Content: "foreground answer"}
	e.processInteractiveEvents(state, session, e.sessions, key, "msg", time.Now(), nil, nil, state.replyCtx, 0)

	if got := p.getSent(); !slices.Equal(got, []string{"background answer", "foreground answer"}) {
		t.Fatalf("sent = %q, want separate background and foreground delivery", got)
	}
	if got := session.GetHistory(0); len(got) != 1 || got[0].Content != "foreground answer" {
		t.Fatalf("history = %#v, want only foreground answer", got)
	}
}
