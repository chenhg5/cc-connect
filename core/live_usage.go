package core

import "net/http"

type usageSender struct {
	platform, userID string
}

// A later heartbeat or scheduled job can hold the same session lock.
// Only the generation acquired by the user counts toward the dashboard.
type liveTurn struct {
	session    *Session
	generation uint64
	sender     usageSender
}

type liveUsage struct {
	ActiveUsers     int `json:"active_users"`
	RunningUsers    int `json:"running_users"`
	QueuedUsers     int `json:"queued_users"`
	RunningRequests int `json:"running_requests"`
	QueuedRequests  int `json:"queued_requests"`
}

// Snapshot each state briefly without taking interactiveMu, which can
// be held across startup of an external agent. Keep identities local.
func collectLiveUsage(engines []*Engine) liveUsage {
	active, running, queued := map[usageSender]bool{}, map[usageSender]bool{}, map[usageSender]bool{}
	var counts liveUsage
	for _, e := range engines {
		e.liveStates.Range(func(_, value any) bool {
			state := value.(*interactiveState)
			state.mu.Lock()
			defer state.mu.Unlock()
			if state.stopped && !state.restartQueuedOnExit {
				return true
			}
			turn := state.liveTurn
			if turn.session != nil && turn.sender.userID != "" && turn.sender.platform != "" {
				if gen, _ := turn.session.busyLockSnapshot(); gen != 0 && gen == turn.generation {
					running[turn.sender] = true
					active[turn.sender] = true
					counts.RunningRequests++
				}
			}
			for _, q := range state.pendingMessages {
				if q.userID == "" || q.msgPlatform == "" {
					continue
				}
				sender := usageSender{q.msgPlatform, q.userID}
				queued[sender] = true
				active[sender] = true
				counts.QueuedRequests++
			}
			return true
		})
	}
	counts.ActiveUsers, counts.RunningUsers, counts.QueuedUsers = len(active), len(running), len(queued)
	return counts
}

func (m *ManagementServer) handleLiveUsage(w http.ResponseWriter, r *http.Request) {
	// Unlike the legacy management endpoints, live usage is opt-in via a configured token.
	if m.token == "" {
		mgmtError(w, http.StatusForbidden, "live usage requires a management token")
		return
	}
	if r.Method != http.MethodGet {
		mgmtError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	m.mu.RLock()
	engines := make([]*Engine, 0, len(m.engines))
	for _, e := range m.engines {
		engines = append(engines, e)
	}
	m.mu.RUnlock()
	w.Header().Set("Cache-Control", "no-store")
	mgmtJSON(w, http.StatusOK, collectLiveUsage(engines))
}
