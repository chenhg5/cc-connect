package core

import "strings"

// SessionSharePlatform exposes the authenticated scope of an original message.
// In a group it returns an exact audience identifier and a reply context
// confined to that audience. Synthetic messages and callbacks are ineligible.
type SessionSharePlatform interface {
	SessionShareScope(msg *Message) (scope SessionShareScope, ok bool)
}

type SessionShareScope struct {
	Direct   bool
	Audience string
	ReplyCtx any
	SentAtMs int64 // provider timestamp from the original event
}

const sharedSideRunMarker = "#share:"

type sessionShareActor struct {
	platform Platform
	userID   string
}

type sessionShare struct {
	audience   string
	ownerKey   string
	sessionID  string
	transcript string
	sentAtMs   int64
}

func (e *Engine) cmdSessionShare(p Platform, msg *Message, raw string) {
	platform, supported := p.(SessionSharePlatform)
	if !supported || msg.UserID == "" || msg.TargetSessionID != "" || msg.FromVoice {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return
	}
	scope, ok := platform.SessionShareScope(msg)
	if !ok || scope.SentAtMs <= 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return
	}
	args := ""
	if i := strings.IndexAny(raw, " \t"); i >= 0 {
		args = strings.TrimSpace(raw[i:])
	}
	fields := strings.Fields(args)
	actor := sessionShareActor{p, msg.UserID}
	reply := func(key MsgKey) {
		e.reply(p, scope.ReplyCtx, e.i18n.T(key))
	}

	switch {
	case scope.Direct && args == "revoke":
		// Remember the revocation timestamp so a delayed grant cannot
		// reopen sharing. When timestamps tie, revocation wins.
		e.sessionSharesMu.Lock()
		current := e.sessionShares[actor]
		if current.ownerKey != "" && current.ownerKey != msg.SessionKey || current.sentAtMs > scope.SentAtMs {
			e.sessionSharesMu.Unlock()
			reply(MsgSessionShareUnavailable)
			return
		}
		e.setSessionShareLocked(actor, sessionShare{ownerKey: msg.SessionKey, sentAtMs: scope.SentAtMs})
		e.sessionSharesMu.Unlock()
		reply(MsgSessionShareRevoked)
	case e.multiWorkspace:
		reply(MsgSessionShareUnavailable)
	case scope.Direct && len(fields) == 3 && fields[0] == "grant" && fields[1] == "full-session":
		e.grantSessionShare(p, msg, actor, fields[2], scope.SentAtMs)
	case !scope.Direct && args == "audience":
		e.reply(p, scope.ReplyCtx, e.i18n.Tf(MsgSessionShareAudience, scope.Audience))
	case !scope.Direct && strings.HasPrefix(args, "run "):
		e.runSessionShare(p, msg, scope, actor, strings.TrimSpace(args[4:]))
	default:
		reply(MsgSessionShareUsage)
	}
}

func (e *Engine) grantSessionShare(p Platform, msg *Message, actor sessionShareActor, audience string, sentAtMs int64) {
	policy, ok := p.(SessionAccessPolicy)
	ownerKey := msg.SessionKey
	selected := e.sessions.ActiveSession(ownerKey)
	if !ok || policy.SessionIsShared(ownerKey) || e.messageLaneKey(msg) != ownerKey ||
		selected == nil || e.sendWorkDirForSession(ownerKey) != "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return
	}
	transcript := selected.GetAgentSessionID()
	if _, owned := e.sessions.OwnedAgentSessionIDs(ownerKey)[transcript]; !owned {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return
	}
	e.sessionSharesMu.Lock()
	if current := e.sessionShares[actor]; current.sentAtMs >= sentAtMs {
		e.sessionSharesMu.Unlock()
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return
	}
	e.setSessionShareLocked(actor, sessionShare{audience, ownerKey, selected.ID, transcript, sentAtMs})
	e.sessionSharesMu.Unlock()
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSessionShareGranted, selected.ID, audience))
}

func (e *Engine) setSessionShareLocked(actor sessionShareActor, share sessionShare) {
	if e.sessionShares == nil {
		e.sessionShares = make(map[sessionShareActor]sessionShare)
	}
	e.sessionShares[actor] = share
}

func (e *Engine) runSessionShare(p Platform, source *Message, scope SessionShareScope, actor sessionShareActor, prompt string) {
	if prompt == "" || e.matchBannedWord(prompt) != "" {
		e.reply(p, scope.ReplyCtx, e.i18n.T(MsgBannedWordBlocked))
		return
	}

	// Acquiring the target's turn lock and checking the grant are one
	// admission decision. Revocation prevents subsequent admissions.
	e.sessionSharesMu.Lock()
	share, ok := e.sessionShares[actor]
	selected := e.sessions.ActiveSession(share.ownerKey)
	if !ok || scope.Audience == "" || share.audience != scope.Audience || scope.SentAtMs <= share.sentAtMs || selected == nil || selected.ID != share.sessionID ||
		selected.GetAgentSessionID() != share.transcript || !sessionActorAllowed(p, share.ownerKey, source.UserID) ||
		e.sendWorkDirForSession(share.ownerKey) != "" {
		e.sessionSharesMu.Unlock()
		e.reply(p, scope.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return
	}
	lockGen, _ := selected.tryLockTurn(true)
	e.sessionSharesMu.Unlock()
	if lockGen == 0 {
		e.reply(p, scope.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}

	msg := *source
	msg.ReplyCtx = scope.ReplyCtx
	msg.Content = prompt
	msg.shareTranscript = share.transcript
	msg.Images, msg.Files, msg.Location = nil, nil, nil
	if msg.MessageID != "" && !e.taskStatuses.TransitionForActor(msg.SessionKey, msg.MessageID, msg.UserID, TaskReceived) {
		selected.Unlock(lockGen)
		return
	}
	if msg.committedInboundReceipt != nil {
		msg.committedInboundReceipt.inboundTransferred = true
	}
	go e.processSessionShare(p, &msg, selected, share, lockGen)
}

func (e *Engine) processSessionShare(p Platform, msg *Message, selected *Session, share sessionShare, lockGen uint64) {
	fail := func() {
		if msg.committedInboundReceipt != nil {
			e.admissions.abandonInbound(msg.committedInboundReceipt)
		}
		e.taskStatuses.Transition(msg.SessionKey, msg.MessageID, TaskFailed)
		selected.Unlock(lockGen)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
	}
	if !e.beginTurn() {
		fail()
		return
	}
	defer e.endTurn()

	ownerKey := share.ownerKey
	sessions := e.sessions
	agent := e.agent
	if _, owned := sessions.OwnedAgentSessionIDs(ownerKey)[share.transcript]; !owned ||
		e.hasInteractiveState(ownerKey+webSideRunMarker+share.sessionID) ||
		e.cleanupInteractiveStateWithPolicy(ownerKey, true) != nil ||
		!e.awaitSessionClose(ownerKey) || e.hasUnsafeResume(ownerKey, share.transcript) ||
		sessions.ActiveSession(ownerKey) != selected || selected.GetAgentSessionID() != share.transcript {
		fail()
		return
	}
	if validator, ok := agent.(SessionIDValidator); ok && !validator.ValidateSessionID(e.ctx, share.transcript, selected.GetAgentCwd()) {
		fail()
		return
	}
	selected.TouchUserActivity()
	e.processInteractiveMessageWith(p, msg, selected, agent, sessions, ownerKey+sharedSideRunMarker+selected.ID, "", msg.SessionKey, ownerKey, lockGen)
}
