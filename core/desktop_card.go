package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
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
	sub          string
	args         []string
	from         desktopPage
	turn         string
	part         int
	explicitPart bool
	selectionAt  int64
	fromCard     bool
	expected     *desktopBinding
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
		req.fromCard = true
		slog.Info("desktop card choice accepted", "action", req.sub)
		ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
		defer cancel()
		return e.desktopView(ctx, d, a, p, panel, req).card
	}
	return nil
}

func (e *Engine) desktopView(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, req desktopRequest) desktopResponse {
	start := time.Now()
	defer func() {
		slog.Info("desktop view ready", "action", desktopActionName(req.sub), "elapsed", time.Since(start))
	}()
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
	case "now", "history", "stop", "leave", "confirm", "allow":
		return e.desktopCurrentView(ctx, d, a, p, panel, req)
	case "show", "take", "past", "list", "live", "archive", "find":
		archived := req.sub == "archive" || req.sub == "past"
		list, err := a.DesktopSessions(ctx, archived)
		if err != nil {
			return e.desktopNotice(panel, e.desktopError(err))
		}
		list = e.desktopRowsFor(panel.key, list)
		switch req.sub {
		case "show", "take", "past":
			return e.desktopDetail(ctx, d, a, p, panel, req, list)
		}
		v, ok := parseDesktopPage(req.sub, req.args)
		if !ok {
			break
		}
		return e.desktopListView(panel, v, v.rows(list), d.binding, d.changedAt)
	}
	return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
}

func (e *Engine) desktopDetail(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, req desktopRequest, list []DesktopSession) desktopResponse {
	if len(req.args) < 1 || (req.sub == "take" && len(req.args) != 1) {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
	}
	s, ok := desktopMatch(list, req.args[0])
	if !ok {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopEmpty))
	}
	if req.sub == "take" && s.chatOwned {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopChatOnly))
	}
	return e.desktopHistoryView(ctx, d, a, p, panel, req, s, req.args[1:])
}

func (e *Engine) desktopHistoryView(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, req desktopRequest, s DesktopSession, args []string) desktopResponse {
	offset := 0
	if len(args) > 0 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 1 || n > 100000 || len(args) > 2 {
			return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
		}
		offset = n - 1
		if len(args) == 2 {
			part, err := strconv.Atoi(args[1])
			if err != nil || part < 1 {
				return e.desktopNotice(panel, e.i18n.T(MsgDesktopHelp))
			}
			req.part = part - 1
			req.explicitPart = true
		}
	}
	conv, canContinue := a.(DesktopConversation)
	var turns []DesktopTurn
	var more bool
	var err error
	if canContinue {
		turns, more, err = conv.DesktopHistory(ctx, s.ID, req.sub == "past", offset)
	} else {
		var t DesktopTurn
		t, err = a.DesktopRead(ctx, s.ID, req.sub == "past", offset)
		turns = []DesktopTurn{t}
	}
	if err != nil {
		return e.desktopNotice(panel, e.desktopError(err))
	}
	if len(turns) == 0 && offset == 0 {
		return e.desktopNotice(panel, e.desktopSource(s)+" "+desktopLabel(s)+"\n"+s.Dir+"\n"+e.i18n.T(MsgDesktopNoTurns))
	}
	if len(turns) == 0 {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopEmpty))
	}
	t := turns[0]
	if req.sub == "take" {
		if (!canContinue && (!s.Active || !t.Active)) || t.ID == "" || e.chatOwned(s.ID) ||
			(req.fromCard && (d.binding != req.expected || d.changedAt != req.selectionAt || req.turn != "" && req.turn != t.ID)) {
			return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale))
		}
		e.bindDesktop(d, a, p, panel.rc, s, t)
	} else if offset == 0 && t.Active && d.binding != nil && d.binding.session.ID == s.ID && !s.chatOwned {
		e.startDesktopWatch(d.binding, a, p, panel.rc, d, t.ID, t.Answer)
	}
	return e.desktopTaskView(panel, req, s, turns, d, offset, more, canContinue)
}

