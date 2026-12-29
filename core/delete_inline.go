package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Inline multi-select delete flow for non-card InlineUXPlatform adapters
// (Telegram). It reuses the deleteModeState machine but renders plain text
// panels with inline buttons. Callback tokens are short opaque references
// (scope + session hash) scoped to the current delete session, so user-defined
// session IDs never appear in callback data and stale buttons from an older
// list cannot toggle or delete a session in a newer selection.

const inlineDeleteScopeLen = 8

func newInlineDeleteScope() string {
	tok := GenerateToken(4) // 8 hex chars
	if len(tok) == inlineDeleteScopeLen {
		return tok
	}
	return sessionPickerID(tok)[:inlineDeleteScopeLen]
}

func inlineDeleteToken(scope, id string) string {
	return scope + sessionPickerID(id)
}

// matchInlineDeleteToken resolves an opaque delete token against the current
// session list. It refuses ambiguous hashes and tokens from another scope.
func matchInlineDeleteToken(candidates []AgentSessionInfo, scope, token string) (*AgentSessionInfo, bool) {
	if len(scope) != inlineDeleteScopeLen || len(token) != inlineDeleteScopeLen+16 || !strings.HasPrefix(token, scope) {
		return nil, false
	}
	hash := token[inlineDeleteScopeLen:]
	var selected *AgentSessionInfo
	for i := range candidates {
		if sessionPickerID(candidates[i].ID) == hash {
			if selected != nil && selected.ID != candidates[i].ID {
				return nil, false
			}
			selected = &candidates[i]
		}
	}
	return selected, selected != nil
}

func (e *Engine) deleteModeStatePointer(laneKey string) *interactiveState {
	interactiveKey := e.interactiveKeyForSessionKey(laneKey)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	return state
}

func snapshotDeleteMode(dm *deleteModeState) *deleteModeState {
	cp := &deleteModeState{
		page:        dm.page,
		phase:       dm.phase,
		hint:        dm.hint,
		result:      dm.result,
		inlineScope: dm.inlineScope,
		selectedIDs: make(map[string]struct{}, len(dm.selectedIDs)),
	}
	for id := range dm.selectedIDs {
		cp.selectedIDs[id] = struct{}{}
	}
	return cp
}

// startInlineDelete enters (or restarts) the multi-select delete panel.
func (e *Engine) startInlineDelete(p Platform, msg *Message) {
	laneKey := e.messageLaneKey(msg)
	e.getOrCreateDeleteModeState(laneKey, p, msg.ReplyCtx)
	if state := e.deleteModeStatePointer(laneKey); state != nil {
		state.mu.Lock()
		if state.deleteMode != nil {
			state.deleteMode.inlineScope = newInlineDeleteScope()
		}
		state.mu.Unlock()
	}
	e.renderInlineDeletePanel(p, msg, laneKey)
}

func (e *Engine) renderInlineDeletePanel(p Platform, msg *Message, laneKey string) {
	state := e.deleteModeStatePointer(laneKey)
	if state == nil {
		e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
		return
	}
	state.mu.Lock()
	var snap *deleteModeState
	if state.deleteMode != nil {
		snap = snapshotDeleteMode(state.deleteMode)
	}
	state.mu.Unlock()
	if snap == nil || snap.inlineScope == "" {
		e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
		return
	}
	agent, sessions := e.sessionContextForKey(laneKey)
	if agent == nil || sessions == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteModeStale))
		return
	}
	agentSessions, err := agent.ListSessions(e.ctx)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
		return
	}
	agentSessions = e.applySessionFilter(agentSessions, sessions, laneKey)

	switch snap.phase {
	case "confirm":
		e.renderInlineDeleteConfirm(p, msg, laneKey, sessions, snap, agentSessions)
	case "result":
		e.renderInlineDeleteResult(p, msg, snap)
	default:
		e.renderInlineDeleteSelect(p, msg, laneKey, sessions, snap, agentSessions)
	}
}

