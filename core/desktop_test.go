package core

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDesktopMatchRejectsDuplicateShortCodes(t *testing.T) {
	list := []DesktopSession{{ID: "1-1234567890"}, {ID: "2-1234567890"}}
	if _, ok := desktopMatch(list, "1234567890"); ok {
		t.Fatal("ambiguous suffix")
	}
	if s, ok := desktopMatch(list, "2-1234567890"); !ok || s.ID != list[1].ID {
		t.Fatal("full id must resolve")
	}
}

func TestDesktopListFiltersAndBounds(t *testing.T) {
	e := &Engine{i18n: NewI18n(LangEnglish)}
	list, _ := (&desktopTestAgent{}).DesktopSessions(context.Background(), false)
	if s := e.desktopList(list, "live", nil); strings.Contains(s, "idle task") || !strings.Contains(s, "runner") {
		t.Fatal(s)
	}
	if s := e.desktopList(list, "find", []string{"PROJECT"}); strings.Contains(s, "idle task") || !strings.Contains(s, "runner") {
		t.Fatal(s)
	}
	if s := e.desktopList(list, "list", []string{"999999999"}); s != e.i18n.T(MsgDesktopEmpty) {
		t.Fatal(s)
	}
}

type desktopCardsStub struct {
	desktopTestPlatform
	handler func(DesktopClick) *Card
	ref     DesktopCardRef
	card    *Card
	fail    bool
}

func (p *desktopCardsStub) SetDesktopCardHandler(h func(DesktopClick) *Card) { p.handler = h }
func (p *desktopCardsStub) SendDesktopCard(ctx context.Context, rc any, c *Card) (DesktopCardRef, error) {
	if p.fail {
		return DesktopCardRef{}, errors.New("unavailable")
	}
	p.ref = DesktopCardRef{"chat", rand.Text()}
	p.card = c
	return p.ref, p.Send(ctx, rc, c.RenderText())
}

type desktopGuardAgent struct {
	desktopTestAgent
	replaced           atomic.Bool
	steers, interrupts atomic.Int32
}

func (a *desktopGuardAgent) DesktopRead(ctx context.Context, id string, archived bool, n int) (DesktopTurn, error) {
	t, err := a.desktopTestAgent.DesktopRead(ctx, id, archived, n)
	if a.replaced.Load() {
		t.ID = "replacement"
	}
	return t, err
}

func (a *desktopGuardAgent) DesktopSteer(ctx context.Context, id, turn, text string, imgs []ImageAttachment) error {
	a.steers.Add(1)
	return a.desktopTestAgent.DesktopSteer(ctx, id, turn, text, imgs)
}

func (a *desktopGuardAgent) DesktopInterrupt(ctx context.Context, id, turn string) error {
	a.interrupts.Add(1)
	return a.desktopTestAgent.DesktopInterrupt(ctx, id, turn)
}

func desktopCardJourney(t *testing.T) (*desktopCardsStub, *desktopGuardAgent, func(string)) {
	t.Helper()
	p := &desktopCardsStub{}
	p.n = "private"
	a := &desktopGuardAgent{}
	e := NewEngine("project", a, []Platform{p}, t.TempDir()+"/s.json", LangEnglish)
	e.initPlatformCapabilities(p)
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, a, func(text string) {
		m := &Message{SessionKey: "private:chat:owner", Platform: p.Name(), UserID: "owner", ReplyCtx: "private", Content: text}
		if text == "fix layout" {
			m.Images = []ImageAttachment{{Data: []byte("image")}}
		}
		e.ReceiveMessage(p, m)
	}
}

