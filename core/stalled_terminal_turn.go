package core

import (
	"sync/atomic"
	"time"
)

const (
	stalledTerminalTurnAge = 2 * time.Minute
	terminalTurnHeartbeat  = 5 * time.Second
)

// terminalDeliverySender reports a successful, attributed terminal result
// after delivering it on Events. The callback belongs to this Send alone.
// Implementations must withhold it for uncorrelated or unsuccessful results.
type terminalDeliverySender interface {
	SendWithTerminalDelivery(prompt, messageID string, images []ImageAttachment, files []FileAttachment, delivered func()) error
}

type terminalTurn struct {
	generation uint64
	// The turn, heartbeat, and stopped flag are checked together under
	// interactiveState.mu. Send and the adapter's reader report independently.
	heartbeat   time.Time
	sent        atomic.Bool
	deliveredAt atomic.Pointer[time.Time]
}

// SetRecoverStalledTerminalTurn enables recovery of a foreground loop that
// stops making progress with its terminal result queued. Set before starting.
func (e *Engine) SetRecoverStalledTerminalTurn(enabled bool) {
	e.recoverStalledTerminalTurn = enabled
}

// beginTerminalTurnLocked is called just before dispatch for each admitted
// prompt. Consecutive queued turns can share a generation but never a receipt.
func (e *Engine) beginTerminalTurnLocked(state *interactiveState, gen uint64, track bool) *terminalTurn {
	if !e.recoverStalledTerminalTurn || e.busyMessageSteer.Load() || !track || state.stopped || state.laneKey == "" || state.background.Load() {
		state.terminalTurn = nil
		return nil
	}
	if _, ok := state.agentSession.(terminalDeliverySender); !ok {
		return nil
	}
	turn := &terminalTurn{generation: gen}
	state.terminalTurn = turn
	return turn
}

func (s *interactiveState) tickTerminalTurn(gen uint64, eventEndsTurn bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return false
	}
	if s.terminalTurn == nil || s.terminalTurn.generation != gen {
		return true
	}
	if eventEndsTurn {
		// Once the consumer enters terminal handling, allow it to finish
		// closing out the turn. This watchdog covers queued results only.
		s.terminalTurn = nil
	} else {
		s.terminalTurn.heartbeat = time.Now()
	}
	return true
}

func (s *interactiveState) isRecoveringTerminalTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recoveringTerminalTurn
}

type stalledTerminalRecovery struct {
	state       *interactiveState
	generation  uint64
	agent       AgentSession
	platform    Platform
	replyCtx    any
	finishClose func()
}

func (e *Engine) closeStalledTerminalTurn(key string, recovery *stalledTerminalRecovery) error {
	defer recovery.finishClose()
	err := e.closeAgentSession(key, recovery.agent, &recovery.state.harnessIDs, recovery.platform, recovery.replyCtx)
	e.cleanupInteractiveState(key, recovery.state)
	return err
}

// claimStalledTerminalTurn invalidates the old owner and reserves the next
// generation before teardown. Competing messages cannot start the same
// process again or take a lock that the recovering input already owns.
func (e *Engine) claimStalledTerminalTurn(key string, session *Session) (*stalledTerminalRecovery, bool) {
	if !e.recoverStalledTerminalTurn {
		return nil, false
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	state := e.interactiveStates[key]
	if state == nil {
		return nil, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.busySession != session {
		return nil, false
	}
	if state.recoveringTerminalTurn {
		return nil, true
	}
	turn := state.terminalTurn
	if turn == nil || e.busyMessageSteer.Load() || state.stopped || state.background.Load() || state.restartQueuedOnExit ||
		state.steerPending != nil || state.steerUncertain || state.agentSession == nil ||
		!state.agentSession.Alive() || !turn.sent.Load() || turn.heartbeat.IsZero() {
		return nil, false
	}
	deliveredAt := turn.deliveredAt.Load()
	now := time.Now()
	if deliveredAt == nil || now.Sub(*deliveredAt) < stalledTerminalTurnAge ||
		now.Sub(turn.heartbeat) < stalledTerminalTurnAge {
		return nil, false
	}
	generation, ok := session.replaceBusyLock(turn.generation)
	if !ok {
		return nil, false
	}
	// Own the process and register its close before the retired loop or a
	// concurrent reset can touch the state or try to start a replacement.
	recovery := &stalledTerminalRecovery{
		state: state, generation: generation, agent: state.agentSession,
		platform: state.platform, replyCtx: state.replyCtx, finishClose: e.beginSessionClose(key),
	}
	state.agentSession = nil
	state.terminalTurn = nil
	state.recoveringTerminalTurn = true
	state.markStoppedLocked()
	return recovery, true
}
