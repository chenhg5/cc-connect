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
