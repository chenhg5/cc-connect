package core

import (
	"context"
	"crypto/rand"
	"strconv"
	"strings"
	"time"
)

// DesktopCardPlatform binds callbacks to the actual private delivery, including
// cards sent by a bot menu where the chat ID is unknown until delivery.
type DesktopCardPlatform interface {
	SendDesktopCard(context.Context, any, *Card) (DesktopCardRef, error)
	SetDesktopCardHandler(func(DesktopClick) *Card)
}

type DesktopCardRef struct{ ChatID, MessageID string }

func (r DesktopCardRef) valid() bool { return r.ChatID != "" && r.MessageID != "" }

type DesktopClick struct {
	Ref                 DesktopCardRef
	Actor, Token, Query string
}

// Only opaque tokens leave the engine. Each screen owns its choices, including
// the exact turn displayed before a takeover and the binding before an interrupt.
type desktopPanel struct {
	ref        DesktopCardRef
	owner, key string
	rc         any
	expires    time.Time
	choices    map[string]desktopRequest
}

type desktopRequest struct {
	sub      string
	args     []string
	from     desktopPage
	turn     string
	expected *desktopBinding
}

type desktopResponse struct {
	card *Card
	text string
}

func (d *desktopControl) keepPanel(panel *desktopPanel) {
	const maxPanels = 12
	if len(d.panels) >= maxPanels {
		d.panels = d.panels[1:]
	}
	d.panels = append(d.panels, panel)
}

func (panel *desktopPanel) action(req desktopRequest) string {
	token := rand.Text()
	panel.choices[token] = req
	return "pc:" + token
}

func (e *Engine) desktopClick(p Platform, c DesktopClick) *Card {
	if !c.Ref.valid() || c.Actor == "" || c.Token == "" {
		return nil
	}
	v, ok := e.desktopControls.Load(desktopActor{p, c.Actor})
	if !ok {
		return nil
	}
	d := v.(*desktopControl)
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, panel := range d.panels {
		if panel.ref != c.Ref || panel.owner != c.Actor {
			continue
		}
		req, ok := panel.choices[c.Token]
		if !ok {
			return nil
		} // duplicate or superseded callback
		msg := &Message{UserID: c.Actor, SessionKey: panel.key, ReplyCtx: panel.rc}
		allowed, a := e.desktopAccess(p, msg)
		if allowed != d || e.disabledCmdsFor(c.Actor)["pc"] {
			return nil
		}
		if time.Now().After(panel.expires) {
			return e.simpleCard("/pc", "grey", e.i18n.T(MsgDesktopExpired))
		}
		if req.sub == "search" {
			q := strings.Join(strings.Fields(c.Query), " ")
			if q == "" || len([]rune(q)) > 100 {
				return e.simpleCard("/pc", "grey", e.i18n.T(MsgDesktopSearchHint))
			}
			req = desktopRequest{sub: "find", args: []string{q}}
		}
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		return e.desktopView(ctx, d, a, p, panel, req).card
	}
	return nil
}

func (e *Engine) desktopView(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, req desktopRequest) desktopResponse {
	panel.choices = make(map[string]desktopRequest)
	panel.expires = time.Now().Add(30 * time.Minute)
	switch req.sub {
	case "searchForm":
		c := NewCard().Title(e.i18n.T(MsgDesktopSearch), "blue")
		c.Markdown(e.i18n.T(MsgDesktopSearchHint))
		search := PrimaryBtn(e.i18n.T(MsgDesktopSearch), panel.action(desktopRequest{sub: "search"}))
		search.Extra = map[string]string{"input": "search"}
		c.Buttons(search).Buttons(DefaultBtn(e.i18n.T(MsgCardBack), panel.page(req.from)))
		return desktopResponse{c.Build(), e.i18n.T(MsgDesktopSearchHint)}
	case "now", "stop", "leave", "confirm":
		return e.desktopCurrentView(ctx, d, a, panel, req)
	case "show", "take", "past", "list", "live", "archive", "find":
		archived := req.sub == "archive" || req.sub == "past"
		list, err := a.DesktopSessions(ctx, archived)
		if err != nil {
			return e.desktopNotice(panel, e.desktopError(err))
		}
		switch req.sub {
		case "show", "take", "past":
			return e.desktopDetail(ctx, d, a, p, panel, req, list)
		}
		v, ok := parseDesktopPage(req.sub, req.args)
		if !ok {
			break
		}
		return e.desktopListView(panel, v, v.rows(list), d.binding)
	}
	return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
}

