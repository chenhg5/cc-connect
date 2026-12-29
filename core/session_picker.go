package core

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// pickerScopeID binds a displayed choice to this store instance. Different
// workspaces may both have local session s1; an old choice must not resolve in
// the new workspace. This is a staleness guard, not an authorization boundary.
func (sm *SessionManager) pickerScopeID() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.pickerScope == "" {
		sm.pickerScope = GenerateToken(16)
	}
	return sm.pickerScope
}

func (sm *SessionManager) invalidatePickerScope() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.pickerScope = ""
}

func sessionPickerID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:8])
}

// References fit Telegram's 64-byte callback budget even for long backend IDs:
// "act:/switch " + "id:" + 32-byte scope + ":" + 16-byte ID hash.
func sessionPickerQuery(sm *SessionManager, id string) string {
	return "id:" + sm.pickerScopeID() + ":" + sessionPickerID(id)
}

// isSessionPickerQuery reports whether query has the generated opaque shape
// ("id:<scope>:<hash>"). Ordinary custom names such as "id:my draft" are not
// matched. Used to distinguish an expired/outdated button from a typed query
// so the former can offer a refresh button without echoing the token.
func isSessionPickerQuery(query string) bool {
	ref, explicit := strings.CutPrefix(query, "id:")
	if !explicit {
		return false
	}
	scope, id, valid := strings.Cut(ref, ":")
	return valid && len(scope) >= 24 && len(scope) <= 32 && len(id) == 16
}

func matchSessionPicker(candidates []AgentSessionInfo, sm *SessionManager, query string) (*AgentSessionInfo, bool) {
	ref, explicit := strings.CutPrefix(query, "id:")
	if !explicit {
		return nil, false
	}
	scope, id, valid := strings.Cut(ref, ":")
	// Preserve ordinary custom names such as "id:my draft". Only the opaque
	// generated shape is reserved, including after its store has expired.
	if !valid || len(scope) < 24 || len(scope) > 32 || len(id) != 16 {
		return nil, false
	}
	if sm == nil || scope != sm.pickerScopeID() {
		return nil, true
	}
	var selected *AgentSessionInfo
	for i := range candidates {
		if sessionPickerID(candidates[i].ID) == id {
			if selected != nil && selected.ID != candidates[i].ID {
				return nil, true // Hash ambiguity must never pick a winner.
			}
			selected = &candidates[i]
		}
	}
	return selected, true
}
