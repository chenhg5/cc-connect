package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const busySteerAckTimeout = 30 * time.Second

// mutedJobSteerNote tells the agent that a muted scheduled job became visible.
const mutedJobSteerNote = "[cc-connect: the user wrote during this muted scheduled task. The task is no longer muted: " +
	"your final answer is delivered to the user, so answer the message below there, along with anything the task had to report. " +
	"Do not end with NO_REPLY.]\n\n"

// SetBusyMessageMode is safe during configuration reload. In-flight sends
// retain their ownership; disabling steer only stops new native dispatch.
func (e *Engine) SetBusyMessageMode(mode string) {
	enabled := strings.EqualFold(strings.TrimSpace(mode), "steer")
	e.busyMessageSteer.Store(enabled)
	if !enabled {
		return
	}
	type wake struct {
		state   *interactiveState
		session *Session
		key     string
	}
	var pending []wake
	e.interactiveMu.Lock()
	for _, state := range e.interactiveStates {
		if state == nil {
			continue
		}
		state.mu.Lock()
		if state.busySession != nil && len(state.pendingMessages) > 0 {
			pending = append(pending, wake{state, state.busySession, state.pendingMessages[0].msgSessionKey})
		}
		state.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	for _, item := range pending {
		_, sessions := e.sessionContextForKey(item.key)
		e.kickBusySteerDispatcher(item.state, item.session, sessions)
	}
}

func busySteerEligible(msg *Message) bool {
	return msg.Audio == nil && msg.Location == nil && !msg.FromVoice &&
		(strings.TrimSpace(msg.Content) != "" || len(msg.Images) > 0 || len(msg.Files) > 0)
}

func nativeBusySender(as AgentSession) (BusySteerSender, bool) {
	sender, ok := as.(BusySteerSender)
	return sender, ok && sender.SupportsBusySteer()
}

// enqueueBusyInput records one admission. Waiting for startup/another ACK is
// temporary: an eligible head is dispatched as soon as the sender is ready.
func (e *Engine) enqueueBusyInput(p Platform, msg *Message, key string, preferSteer bool, notice MsgKey, session *Session, sessions *SessionManager) bool {
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	if state == nil {
		e.interactiveMu.Unlock()
		return false
	}
	state.mu.Lock()
	e.interactiveMu.Unlock()
	if (state.startErr != nil && supportsResumeChoices(p)) || (state.stopped && !state.restartQueuedOnExit) || state.steerUncertain {
		state.mu.Unlock()
		return false
	}
	// A committed delivery has already been ordered by its strict admission
	// claim; only legacy messages are subject to the local watermark.
	if msg.committedVoiceReceipt == nil && msg.committedInboundReceipt == nil && e.isStaleUserMessageLocked(state, msg.UserMessageTimeMs) {
		snap := userMessageWatermarkSnapshotLocked(state)
		state.mu.Unlock()
		e.logStaleUserMessageDropped("reject_before_queue", msg, key, snap)
		return true
	}
	reserved := len(state.committedVoiceSlots)
	if msg.committedVoiceReceipt != nil && len(msg.committedVoiceReceipt.tokens) == 1 {
		if _, own := state.committedVoiceSlots[msg.committedVoiceReceipt.tokens[0].key]; own {
			reserved--
		}
	}
	if msg.committedInboundReceipt != nil && len(msg.committedInboundReceipt.tokens) > 0 {
		if _, own := state.committedVoiceSlots[msg.committedInboundReceipt.tokens[0].key]; own {
			reserved--
		}
	}
	depth := len(state.pendingMessages) + reserved
	if state.steerPending != nil {
		depth++
	}
	if depth >= e.maxQueuedMessages {
		state.mu.Unlock()
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgQueueFull, depth))
		return true
	}
	if msg.MessageID != "" && !e.taskStatuses.TransitionForActor(msg.SessionKey, msg.MessageID, msg.UserID, TaskReceived) {
		state.mu.Unlock()
		return true // an already accepted delivery must not enter the queue twice
	}
	q := queuedBusyInput(p, msg)
	q.steerWhenReady = preferSteer && busySteerEligible(msg) && !state.stopped && !state.restartQueuedOnExit &&
		session != nil && session.Busy() &&
		(state.steerStarting || (!state.steerAdmissionClosed && !state.steerHandoff))
	if state.agentSession != nil {
		if _, native := nativeBusySender(state.agentSession); !native || !state.agentSession.Alive() {
			q.steerWhenReady = false
		}
	}
	if q.steerWhenReady {
		notice = MsgSteerWaiting
	}
	accepted := make(chan struct{})
	q.accepted = accepted
	receipt := make(chan struct{})
	q.receiptSent = receipt
	state.pendingMessages = append(state.pendingMessages, q)
	// The queue now owns the committed receipt; the admission entry point must
	// not abandon it when handleMessage returns. A committed voice frees its
	// transcribing slot because the queued message accounts for it instead.
	if msg.committedVoiceReceipt != nil && len(msg.committedVoiceReceipt.tokens) == 1 {
		delete(state.committedVoiceSlots, msg.committedVoiceReceipt.tokens[0].key)
		msg.committedVoiceReceipt.voiceTransferred = true
	}
	if msg.committedInboundReceipt != nil {
		msg.committedInboundReceipt.inboundTransferred = true
	}
	busySession := state.busySession
	queueDepth := len(state.pendingMessages)
	state.mu.Unlock()
	if busySession != nil {
		busySession.TouchUserActivity()
	}
	runMessageAccepted(msg)
	slog.Debug("user message accepted into queue",
		"session", msg.SessionKey,
		"interactive_key", key,
		"msg_id", msg.MessageID,
		"msg_create_time_ms", msg.UserMessageTimeMs,
		"queue_depth", queueDepth,
	)
	slog.Info("message queued for busy session",
		"session", msg.SessionKey,
		"user", msg.UserName,
		"queue_depth", queueDepth,
	)
	if q.steerWhenReady {
		close(accepted)
		// Receipt IO is independent of native dispatch. Final feedback waits for
		// this receipt, but the next file/text need not wait for platform latency.
		go func() {
			if !msg.QuietQueueNotice {
				e.reply(p, msg.ReplyCtx, e.i18n.T(notice))
			}
			close(receipt)
		}()
	} else {
		if !msg.QuietQueueNotice {
			e.reply(p, msg.ReplyCtx, e.i18n.T(notice))
		}
		close(receipt)
		close(accepted)
	}
	if session != nil && sessions != nil {
		e.kickBusySteerDispatcher(state, session, sessions)
	}
	return true
}