func (e *Engine) renderInlineDeleteSelect(p Platform, msg *Message, laneKey string, sessions *SessionManager, dm *deleteModeState, agentSessions []AgentSessionInfo) {
	if len(agentSessions) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgListEmpty))
		return
	}
	total := len(agentSessions)
	totalPages := (total + inlineUXPageSize - 1) / inlineUXPageSize
	page := dm.page
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * inlineUXPageSize
	end := min(start+inlineUXPageSize, total)
	activeSession := sessions.GetOrCreateActive(laneKey)
	activeAgentID := activeSession.GetAgentSessionID()
	activeLocalID := localSessionPrefix + activeSession.ID

	var sb strings.Builder
	title := e.i18n.T(MsgDeleteModeTitle)
	if totalPages > 1 {
		title = fmt.Sprintf("%s · %d/%d", title, page, totalPages)
	}
	sb.WriteString(title)
	sb.WriteString("\n")
	sb.WriteString(e.i18n.Tf(MsgDeleteModeSelectedCount, len(dm.selectedIDs)))
	if dm.hint != "" {
		sb.WriteString("\n")
		sb.WriteString(dm.hint)
	}

	var buttons [][]ButtonOption
	var row []ButtonOption
	for i := start; i < end; i++ {
		s := agentSessions[i]
		name := truncateRunes(e.inlineDeleteDisplayName(sessions, &s), 14)
		marker := "⬜"
		var data string
		if (activeAgentID != "" && s.ID == activeAgentID) || s.ID == activeLocalID {
			marker = "▶"
			// The active session cannot be deleted; tapping re-renders the
			// page instead of toggling.
			data = fmt.Sprintf("cmd:/delete ~p %s %d", dm.inlineScope, page)
		} else if _, selected := dm.selectedIDs[s.ID]; selected {
			marker = "☑"
			data = "cmd:/delete ~t " + inlineDeleteToken(dm.inlineScope, s.ID)
		} else {
			data = "cmd:/delete ~t " + inlineDeleteToken(dm.inlineScope, s.ID)
		}
		if !buttonDataFits(data) {
			continue
		}
		row = append(row, ButtonOption{Text: fmt.Sprintf("%s #%d %s", marker, i+1, name), Data: data})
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
		nav = append(nav, ButtonOption{Text: e.i18n.T(MsgCardPrev), Data: fmt.Sprintf("cmd:/delete ~p %s %d", dm.inlineScope, page-1)})
	}
	if page < totalPages {
		nav = append(nav, ButtonOption{Text: e.i18n.T(MsgCardNext), Data: fmt.Sprintf("cmd:/delete ~p %s %d", dm.inlineScope, page+1)})
	}
	if len(nav) > 0 {
		buttons = append(buttons, nav)
	}

	var actions []ButtonOption
	deleteLabel := fmt.Sprintf("%s (%d)", e.i18n.T(MsgDeleteModeDeleteSelected), len(dm.selectedIDs))
	if b, ok := btnIfFits(deleteLabel, "cmd:/delete ~c "+dm.inlineScope); ok {
		actions = append(actions, b)
	}
	if b, ok := btnIfFits(e.i18n.T(MsgDeleteModeCancel), "cmd:/delete ~x "+dm.inlineScope); ok {
		actions = append(actions, b)
	}
	if len(actions) > 0 {
		buttons = append(buttons, actions)
	}
	e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
}

