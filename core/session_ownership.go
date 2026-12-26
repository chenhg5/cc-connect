package core

// OwnedAgentSessionIDs returns the agent transcript IDs uniquely tracked under
// userKey, including IDs retained after a session reset. Empty, unknown and
// multiply owned IDs are absent: an empty result means no access, never an
// invitation to fall back to an agent's project-wide list.
//
// userKey is the platform's conversation key, not an actor ID. A platform that
// deliberately shares keys between people must impose its own shared-session
// policy before using this set as a per-person access boundary.
//
// Unlike KnownAgentSessionIDs and AgentSessionOwners, this query does not fall
// back to legacyData's project-wide visibility. A legacy store can still prove
// ownership of explicitly recorded IDs without exposing its untracked ones.
func (sm *SessionManager) OwnedAgentSessionIDs(userKey string) map[string]struct{} {
	owned := make(map[string]struct{})
	if sm == nil || userKey == "" {
		return owned
	}
	for id, owner := range sm.transcriptOwners() {
		if owner == userKey {
			owned[id] = struct{}{}
		}
	}
	return owned
}

// transcriptOwners retains ambiguous IDs so other views can deny access.
func (sm *SessionManager) transcriptOwners() map[string]string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	owners := make(map[string]string)
	record := func(id, key string) {
		if id == "" || id == ContinueSession {
			return
		}
		if owner, found := owners[id]; !found {
			owners[id] = key
		} else if owner != key {
			// The empty owner is a sticky ambiguous marker. Do not pick a
			// winner based on randomized map iteration or session ordering.
			owners[id] = ""
		}
	}
	for key, ids := range sm.userSessions {
		for _, sid := range ids {
			s := sm.sessions[sid]
			if s == nil {
				continue
			}
			s.mu.Lock()
			record(s.AgentSessionID, key)
			for _, id := range s.PastAgentSessionIDs {
				record(id, key)
			}
			s.mu.Unlock()
		}
	}
	return owners
}

// Move only the personal menu bucket explicitly authenticated by the platform.
// An existing chat selection takes precedence over a legacy menu selection.
func (sm *SessionManager) mergePrivateMenu(key, menu string) {
	if menu == "" || key == menu {
		return
	}
	sm.mu.Lock()
	if len(sm.userSessions[menu]) == 0 {
		sm.mu.Unlock()
		return
	}
	sm.userSessions[key] = append(sm.userSessions[key], sm.userSessions[menu]...)
	if sm.activeSession[key] == "" {
		sm.activeSession[key] = sm.activeSession[menu]
	}
	delete(sm.userSessions, menu)
	delete(sm.activeSession, menu)
	sm.mu.Unlock()
	sm.Save()
}