func (e *Engine) desktopCurrentView(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, req desktopRequest) desktopResponse {
	b := d.binding
	if b == nil {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopNone))
	}
	stale := func() desktopResponse { return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale)) }
	if req.expected != nil && req.expected != b {
		return stale()
	}
	if req.sub == "leave" {
		e.releaseDesktop(d)
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopLeft))
	}
	if e.chatOwned(b.session.ID) {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopChatOnly))
	}
	switch req.sub {
	case "allow":
		if b.pending == nil || len(req.args) != 1 || req.args[0] != b.pending.code || time.Now().After(b.pending.expires) {
			return stale()
		}
		input := b.pending
		b.pending = nil
		return e.sendDesktopInput(ctx, d, a, p, panel, *input)
	case "stop", "confirm":
		t, err := a.DesktopRead(ctx, b.session.ID, false, 0)
		if err != nil {
			return e.desktopNotice(panel, e.desktopError(err))
		}
		if !t.Active || t.ID == "" || req.turn != "" && req.turn != t.ID {
			return stale()
		}
		if req.sub == "stop" && (len(req.args) != 1 || req.args[0] != desktopKey(t.ID)) {
			b.stopTurn = t.ID
			b.stopUntil = time.Now().Add(3 * time.Minute)
			return e.desktopConfirmView(panel, b, t.ID)
		}
		if req.sub == "confirm" && (req.expected != b || req.turn != t.ID) || b.stopTurn != t.ID || time.Now().After(b.stopUntil) {
			return stale()
		}
		b.stopTurn = ""
		if err := a.DesktopInterrupt(ctx, b.session.ID, t.ID); err != nil {
			return e.desktopNotice(panel, e.desktopError(err))
		}
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopStopping))
	}
	return e.desktopHistoryView(ctx, d, a, p, panel, req, b.session, req.args)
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