// A single dispatcher owns native writes for each interactive state. It checks
// readiness and claims the head atomically, then does all IO outside state.mu.
func (e *Engine) kickBusySteerDispatcher(state *interactiveState, session *Session, sessions *SessionManager) {
	state.mu.Lock()
	if state.steerDispatcherRunning || state.stopped || state.steerUncertain ||
		state.steerAdmissionClosed || state.steerHandoff || state.agentSession == nil ||
		len(state.pendingMessages) == 0 || !state.pendingMessages[0].steerWhenReady || !e.busyMessageSteer.Load() {
		state.mu.Unlock()
		return
	}
	state.steerDispatcherRunning = true
	state.mu.Unlock()
	go e.dispatchBusySteerQueue(state, session, sessions)
}

func (e *Engine) dispatchBusySteerQueue(state *interactiveState, session *Session, sessions *SessionManager) {
	for {
		state.mu.Lock()
		if state.stopped || state.steerUncertain || state.steerHandoff || state.steerAdmissionClosed ||
			state.steerPending != nil || len(state.pendingMessages) == 0 || !state.pendingMessages[0].steerWhenReady ||
			!e.busyMessageSteer.Load() || !session.Busy() {
			state.steerDispatcherRunning = false
			state.mu.Unlock()
			return
		}
		q := state.pendingMessages[0]
		as := state.agentSession
		sender, native := nativeBusySender(as)
		if as == nil || !as.Alive() || !native {
			state.pendingMessages[0].steerWhenReady = false
			state.steerDispatcherRunning = false
			state.mu.Unlock()
			e.replyBusyInput(q, MsgSteerFallbackQueue)
			return
		}
		// Admission callbacks must complete before sending; platform receipt
		// IO is independent and must not delay native dispatch.
		if q.accepted != nil {
			select {
			case <-q.accepted:
			default:
				state.steerDispatcherRunning = false
				state.mu.Unlock()
				return
			}
		}
		state.pendingMessages = state.pendingMessages[1:]
		done := make(chan struct{})
		state.steerPending = done
		state.steerInputTimeMs = q.userMessageTimeMs
		if state.stopCh == nil {
			state.stopCh = make(chan struct{})
		}
		stop := state.stopCh
		state.mu.Unlock()
		e.deliverBusyInput(state, session, sessions, as, sender, q, done, stop, "")
	}
}

