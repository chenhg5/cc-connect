package core

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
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

// PrivateMenuAccess derives chat keys only from authenticated private events.
type PrivateMenuAccess interface {
	DesktopAccess
	PrivateChatKey(actor string) string
	PrivateMenuKey(actor string) string
}

// DesktopConversation is optional. Older adapters only support active turns.
type DesktopConversation interface {
	DesktopHistory(context.Context, string, bool, int) ([]DesktopTurn, bool, error)
	DesktopContinue(ctx context.Context, session DesktopSession, expectedTurn, policy, text string, images []ImageAttachment) (string, error)
}

// DesktopPolicyReview means no input was sent. Retry only after the owner
// confirms this exact effective policy for the same thread and previous turn.
type DesktopPolicyReview struct{ Policy string }

func (*DesktopPolicyReview) Error() string { return "desktop permissions require confirmation" }

type DesktopSession struct {
	chatOwned      bool
	ID, Title, Dir string
	Active         bool
}

type DesktopTurn struct {
	ID, Question, Answer string
	Active, Waiting      bool
	Status, Transcript   string
}

var ErrDesktopStale = errors.New("desktop turn unavailable")

// A binding is local to this process. No desktop ID enters the chat history.
type desktopBinding struct {
	session   DesktopSession
	cancel    context.CancelFunc
	watchTurn string
	pending   *desktopPending
	stopTurn  string
	stopUntil time.Time
}

type desktopPending struct {
	code, turn, policy, text string
	images                   []ImageAttachment
	expires                  time.Time
}

type desktopControl struct {
	mu        sync.Mutex
	binding   *desktopBinding
	changedAt int64
	panels    []*desktopPanel
}

func (e *Engine) releaseDesktop(d *desktopControl) string {
	if d == nil || d.binding == nil {
		return ""
	}
	d.binding.cancel()
	d.binding.pending = nil
	d.binding = nil
	d.changedAt = time.Now().UnixMilli()
	return "\n" + e.i18n.T(MsgDesktopChatSelected)
}

func (e *Engine) desktopRowsFor(key string, list []DesktopSession) []DesktopSession {
	owners := e.sessions.transcriptOwners()
	rows := make([]DesktopSession, 0, len(list))
	for _, s := range list {
		owner, tracked := owners[s.ID]
		if tracked && owner != key {
			continue
		}
		s.chatOwned = tracked
		rows = append(rows, s)
	}
	return rows
}

func (e *Engine) chatOwned(id string) bool {
	_, tracked := e.sessions.transcriptOwners()[id]
	return tracked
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
	sort.SliceStable(visible, func(i, j int) bool { return visible[i].Active && !visible[j].Active })
	const size = 5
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
		lines = append(lines, mark+" "+e.desktopSource(s)+" "+desktopLabel(s))
	}
	return strings.Join(lines, "\n") + "\n" + e.i18n.T(MsgDesktopHelp)
}

func (e *Engine) desktopSource(s DesktopSession) string {
	if s.chatOwned {
		return e.i18n.T(MsgDesktopChatSource)
	}
	return e.i18n.T(MsgDesktopPCSource)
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
		d.binding = previous
		if previous != nil {
			previous.watchTurn = ""
		}
	}
}

func (e *Engine) bindDesktop(d *desktopControl, a DesktopController, p Platform, rc any, s DesktopSession, t DesktopTurn) {
	if d.binding != nil {
		d.binding.pending = nil
		d.binding.cancel()
	}
	b := &desktopBinding{session: s, cancel: func() {}}
	d.binding = b
	d.changedAt = time.Now().UnixMilli()
	if t.Active {
		e.startDesktopWatch(b, a, p, rc, d, t.ID, t.Answer)
	}
}

func (e *Engine) startDesktopWatch(b *desktopBinding, a DesktopController, p Platform, rc any, d *desktopControl, turn, last string) {
	if b.watchTurn == turn {
		return
	}
	b.cancel()
	watch, cancel := context.WithCancel(e.ctx)
	b.cancel = cancel
	b.watchTurn = turn
	go e.watchDesktop(watch, d, b, a, p, rc, turn, last)
}

func (e *Engine) steerDesktop(p Platform, msg *Message, text string) bool {
	d, a := e.desktopAccess(p, msg)
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if msg.UserMessageTimeMs > 0 && msg.UserMessageTimeMs < d.changedAt {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDesktopDelayed))
		return true
	}
	b := d.binding
	if b == nil {
		return false
	}
	if e.disabledCmdsFor(msg.UserID)["pc"] || len(msg.Files) > 0 || msg.Audio != nil || msg.Location != nil || (text == "" && len(msg.Images) == 0) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDesktopInput))
		return true
	}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	b.pending = nil
	panel := &desktopPanel{owner: msg.UserID, key: msg.SessionKey, rc: msg.ReplyCtx, choices: make(map[string]desktopRequest)}
	result := e.sendDesktopInput(ctx, d, a, p, panel, desktopPending{text: text, images: msg.Images})
	if b.pending != nil {
		if sender, ok := p.(DesktopCardPlatform); ok {
			ref, err := sender.SendDesktopCard(ctx, msg.ReplyCtx, result.card)
			if err == nil && ref.valid() {
				panel.ref = ref
				panel.expires = b.pending.expires
				d.keepPanel(panel)
				return true
			}
			slog.Warn("desktop permission card failed", "error", err)
		}
	}
	e.reply(p, msg.ReplyCtx, result.text)
	return true
}

