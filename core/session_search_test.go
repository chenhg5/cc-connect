package core

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestSearchCommandSessions_HistoryScopeAndMetadata(t *testing.T) {
	sm := NewSessionManager("")
	ours := sm.NewSession("ours", "summary")
	ours.SetAgentSessionID("owned", "stub")
	ours.AddHistory("user", "设计数据库：POSTGRES connection pool")
	other := sm.NewSession("other", "other")
	other.SetAgentSessionID("not-ours", "stub")
	other.AddHistory("user", "private POSTGRES password")
	sm.SetSessionName("owned", "custom title")
	candidates := []AgentSessionInfo{{ID: "owned", Summary: "original topic"}, {ID: "not-ours", Summary: "other topic"}}
	for _, query := range []string{"postgres", "数据库", "custom", "original", "owned"} {
		t.Run(query, func(t *testing.T) {
			results := searchCommandSessions(candidates, sm, "ours", query)
			if len(results) != 1 || results[0].id != "owned" {
				t.Fatalf("query %q: %+v", query, results)
			}
			if strings.Contains(results[0].snippet, "password") {
				t.Fatal("another conversation's history leaked")
			}
		})
	}
}

func TestCmdSearch_LocalAndHiddenSessions(t *testing.T) {
	a := &stubListAgent{sessions: []AgentSessionInfo{{ID: "hidden", Summary: "needle"}}}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	hidden := e.sessions.NewSession("ours", "scheduled")
	hidden.SetAgentSessionID("hidden", "stub")
	hidden.HiddenFromList = true
	local := e.sessions.NewSession("ours", "draft needle")
	e.cmdSearch(p, &Message{SessionKey: "ours"}, []string{"needle"})
	text := strings.Join(p.getSent(), "\n")
	if !strings.Contains(text, "/switch "+sessionPickerQuery(e.sessions, localSessionPrefix+local.ID)) || strings.Contains(text, "/switch "+sessionPickerQuery(e.sessions, "hidden")) {
		t.Fatalf("visible search results: %s", text)
	}
	p.clearSent()
	e.cmdSearch(p, &Message{SessionKey: "ours"}, []string{"  "})
	if got := p.getSent(); len(got) != 1 || got[0] != e.i18n.T(MsgSearchUsage) {
		t.Fatalf("blank search must show usage: %v", got)
	}
}

func TestCmdSearch_StableButtonsAndResultLimit(t *testing.T) {
	a := &stubListAgent{}
	for i := range 25 {
		a.sessions = append(a.sessions, AgentSessionInfo{ID: fmt.Sprintf("session-%02d", i), Summary: "needle"})
	}
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "card"}}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	trackSessionCommandFixtures(e.sessions, "ours", a.Name(), a.sessions)
	e.cmdSearch(p, &Message{SessionKey: "ours"}, []string{"needle"})
	if len(p.repliedCards) != 1 {
		t.Fatalf("cards: %d", len(p.repliedCards))
	}
	items := 0
	for _, element := range p.repliedCards[0].Elements {
		if item, ok := element.(CardListItem); ok {
			if item.BtnValue != "act:/switch "+sessionPickerQuery(e.sessions, fmt.Sprintf("session-%02d", items)) {
				t.Fatalf("unstable search action: %s", item.BtnValue)
			}
			items++
		}
	}
	if items != maxSessionSearchResults || !strings.Contains(p.repliedCards[0].RenderText(), "20 of 25") {
		t.Fatalf("result limit not visible: %s", p.repliedCards[0].RenderText())
	}

	inline := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "inline"}}
	e.cmdSearch(inline, &Message{SessionKey: "ours"}, []string{"session-01"})
	if len(inline.buttonRows) != 1 || inline.buttonRows[0][0].Data != "cmd:/switch "+sessionPickerQuery(e.sessions, "session-01") {
		t.Fatalf("inline results: %+v", inline.buttonRows)
	}
}

func TestSessionSearchSnippet_UnicodeAndBounded(t *testing.T) {
	s := &Session{}
	s.AddHistory("assistant", strings.Repeat("前", 100)+"数据库\n连接"+strings.Repeat("后", 100))
	got := s.searchHistory("数据库")
	if !strings.Contains(got, "数据库 连接") || len([]rune(got)) > 83 || strings.Contains(got, "\n") {
		t.Fatalf("snippet = %q", got)
	}
}

