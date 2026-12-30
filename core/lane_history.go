package core

import (
	"sort"
	"strings"
)

// LaneDisplaySession is a read-only lookup. A retained conversation can
// outlive its active binding, for example after an empty-session prune.
func (sm *SessionManager) LaneDisplaySession(key string) *Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.laneDisplaySessionLocked(key)
}

func (sm *SessionManager) laneDisplaySessionLocked(key string) *Session {
	if s := sm.sessions[sm.activeSession[key]]; s != nil {
		return s
	}
	ids := sm.userSessions[key]
	for i := len(ids) - 1; i >= 0; i-- {
		if s := sm.sessions[ids[i]]; s != nil {
			s.mu.Lock()
			hidden := s.HiddenFromList
			s.mu.Unlock()
			if !hidden {
				return s
			}
		}
	}
	return nil
}

// Only remove a never-used default. Keep the lane number valid for the
// return shortcut and let the next message allocate a fresh session.
func (sm *SessionManager) dropEmptyLaneSessionLocked(l *Lane) {
	if l.Status != LaneStatusIdle || l.inputReserved || l.WaitingInput || len(sm.userSessions[l.Key]) != 1 {
		return
	}
	s := sm.sessions[sm.activeSession[l.Key]]
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy || len(s.History) > 0 || s.AgentSessionID != "" || len(s.PastAgentSessionIDs) > 0 ||
		s.Name != "default" || s.ActiveProvider != "" || s.HiddenFromList || !s.LastUserActivity.IsZero() {
		return
	}
	delete(sm.sessions, s.ID)
	delete(sm.activeSession, l.Key)
	delete(sm.userSessions, l.Key)
}

// LaneWithHistory reads both the bounded index and previously archived lanes.
// Never search the provider's project-wide transcript list for an old lane.
func (sm *SessionManager) LaneWithHistory(baseKey string, id int) *Lane {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return cloneLane(sm.laneWithHistoryLocked(baseKey, id))
}

func (sm *SessionManager) laneWithHistoryLocked(baseKey string, id int) *Lane {
	cl := sm.chatLanes[baseKey]
	if cl == nil || id < 1 {
		return nil
	}
	key := LaneKeyForID(baseKey, id)
	if l := cl.Lanes[key]; l != nil {
		return l
	}
	if id >= cl.NextID {
		return nil
	}
	s := sm.laneDisplaySessionLocked(key)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.HiddenFromList || (len(s.History) == 0 && s.AgentSessionID == "" && s.Name == "default") {
		return nil
	}
	l := &Lane{ID: id, Key: key, BaseKey: baseKey, Status: LaneStatusIdle, Archived: true,
		CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, FinishedAt: s.UpdatedAt}
	for i := len(s.History) - 1; i >= 0; i-- {
		if s.History[i].Role == "user" {
			l.Question = truncateLaneQuestion(s.History[i].Content)
			l.StartedAt = s.History[i].Timestamp
			break
		}
	}
	if l.Question == "" && s.Name != "default" {
		l.Question = truncateLaneQuestion(s.Name)
	}
	return l
}

// LaneHistory includes the original bucket (#1), synthetic buckets and any
// live lanes. Retention never changes transcript ownership or duplicates it.
func (sm *SessionManager) LaneHistory(baseKey string) []*Lane {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	cl := sm.chatLanes[baseKey]
	if cl == nil {
		return nil
	}
	out := make([]*Lane, 0, len(cl.Lanes))
	for key, l := range cl.Lanes {
		if l == nil || key == cl.Foreground {
			continue
		}
		cp := cloneLane(l)
		if l.Status == LaneStatusIdle && l.Question == "" {
			s := sm.laneDisplaySessionLocked(key)
			if s == nil {
				continue
			}
			s.mu.Lock()
			empty := len(s.History) == 0 && s.AgentSessionID == "" && s.Name == "default"
			if s.Name != "default" {
				cp.Question = truncateLaneQuestion(s.Name)
			}
			s.mu.Unlock()
			if empty {
				continue
			}
			if cp.Question == "" {
				cp.Question = truncateLaneQuestion(lastUserQuestionFromSession(s))
			}
		}
		out = append(out, cp)
	}
	for key := range sm.userSessions {
		if cl.Lanes[key] != nil || (key != baseKey && !strings.HasPrefix(key, baseKey+laneKeyMarker)) {
			continue
		}
		id := parseLaneID(key)
		if LaneKeyForID(baseKey, id) != key {
			continue
		}
		if l := sm.laneWithHistoryLocked(baseKey, id); l != nil {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}