func (e *Engine) sendDesktopInput(ctx context.Context, d *desktopControl, a DesktopController, p Platform, panel *desktopPanel, input desktopPending) desktopResponse {
	b := d.binding
	if e.chatOwned(b.session.ID) {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopChatOnly))
	}
	t, err := a.DesktopRead(ctx, b.session.ID, false, 0)
	if err != nil {
		return e.desktopNotice(panel, e.desktopError(err))
	}
	if t.ID == "" || input.turn != "" && (input.turn != t.ID || t.Active) {
		return e.desktopNotice(panel, e.i18n.T(MsgDesktopStale))
	}
	turn := t.ID
	if t.Active {
		err = a.DesktopSteer(ctx, b.session.ID, t.ID, input.text, input.images)
	} else if conv, ok := a.(DesktopConversation); ok {
		turn, err = conv.DesktopContinue(ctx, b.session, t.ID, input.policy, input.text, input.images)
		var review *DesktopPolicyReview
		if errors.As(err, &review) && review.Policy != "" {
			input.code = rand.Text()[:10]
			input.turn = t.ID
			input.policy = review.Policy
			input.expires = time.Now().Add(3 * time.Minute)
			b.pending = &input
			time.AfterFunc(time.Until(input.expires), func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				if b.pending == &input {
					b.pending = nil
				}
			})
			text := e.i18n.Tf(MsgDesktopReview, desktopLabel(b.session), input.policy, input.code)
			c := NewCard().Title(e.i18n.T(MsgDesktopTitle), "orange").Markdown(text)
			c.Buttons(PrimaryBtn(e.i18n.T(MsgDesktopApprove), panel.action(desktopRequest{sub: "allow", args: []string{input.code}, expected: b})))
			return desktopResponse{c.Build(), text}
		}
	} else {
		err = ErrDesktopStale
	}
	if err != nil {
		return e.desktopNotice(panel, e.desktopError(err))
	}
	if turn != t.ID {
		t.Answer = ""
	}
	e.startDesktopWatch(b, a, p, panel.rc, d, turn, t.Answer)
	return e.desktopNotice(panel, e.i18n.Tf(MsgDesktopSent, desktopKey(b.session.ID)))
}

func (e *Engine) watchDesktop(ctx context.Context, d *desktopControl, b *desktopBinding, a DesktopController, p Platform, rc any, turn, last string) {
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if b.watchTurn == turn && ctx.Err() == nil {
			b.watchTurn = ""
		}
	}()
	waiting := false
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
		done := err != nil || t.ID != turn || !t.Active
		if !done && waiting == t.Waiting && (t.Answer == "" || t.Answer == last) {
			continue
		}
		d.mu.Lock()
		if d.binding != b || ctx.Err() != nil || e.chatOwned(b.session.ID) {
			d.mu.Unlock()
			return
		}
		out := "🖥 " + desktopKey(b.session.ID)
		waiting = t.Waiting
		if waiting {
			out += "\n" + e.i18n.T(MsgDesktopWaiting)
		}
		if t.ID == turn && t.Answer != "" && t.Answer != last {
			last = t.Answer
			out += "\n" + last
		}
		// Keep the selection until /pc leave to avoid misrouting late messages.
		if done {
			if t.ID == turn {
				out += "\n" + e.i18n.T(desktopStatus(t))
			}
			out += "\n" + e.i18n.T(MsgDesktopDone)
		}
		d.mu.Unlock()
		e.sendDesktopProgress(ctx, p, rc, out)
		if done {
			return
		}
	}
}

func (e *Engine) sendDesktopProgress(ctx context.Context, p Platform, rc any, text string) {
	for _, chunk := range desktopChunks(text) {
		if ctx.Err() != nil {
			return
		}
		if sender, ok := p.(DesktopCardPlatform); ok {
			if err := e.waitOutgoing(p); err != nil {
				return
			}
			sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := sender.SendDesktopCard(sendCtx, rc, NewCard().Markdown(chunk).Build())
			cancel()
			if err == nil {
				continue
			}
			slog.Warn("desktop progress card failed")
		}
		if ctx.Err() == nil {
			e.sendRaw(p, rc, chunk)
		}
	}
}

func desktopChunks(text string) []string {
	if text == "" {
		return []string{""}
	}
	const limit = 2400
	runes := []rune(text)
	var chunks []string
	for len(runes) > 0 {
		n := min(limit, len(runes))
		chunks = append(chunks, string(runes[:n]))
		runes = runes[n:]
	}
	return chunks
}