type searchFailingListAgent struct{ stubAgent }

func (*searchFailingListAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, fmt.Errorf("backend unavailable")
}

func TestCmdSearch_ListErrorIsVisible(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &searchFailingListAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.cmdSearch(p, &Message{SessionKey: "ours"}, []string{"needle"})
	if text := strings.Join(p.getSent(), "\n"); !strings.Contains(text, "Search error") || !strings.Contains(text, "backend unavailable") {
		t.Fatalf("search error: %s", text)
	}
}

func TestCmdSearch_CardRestoresLocalDraftAndRefusesHiddenSession(t *testing.T) {
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "card"}}
	e := NewEngine("test", &stubListAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	first := e.sessions.NewSession("ours", "needle draft")
	first.AddHistory("user", "draft details")
	e.sessions.NewSession("ours", "other draft")
	e.cmdSearch(p, &Message{SessionKey: "ours"}, []string{"needle"})
	item := p.repliedCards[0].Elements[0].(CardListItem)
	if item.BtnValue != "act:/switch "+sessionPickerQuery(e.sessions, localSessionPrefix+first.ID) {
		t.Fatalf("local callback: %s", item.BtnValue)
	}
	// A new item arriving after the result must not change the target.
	e.sessions.NewSession("ours", "later draft")
	e.executeCardAction("/switch", sessionPickerQuery(e.sessions, localSessionPrefix+first.ID), "ours")
	if got := e.sessions.GetOrCreateActive("ours"); got != first || got.HistoryLen() != 1 {
		t.Fatal("card did not restore the original local draft")
	}
	first.HiddenFromList = true
	current := e.sessions.NewSession("ours", "current")
	e.executeCardAction("/switch", sessionPickerQuery(e.sessions, localSessionPrefix+first.ID), "ours")
	if e.sessions.GetOrCreateActive("ours") != current {
		t.Fatal("stale callback switched to a now-hidden session")
	}
}

func TestCmdSearch_LocalizedResultFormats(t *testing.T) {
	for _, lang := range []Language{LangEnglish, LangChinese, LangTraditionalChinese, LangJapanese, LangSpanish} {
		t.Run(string(lang), func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			a := &stubListAgent{sessions: []AgentSessionInfo{{ID: "result-id", Summary: "needle"}}}
			e := NewEngine("test", a, []Platform{p}, "", lang)
			trackSessionCommandFixtures(e.sessions, "ours", a.Name(), a.sessions)
			t.Cleanup(func() { _ = e.Stop() })
			e.cmdSearch(p, &Message{SessionKey: "ours"}, []string{"needle"})
			if got := strings.Join(p.getSent(), "\n"); strings.Contains(got, "%!") || !strings.Contains(got, "/switch "+sessionPickerQuery(e.sessions, "result-id")) {
				t.Fatalf("localized results: %s", got)
			}
		})
	}
}

func TestCmdSearch_NumericIDCannotBeMistakenForListPosition(t *testing.T) {
	a := &stubListAgent{sessions: []AgentSessionInfo{{ID: "other", Summary: "other"}, {ID: "1", Summary: "needle"}}}
	p := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	msg := &Message{SessionKey: "ours"}
	trackSessionCommandFixtures(e.sessions, msg.SessionKey, a.Name(), a.sessions)
	e.cmdSearch(p, msg, []string{"needle"})
	if len(p.buttonRows) != 1 || len(p.buttonRows[0]) != 1 {
		t.Fatalf("numeric search buttons: %+v", p.buttonRows)
	}
	if p.buttonRows[0][0].Data != "cmd:/switch "+sessionPickerQuery(e.sessions, "1") {
		t.Fatalf("numeric target: %+v", p.buttonRows)
	}
	e.cmdSwitch(p, msg, []string{sessionPickerQuery(e.sessions, "1")})
	if got := e.sessions.GetOrCreateActive("ours").GetAgentSessionID(); got != "1" {
		t.Fatalf("numeric search target activated %q", got)
	}
}
