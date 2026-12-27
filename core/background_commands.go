package core

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const backgroundPageSize = 10

func (e *Engine) backgroundDuration(d time.Duration) string {
	if d < time.Second {
		return e.i18n.T(MsgBgUnderSecond)
	}
	if d < time.Minute {
		return e.i18n.Tf(MsgBgSeconds, int(d/time.Second))
	}
	return formatDurationI18n(d, e.i18n.CurrentLang())
}

func (e *Engine) backgroundCapacity(active int) string {
	_, limit := e.backgroundSettings()
	if limit < 0 {
		return fmt.Sprintf("%d/∞", active)
	}
	return fmt.Sprintf("%d/%d", active, limit)
}

// A question may be pending after the agent has finished a turn. Surface that
// conversation first, without charging a completed turn against the quota.
func (e *Engine) backgroundWaitingInput(l *Lane) bool {
	if l.Archived {
		return false
	}
	key := l.Key
	if l.Workspace != "" {
		key = normalizeWorkspacePath(l.Workspace) + ":" + key
	}
	state := e.lookupInteractiveState(key)
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.baseSessionKey == l.BaseKey && !state.stopped &&
		(state.pendingUserInput != nil || state.pending != nil && len(state.pending.Questions) > 0)
}

func (e *Engine) backgroundStatus(l *Lane) string {
	label := e.laneStatusLabel(l.Status)
	switch {
	case l.WaitingInput:
		label = e.i18n.T(MsgBgWaitingInput)
	case l.Archived:
		label = e.i18n.T(MsgBgArchive)
	}
	switch l.Delivery {
	case DeliveryUnknown:
		label += " · " + e.i18n.T(MsgBgDeliveryUncertain)
	case DeliveryFailed:
		label += " · " + e.i18n.T(MsgBgDeliveryFailed)
	}
	return label
}

func (e *Engine) backgroundRow(l *Lane) string {
	label := e.backgroundStatus(l)
	q := truncateRunes(strings.Join(strings.Fields(l.Question), " "), 40)
	if q == "" {
		q = e.i18n.T(MsgBgUnknownQuestion)
	}
	timestamp, template := l.FinishedAt, MsgBgListItem
	if l.Status.Active() {
		timestamp, template = l.StartedAt, MsgBgActiveItem
	}
	if timestamp.IsZero() {
		timestamp = l.UpdatedAt
	}
	if timestamp.IsZero() {
		return fmt.Sprintf("#%d [%s] · %s", l.ID, label, q)
	}
	age := e.backgroundDuration(time.Since(timestamp))
	return e.i18n.Tf(template, l.ID, label, age, q)
}

// Dispatch the canonical command even when a user-defined skill shadows /bg
// or /fg. Short labels remain useful commands on text-only platforms.
func backgroundButton(command string) CardButton {
	full := strings.Replace(command, "/bg ", "/background ", 1)
	full = strings.Replace(full, "/fg ", "/foreground ", 1)
	return DefaultBtn(command, "cmd:"+full)
}

func backgroundActions(cb *CardBuilder, l *Lane, detail, foreground bool) {
	var actions []CardButton
	if !foreground {
		actions = append(actions, backgroundButton(fmt.Sprintf("/fg %d", l.ID)))
	}
	if !detail {
		actions = append(actions, backgroundButton(fmt.Sprintf("/bg show %d", l.ID)))
	}
	if !foreground && l.Status.Active() {
		stop := backgroundButton(fmt.Sprintf("/bg stop %d", l.ID))
		stop.Type = "danger"
		actions = append(actions, stop)
	}
	if l.Status == LaneStatusWaitingPermission && !l.WaitingInput && !foreground {
		// Approval buttons must stay bound to the prompt that issued them.
		// Only the original prompt supplies them, never a stale overview.
		cb.Markdownf("`/bg allow %d` · `/bg deny %d`", l.ID, l.ID)
	}
	cb.Buttons(actions...)
}

func (e *Engine) replyBackgroundCard(p Platform, ctx any, card *Card) {
	text := card.RenderText()
	// A saved answer can exceed one platform message. Preserve its full text
	// rather than trimming the very result the user is trying to recover.
	if chunks := SplitMessageCodeFenceAware(text, maxPlatformMessageLen); len(chunks) > 1 {
		if err := e.replyWithError(p, ctx, chunks[0]); err != nil {
			return
		}
		for _, part := range chunks[1:] {
			if err := e.sendWithError(p, ctx, part); err != nil {
				return
			}
		}
		return
	}
	cs, cards := p.(CardSender)
	bs, buttons := p.(InlineButtonSender)
	if cards || (buttons && card.HasButtons()) {
		if err := e.waitOutgoing(p); err != nil {
			return
		}
		var err error
		if cards {
			err = cs.ReplyCard(e.ctx, ctx, e.renderCardForPlatform(p, card))
		} else {
			err = bs.SendWithButtons(e.ctx, ctx, text, card.CollectButtons())
		}
		if err == nil {
			return
		}
		slog.Warn("background overview: interactive reply failed", "error", SafeError(err))
		if deliveryOutcomeForSend(err) == DeliveryUnknown {
			return
		}
	}
	e.reply(p, ctx, text)
}

func (e *Engine) cmdBgList(p Platform, msg *Message, args ...string) {
	e.backgroundOverview(p, msg, args, false)
}

func (e *Engine) cmdBgHistory(p Platform, msg *Message, args []string) {
	e.backgroundOverview(p, msg, args, true)
}

