package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestSessionPicker_ClickKeepsTargetAfterListReorders(t *testing.T) {
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	a := &stubListAgent{sessions: []AgentSessionInfo{
		{ID: "first-id", Summary: "first task"},
		{ID: "target-id", Summary: "wanted task"},
	}}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:user"
	trackSessionCommandFixtures(e.sessions, key, a.Name(), a.sessions)
	e.ReceiveMessage(p, &Message{SessionKey: key, UserID: "user", Platform: p.Name(), Content: "/list"})
	if len(p.repliedCards) != 1 {
		t.Fatalf("list cards = %d, want 1", len(p.repliedCards))
	}
	var action string
	for _, element := range p.repliedCards[0].Elements {
		if item, ok := element.(CardListItem); ok && strings.Contains(item.Text, "wanted task") {
			action = item.BtnValue
		}
	}
	if action == "" {
		t.Fatal("wanted task has no action")
	}
	// Another task arrives before the user taps the older card. Its custom
	// name also happens to equal the original target's ID.
	a.sessions = append([]AgentSessionInfo{{ID: "new-id", Summary: "new task"}}, a.sessions...)
	trackSessionCommandFixtures(e.sessions, key, a.Name(), a.sessions)
	e.sessions.SetSessionName("new-id", "target-id")
	e.handleCardNavForUser(action, key, "user")
	if got := e.sessions.GetOrCreateActive(key).GetAgentSessionID(); got != "target-id" {
		t.Fatalf("tapped wanted task, activated %q (action=%q)", got, action)
	}
	// Manual numeric switches remain compatible with the current list.
	e.cmdSwitch(p, &Message{SessionKey: key}, []string{"1"})
	if got := e.sessions.GetOrCreateActive(key).GetAgentSessionID(); got != "new-id" {
		t.Fatalf("manual numeric switch activated %q", got)
	}
}

func TestSessionPicker_PageUsesFullIDs(t *testing.T) {
	a := &stubListAgent{}
	for i := range 25 {
		a.sessions = append(a.sessions, AgentSessionInfo{ID: fmt.Sprintf("session-%02d", i), Summary: "task"})
	}
	e := NewEngine("test", a, nil, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	trackSessionCommandFixtures(e.sessions, "test:user", a.Name(), a.sessions)
	card, err := e.renderListCard("test:user", 2)
	if err != nil {
		t.Fatal(err)
	}
	i := 20
	for _, element := range card.Elements {
		if item, ok := element.(CardListItem); ok {
			if want := "act:/switch " + sessionPickerQuery(e.sessions, fmt.Sprintf("session-%02d", i)); item.BtnValue != want {
				t.Fatalf("page 2 action = %q, want %q", item.BtnValue, want)
			}
			i++
		}
	}
	if i != 25 {
		t.Fatalf("page 2 ended at %d, want 25", i)
	}
}

func TestSessionPicker_ExplicitIDNeverFallsBackToNameIndexOrPrefix(t *testing.T) {
	e := newTestEngine()
	candidates := []AgentSessionInfo{{ID: "other"}, {ID: "2"}, {ID: "2-longer"}, {ID: localSessionPrefix + "s1"}, {ID: "s1"}}
	e.sessions.SetSessionName("other", "2")
	for _, id := range []string{"2", "s1", localSessionPrefix + "s1"} {
		if got := e.matchSession(candidates, e.sessions, sessionPickerQuery(e.sessions, id)); got == nil || got.ID != id {
			t.Fatalf("explicit %q resolved to %+v", id, got)
		}
	}
	if got := e.matchSession(candidates, e.sessions, sessionPickerQuery(e.sessions, "2-long")); got != nil {
		t.Fatalf("missing exact ID fell back to a prefix: %+v", got)
	}
	if got := e.matchSession(candidates, e.sessions, "1"); got == nil || got.ID != "other" {
		t.Fatalf("bare numeric index changed: %+v", got)
	}
}

func TestSessionPicker_InlineButtonsSwitchSession(t *testing.T) {
	p := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "inline"}}
	a := &stubListAgent{}
	for i := range 25 {
		a.sessions = append(a.sessions, AgentSessionInfo{ID: fmt.Sprintf("session-%02d", i), Summary: fmt.Sprintf("task %02d", i)})
	}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:user"
	trackSessionCommandFixtures(e.sessions, key, a.Name(), a.sessions)

	e.ReceiveMessage(p, &Message{SessionKey: key, UserID: "user", Platform: p.Name(), Content: "/list"})
	if len(p.buttonRows) != listPageSize+1 {
		t.Fatalf("page 1 button rows = %d, want %d", len(p.buttonRows), listPageSize+1)
	}
	first := p.buttonRows[0][0]
	wantFirst := "cmd:/switch " + sessionPickerQuery(e.sessions, "session-00")
	if first.Data != wantFirst {
		t.Fatalf("first button data = %q, want %q", first.Data, wantFirst)
	}
	if len(first.Data) > 64 {
		t.Fatalf("button callback data = %d bytes, want <= 64", len(first.Data))
	}
	if !strings.Contains(p.buttonContent, e.i18n.T(MsgListButtonHint)) {
		t.Fatalf("inline list hint missing: %s", p.buttonContent)
	}
	nav := p.buttonRows[len(p.buttonRows)-1]
	if len(nav) != 1 || nav[0].Data != "cmd:/list 2" {
		t.Fatalf("page 1 nav row = %+v", nav)
	}

	// Pressing the button runs the same /switch path as typing the command.
	e.ReceiveMessage(p, &Message{SessionKey: key, UserID: "user", Platform: p.Name(), Content: strings.TrimPrefix(first.Data, "cmd:")})
	if got := e.sessions.GetOrCreateActive(key).GetAgentSessionID(); got != "session-00" {
		t.Fatalf("button switched to %q, want session-00", got)
	}

	p.buttonRows = nil
	p.buttonContent = ""
	e.ReceiveMessage(p, &Message{SessionKey: key, UserID: "user", Platform: p.Name(), Content: "/list 2"})
	if len(p.buttonRows) != 6 {
		t.Fatalf("page 2 button rows = %d, want 6", len(p.buttonRows))
	}
	if got, want := p.buttonRows[0][0].Data, "cmd:/switch "+sessionPickerQuery(e.sessions, "session-20"); got != want {
		t.Fatalf("page 2 first button = %q, want %q", got, want)
	}
	nav = p.buttonRows[len(p.buttonRows)-1]
	if len(nav) != 1 || nav[0].Data != "cmd:/list 1" {
		t.Fatalf("page 2 nav row = %+v", nav)
	}
}