func (e *Engine) desktopListView(p *desktopPanel, v desktopPage, r desktopRows, b *desktopBinding, changedAt int64) desktopResponse {
	title := e.i18n.T(MsgDesktopTitle)
	if r.total > 0 && v.page <= r.pages {
		title = e.i18n.Tf(MsgDesktopPage, r.total, v.page, r.pages)
	}
	c := NewCard().Title(title, "blue")
	e.desktopTabs(c, p, v.sub)
	if v.query != "" {
		c.Note("🔎 " + truncateRunes(v.query, 100))
	}
	if b != nil && !e.chatOwned(b.session.ID) {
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
		c.ListItemBtn(icon+e.desktopSource(s)+" "+desktopLabel(s), e.i18n.T(MsgBgDetailsButton), style, p.action(desktopRequest{sub: show, args: []string{s.ID}, from: v}))
		if s.chatOwned {
			c.Buttons(DefaultBtn(e.i18n.T(MsgDesktopChatList), "nav:/list"))
		} else if show == "show" {
			c.Buttons(PrimaryBtn(e.i18n.T(MsgDesktopTake), p.action(desktopRequest{sub: "take", args: []string{s.ID}, expected: b, selectionAt: changedAt, from: v})))
		}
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

func desktopStatus(t DesktopTurn) MsgKey {
	status := MsgDesktopComplete
	switch {
	case t.Waiting:
		status = MsgDesktopWaiting
	case t.Active:
		status = MsgDesktopRunning
	case t.Status == "failed":
		status = MsgDesktopFailed
	case t.Status == "interrupted":
		status = MsgDesktopInterrupted
	}
	return status
}

func (e *Engine) desktopTranscript(turns []DesktopTurn) string {
	var out []string
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		status := desktopStatus(t)
		out = append(out, e.i18n.T(status))
		if t.Transcript != "" {
			out = append(out, t.Transcript)
			continue
		}
		if t.Question != "" {
			out = append(out, "👤 "+t.Question)
		}
		if t.Answer != "" {
			out = append(out, "💬 "+t.Answer)
		}
	}
	return strings.Join(out, "\n")
}

func (e *Engine) desktopTaskView(p *desktopPanel, req desktopRequest, s DesktopSession, turns []DesktopTurn, d *desktopControl, offset int, more, canContinue bool) desktopResponse {
	b, t := d.binding, turns[0]
	linked := b != nil && b.session.ID == s.ID && !s.chatOwned && req.sub != "past"
	title, color := e.i18n.T(MsgDesktopTitle), "blue"
	header := e.desktopSource(s) + " " + desktopLabel(s) + "\n" + s.Dir
	if linked {
		title, color = e.i18n.T(MsgDesktopProgress), "green"
		header += "\n" + e.i18n.T(MsgDesktopTaken)
	} else if s.chatOwned {
		header += "\n" + e.i18n.T(MsgDesktopChatOnly)
	}
	body := desktopChunks(e.desktopTranscript(turns))
	parts := len(body)
	part := min(req.part, parts-1)
	if !req.explicitPart {
		part = parts - 1
	}
	sub := "show"
	if req.sub == "past" {
		sub = "past"
	}
	makePage := func(start, part int) desktopRequest {
		return desktopRequest{sub: sub, args: []string{s.ID, strconv.Itoa(start + 1)}, from: req.from, part: part, explicitPart: true}
	}
	if parts > 1 && offset == 0 {
		header += "\n" + e.i18n.T(desktopStatus(t))
	}
	text := header + "\n" + body[part]
	if parts > 1 {
		text += fmt.Sprintf("\n%d/%d", part+1, parts)
		if part > 0 {
			text += fmt.Sprintf(" · ← /pc %s %s %d %d", sub, desktopKey(s.ID), offset+1, part)
		}
		if part+1 < parts {
			text += fmt.Sprintf(" · → /pc %s %s %d %d", sub, desktopKey(s.ID), offset+1, part+2)
		}
	}
	c := NewCard().Title(title, color).Markdown(text)
	if linked {
		c.ButtonsEqual(DefaultBtn(e.i18n.T(MsgDesktopRefresh), p.action(desktopRequest{sub: "now", expected: b, from: req.from})),
			DefaultBtn(e.i18n.T(MsgDesktopLeave), p.action(desktopRequest{sub: "leave", expected: b})))
		if offset == 0 && t.Active {
			c.Buttons(DangerBtn(e.i18n.T(MsgDesktopStop), p.action(desktopRequest{sub: "stop", expected: b, turn: t.ID})))
		}
	} else if s.chatOwned {
		c.Buttons(DefaultBtn(e.i18n.T(MsgDesktopChatList), "nav:/list"))
	} else if (canContinue || t.Active && s.Active) && t.ID != "" && sub != "past" && offset == 0 {
		c.Note(e.i18n.T(MsgDesktopReadOnly)).Buttons(PrimaryBtn(e.i18n.T(MsgDesktopTake), p.action(desktopRequest{sub: "take", args: []string{s.ID}, turn: t.ID, expected: b, selectionAt: d.changedAt, from: req.from})))
	}
	var pages []CardButton
	if more {
		pages = append(pages, DefaultBtn(e.i18n.T(MsgDesktopOlder), p.action(makePage(offset+len(turns), 0))))
	}
	if offset > 0 {
		pages = append(pages, DefaultBtn(e.i18n.T(MsgDesktopNewer), p.action(makePage(max(0, offset-3), 0))))
	}
	if part > 0 {
		pages = append(pages, DefaultBtn(e.i18n.T(MsgCardPrev), p.action(makePage(offset, part-1))))
	}
	if part+1 < parts {
		pages = append(pages, DefaultBtn(e.i18n.T(MsgCardNext), p.action(makePage(offset, part+1))))
	}
	if len(pages) > 0 {
		c.Buttons(pages...)
	}
	back := req.from
	if back.sub == "" && sub == "past" {
		back.sub = "archive"
	}
	nav := []CardButton{DefaultBtn(e.i18n.T(MsgCardBack), p.page(back))}
	if !linked {
		nav = append(nav, DefaultBtn(e.i18n.T(MsgDesktopRefresh), p.action(makePage(offset, part))))
	}
	c.ButtonsEqual(nav...)
	return desktopResponse{c.Build(), text}
}

func (e *Engine) desktopConfirmView(p *desktopPanel, b *desktopBinding, turn string) desktopResponse {
	text := e.i18n.Tf(MsgDesktopConfirm, desktopLabel(b.session), desktopKey(turn))
	c := NewCard().Title(e.i18n.T(MsgDesktopStop), "red").Markdown(text)
	c.ButtonsEqual(DefaultBtn(e.i18n.T(MsgCardBack), p.action(desktopRequest{sub: "now", expected: b})),
		DangerBtn(e.i18n.T(MsgDesktopInterrupt), p.action(desktopRequest{sub: "confirm", expected: b, turn: turn})))
	return desktopResponse{c.Build(), text}
}

// Never log arbitrary input, search terms, session IDs or confirmation tokens.
func desktopActionName(sub string) string {
	switch sub {
	case "show", "take", "past", "list", "live", "archive", "find", "searchForm", "history", "now", "stop", "leave", "confirm", "allow":
		return sub
	}
	return "help"
}