func (e *Engine) backgroundOverview(p Platform, msg *Message, args []string, history bool) {
	page := 1
	if len(args) > 0 {
		n, err := strconv.Atoi(args[0])
		if len(args) != 1 || err != nil || n < 1 {
			key := MsgBgUsage
			if history {
				key = MsgBgHistoryUsage
			}
			e.reply(p, msg.ReplyCtx, e.i18n.T(key))
			return
		}
		page = n
	}
	_, sm, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	base := BaseKeyForLaneKey(msg.SessionKey)
	all := sm.LaneHistory(base)
	if len(all) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgListEmpty))
		return
	}
	var waiting, running, recent []*Lane
	active := 0
	for _, l := range all {
		l.WaitingInput = e.backgroundWaitingInput(l)
		if l.occupiesSlot() {
			active++
		}
		switch {
		case l.WaitingInput || l.Status == LaneStatusWaitingPermission:
			waiting = append(waiting, l)
		case l.Status.Active():
			running = append(running, l)
		case len(recent) < 3:
			recent = append(recent, l)
		}
	}
	items := all
	if !history {
		items = append(waiting, running...)
	}
	pages := max(1, (len(items)+backgroundPageSize-1)/backgroundPageSize)
	page = min(page, pages)
	title := e.i18n.Tf(MsgBgListTitle, e.backgroundCapacity(active))
	if history {
		title = e.i18n.Tf(MsgBgHistoryTitle, page, pages)
	} else if pages > 1 {
		title += fmt.Sprintf(" · %d/%d", page, pages)
	}
	cb := NewCard().Title(title, "blue").Markdown(e.i18n.Tf(MsgBgForeground, sm.ForegroundLane(base).ID))
	items = items[(page-1)*backgroundPageSize : min(page*backgroundPageSize, len(items))]
	e.backgroundRows(cb, items, history)
	if !history && page == 1 && len(recent) > 0 {
		e.backgroundRows(cb, recent, false)
	}
	backgroundPager(cb, history, page, pages)
	e.replyBackgroundCard(p, msg.ReplyCtx, cb.Build())
}

func (e *Engine) backgroundRows(cb *CardBuilder, items []*Lane, history bool) {
	var section MsgKey
	for _, l := range items {
		if history {
			button := backgroundButton(fmt.Sprintf("/bg show %d", l.ID))
			cb.ListItem(e.backgroundRow(l), button.Text, button.Value)
			continue
		}
		group := MsgBgRecent
		switch {
		case l.WaitingInput || l.Status == LaneStatusWaitingPermission:
			group = MsgBgNeedsAttention
		case l.Status.Active():
			group = MsgBgRunningGroup
		}
		if section != group {
			cb.Markdown("**" + e.i18n.T(group) + "**")
			section = group
		}
		cb.Markdown(e.backgroundRow(l))
		backgroundActions(cb, l, false, false)
	}
}

func backgroundPager(cb *CardBuilder, history bool, page, pages int) {
	command, other := "/bg list", "/bg history"
	if history {
		command, other = other, command
	}
	var actions []CardButton
	if page > 1 {
		actions = append(actions, backgroundButton(fmt.Sprintf("%s %d", command, page-1)))
	}
	if page < pages {
		actions = append(actions, backgroundButton(fmt.Sprintf("%s %d", command, page+1)))
	}
	cb.Buttons(append(actions, backgroundButton(other))...)
}

func (e *Engine) cmdBgShow(p Platform, msg *Message, args []string) {
	id, ok := parseLaneIDArg(args)
	if !ok || len(args) != 1 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBgShowUsage))
		return
	}
	_, sm, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	base := BaseKeyForLaneKey(msg.SessionKey)
	l := sm.LaneWithHistory(base, id)
	if l == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBgNotFound, id))
		return
	}
	l.WaitingInput = e.backgroundWaitingInput(l)
	question, result := l.Question, ""
	if s := sm.LaneDisplaySession(l.Key); s != nil {
		if sid := s.GetAgentSessionID(); sid != "" {
			if _, owned := sm.OwnedAgentSessionIDs(l.Key)[sid]; !owned {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
				return
			}
		}
		// Read only the most recent turn. A failed/stopped turn can have a
		// question and no answer, in which case the previous answer is stale.
		entries := s.GetHistory(2)
		if n := len(entries); n > 0 && entries[n-1].Role == "assistant" {
			result, _ = resolveUnsolicitedReply(entries[n-1].Content)
			entries = entries[:n-1]
		}
		if n := len(entries); n > 0 && entries[n-1].Role == "user" {
			question = entries[n-1].Content
		}
	}
	cb := NewCard().Title(fmt.Sprintf("#%d · %s", l.ID, e.backgroundStatus(l)), "blue")
	end, durationKey := l.FinishedAt, MsgBgDuration
	if l.Status.Active() {
		end, durationKey = time.Now(), MsgBgElapsed
	}
	if !l.StartedAt.IsZero() && end.After(l.StartedAt) {
		cb.Markdown(e.i18n.Tf(durationKey, e.backgroundDuration(end.Sub(l.StartedAt))))
	}
	if question == "" {
		question = e.i18n.T(MsgBgUnknownQuestion)
	}
	cb.Markdown(e.i18n.Tf(MsgBgResultQuestion, question))
	if result != "" {
		cb.Markdown(result)
	} else if l.Status == LaneStatusCompleted {
		cb.Markdown(e.i18n.T(MsgBgResultEmpty))
	}
	backgroundActions(cb, l, true, sm.LaneIsForeground(l.Key))
	cb.Buttons(backgroundButton("/bg list"))
	e.replyBackgroundCard(p, msg.ReplyCtx, cb.Build())
}