func (p *desktopCardsStub) choice(t *testing.T, label string) DesktopClick {
	t.Helper()
	var token string
	for _, element := range p.card.Elements {
		switch row := element.(type) {
		case CardActions:
			for _, btn := range row.Buttons {
				if btn.Text == label {
					token = btn.Value
				}
			}
		case CardListItem:
			if strings.Contains(row.Text, label) {
				token = row.BtnValue
			}
		}
	}
	if !strings.HasPrefix(token, "pc:") {
		t.Fatalf("missing %q in %s", label, p.card.RenderText())
	}
	return DesktopClick{Actor: "owner", Ref: p.ref, Token: strings.TrimPrefix(token, "pc:")}
}

func (p *desktopCardsStub) press(t *testing.T, c DesktopClick, want string) {
	t.Helper()
	card := p.handler(c)
	if card == nil || !strings.Contains(card.RenderText(), want) {
		t.Fatalf("expected %q, got %#v", want, card)
	}
	p.card = card
	if err := p.Send(context.Background(), "private", card.RenderText()); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopCardsRejectForwardedStaleAndReplayedClicks(t *testing.T) {
	p, a, send := desktopCardJourney(t)
	send("/pc")
	show := p.choice(t, "runner")
	for _, field := range []string{"actor", "chat", "message", "token"} {
		bad := show
		switch field {
		case "actor":
			bad.Actor = "other"
		case "chat":
			bad.Ref.ChatID = "group"
		case "message":
			bad.Ref.MessageID = "copy"
		case "token":
			bad.Token = "take"
		}
		if p.handler(bad) != nil {
			t.Fatal(field)
		}
	}
	p.press(t, show, "Read-only")
	if p.handler(show) != nil {
		t.Fatal("replayed button")
	}
	p.press(t, p.choice(t, "Refresh"), "Read-only")
	take := p.choice(t, "Take over")
	a.replaced.Store(true)
	p.press(t, take, "unavailable")
	send("/pcnow")
	if !strings.Contains(p.card.RenderText(), "No desktop") || a.steers.Load() != 0 || a.interrupts.Load() != 0 {
		t.Fatal("stale takeover changed the task")
	}
}

func TestDesktopCardsSearchArchiveAndFallback(t *testing.T) {
	p, a, send := desktopCardJourney(t)
	send("/pc")
	p.press(t, p.choice(t, "Archived"), "archived task")
	p.press(t, p.choice(t, "archived task"), "answer-0")
	if strings.Contains(p.card.RenderText(), "Take over") {
		t.Error("archived takeover")
	}
	p.press(t, p.choice(t, "← Back"), "archived task")
	p.press(t, p.choice(t, "All"), "runner")
	p.press(t, p.choice(t, "Search sessions"), "title or path")
	query := p.choice(t, "Search sessions")
	query.Query = "project"
	p.press(t, query, "runner")
	if strings.Contains(p.card.RenderText(), "idle task") {
		t.Fatal("search filter ignored")
	}
	p.press(t, p.choice(t, "runner"), "Read-only")
	p.press(t, p.choice(t, "← Back"), "project")
	p.press(t, p.choice(t, "Search sessions"), "title or path")
	query = p.choice(t, "Search sessions")
	query.Query = "/pc stop abcdefghij"
	p.press(t, query, "No unique match")
	if a.steers.Load() != 0 || a.interrupts.Load() != 0 {
		t.Fatal("search executed input")
	}
	p.fail = true
	send("/pclive")
	sent := p.getSent()
	if !strings.Contains(sent[len(sent)-1], "/pc take ID") {
		t.Fatal("text fallback missing")
	}
}

func TestDesktopCardStopBoundToSelection(t *testing.T) {
	p, a, send := desktopCardJourney(t)
	send("/pc take 1234567890")
	p.press(t, p.choice(t, "Request interruption"), "Confirm")
	stop := p.choice(t, "Confirm interruption")
	send("/pcleave")
	send("/pc take 1234567890")
	p.press(t, stop, "unavailable")
	if a.interrupts.Load() != 0 {
		t.Fatal("old confirmation interrupted another selection")
	}
}

func TestDesktopPageBoundaries(t *testing.T) {
	var all []DesktopSession
	for i := range 18 {
		all = append(all, DesktopSession{ID: strconv.Itoa(i), Dir: "/work", Active: i%2 == 0})
	}
	for _, tc := range []struct {
		sub   string
		args  []string
		first string
		size  int
	}{
		{"list", []string{"2"}, "10", 5}, {"list", []string{"4"}, "13", 3},
		{"live", []string{"2"}, "10", 4}, {"find", []string{"3", "work"}, "3", 5},
	} {
		page, ok := parseDesktopPage(tc.sub, tc.args)
		rows := page.rows(all)
		if !ok || len(rows.items) != tc.size || rows.items[0].ID != tc.first {
			t.Errorf("%+v => %+v", tc, rows)
		}
	}
}

func (*desktopCardsStub) PrivateChatKey(actor string) string { return "private:chat:" + actor }
func (*desktopCardsStub) PrivateMenuKey(actor string) string { return "private:menu:" + actor }

func TestDesktopCardSwitchReleaseAndOwnership(t *testing.T) {
	p := &desktopCardsStub{}
	p.n = "private"
	a := &desktopGuardAgent{}
	e := NewEngine("project", a, []Platform{p}, t.TempDir()+"/s.json", LangEnglish)
	e.initPlatformCapabilities(p)
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	const key = "private:chat:owner"
	send := func(content string) {
		e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "owner", ReplyCtx: "private", Content: content})
	}
	session := e.sessions.NewSession("private:menu:owner", "legacy")
	session.SetAgentSessionID("saved", "stub")
	session.SetAgentSessionID("newer", "stub")
	send("/pc")
	if !strings.Contains(p.card.RenderText(), "[Chat] saved") {
		t.Fatal(p.card.RenderText())
	}
	send("/pc take saved")
	if !strings.Contains(p.card.RenderText(), "/list") {
		t.Fatal("past chat session not protected")
	}
	send("/new chatB")
	for _, action := range []string{"act:/switch chatB", "act:/new"} {
		send("/pc take 1234567890")
		card := e.handleCardNavWithPlatform(p, action, key, "owner")
		if !strings.Contains(card.RenderText(), "Disconnected from desktop") {
			t.Fatal(card.RenderText())
		}
		send("/pcnow")
		if !strings.Contains(p.card.RenderText(), "No desktop") {
			t.Fatal("card failed to release")
		}
	}
	send("/pc take 1234567890")
	e.sessions.NewSession("other", "foreign").SetAgentSessionID("thread-1234567890", "stub")
	send("/pc stop")
	if !strings.Contains(p.card.RenderText(), "/list") {
		t.Fatal("newly chat-owned task not protected")
	}
	send("/pc show 1234567890")
	if strings.Contains(p.card.RenderText(), "answer-0") {
		t.Fatal("foreign history exposed")
	}
}

func TestDesktopStopConfirmationPinnedAcrossTurns(t *testing.T) {
	p, a, send := desktopCardJourney(t)
	send("/pc take 1234567890")
	send("/pc stop")
	confirm := p.choice(t, "Confirm interruption")
	a.replaced.Store(true)
	p.press(t, confirm, "unavailable")
	if a.interrupts.Load() != 0 {
		t.Fatal("wrong turn interrupted")
	}
}

func TestDesktopHistoryLongUnicodeAnswer(t *testing.T) {
	e := &Engine{i18n: NewI18n(LangEnglish)}
	panel := &desktopPanel{choices: map[string]desktopRequest{}}
	turns := []DesktopTurn{{ID: "current", Answer: strings.Repeat("界", 3000) + "tail"}}
	for i, want := range []string{"界", "tail"} {
		view := e.desktopTaskView(panel, desktopRequest{sub: "show", part: i, explicitPart: true}, DesktopSession{ID: "s"}, turns, &desktopControl{}, 0, false, true)
		if strings.Contains(view.text, "�") || !strings.Contains(view.text, want) {
			t.Fatal("lost unicode or end of answer")
		}
	}
}