var errBusySteerAdmission = errors.New("busy steer admission unavailable")

// sendBusySteer applies the same admission handoff as sendInteractiveAgent
// immediately before the native steer write. A definite SteerNotAcceptedError
// proves the adapter did not write the input, so the handoff is restored for
// the queued fallback to deliver the same admitted message once.
func (e *Engine) sendBusySteer(ctx context.Context, sender BusySteerSender, prompt string, q queuedMessage) (SteerResult, error) {
	voice, inbound := q.committedVoiceReceipt, q.committedInboundReceipt
	if voice == nil && inbound == nil {
		return sender.SendBusySteer(ctx, prompt, q.messageID, q.images, q.files)
	}
	if voice != nil {
		if err := e.admissions.handoffVoice(voice, q.platform, q.msgSessionKey, q.userID); err != nil {
			e.admissions.abandonVoice(voice)
			if inbound != nil {
				e.admissions.abandonInbound(inbound)
			}
			return SteerResult{}, fmt.Errorf("%w: %v", errBusySteerAdmission, err)
		}
	}
	if inbound != nil {
		if err := e.admissions.handoffInbound(inbound, q.platform, q.msgSessionKey, q.userID); err != nil {
			if voice != nil {
				e.admissions.abandonVoice(voice)
			}
			e.admissions.abandonInbound(inbound)
			return SteerResult{}, fmt.Errorf("%w: %v", errBusySteerAdmission, err)
		}
	}
	result, err := sender.SendBusySteer(ctx, prompt, q.messageID, q.images, q.files)
	var rejected *SteerNotAcceptedError
	if errors.As(err, &rejected) {
		rearmed := true
		if voice != nil {
			rearmed = e.rearmBusySteerVoice(voice) && rearmed
		}
		if inbound != nil {
			rearmed = e.rearmBusySteerInbound(inbound) && rearmed
		}
		if !rearmed {
			e.abandonQueuedReceipt(&q)
			return SteerResult{}, fmt.Errorf("%w: %v", errBusySteerAdmission, err)
		}
		return result, err
	}
	e.abandonQueuedReceipt(&q)
	return result, err
}

// rearmBusySteerInbound restores pending handoff state after a definite
// pre-write steer rejection so the queued Send fallback may deliver the same
// admitted message. Reset or access revocation permanently refuses rearm.
func (e *Engine) rearmBusySteerInbound(receipt *InboundCommittedReceipt) bool {
	a := e.admissions
	if a == nil || receipt == nil || receipt.owner != a || len(receipt.tokens) == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	for _, t := range receipt.tokens {
		if !a.validLocked(t) || t.state != inboundConsumed ||
			!sessionActorAllowed(t.request.Platform, t.request.SessionKey, t.request.ActorID) ||
			!a.engine.activeSessionOwned(a.engine.sessions, t.request.SessionKey) {
			return false
		}
	}
	for _, t := range receipt.tokens {
		t.inboundPending = true
	}
	a.reclaimGenerationsLocked()
	return true
}

