package core

import (
	"strings"
	"time"
)

// pendingTextInputTTL bounds how long a ForceReply prompt can capture the
// user's next plain-text message. After it expires the text goes to the agent
// as usual.
const pendingTextInputTTL = 5 * time.Minute

// pendingTextInputState remembers a prompt that is waiting for a one-line
// text reply (rename / search). It is stored on the lane's interactiveState
// and consumed by the next plain-text message from the same user.
type pendingTextInputState struct {
	kind      string // "name" | "search"
	userID    string
	targetID  string // "name": agent session ID to rename
	expiresAt time.Time
}

func (e *Engine) setPendingTextInput(msg *Message, st *pendingTextInputState) {
	interactiveKey := e.interactiveKeyForMessage(msg)
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[interactiveKey]
	if !ok || state == nil {
		state = &interactiveState{}
		e.interactiveStates[interactiveKey] = state
	}
	e.interactiveMu.Unlock()
	state.mu.Lock()
	state.pendingTextInput = st
	state.mu.Unlock()
}

func (e *Engine) clearPendingTextInput(interactiveKey string) {
	if interactiveKey == "" {
		return
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	state.pendingTextInput = nil
	state.mu.Unlock()
}

// handlePendingTextInput consumes the user's reply to a ForceReply prompt.
// Commands are never consumed (the command dispatcher clears the pending
// prompt first), and replies from another user in a shared chat are ignored.
func (e *Engine) handlePendingTextInput(p Platform, msg *Message, content, interactiveKey string) bool {
	if strings.HasPrefix(strings.TrimSpace(content), "/") {
		e.clearPendingTextInput(interactiveKey)
		return false
	}
	if interactiveKey == "" {
		interactiveKey = e.interactiveKeyForMessage(msg)
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return false
	}
	now := time.Now()
	state.mu.Lock()
	st := state.pendingTextInput
	if st == nil {
		state.mu.Unlock()
		return false
	}
	if !st.expiresAt.IsZero() && now.After(st.expiresAt) {
		state.pendingTextInput = nil
		state.mu.Unlock()
		return false
	}
	if st.userID != "" && msg.UserID != "" && st.userID != msg.UserID {
		state.mu.Unlock()
		return false
	}
	state.pendingTextInput = nil
	state.mu.Unlock()

	switch st.kind {
	case "name":
		name := strings.TrimSpace(content)
		if name == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameUsage))
			return true
		}
		if st.targetID == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameNoSession))
			return true
		}
		e.sessions.SetSessionName(st.targetID, name)
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgNameSetCompact, name))
		return true
	case "search":
		keyword := strings.TrimSpace(content)
		if keyword == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSearchUsage))
			return true
		}
		e.cmdSearch(p, msg, []string{keyword})
		return true
	}
	return false
}

// promptForSessionName starts the ForceReply rename prompt for the active
// session. Returns false when the platform cannot prompt for text input.
func (e *Engine) promptForSessionName(p Platform, msg *Message) bool {
	prompter, ok := p.(TextInputPrompter)
	if !ok {
		return false
	}
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return true
	}
	laneKey := e.messageLaneKey(msg)
	if !e.activeSessionOwned(sessions, laneKey) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
		return true
	}
	session := sessions.GetOrCreateActive(laneKey)
	targetID := session.GetAgentSessionID()
	if targetID == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameNoSession))
		return true
	}
	current := e.currentSessionDisplayName(agent, sessions, targetID)
	e.setPendingTextInput(msg, &pendingTextInputState{
		kind: "name", userID: msg.UserID, targetID: targetID,
		expiresAt: time.Now().Add(pendingTextInputTTL),
	})
	if err := prompter.PromptTextInput(e.ctx, msg.ReplyCtx, e.i18n.Tf(MsgNamePrompt, current), truncateRunes(current, 32)); err != nil {
		e.clearPendingTextInput(e.interactiveKeyForMessage(msg))
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgNameUsage))
	}
	return true
}

// promptForSearch starts the ForceReply search prompt.
func (e *Engine) promptForSearch(p Platform, msg *Message) bool {
	prompter, ok := p.(TextInputPrompter)
	if !ok {
		return false
	}
	e.setPendingTextInput(msg, &pendingTextInputState{
		kind: "search", userID: msg.UserID,
		expiresAt: time.Now().Add(pendingTextInputTTL),
	})
	if err := prompter.PromptTextInput(e.ctx, msg.ReplyCtx, e.i18n.T(MsgSearchPrompt), ""); err != nil {
		e.clearPendingTextInput(e.interactiveKeyForMessage(msg))
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSearchUsage))
	}
	return true
}
