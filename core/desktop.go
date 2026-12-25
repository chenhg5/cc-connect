package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DesktopAccess must authenticate both the actor and the private destination.
// An ordinary allowlist or privileged command role does not grant this access.
type DesktopAccess interface {
	DesktopOwner(*Message) bool
}

// DesktopController operates on the local account's existing tasks. Implementations
// must check account ownership and pin mutations to the exact turn, never resume
// an idle session or create a new turn as a fallback.
type DesktopController interface {
	DesktopSessions(ctx context.Context, archived bool) ([]DesktopSession, error)
	DesktopRead(ctx context.Context, id string, archived bool, offset int) (DesktopTurn, error)
	DesktopSteer(ctx context.Context, id, turn, text string, images []ImageAttachment) error
	DesktopInterrupt(ctx context.Context, id, turn string) error
}

type DesktopSession struct {
	ID, Title, Dir string
	Active         bool
}

type DesktopTurn struct {
	ID, Question, Answer string
	Active, Waiting      bool
}

var ErrDesktopStale = errors.New("desktop turn unavailable")

// Bind only for the lifetime of one existing turn. No provider session ID
// is imported into the chat's SessionManager or used for /switch.
type desktopBinding struct {
	session DesktopSession
	turn    string
	cancel  context.CancelFunc
}

type desktopControl struct {
	mu      sync.Mutex
	binding *desktopBinding
	panels  []*desktopPanel
}

type desktopActor struct {
	platform Platform
	actor    string
}

func (e *Engine) desktopAccess(p Platform, msg *Message) (*desktopControl, DesktopController) {
	gate, ok := p.(DesktopAccess)
	agent, supported := e.agent.(DesktopController)
	if !ok || !supported || msg.UserID == "" || !gate.DesktopOwner(msg) {
		return nil, nil
	}
	// A menu callback may have a different chat key than a text message.
	v, _ := e.desktopControls.LoadOrStore(desktopActor{p, msg.UserID}, &desktopControl{})
	return v.(*desktopControl), agent
}

func desktopKey(id string) string {
	if len(id) > 10 {
		return id[len(id)-10:]
	}
	return id
}

func desktopMatch(list []DesktopSession, key string) (DesktopSession, bool) {
	var found DesktopSession
	for _, s := range list {
		if key != "" && (key == s.ID || key == desktopKey(s.ID)) {
			if found.ID != "" {
				return DesktopSession{}, false
			}
			found = s
		}
	}
	return found, found.ID != ""
}

func desktopLabel(s DesktopSession) string {
	title := strings.Join(strings.Fields(s.Title), " ")
	return fmt.Sprintf("%s · %s · %s", desktopKey(s.ID), truncateRunes(filepath.Base(s.Dir), 32), truncateRunes(title, 56))
}

type desktopPage struct {
	sub, query string
	page       int
}

type desktopRows struct {
	items                []DesktopSession
	total, pages, active int
}

func parseDesktopPage(sub string, args []string) (desktopPage, bool) {
	view := desktopPage{sub: sub, page: 1}
	if len(args) > 0 {
		n, err := strconv.Atoi(args[0])
		if sub != "find" {
			if err != nil || n < 1 || len(args) != 1 {
				return view, false
			}
			view.page = n
		} else {
			if len(args) > 1 && err == nil && n > 0 {
				view.page, args = n, args[1:]
			}
			view.query = strings.Join(args, " ")
		}
	}
	return view, sub != "find" || view.query != ""
}

func (v desktopPage) rows(list []DesktopSession) desktopRows {
	var r desktopRows
	var visible []DesktopSession
	query := strings.ToLower(v.query)
	for _, s := range list {
		if v.sub == "live" && !s.Active {
			continue
		}
		if v.sub == "find" && !strings.Contains(strings.ToLower(s.Title+" "+s.Dir+" "+s.ID), query) {
			continue
		}
		visible = append(visible, s)
		if s.Active {
			r.active++
		}
	}
	const size = 8
	r.total = len(visible)
	r.pages = (r.total + size - 1) / size
	if v.page >= 1 && v.page <= r.pages {
		r.items = visible[(v.page-1)*size : min(v.page*size, r.total)]
	}
	return r
}

func (e *Engine) desktopList(list []DesktopSession, sub string, args []string) string {
	v, ok := parseDesktopPage(sub, args)
	if !ok {
		return e.i18n.T(MsgDesktopHelp)
	}
	return e.desktopListText(v, v.rows(list))
}

func (e *Engine) desktopListText(v desktopPage, r desktopRows) string {
	if len(r.items) == 0 {
		return e.i18n.T(MsgDesktopEmpty)
	}
	lines := []string{e.i18n.Tf(MsgDesktopPage, r.total, v.page, r.pages)}
	for _, s := range r.items {
		mark := "⚪"
		if s.Active {
			mark = "🟢"
		}
		lines = append(lines, mark+" "+desktopLabel(s))
	}
	return strings.Join(lines, "\n") + "\n" + e.i18n.T(MsgDesktopHelp)
}

