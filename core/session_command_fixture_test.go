package core

// trackSessionCommandFixtures records the caller's ownership without changing
// its active session. Backend candidates alone no longer grant command access.
func trackSessionCommandFixtures(sm *SessionManager, key, agentName string, candidates []AgentSessionInfo) {
	known := sm.OwnedAgentSessionIDs(key)
	for _, candidate := range candidates {
		if _, ok := known[candidate.ID]; ok {
			continue
		}
		saved := sm.NewSideSession(key, candidate.Summary)
		saved.SetAgentSessionID(candidate.ID, agentName)
		known[candidate.ID] = struct{}{}
	}
}
