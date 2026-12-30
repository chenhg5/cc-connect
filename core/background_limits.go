package core

import (
	"log/slog"
	"time"
)

// A single atomic load keeps reloads from mixing two different policies.
// Both an explicit zero and enabled=false disallow net new background work.
func (e *Engine) backgroundSettings() (bool, int) {
	limit := int(e.backgroundLimit.Load())
	return limit != 0, limit
}

func (l *Lane) occupiesSlot() bool {
	return l != nil && (l.Status.Active() || l.inputReserved)
}

func (cl *ChatLanes) activeBackground() int {
	count := 0
	if cl != nil {
		for key, l := range cl.Lanes {
			if key != cl.Foreground && l.occupiesSlot() {
				count++
			}
		}
	}
	return count
}

func (cl *ChatLanes) atBackgroundLimit(limit int) bool {
	return limit >= 0 && cl.activeBackground() >= limit
}

func (sm *SessionManager) activeBackground(baseKey string) int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.chatLanes[baseKey].activeBackground()
}

// Reserve before acknowledging a late async answer. The normal message path
// takes over the slot on acceptance. A rejected re-dispatch releases it too.
func (e *Engine) canResumeBackgroundInput(sm *SessionManager, key string) bool {
	_, limit := e.backgroundSettings()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	l := sm.laneByKeyLocked(key)
	if l == nil {
		return false
	}
	cl := sm.chatLanes[l.BaseKey]
	if key != cl.Foreground && !l.occupiesSlot() && cl.atBackgroundLimit(limit) {
		return false
	}
	l.inputReserved = true
	return true
}

func (sm *SessionManager) releaseBackgroundInput(key string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if l := sm.laneByKeyLocked(key); l != nil {
		l.inputReserved = false
	}
}

// beginLaneTurn is the last admission check for messages with a pinned lane
// (including voice and async re-dispatch). A queued follow-up keeps its slot.
func (sm *SessionManager) beginLaneTurn(key, question string, limit int) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	l := sm.laneByKeyLocked(key)
	if l == nil {
		return !IsLaneKey(key)
	}
	cl := sm.chatLanes[l.BaseKey]
	if key != cl.Foreground && !l.occupiesSlot() && cl.atBackgroundLimit(limit) {
		return false
	}
	l.WaitingInput = false
	l.Question = truncateLaneQuestion(question)
	l.StartedAt = time.Now()
	l.setStatus(LaneStatusRunning, "", l.StartedAt)
	sm.saveLocked()
	return true
}

func (e *Engine) backgroundLimitMessage() string {
	e.backgroundRejections.Add(1)
	e.logBackgroundUsage()
	enabled, limit := e.backgroundSettings()
	if !enabled {
		return e.i18n.T(MsgBgDisabled)
	}
	return e.i18n.Tf(MsgBgLimitReached, limit)
}

// Log aggregate process pressure, never prompts or transcript IDs.
func (e *Engine) logBackgroundUsage() {
	var active, live int
	e.interactiveMu.Lock()
	for _, st := range e.interactiveStates {
		if st == nil {
			continue
		}
		st.mu.Lock()
		if st.agentSession != nil && st.agentSession.Alive() {
			live++
			if st.backgroundState() && st.busySession != nil && st.busySession.Busy() {
				active++
			}
		}
		st.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	slog.Info("background task usage", "project", e.name, "active_background", active,
		"live_sessions", live, "rejections", e.backgroundRejections.Load())
}
