package core

import (
	"context"
	"time"
)

const (
	// An unset project option differs from an explicit zero, which disables
	// idle process reclamation even for background sessions.
	unsetAgentSessionIdleTimeout = -1
	defaultBackgroundIdleTimeout = 15 * time.Minute
)

// ResetAgentSessionIdleTimeout restores the default behavior when a project
// removes agent_session_idle_timeout_mins on reload.
func (e *Engine) ResetAgentSessionIdleTimeout() {
	e.setAgentSessionIdlePolicy(unsetAgentSessionIdleTimeout)
}

func (e *Engine) setAgentSessionIdlePolicy(timeout time.Duration) {
	e.setResumeAwareIdlePolicy(timeout, 0)
}

func (e *Engine) setResumeAwareIdlePolicy(resumeTimeout, noResumeTimeout time.Duration) {
	prevResume := e.agentSessionIdleTimeoutNanos.Swap(int64(resumeTimeout))
	prevNoResume := e.agentSessionNoResumeIdleTimeoutNanos.Swap(int64(noResumeTimeout))
	if prevResume == int64(resumeTimeout) && prevNoResume == int64(noResumeTimeout) {
		return
	}
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	for key, state := range e.interactiveStates {
		e.refreshLaneIdleClose(key, state)
	}
}

// refreshLaneIdleClose applies a foreground switch or setting change to a
// process that may already be idle. Busy turns arm their own timer on exit.
func (e *Engine) refreshLaneIdleClose(key string, state *interactiveState) {
	if state == nil {
		return
	}
	state.mu.Lock()
	if state.busySession != nil && state.busySession.Busy() {
		cancel := state.detachIdleCloseLocked()
		state.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	state.mu.Unlock()
	e.scheduleAgentSessionIdleClose(key, state)
}

func (e *Engine) idleTimeoutForStateLocked(state *interactiveState) time.Duration {
	resumeTimeout := time.Duration(e.agentSessionIdleTimeoutNanos.Load())
	if resumeTimeout == unsetAgentSessionIdleTimeout {
		if !state.backgroundState() || state.busySession == nil {
			return 0
		}
		if id := state.busySession.GetAgentSessionID(); id == "" || id == ContinueSession {
			return 0
		}
		return defaultBackgroundIdleTimeout
	}
	noResumeTimeout := time.Duration(e.agentSessionNoResumeIdleTimeoutNanos.Load())
	if noResumeTimeout > 0 && !sessionSupportsNativeResume(e.agent, state.agentSession) {
		return noResumeTimeout
	}
	return resumeTimeout
}

// idleTimeoutLocked is checked both when arming and when firing. The caller
// holds state.mu. The foreground drain still holds the session's busy lock
// while arming the timer, so we check that lock separately at expiry.
func (e *Engine) idleTimeoutLocked(state *interactiveState) time.Duration {
	timeout := e.idleTimeoutForStateLocked(state)
	if timeout <= 0 || state.stopped || state.agentSession == nil || !state.agentSession.Alive() ||
		state.pending != nil || state.pendingUserInput != nil || state.unsolicitedTurnActive ||
		len(state.pendingMessages) != 0 || state.queuedDispatch != nil {
		return 0
	}
	return timeout
}

// detachIdleCloseLocked removes and returns the pending idle-close cancel func
// without invoking it. Call it under state.mu and run the returned func (if
// any) after releasing the lock — an injected test hook may block inside
// cancel(), so it must never run while state.mu is held.
func (state *interactiveState) detachIdleCloseLocked() context.CancelFunc {
	cancel := state.agentSessionIdleCancel
	state.agentSessionIdleCancel = nil
	state.agentSessionIdleToken = 0
	return cancel
}