func (e *Engine) renderInlineDeleteConfirm(p Platform, msg *Message, laneKey string, sessions *SessionManager, dm *deleteModeState, agentSessions []AgentSessionInfo) {
	names := make([]string, 0, len(dm.selectedIDs))
	for i := range agentSessions {
		if _, ok := dm.selectedIDs[agentSessions[i].ID]; ok {
			names = append(names, "- "+e.inlineDeleteDisplayName(sessions, &agentSessions[i]))
		}
	}
	if len(names) == 0 {
		// Everything selected disappeared (or was cleared). Return to the
		// picker with a hint instead of showing an empty confirmation.
		if state := e.deleteModeStatePointer(laneKey); state != nil {
			state.mu.Lock()
			if state.deleteMode != nil {
				state.deleteMode.phase = "select"
				state.deleteMode.hint = e.i18n.T(MsgDeleteModeEmptySelection)
			}
			state.mu.Unlock()
		}
		e.renderInlineDeletePanel(p, msg, laneKey)
		return
	}
	const maxConfirmNames = 30
	shown := names
	if len(shown) > maxConfirmNames {
		shown = shown[:maxConfirmNames]
	}
	var sb strings.Builder
	sb.WriteString(e.i18n.Tf(MsgDeleteModeConfirmInline, len(names)))
	sb.WriteString("\n\n")
	sb.WriteString(strings.Join(shown, "\n"))
	if len(names) > len(shown) {
		sb.WriteString("\n…")
	}
	buttons := [][]ButtonOption{{
		{Text: e.i18n.T(MsgDeleteModeConfirmButton), Data: "cmd:/delete ~s " + dm.inlineScope},
		{Text: e.i18n.T(MsgDeleteModeBackButton), Data: "cmd:/delete ~b " + dm.inlineScope},
	}}
	e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
}

func (e *Engine) renderInlineDeleteResult(p Platform, msg *Message, dm *deleteModeState) {
	text := e.i18n.T(MsgDeleteModeResultTitle)
	if strings.TrimSpace(dm.result) != "" {
		text += "\n\n" + dm.result
	}
	buttons := [][]ButtonOption{{{Text: e.i18n.T(MsgBtnBackToList), Data: "cmd:/list"}}}
	e.replyWithButtons(p, msg.ReplyCtx, text, buttons)
}