// rearmBusySteerVoice mirrors rearmBusySteerInbound for a committed voice.
func (e *Engine) rearmBusySteerVoice(receipt *InboundCommittedReceipt) bool {
	a := e.admissions
	if a == nil || receipt == nil || receipt.owner != a || !receipt.voiceContinued || len(receipt.tokens) != 1 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	t := receipt.tokens[0]
	if a.closed || !a.validLocked(t) || t.state != inboundConsumed ||
		!sessionActorAllowed(t.request.Platform, t.request.SessionKey, t.request.ActorID) ||
		!a.engine.activeSessionOwned(a.engine.sessions, t.request.SessionKey) {
		return false
	}
	t.voicePending = true
	a.reclaimGenerationsLocked()
	return true
}

func (e *Engine) deliverBusyInput(state *interactiveState, session *Session, sessions *SessionManager, as AgentSession, sender BusySteerSender, q queuedMessage, done chan struct{}, stop <-chan struct{}, successNotice MsgKey) {
	ctx, cancel := context.WithTimeout(e.ctx, busySteerAckTimeout)
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	// The user takes part in the running job from here on. Left muted, the
	// answer to their message would be discarded with the rest of its output.
	state.mu.Lock()
	muted, _ := state.platform.(*mutePlatform)
	state.mu.Unlock()
	content := q.content
	if muted != nil {
		content = mutedJobSteerNote + content
	}
	prompt := e.buildSenderPrompt(content, q.userID, q.userName, q.msgPlatform, q.msgSessionKey, q.channelKey, q.sentAtMs)
	result, err := e.sendBusySteer(ctx, sender, prompt, q)
	cancel()
	var rejected *SteerNotAcceptedError
	definite := errors.As(err, &rejected)
	invalidAdmission := errors.Is(err, errBusySteerAdmission)
	unknown := !definite && !invalidAdmission && (err != nil || (result.Disposition != SteerQueued && result.Disposition != SteerStarted && result.Disposition != SteerHandled))
	state.mu.Lock()
	stopped := state.stopped || state.agentSession != as
	if !stopped {
		q.steerWhenReady = false
		if muted != nil && !definite && !invalidAdmission && state.platform == Platform(muted) {
			state.platform = muted.Platform
			slog.Info("muted job made visible by a steered message", "session", q.msgSessionKey, "kind", muted.kind, "job", muted.jobID)
		}
		switch {
		case definite:
			state.pendingMessages = append([]queuedMessage{q}, state.pendingMessages...)
		case unknown:
			state.steerUncertain = true
			state.steerAdmissionClosed = true
		case result.Disposition == SteerStarted && !result.ContinuesTurn:
			q.alreadySent = true
			state.pendingMessages = append([]queuedMessage{q}, state.pendingMessages...)
			state.steerAdmissionClosed = true
		}
		if !definite && !invalidAdmission {
			if q.userMessageTimeMs > state.currentTurnUserMessageTimeMs && (result.Disposition != SteerStarted || result.ContinuesTurn) {
				state.currentTurnUserMessageTimeMs = q.userMessageTimeMs
			}
			// The latest input is no longer the original, replayable prompt.
			session.ClearAgentPrompt()
			session.AddHistory("user", q.content)
		}
	}
	state.mu.Unlock()
	if !stopped && !definite && !invalidAdmission {
		sessions.Save()
	}
	state.mu.Lock()
	state.steerPending = nil
	state.steerInputTimeMs = 0
	close(done)
	state.mu.Unlock()
	if stopped {
		e.abandonQueuedReceipt(&q)
		e.replyBusyInput(q, MsgPsSendFailed)
	} else if invalidAdmission {
		e.replyBusyInput(q, MsgMessageAdmissionUnavailable)
	} else if definite {
		e.replyBusyInput(q, MsgSteerFallbackQueue)
	} else if unknown {
		slog.Warn("busy-steer: delivery unconfirmed; automatic input paused", "session", q.msgSessionKey, "error", err)
		e.dropQueueForUncertainSteer(state)
		e.replyBusyInput(q, MsgSteerDeliveryUnknown)
	} else if successNotice != "" && (result.Disposition != SteerStarted || result.ContinuesTurn) {
		e.replyBusyInput(q, successNotice)
	} else {
		e.replyBusyInput(q, busySteerReplyKey(result.Disposition))
	}
}

