package core

// SessionAccessPolicy lets an adapter describe its authenticated conversation
// keys without teaching core about platform-specific ID formats.
type SessionAccessPolicy interface {
	SessionIsShared(sessionKey string) bool
	SessionActorAllowed(sessionKey, userID string) bool
}

func sessionActorAllowed(p Platform, key, userID string) bool {
	policy, ok := p.(SessionAccessPolicy)
	return !ok || policy.SessionActorAllowed(key, userID)
}

func (e *Engine) platformForSessionKey(key string) Platform {
	for _, p := range e.platformSnapshot() {
		if p.Name() == extractPlatformName(key) {
			return p
		}
	}
	return nil
}

// setTurnActorLocked prevents one member's "allow all" consent from leaking
// into another member's later turn in an explicitly shared conversation.
// The caller must hold state.mu.
func (state *interactiveState) setTurnActorLocked(actor string) {
	if state.currentActorID != actor {
		state.approveAll = false
	}
	state.currentActorID = actor
}

func sharedSessionCommand(source Platform, key, command string) bool {
	switch command {
	case "bg", "fg", "list", "switch", "history", "delete", "search", "name", "current", "delete-mode", "group":
	default:
		return false
	}
	policy, ok := source.(SessionAccessPolicy)
	return ok && policy.SessionIsShared(key)
}

// A prompt's actor is captured when the turn starts, not inferred from a shared
// conversation key or from a card's embedded values. Legacy adapters retain
// their existing behavior for ownerless prompts until they provide a policy.
func promptActorAllowed(p Platform, owner, actor string) bool {
	if owner != "" {
		return actor == owner
	}
	_, strict := p.(SessionAccessPolicy)
	return !strict
}

// activeSessionOwned also covers persisted active bindings created before
// session command filtering was enforced. A fresh local session has no provider
// transcript yet; an existing transcript must have an unambiguous owner.
func (e *Engine) activeSessionOwned(sm *SessionManager, key string) bool {
	if sm == nil || key == "" {
		return false
	}
	id := sm.GetOrCreateActive(key).GetAgentSessionID()
	if id == "" {
		return true
	}
	_, owned := sm.OwnedAgentSessionIDs(key)[id]
	return owned
}