// handleInlineDeleteAction dispatches the ~-prefixed internal callbacks of the
// inline delete flow. Every mutating action carries the delete session scope
// so a button from an old panel cannot act on a newer selection.
func (e *Engine) handleInlineDeleteAction(p Platform, msg *Message, args []string) {
	laneKey := e.messageLaneKey(msg)
	sub := strings.TrimPrefix(args[0], "~")
	scopeArg := ""
	if len(args) > 1 {
		scopeArg = args[1]
	}

	// "cancel" is harmless without state; everything else needs a live scope.
	if sub == "x" {
		if state := e.deleteModeStatePointer(laneKey); state != nil {
			state.mu.Lock()
			if state.deleteMode != nil && (scopeArg == "" || state.deleteMode.inlineScope == scopeArg) {
				state.deleteMode = nil
			}
			state.mu.Unlock()
		}
		e.replyWithButtons(p, msg.ReplyCtx, e.i18n.T(MsgDeleteModeCancelled), [][]ButtonOption{{
			{Text: e.i18n.T(MsgBtnBackToList), Data: "cmd:/list"},
		}})
		return
	}

	state := e.deleteModeStatePointer(laneKey)
	if state == nil {
		e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
		return
	}

	switch sub {
	case "p":
		// args: ~p <scope> <page>
		if len(args) < 3 || scopeArg == "" {
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		state.mu.Lock()
		if state.deleteMode == nil || state.deleteMode.inlineScope != scopeArg {
			state.mu.Unlock()
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		if n, err := strconv.Atoi(args[2]); err == nil && n > 0 {
			state.deleteMode.page = n
		}
		state.deleteMode.phase = "select"
		state.deleteMode.hint = ""
		state.mu.Unlock()
		e.renderInlineDeletePanel(p, msg, laneKey)

	case "t":
		// args: ~t <token>
		token := ""
		if len(args) > 1 {
			token = args[1]
		}
		state.mu.Lock()
		dm := state.deleteMode
		if dm == nil || dm.inlineScope == "" || len(token) != len(dm.inlineScope)+16 || !strings.HasPrefix(token, dm.inlineScope) {
			state.mu.Unlock()
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		scope := dm.inlineScope
		state.mu.Unlock()

		agent, sessions := e.sessionContextForKey(laneKey)
		if agent == nil || sessions == nil {
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		agentSessions, err := agent.ListSessions(e.ctx)
		if err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgError, err))
			return
		}
		agentSessions = e.applySessionFilter(agentSessions, sessions, laneKey)
		matched, ok := matchInlineDeleteToken(agentSessions, scope, token)
		if !ok {
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		activeSession := sessions.GetOrCreateActive(laneKey)
		activeAgentID := activeSession.GetAgentSessionID()
		activeLocalID := localSessionPrefix + activeSession.ID
		state.mu.Lock()
		if state.deleteMode == nil || state.deleteMode.inlineScope != scope {
			state.mu.Unlock()
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		dm = state.deleteMode
		if matched.ID == activeLocalID || (activeAgentID != "" && matched.ID == activeAgentID) {
			dm.hint = e.i18n.T(MsgDeleteActiveDenied)
			dm.phase = "select"
		} else {
			if _, selected := dm.selectedIDs[matched.ID]; selected {
				delete(dm.selectedIDs, matched.ID)
			} else {
				dm.selectedIDs[matched.ID] = struct{}{}
			}
			dm.phase = "select"
			dm.hint = ""
		}
		state.mu.Unlock()
		e.renderInlineDeletePanel(p, msg, laneKey)

	case "c":
		state.mu.Lock()
		if state.deleteMode == nil || state.deleteMode.inlineScope != scopeArg {
			state.mu.Unlock()
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		if len(state.deleteMode.selectedIDs) == 0 {
			state.deleteMode.phase = "select"
			state.deleteMode.hint = e.i18n.T(MsgDeleteModeEmptySelection)
		} else {
			state.deleteMode.phase = "confirm"
			state.deleteMode.hint = ""
		}
		state.mu.Unlock()
		e.renderInlineDeletePanel(p, msg, laneKey)

	case "b":
		state.mu.Lock()
		if state.deleteMode == nil || state.deleteMode.inlineScope != scopeArg {
			state.mu.Unlock()
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		state.deleteMode.phase = "select"
		state.deleteMode.hint = ""
		state.mu.Unlock()
		e.renderInlineDeletePanel(p, msg, laneKey)

	case "s":
		state.mu.Lock()
		if state.deleteMode == nil || state.deleteMode.inlineScope != scopeArg {
			state.mu.Unlock()
			e.replyStaleList(p, msg, e.i18n.T(MsgDeleteModeStale), "cmd:/delete")
			return
		}
		if len(state.deleteMode.selectedIDs) == 0 {
			state.deleteMode.phase = "select"
			state.deleteMode.hint = e.i18n.T(MsgDeleteModeEmptySelection)
			state.mu.Unlock()
			e.renderInlineDeletePanel(p, msg, laneKey)
			return
		}
		ids := make(map[string]struct{}, len(state.deleteMode.selectedIDs))
		for id := range state.deleteMode.selectedIDs {
			ids[id] = struct{}{}
		}
		state.deleteMode.selectedIDs = make(map[string]struct{})
		state.deleteMode.phase = "deleting"
		state.deleteMode.hint = e.i18n.Tf(MsgDeleteModeDeletingBody, len(ids))
		state.mu.Unlock()

		lines := e.submitInlineDeleteSelection(laneKey, ids)

		if state := e.deleteModeStatePointer(laneKey); state != nil {
			state.mu.Lock()
			if state.deleteMode != nil && state.deleteMode.inlineScope == scopeArg {
				state.deleteMode.result = strings.Join(lines, "\n")
				state.deleteMode.hint = ""
				state.deleteMode.phase = "result"
			}
			state.mu.Unlock()
		}
		e.renderInlineDeletePanel(p, msg, laneKey)

	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgDeleteUsage))
	}
}

// inlineDeleteDisplayName returns a user-facing name for an inline delete
// panel without ever falling back to a raw session ID.
func (e *Engine) inlineDeleteDisplayName(sessions *SessionManager, s *AgentSessionInfo) string {
	if s == nil {
		return e.i18n.T(MsgUntitled)
	}
	if name := sessions.GetSessionName(s.ID); name != "" {
		return name
	}
	if summary := strings.Join(strings.Fields(s.Summary), " "); summary != "" {
		return summary
	}
	return e.i18n.T(MsgUntitled)
}

// submitInlineDeleteSelection mirrors submitDeleteModeSelection for the inline
// delete flow: missing sessions are reported only as an aggregate count so raw
// session IDs never appear in the visible result, and display names never fall
// back to session IDs.
func (e *Engine) submitInlineDeleteSelection(sessionKey string, selectedIDs map[string]struct{}) []string {
	agent, sessions := e.sessionContextForKey(sessionKey)
	deleter, ok := agent.(SessionDeleter)
	if !ok {
		return []string{e.i18n.T(MsgDeleteNotSupported)}
	}
	agentSessions, err := agent.ListSessions(e.ctx)
	if err != nil {
		return []string{e.i18n.Tf(MsgError, err)}
	}
	agentSessions = e.applySessionFilter(agentSessions, sessions, sessionKey)
	seen := make(map[string]struct{}, len(agentSessions))
	lines := make([]string, 0, len(selectedIDs))
	for i := range agentSessions {
		s := &agentSessions[i]
		seen[s.ID] = struct{}{}
		if _, ok := selectedIDs[s.ID]; !ok {
			continue
		}
		if line := e.inlineDeleteSingleSessionReply(deleter, s, sessions, sessionKey); line != "" {
			lines = append(lines, line)
		}
	}
	missing := 0
	for id := range selectedIDs {
		if _, ok := seen[id]; !ok {
			missing++
		}
	}
	if missing > 0 {
		lines = append(lines, e.i18n.Tf(MsgDeleteModeMissingGeneric, missing))
	}
	if len(lines) == 0 {
		lines = append(lines, e.i18n.T(MsgDeleteModeEmptySelection))
	}
	return lines
}

func (e *Engine) inlineDeleteSingleSessionReply(deleter SessionDeleter, matched *AgentSessionInfo, sessions *SessionManager, laneKey string) string {
	if matched == nil {
		return ""
	}
	if _, ok := sessions.OwnedAgentSessionIDs(laneKey)[matched.ID]; !ok {
		return e.i18n.T(MsgSessionOwnershipUnknown)
	}
	activeSession := sessions.GetOrCreateActive(laneKey)
	if activeSession.GetAgentSessionID() == matched.ID ||
		(matched.ID != "" && matched.ID == localSessionPrefix+activeSession.ID) {
		return e.i18n.T(MsgDeleteActiveDenied)
	}
	displayName := e.inlineDeleteDisplayName(sessions, matched)
	err := sessions.DeleteAgentSessionIfInactive(matched.ID, laneKey, func() error {
		return deleter.DeleteSession(e.ctx, matched.ID)
	})
	switch {
	case errors.Is(err, ErrAgentSessionActive):
		return e.i18n.T(MsgDeleteActiveDenied)
	case errors.Is(err, ErrAgentSessionActiveElsewhere):
		return e.i18n.Tf(MsgDeleteInUseDenied, displayName)
	case errors.Is(err, ErrSessionDeletionNotSupported):
		return e.i18n.T(MsgDeleteNotSupported)
	case err != nil:
		return e.i18n.Tf(MsgFailedToDeleteSession, displayName, err)
	}
	return fmt.Sprintf(e.i18n.T(MsgDeleteSuccess), displayName)
}