func (e *Engine) waitBusyInputAccepted(state *interactiveState, q queuedMessage) bool {
	if q.accepted == nil {
		return true
	}
	select {
	case <-q.accepted:
		return true
	case <-state.stopSignal():
		return false
	case <-e.ctx.Done():
		return false
	}
}

func queuedBusyInput(p Platform, msg *Message) queuedMessage {
	return queuedMessage{
		messageID: msg.MessageID, platform: p, replyCtx: msg.ReplyCtx,
		content: msg.Content, images: msg.Images, files: msg.Files, fromVoice: msg.FromVoice,
		committedVoice:          msg.committedVoiceReceipt != nil,
		committedVoiceReceipt:   msg.committedVoiceReceipt,
		committedInboundReceipt: msg.committedInboundReceipt,
		silentEmpty:             msg.SilentEmpty,
		userID:                  msg.UserID, userName: msg.UserName, msgPlatform: msg.Platform,
		msgSessionKey: msg.SessionKey, channelKey: msg.ChannelKey, userMessageTimeMs: msg.UserMessageTimeMs,
		sentAtMs: msg.sentAtForPrompt(),
	}
}

func (e *Engine) finishBusySteerAdmission(state *interactiveState) {
	state.mu.Lock()
	state.steerStarting = false
	state.steerAdmissionClosed = true
	done := state.steerPending
	state.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-state.stopSignal():
		case <-e.ctx.Done():
		}
	}
	var fallback []queuedMessage
	state.mu.Lock()
	if !state.stopped && !state.steerUncertain {
		for index := range state.pendingMessages {
			if state.pendingMessages[index].steerWhenReady {
				fallback = append(fallback, state.pendingMessages[index])
				state.pendingMessages[index].steerWhenReady = false
			}
		}
	}
	state.mu.Unlock()
	for _, input := range fallback {
		e.replyBusyInput(input, MsgSteerFallbackQueue)
	}
}

func (e *Engine) rejectUncertainSteer(p Platform, msg *Message, key string) bool {
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	uncertain := false
	if state != nil {
		state.mu.Lock()
		uncertain = state.steerUncertain && !state.stopped
		state.mu.Unlock()
	}
	e.interactiveMu.Unlock()
	if uncertain {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSteerInputPaused))
	}
	return uncertain
}

func (e *Engine) dropQueueForUncertainSteer(state *interactiveState) bool {
	state.mu.Lock()
	uncertain := state.steerUncertain
	var pending []queuedMessage
	if uncertain {
		pending = state.pendingMessages
		state.pendingMessages = nil
	}
	state.mu.Unlock()
	for _, q := range pending {
		e.abandonQueuedReceipt(&q)
		e.replyBusyInput(q, MsgSteerQueueNotDelivered)
	}
	return uncertain
}

// abandonQueuedReceipt settles the strict inbound admission claim of a queued
// message that will never reach an AgentSession.Send.
func (e *Engine) abandonQueuedReceipt(q *queuedMessage) {
	if q == nil || e.admissions == nil {
		return
	}
	if q.committedVoiceReceipt != nil {
		e.admissions.abandonVoice(q.committedVoiceReceipt)
	}
	if q.committedInboundReceipt != nil {
		e.admissions.abandonInbound(q.committedInboundReceipt)
	}
}

func busySteerReplyKey(d SteerDisposition) MsgKey {
	switch d {
	case SteerQueued:
		return MsgSteerQueued
	case SteerStarted:
		return MsgSteerStarted
	case SteerHandled:
		return MsgSteerHandled
	default:
		return MsgSteerDeliveryUnknown
	}
}

func (e *Engine) sealBusySteerHandoff(state *interactiveState) {
	state.mu.Lock()
	state.steerHandoff = true
	state.mu.Unlock()
	e.finishBusySteerAdmission(state)
}

func (e *Engine) replyBusyInput(q queuedMessage, notice MsgKey) {
	go func() {
		if q.receiptSent != nil {
			select {
			case <-q.receiptSent:
			case <-e.ctx.Done():
				return
			}
		}
		e.reply(q.platform, q.replyCtx, e.i18n.T(notice))
	}()
}