func (e *Engine) desktopDetail(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, req desktopRequest, list []DesktopSession) desktopResponse {
	args := req.args
	if len(args) < 1 || len(args) > 2 || (req.sub == "take" && len(args) != 1) {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
	}
	s, ok := desktopMatch(list, args[0])
	if !ok {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopEmpty))
	}
	n := 1
	if len(args) == 2 {
		var err error
		n, err = strconv.Atoi(args[1])
		if err != nil || n < 1 || n > 100 {
			return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
		}
	}
	t, err := a.DesktopRead(ctx, s.ID, req.sub == "past", n-1)
	if err != nil {
		return e.desktopNotice(panel, e.desktopError(err))
	}
	if req.sub == "take" {
		if !s.Active || !t.Active || t.ID == "" || (req.turn != "" && (t.ID != req.turn || d.binding != req.expected)) {
			return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale))
		}
		e.bindDesktop(d, a, p, panel.rc, s, t)
	}
	return e.desktopTaskView(panel, req, s, t, d.binding, n)
}

func (e *Engine) desktopCurrentView(ctx context.Context, d *desktopControl, a DesktopController, panel *desktopPanel, req desktopRequest) desktopResponse {
	b := d.binding
	if b == nil {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopNone))
	}
	if req.expected != nil && req.expected != b {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale))
	}
	switch req.sub {
	case "leave":
		b.cancel()
		d.binding = nil
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopLeft))
	case "stop", "confirm":
		if req.sub == "stop" && (len(req.args) != 1 || req.args[0] != desktopKey(b.turn)) {
			return e.desktopConfirmView(panel, b)
		}
		if req.sub == "confirm" && req.expected != b {
			return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale))
		}
		if err := a.DesktopInterrupt(ctx, b.session.ID, b.turn); err != nil {
			return e.desktopNotice(panel, e.desktopError(err))
		}
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopStopping))
	}
	t, err := a.DesktopRead(ctx, b.session.ID, false, 0)
	if err != nil {
		return e.desktopNotice(panel, e.desktopError(err))
	}
	if t.ID != b.turn {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale))
	}
	return e.desktopTaskView(panel, req, b.session, t, b, 1)
}

func (p *desktopPanel) page(v desktopPage) string {
	args := []string{strconv.Itoa(max(1, v.page))}
	if v.query != "" {
		args = append(args, v.query)
	}
	if v.sub == "" {
		v.sub = "list"
	}
	return p.action(desktopRequest{sub: v.sub, args: args})
}

func (e *Engine) desktopTabs(c *CardBuilder, p *desktopPanel, selected string) {
	var tabs []CardButton
	for _, tab := range []struct {
		sub   string
		label MsgKey
	}{{"list", MsgDesktopAll}, {"live", MsgDesktopLive}, {"archive", MsgDesktopArchive}} {
		style := "default"
		if tab.sub == selected {
			style = "primary"
		}
		tabs = append(tabs, Btn(e.i18n.T(tab.label), style, p.page(desktopPage{sub: tab.sub})))
	}
	c.ButtonsEqual(tabs...)
}

func (e *Engine) desktopNotice(p *desktopPanel, text string) desktopResponse {
	c := NewCard().Title(e.i18n.T(MsgDesktopTitle), "blue").Markdown(text)
	e.desktopTabs(c, p, "")
	return desktopResponse{c.Build(), text}
}

