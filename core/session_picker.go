package core

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// pickerScopeID binds a displayed choice to this store. Different workspaces
// may both have local session s1; an old choice must not resolve in the new
// workspace. This is a staleness guard, not an authorization boundary.
//
// The scope is persisted with the store snapshot so a /list card stays valid
// when the manager is recreated from the same file (idle workspace reaping in
// multi-workspace mode, or a process restart). Only /dir changes call
// invalidatePickerScope and rotate it.
func (sm *SessionManager) pickerScopeID() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.pickerScope == "" {
		sm.pickerScope = GenerateToken(16)
		// Persist the freshly minted scope right away: a /list card can be
		// shown before any other state change, and the store may be reaped
		// or restarted before the next Save. Without this write the new
		// manager would mint a different token and the card would fail.
		sm.saveLocked()
	}
	return sm.pickerScope
}

// pickerScopeCurrent returns the current scope without minting one. A manager
// that has not shown a picker yet has no valid scope to match against.
func (sm *SessionManager) pickerScopeCurrent() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.pickerScope
}

// invalidatePickerScope rotates the scope so choices shown before a /dir
// change cannot resolve afterwards. The rotated value is persisted at once so
// a manager rebuilt from the same file before the next Save still rejects the
// pre-change choices.
func (sm *SessionManager) invalidatePickerScope() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.pickerScope = GenerateToken(16)
	sm.saveLocked()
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
	if sm == nil || scope != sm.pickerScopeCurrent() {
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
