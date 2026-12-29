package core

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

// inlineUXPageSize is the number of session rows per page for platforms that
// use the compact two-column inline keyboard layout. Telegram's 20
// single-column buttons cover most of a phone screen; 10 rows in two columns
// keep the whole picker visible without scrolling.
const inlineUXPageSize = 10

// maxCallbackDataBytes is the Telegram Bot API hard limit for callback_data.
// Other inline-button platforms accept at least as much, so keeping every
// generated button within this budget is safe across adapters.
const maxCallbackDataBytes = 64

// supportsInlineUX reports whether the platform opted into the button-driven,
// in-place edit UX. Platform adapters that implement InlineButtonSender but
// have not verified callback editing (Discord, QQBot, Max, Cloud-Web) keep the
// legacy text replies.
func supportsInlineUX(p Platform) bool {
	ux, ok := p.(InlineUXPlatform)
	return ok && ux.SupportsInlineUX()
}

// buttonDataFits reports whether callback data stays within the platform
// callback budget. Callers must not emit a button whose data exceeds it —
// Telegram rejects the whole message with BUTTON_DATA_INVALID.
func buttonDataFits(data string) bool {
	return len(data) <= maxCallbackDataBytes
}

// btnIfFits returns the button and true when its callback data fits the
// platform budget. Optional buttons (long user-defined names) are simply
// omitted instead of breaking the entire keyboard.
func btnIfFits(text, data string) (ButtonOption, bool) {
	if !buttonDataFits(data) {
		return ButtonOption{}, false
	}
	return ButtonOption{Text: text, Data: data}, true
}

// appendButton appends b to row when it fits; returns the (possibly extended)
// row. Callers should only use this for optional buttons.
func appendButton(row []ButtonOption, text, data string) []ButtonOption {
	if b, ok := btnIfFits(text, data); ok {
		return append(row, b)
	}
	return row
}

// refreshButtons returns the single "refresh" button row for a stale panel.
func (e *Engine) refreshButtons(refreshCmd string) [][]ButtonOption {
	if !buttonDataFits(refreshCmd) {
		return nil
	}
	return [][]ButtonOption{{{Text: e.i18n.T(MsgBtnRefresh), Data: refreshCmd}}}
}

// replyStaleList tells the user their list is outdated and offers a one-tap
// refresh. Used for stale picker tokens, expired delete selections and
// invalid directory indices reached from a button.
func (e *Engine) replyStaleList(p Platform, msg *Message, text, refreshCmd string) {
	buttons := e.refreshButtons(refreshCmd)
	if supportsInlineUX(p) && len(buttons) > 0 {
		e.replyWithButtons(p, msg.ReplyCtx, text, buttons)
		return
	}
	e.reply(p, msg.ReplyCtx, text)
}

// replyStaleEntity replies to a callback whose target no longer exists: on
// InlineUX platforms the callback message becomes the error text with a
// one-tap refresh button; plain typed commands and legacy platforms keep the
// plain text reply.
func (e *Engine) replyStaleEntity(p Platform, msg *Message, text, refreshCmd string) {
	if supportsInlineUX(p) && msg.FromCallback {
		e.replyStaleList(p, msg, text, refreshCmd)
		return
	}
	e.reply(p, msg.ReplyCtx, text)
}

// inlineSessionName renders a session display name for the compact picker:
// a custom name wins (marked with 📌), otherwise the cleaned summary.
func inlineSessionName(sessions *SessionManager, s *AgentSessionInfo, empty string) string {
	name := sessions.GetSessionName(s.ID)
	if name != "" {
		return "📌 " + name
	}
	name = strings.ReplaceAll(s.Summary, "\n", " ")
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return empty
	}
	return name
}

// activeSessionIndex returns the 1-based index of the active session within
// agentSessions, or 0 when the active binding is not in the list.
func activeSessionIndex(agentSessions []AgentSessionInfo, sessions *SessionManager, activeAgentID string, activeLocalID string) int {
	for i := range agentSessions {
		if (activeAgentID != "" && agentSessions[i].ID == activeAgentID) || agentSessions[i].ID == activeLocalID {
			return i + 1
		}
	}
	return 0
}

