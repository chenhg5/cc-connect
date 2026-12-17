package core

// ChatWelcomeProvider supplies local introductory text for an authenticated
// private-chat entry. Empty text means the event is already handled or denied.
// It must never invoke an agent or enqueue a conversational message.
type ChatWelcomeProvider func(sessionKey, userID string) string

type ChatWelcomeAware interface {
	SetChatWelcomeProvider(ChatWelcomeProvider)
}

func (e *Engine) prepareChatWelcome(p Platform, key, actor string) string {
	if actor == "" || !sessionActorAllowed(p, key, actor) || !e.sessions.claimChatWelcome(key, actor) {
		return ""
	}
	name := e.name
	if name == "" {
		name = e.agent.Name()
	}
	return e.i18n.Tf(MsgWelcome, name) + "\n\n" + e.i18n.T(MsgTeamWelcomeRules)
}

// claimChatWelcome records an at-most-once attempt per authenticated private
// conversation, independently of /new, transcript IDs and local history.
// An ambiguous send outcome is not automatically retried; /start remains usable.
func (sm *SessionManager) claimChatWelcome(key, actor string) bool {
	if key == "" || actor == "" {
		return false
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.welcomeSeen == nil {
		sm.welcomeSeen = make(map[string]bool)
	}
	identity := key + "\x00" + actor
	if sm.welcomeSeen[identity] {
		return false
	}
	sm.welcomeSeen[identity] = true
	sm.saveLocked()
	return true
}