func (e *Engine) desktopSummary(s DesktopSession, t DesktopTurn) string {
	status := "⚪"
	if t.Active {
		status = "🟢"
	}
	lines := []string{status + " " + desktopLabel(s), s.Dir}
	if t.Waiting {
		lines = append(lines, e.i18n.T(MsgDesktopWaiting))
	}
	if t.Question != "" {
		lines = append(lines, "👤 "+truncateRunes(t.Question, 500))
	}
	if t.Answer != "" {
		lines = append(lines, "💬 "+truncateRunes(t.Answer, 1600))
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) desktopError(err error) string {
	if errors.Is(err, ErrDesktopStale) {
		return e.i18n.T(MsgDesktopStale)
	}
	slog.Warn("desktop request failed", "error", err)
	return e.i18n.T(MsgDesktopError)
}

func (e *Engine) cmdDesktop(p Platform, msg *Message, cmd string, args []string) {
	d, a := e.desktopAccess(p, msg)
	if d == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDesktopDenied))
		return
	}
	sub := "list"
	if cmd != "pc" {
		sub = strings.TrimPrefix(cmd, "pc")
	} else if len(args) > 0 {
		if _, err := strconv.Atoi(args[0]); err != nil {
			sub, args = strings.ToLower(args[0]), args[1:]
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	previous := d.binding
	req := desktopRequest{sub: sub, args: args}
	panel := &desktopPanel{owner: msg.UserID, key: msg.SessionKey, rc: msg.ReplyCtx}
	view := e.desktopView(ctx, d, a, p, panel, req)
	if sender, ok := p.(DesktopCardPlatform); ok && view.card != nil {
		if err := e.waitOutgoing(p); err != nil {
			slog.Warn("desktop card rate limit", "error", err)
		} else if ref, err := sender.SendDesktopCard(ctx, msg.ReplyCtx, view.card); err == nil && ref.valid() {
			panel.ref = ref
			d.keepPanel(panel)
			return
		} else {
			slog.Warn("desktop card unavailable, using text", "error", err)
		}
	}
	if err := e.replyWithError(p, msg.ReplyCtx, view.text); err != nil && d.binding != nil && previous != d.binding {
		d.binding.cancel()
		d.binding = nil
	}
}

func (e *Engine) bindDesktop(d *desktopControl, a DesktopController, p Platform, rc any, s DesktopSession, t DesktopTurn) {
	if d.binding != nil {
		d.binding.cancel()
	}
	watch, cancel := context.WithCancel(e.ctx)
	b := &desktopBinding{s, t.ID, cancel}
	d.binding = b
	go e.watchDesktop(watch, d, b, a, p, rc, t.Answer)
}

// Route ordinary text/images only after explicit takeover. A stale selection
// never falls through to a new chat turn. Slash commands remain local.
func (e *Engine) steerDesktop(p Platform, msg *Message, text string) bool {
	d, a := e.desktopAccess(p, msg)
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	b := d.binding
	if b == nil {
		return false
	}
	if e.disabledCmdsFor(msg.UserID)["pc"] || len(msg.Files) > 0 || msg.Audio != nil || msg.Location != nil || (text == "" && len(msg.Images) == 0) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDesktopInput))
		return true
	}
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	if err := a.DesktopSteer(ctx, b.session.ID, b.turn, text, msg.Images); err != nil {
		e.reply(p, msg.ReplyCtx, e.desktopError(err))
	} else {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgDesktopSent, desktopKey(b.session.ID)))
	}
	return true
}

func (e *Engine) watchDesktop(ctx context.Context, d *desktopControl, b *desktopBinding, a DesktopController, p Platform, rc any, last string) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		t, err := a.DesktopRead(check, b.session.ID, false, 0)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, ErrDesktopStale) {
			slog.Warn("desktop watch stopped", "error", err)
			d.mu.Lock()
			if d.binding == b && ctx.Err() == nil {
				e.sendRaw(p, rc, e.i18n.T(MsgDesktopError))
			}
			d.mu.Unlock()
			return
		}
		done := err != nil || t.ID != b.turn || !t.Active
		if !done && (t.Answer == "" || t.Answer == last) {
			continue
		}
		d.mu.Lock()
		if d.binding != b || ctx.Err() != nil {
			d.mu.Unlock()
			return
		}
		out := "🖥 " + desktopKey(b.session.ID)
		if t.ID == b.turn && t.Answer != "" && t.Answer != last {
			last = t.Answer
			out += "\n" + truncateRunes(last, 1800)
		}
		// Keep the selection until /pc leave to avoid misrouting late messages.
		if done {
			out += "\n" + e.i18n.T(MsgDesktopDone)
		}
		e.sendRaw(p, rc, out)
		d.mu.Unlock()
		if done {
			return
		}
	}
}
