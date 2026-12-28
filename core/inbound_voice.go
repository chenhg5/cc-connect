package core

import (
	"context"
	"errors"
)

// sendInteractiveAgent is the sole AgentSession.Send handoff for an accepted
// interactive message. A committed voice retains its generation while it is
// queued; every send path must consume or abandon that receipt here.
func (e *Engine) sendInteractiveAgent(as AgentSession, prompt, messageID string, images []ImageAttachment, files []FileAttachment, voiceReceipt, inboundReceipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	return e.sendInteractiveAgentWithContext(context.Background(), as, prompt, messageID, images, files, voiceReceipt, inboundReceipt, p, sessionKey, actorID)
}

func (e *Engine) sendInteractiveAgentWithContext(ctx context.Context, as AgentSession, prompt, messageID string, images []ImageAttachment, files []FileAttachment, voiceReceipt, inboundReceipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	if voiceReceipt != nil {
		defer e.admissions.abandonVoice(voiceReceipt)
	}
	if inboundReceipt != nil {
		defer e.admissions.abandonInbound(inboundReceipt)
	}
	if as == nil {
		return errors.New("agent session became nil")
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if voiceReceipt != nil {
		if err := e.admissions.handoffVoice(voiceReceipt, p, sessionKey, actorID); err != nil {
			return err
		}
	}
	if inboundReceipt != nil {
		if err := e.admissions.handoffInbound(inboundReceipt, p, sessionKey, actorID); err != nil {
			return err
		}
	}
	if ctxSender, ok := as.(contextTurnSender); ok {
		return ctxSender.SendWithContext(ctx, prompt, messageID, images, files)
	}
	return as.Send(prompt, messageID, images, files)
}

// ReceiveAdmittedVoice is the opt-in strict STT entry. A platform must have
// admitted the original provider delivery before downloading its audio. Core
// validates that token against the unchanged original message and durably
// claims it before transcription. Existing platforms continue to use
// ReceiveMessage; none are switched by this API's presence.
func (e *Engine) ReceiveAdmittedVoice(p Platform, msg *Message, token *InboundAdmission) error {
	e.platformLifecycleMu.Lock()
	a := e.admissions
	e.platformLifecycleMu.Unlock()
	strict, strictPlatform := p.(StrictInboundAdmissionPlatform)
	if a == nil || !strictPlatform || !strict.RequiresStrictInboundAdmission() || msg == nil || token == nil || token.owner != a || e.ctx.Err() != nil {
		return ErrInboundUnavailable
	}
	namespace := msg.ChatID
	if namespace == "" {
		namespace = msg.ChannelKey
	}
	req := token.request // immutable after Core issuance
	if !sameInboundPlatformInstance(p, req.Platform) || namespace == "" || req.Namespace != namespace ||
		req.SessionKey != msg.SessionKey || req.ActorID != msg.UserID || req.MessageID != msg.MessageID ||
		req.CreateTimeMs != msg.UserMessageTimeMs || msg.UserMessageTimeMs <= 0 || msg.Platform != p.Name() ||
		msg.ProviderTimestampAbsent || msg.Recalled || msg.Audio == nil || len(msg.ReplayIDs) != 0 || msg.FromVoice {
		return ErrInboundUnavailable
	}
	if !e.speech.Enabled || e.speech.STT == nil || (NeedsConversion(msg.Audio.Format) && !HasFFmpeg()) ||
		!e.strictVoiceCurrentAccess(p, msg) {
		return ErrInboundUnavailable
	}
	lease, err := a.reserve([]*InboundAdmission{token})
	if err != nil {
		return err
	}
	// Reserve the admission slot on the chat's live foreground lane state.
	// After /bg the foreground lane key can differ from the platform chat key.
	interactiveKey := e.interactiveKeyForSessionKey(e.foregroundLaneKeyForSession(msg.SessionKey))
	receipt, err := a.claimVoice(lease, func() (func(), error) {
		return e.reserveCommittedVoiceSlot(interactiveKey, p, msg.ReplyCtx, token)
	})
	if err != nil {
		return err
	}
	defer e.releaseCommittedVoiceSlot(interactiveKey, token.key)
	defer func() {
		if !receipt.voiceTransferred {
			a.abandonVoice(receipt)
		}
	}()
	continued := *msg // never mutate the adapter's original message
	continued.committedVoiceReceipt = receipt
	e.processMessage(p, &continued)
	return nil
}

func (e *Engine) strictVoiceCurrentAccess(p Platform, msg *Message) bool {
	if detector, ok := p.(MessageRecallDetector); ok {
		recalled, err := detector.IsMessageRecalled(e.ctx, msg.ReplyCtx)
		if err != nil || recalled {
			return false
		}
	}
	// A recall lookup can block on provider HTTP. Read mutable actor and
	// ownership policy after it returns, never before that I/O.
	return sessionActorAllowed(p, msg.SessionKey, msg.UserID) && e.activeSessionOwned(e.sessions, msg.SessionKey)
}

// Called under admission.mu. State locks are acquired only in the permitted
// admission -> interactive -> state direction. The slot is visible to normal
// queue capacity checks and to the watermark during a slow transcription.
func (e *Engine) reserveCommittedVoiceSlot(interactiveKey string, p Platform, replyCtx any, token *InboundAdmission) (func(), error) {
	e.ensureInteractiveStateForQueueing(interactiveKey, p, replyCtx)
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	if state == nil {
		e.interactiveMu.Unlock()
		return nil, ErrInboundUnavailable
	}
	state.mu.Lock()
	defer e.interactiveMu.Unlock()
	defer state.mu.Unlock()
	if state.stopped && !state.restartQueuedOnExit {
		return nil, ErrInboundUnavailable
	}
	if len(state.pendingMessages)+len(state.committedVoiceSlots) >= e.maxQueuedMessages {
		return nil, ErrInboundCapacity
	}
	if state.committedVoiceSlots == nil {
		state.committedVoiceSlots = make(map[string]int64)
	}
	if _, exists := state.committedVoiceSlots[token.key]; exists {
		return nil, ErrInboundLease
	}
	state.committedVoiceSlots[token.key] = token.request.CreateTimeMs
	return func() { e.releaseCommittedVoiceSlot(interactiveKey, token.key) }, nil
}

func (e *Engine) releaseCommittedVoiceSlot(interactiveKey, tokenKey string) {
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	if state != nil {
		state.mu.Lock()
		delete(state.committedVoiceSlots, tokenKey)
		state.mu.Unlock()
	}
	e.interactiveMu.Unlock()
}