func (e *Engine) desktopListView(p *desktopPanel, v desktopPage, r desktopRows, b *desktopBinding) desktopResponse {
	title := e.i18n.T(MsgDesktopTitle)
	if r.total > 0 && v.page <= r.pages {
		title = e.i18n.Tf(MsgDesktopPage, r.total, v.page, r.pages)
	}
	c := NewCard().Title(title, "blue")
	e.desktopTabs(c, p, v.sub)
	if v.query != "" {
		c.Note("🔎 " + truncateRunes(v.query, 100))
	}
	if b != nil {
		c.ListItemBtn("📌 "+desktopLabel(b.session), e.i18n.T(MsgDesktopProgress), "primary", p.action(desktopRequest{sub: "now", expected: b}))
	}
	if len(r.items) == 0 {
		c.Markdown(e.i18n.T(MsgDesktopEmpty))
	} else if v.sub != "archive" {
		c.Note(e.i18n.Tf(MsgDesktopCount, r.active))
	}
	show := "show"
	if v.sub == "archive" {
		show = "past"
	}
	for _, s := range r.items {
		icon, style := "⚪ ", "default"
		if s.Active {
			icon, style = "🟢 ", "primary"
		}
		c.ListItemBtn(icon+desktopLabel(s), e.i18n.T(MsgBgDetailsButton), style, p.action(desktopRequest{sub: show, args: []string{s.ID}, from: v}))
	}
	var nav []CardButton
	prev, next := v, v
	prev.page--
	next.page++
	if v.page > 1 {
		nav = append(nav, DefaultBtn(e.i18n.T(MsgCardPrev), p.page(prev)))
	}
	nav = append(nav, DefaultBtn(e.i18n.T(MsgDesktopRefresh), p.page(v)))
	if v.page < r.pages {
		nav = append(nav, DefaultBtn(e.i18n.T(MsgCardNext), p.page(next)))
	}
	c.ButtonsEqual(nav...)
	if v.sub != "archive" {
		c.Buttons(DefaultBtn(e.i18n.T(MsgDesktopSearch), p.action(desktopRequest{sub: "searchForm", from: v})))
	}
	c.Note(e.i18n.T(MsgDesktopShortcut))
	return desktopResponse{c.Build(), e.desktopListText(v, r)}
}

func (e *Engine) desktopTaskView(p *desktopPanel, req desktopRequest, s DesktopSession, t DesktopTurn, b *desktopBinding, n int) desktopResponse {
	linked := b != nil && b.session.ID == s.ID && b.turn == t.ID
	title, color := e.i18n.T(MsgDesktopTitle), "blue"
	text := e.desktopSummary(s, t)
	if linked {
		title, color = e.i18n.T(MsgDesktopProgress), "green"
		if t.Active {
			text += "\n" + e.i18n.T(MsgDesktopTaken)
		} else {
			text += "\n" + e.i18n.T(MsgDesktopDone)
		}
	}
	c := NewCard().Title(title, color).Markdown(text)
	if linked {
		c.ButtonsEqual(DefaultBtn(e.i18n.T(MsgDesktopRefresh), p.action(desktopRequest{sub: "now", expected: b, from: req.from})),
			DefaultBtn(e.i18n.T(MsgDesktopLeave), p.action(desktopRequest{sub: "leave", expected: b})))
		if t.Active {
			c.Buttons(DangerBtn(e.i18n.T(MsgDesktopStop), p.action(desktopRequest{sub: "stop", expected: b})))
		}
	} else if t.Active && s.Active && t.ID != "" && req.sub != "past" && n == 1 {
		c.Note(e.i18n.T(MsgDesktopReadOnly)).Buttons(PrimaryBtn(e.i18n.T(MsgDesktopTake), p.action(desktopRequest{sub: "take", args: []string{s.ID}, turn: t.ID, expected: b, from: req.from})))
	}
	back := req.from
	if back.sub == "" && req.sub == "past" {
		back.sub = "archive"
	}
	nav := []CardButton{DefaultBtn(e.i18n.T(MsgCardBack), p.page(back))}
	if !linked {
		nav = append(nav, DefaultBtn(e.i18n.T(MsgDesktopRefresh), p.action(req)))
	}
	c.ButtonsEqual(nav...)
	return desktopResponse{c.Build(), text}
}

func (e *Engine) desktopConfirmView(p *desktopPanel, b *desktopBinding) desktopResponse {
	text := e.i18n.Tf(MsgDesktopConfirm, desktopLabel(b.session), desktopKey(b.turn))
	c := NewCard().Title(e.i18n.T(MsgDesktopStop), "red").Markdown(text)
	c.ButtonsEqual(DefaultBtn(e.i18n.T(MsgCardBack), p.action(desktopRequest{sub: "now", expected: b})),
		DangerBtn(e.i18n.T(MsgDesktopInterrupt), p.action(desktopRequest{sub: "confirm", expected: b})))
	return desktopResponse{c.Build(), text}
}
