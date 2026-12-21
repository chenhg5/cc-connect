package core

import (
	"errors"
	"time"
)

// NativeContextCompactionSupporter reports whether the configured backend
// can compact a thread with a protocol operation.
type NativeContextCompactionSupporter interface {
	SupportsNativeContextCompaction() bool
}

// NativeContextCompactionSession starts manual compaction on a specific thread.
// A nil start error acknowledges the request. The result channel then supplies
// exactly one outcome (nil on confirmed completion).
type NativeContextCompactionSession interface {
	StartContextCompaction(threadID string) (<-chan error, error)
}

var (
	ErrContextCompactionUnsupported = errors.New("native context compaction is unsupported")
	ErrContextCompactionBusy        = errors.New("thread has active work")
	ErrContextCompactionFailed      = errors.New("context compaction failed")
	ErrContextCompactionUnknown     = errors.New("context compaction outcome is unknown")
)

const nativeContextCompactionTimeout = 3 * time.Minute

func supportsContextCommand(agent Agent) bool {
	native, ok := agent.(NativeContextCompactionSupporter)
	return ok && native.SupportsNativeContextCompaction()
}

func (e *Engine) contextCommandTarget(p Platform, msg *Message) (*SessionManager, string) {
	if workspace := e.sendWorkDirForSession(msg.SessionKey); workspace != "" {
		agent, sessions, err := e.getOrCreateWorkspaceAgent(workspace)
		if err == nil && supportsContextCommand(agent) {
			return sessions, workspace + ":" + e.messageLaneKey(msg)
		}
		return nil, ""
	}
	agent, sessions, key, err := e.commandContext(p, msg)
	if err != nil || !supportsContextCommand(agent) {
		return nil, ""
	}
	return sessions, key
}

func (e *Engine) cmdContext(p Platform, msg *Message, sessions *SessionManager, key string) {
	lane := e.messageLaneKey(msg)
	session := sessions.ActiveSession(lane)
	state := e.lookupInteractiveState(key)
	if session == nil || state == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextUnavailable))
		return
	}
	threadID := session.GetAgentSessionID()
	state.mu.Lock()
	live := state.agentSession
	state.mu.Unlock()
	if live == nil || !live.Alive() || threadID == "" || live.CurrentSessionID() != threadID {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextUnavailable))
		return
	}
	usage := replyFooterSessionContextUsage(live)
	switch {
	case usage == nil || (usage.UsedTokens <= 0 && usage.ContextWindow <= 0) ||
		sessions.ActiveSessionID(lane) != session.ID || session.GetAgentSessionID() != threadID:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextUnavailable))
	case usage.UsedTokens <= 0 && usage.ContextWindow > 0:
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgContextCountUnavailable, usage.ContextWindow))
	case usage.ContextWindow <= 0:
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgContextWindowUnavailable, usage.UsedTokens))
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgContextUsage, usage.UsedTokens,
			max(0, usage.ContextWindow-usage.UsedTokens), usage.ContextWindow))
	}
}

func (e *Engine) cmdNativeContextCompaction(p Platform, msg *Message, agent Agent, sessions *SessionManager, key, workspace string) {
	if e.rejectUncertainSteer(p, msg, key) {
		return
	}
	lane := e.messageLaneKey(msg)
	session := sessions.ActiveSession(lane)
	if session == nil || session.GetAgentSessionID() == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCompressNoSession))
		return
	}
	gen, locked := session.TryLock()
	if !locked {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}
	if !e.beginTurn() {
		session.Unlock(gen)
		return
	}
	if msg.committedInboundReceipt != nil {
		msg.committedInboundReceipt.inboundTransferred = true
	}
	go func() {
		defer e.endTurn()
		e.runNativeContextCompaction(p, msg, agent, session, sessions, key, workspace, gen)
	}()
}

func (e *Engine) runNativeContextCompaction(p Platform, msg *Message, agent Agent, session *Session, sessions *SessionManager, key, workspace string, gen uint64) {
	receipt := msg.committedInboundReceipt
	if receipt != nil {
		defer e.admissions.abandonInbound(receipt)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			session.Unlock(gen)
		}
	}()
	lane := e.messageLaneKey(msg)
	threadID := session.GetAgentSessionID()
	if threadID == "" || sessions.AgentSessionActiveElsewhere(threadID, lane) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCompressNoSession))
		return
	}
	state := e.getOrCreateInteractiveStateWithResumePolicy(key, p, msg.ReplyCtx, session, sessions, agent, msg.SessionKey, lane, false, threadID)
	if state == nil || state.isStopped() || !session.ownsBusyLock(gen) {
		return
	}

	// Claim the same foreground queue and event-reader ownership as /compress.
	e.sealBusySteerHandoff(state)
	if e.dropQueueForUncertainSteer(state) {
		return
	}
	e.stopUnsolicitedReader(state)
	e.cancelAgentSessionIdleClose(state)
	state.mu.Lock()
	live := state.agentSession
	state.platform, state.replyCtx = p, msg.ReplyCtx
	state.workspaceDir = workspace
	state.mu.Unlock()

	compactor, ok := live.(NativeContextCompactionSession)
	if !ok || !live.Alive() || live.CurrentSessionID() != threadID {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgFailedToStartAgentSession))
		e.drainOrphanedQueue(session, sessions, key, agent, workspace, gen)
		unlocked = true
		return
	}

	if receipt != nil {
		if err := e.admissions.handoffInbound(receipt, p, msg.SessionKey, msg.UserID); err != nil {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgMessageAdmissionUnavailable))
			e.drainQueuedMessagesAfterCompress(state, session, sessions, key, &unlocked, gen)
			return
		}
	}
	// The stop path uses this lock before deciding whether the running
	// agent can be kept alive. Give it a stable view of RPC submission.
	state.goalMu.Lock()
	if state.isStopped() || !session.ownsBusyLock(gen) || session.GetAgentSessionID() != threadID ||
		sessions.ActiveSessionID(lane) != session.ID {
		state.goalMu.Unlock()
		return
	}
	result, err := compactor.StartContextCompaction(threadID)
	state.goalMu.Unlock()
	if err == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextCompactionAccepted))
		var settled bool
		err, settled = e.waitNativeContextCompaction(state, result)
		if !settled {
			if e.ctx.Err() == nil {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextCompactionUnknown))
				if !state.isStopped() {
					e.cleanupInteractiveState(key, state)
				}
			}
			return
		}
	}
	if state.isStopped() || !session.ownsBusyLock(gen) {
		return
	}
	switch {
	case err == nil:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCompressDone))
	case errors.Is(err, ErrContextCompactionUnsupported):
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextCompactionUnavailable))
	case errors.Is(err, ErrContextCompactionBusy):
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
	case errors.Is(err, ErrContextCompactionFailed):
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextCompactionFailed))
	default:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgContextCompactionUnknown))
	}
	if !live.Alive() {
		e.recoverAfterCompressExit(state, session, sessions, key, gen)
		unlocked = true
		return
	}
	e.drainQueuedMessagesAfterCompress(state, session, sessions, key, &unlocked, gen)
}

func (e *Engine) waitNativeContextCompaction(state *interactiveState, result <-chan error) (error, bool) {
	timer := time.NewTimer(nativeContextCompactionTimeout)
	defer timer.Stop()
	select {
	case err, open := <-result:
		if !open {
			return ErrContextCompactionUnknown, false
		}
		return err, true
	case <-timer.C:
	case <-state.stopSignal():
	case <-e.ctx.Done():
	}
	return ErrContextCompactionUnknown, false
}