// cmdListInline renders the compact two-column session picker used on
// InlineUXPlatform adapters. Pagination and selection update the same message
// in place when the callback platform supports editing.
func (e *Engine) cmdListInline(p Platform, msg *Message, args []string) {
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	laneKey := e.messageLaneKey(msg)
	agentSessions, err := e.listCommandSessions(agent, sessions, laneKey)
	if err != nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgListError), err))
		return
	}
	if len(agentSessions) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgListEmpty))
		return
	}

	total := len(agentSessions)
	totalPages := (total + inlineUXPageSize - 1) / inlineUXPageSize
	page := 1
	if len(args) > 0 {
		if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
			page = n
		}
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * inlineUXPageSize
	end := min(start+inlineUXPageSize, total)

	activeSession := sessions.GetOrCreateActive(laneKey)
	activeAgentID := activeSession.GetAgentSessionID()
	activeIndex := activeSessionIndex(agentSessions, sessions, activeAgentID, localSessionPrefix+activeSession.ID)

	var sb strings.Builder
	if totalPages > 1 {
		sb.WriteString(e.i18n.Tf(MsgListTitlePaged, agent.Name(), total, page, totalPages))
	} else {
		sb.WriteString(e.i18n.Tf(MsgListTitle, agent.Name(), total))
	}
	if activeIndex > 0 {
		s := agentSessions[activeIndex-1]
		name := inlineSessionName(sessions, &s, e.i18n.T(MsgListEmptySummary))
		sb.WriteString(e.i18n.Tf(MsgListCurrentLine, activeIndex, truncateRunes(name, 24), s.MessageCount))
		sb.WriteString("\n")
	}
	sb.WriteString(e.i18n.T(MsgListButtonHint))

	var buttons [][]ButtonOption
	// If the current session lives on another page, keep a one-tap jump at
	// the top instead of forcing the user to page through to find it.
	if activeIndex > 0 && (activeIndex-1 < start || activeIndex-1 >= end) {
		curPage := (activeIndex-1)/inlineUXPageSize + 1
		buttons = append(buttons, []ButtonOption{{
			Text: fmt.Sprintf(e.i18n.T(MsgListCurrentJump), activeIndex),
			Data: fmt.Sprintf("cmd:/list %d", curPage),
		}})
	}

	var row []ButtonOption
	for i := start; i < end; i++ {
		s := agentSessions[i]
		marker := "◻"
		if i+1 == activeIndex {
			marker = "▶"
		}
		name := inlineSessionName(sessions, &s, e.i18n.T(MsgListEmptySummary))
		label := fmt.Sprintf("%s #%d %s", marker, i+1, truncateRunes(name, 18))
		data := "cmd:/switch " + sessionPickerQuery(sessions, s.ID)
		if !buttonDataFits(data) {
			// Should not happen with the current token format; skip instead
			// of sending an invalid keyboard.
			continue
		}
		row = append(row, ButtonOption{Text: label, Data: data})
		if len(row) == 2 {
			buttons = append(buttons, row)
			row = nil
		}
	}
	if len(row) > 0 {
		buttons = append(buttons, row)
	}

	var nav []ButtonOption
	if page > 1 {
		nav = append(nav, ButtonOption{Text: e.i18n.T(MsgCardPrev), Data: fmt.Sprintf("cmd:/list %d", page-1)})
	}
	if page < totalPages {
		nav = append(nav, ButtonOption{Text: e.i18n.T(MsgCardNext), Data: fmt.Sprintf("cmd:/list %d", page+1)})
	}
	if len(nav) > 0 {
		buttons = append(buttons, nav)
	}

	disabled := e.disabledCmdsFor(msg.UserID)
	var actions []ButtonOption
	if !disabled["search"] && !sharedSessionCommand(p, msg.SessionKey, "search") {
		actions = appendButton(actions, e.i18n.T(MsgBtnSearch), "cmd:/search")
	}
	if !disabled["delete"] && !sharedSessionCommand(p, msg.SessionKey, "delete") {
		actions = appendButton(actions, e.i18n.T(MsgBtnDelete), "cmd:/delete")
	}
	if len(actions) > 0 {
		buttons = append(buttons, actions)
	}

	e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
}

// replySwitchSuccessInline collapses a switch action into a compact, single
// message with follow-up actions (history, back to list, rename). It replaces
// the technical short session ID shown by the legacy text confirmation.
func (e *Engine) replySwitchSuccessInline(p Platform, msg *Message, displayName string, messageCount int) {
	if displayName == "" {
		displayName = e.i18n.T(MsgUntitled)
	}
	text := e.i18n.Tf(MsgSwitchSuccessCompact, displayName, messageCount)
	var buttons [][]ButtonOption
	var row []ButtonOption
	row = appendButton(row, e.i18n.T(MsgBtnHistory), "cmd:/history")
	row = appendButton(row, e.i18n.T(MsgBtnBackToList), "cmd:/list")
	if len(row) > 0 {
		buttons = append(buttons, row)
	}
	if b, ok := btnIfFits(e.i18n.T(MsgBtnRename), "cmd:/name"); ok {
		buttons = append(buttons, []ButtonOption{b})
	}
	if len(buttons) == 0 {
		e.reply(p, msg.ReplyCtx, text)
		return
	}
	e.replyWithButtons(p, msg.ReplyCtx, text, buttons)
}

// turnStopState tracks whether the user stopped this turn via the inline stop
// button. stopButtonConfirmed is set by cmdStop only when the stop came from a
// callback button and succeeded: in that case the callback reply already
// replaced the originating progress/preview message with the "stopped"
// confirmation, so the message writers must not overwrite or delete it.
// latched keeps the writers suppressed for the rest of the turn.
type turnStopState struct {
	state   *interactiveState
	latched atomic.Bool
}

func (t *turnStopState) stopped() bool {
	if t == nil {
		return false
	}
	if t.latched.Load() {
		return true
	}
	t.state.mu.Lock()
	s := t.state.stopButtonConfirmed
	t.state.mu.Unlock()
	if s {
		t.latched.Store(true)
	}
	return s
}

// stopTaskButtons returns the "stop task" inline button row for a running
// turn, or nil when the platform/lane cannot show it.
func (e *Engine) stopTaskButtons(p Platform, state *interactiveState) [][]ButtonOption {
	if state == nil || state.backgroundState() || !supportsInlineUX(p) {
		return nil
	}
	if _, ok := p.(ButtonPreviewStarter); !ok {
		return nil
	}
	if _, ok := p.(ButtonMessageUpdater); !ok {
		return nil
	}
	text := strings.TrimSpace(e.i18n.T(MsgStopButton))
	data := "cmd:/stop"
	if text == "" || !buttonDataFits(data) {
		return nil
	}
	return [][]ButtonOption{{{Text: text, Data: data}}}
}

// attachTurnStopButtons wires the stop check and stop button onto a turn's
// progress/stream writers.
func (e *Engine) attachTurnStopButtons(p Platform, state *interactiveState, stop *turnStopState, cp *compactProgressWriter, sp *streamPreview) {
	if stop != nil {
		check := stop.stopped
		cp.setStopCheck(check)
		sp.setStopCheck(check)
	}
	if btns := e.stopTaskButtons(p, state); len(btns) > 0 {
		cp.setButtons(btns)
		sp.setButtons(btns)
	}
}
