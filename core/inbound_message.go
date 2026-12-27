package core

import (
	"errors"
)

// ReceiveAdmittedMessage is the committed entry for an ordinary provider
// delivery, including an adapter-coalesced batch. Every original member must
// carry its own Core-issued handle. The durable claim and UNKNOWN receipt are
// published together before any command, queue, or Agent side effect.
func (e *Engine) ReceiveAdmittedMessage(p Platform, msg *Message, tokens []*InboundAdmission) error {
	a := e.admissions
	strict, ok := p.(StrictInboundAdmissionPlatform)
	if a == nil || !ok || !strict.RequiresStrictInboundAdmission() || msg == nil ||
		msg.Recalled || msg.Audio != nil || msg.ProviderTimestampAbsent ||
		msg.Platform != p.Name() || msg.MessageID == "" || msg.UserMessageTimeMs <= 0 ||
		msg.SessionKey == "" || msg.UserID == "" || e.ctx.Err() != nil {
		return ErrInboundUnavailable
	}
	namespace := msg.ChatID
	if namespace == "" {
		namespace = msg.ChannelKey
	}
	if namespace == "" || !sessionActorAllowed(p, msg.SessionKey, msg.UserID) ||
		!e.activeSessionOwned(e.sessions, msg.SessionKey) {
		return ErrInboundUnavailable
	}
	canonical := false
	for _, token := range tokens {
		if token == nil || token.owner != a ||
			!sameInboundPlatformInstance(p, token.request.Platform) ||
			token.request.Namespace != namespace || token.request.SessionKey != msg.SessionKey ||
			token.request.ActorID != msg.UserID {
			return ErrInboundUnavailable
		}
		if token.request.MessageID == msg.MessageID && token.request.CreateTimeMs == msg.UserMessageTimeMs {
			canonical = true
		}
	}
	if !canonical {
		return ErrInboundUnavailable
	}
	lease, err := a.reserve(tokens)
	if err != nil {
		return err
	}
	// Reserve the admission slot on the chat's live foreground lane state.
	// After /bg the foreground lane key can differ from the platform chat key.
	interactiveKey := e.interactiveKeyForSessionKey(e.foregroundLaneKeyForSession(msg.SessionKey))
	receipt, err := a.claimPrepared(lease, func() (func(), error) {
		return e.reserveCommittedVoiceSlot(interactiveKey, p, msg.ReplyCtx, tokens[0])
	}, false)
	if err != nil {
		return err
	}
	defer e.releaseCommittedVoiceSlot(interactiveKey, tokens[0].key)
	copy := *msg
	copy.ReplayIDs = make([]string, 0, len(tokens))
	for _, token := range tokens {
		copy.ReplayIDs = append(copy.ReplayIDs, token.request.MessageID)
	}
	copy.committedInboundReceipt = receipt
	defer func() {
		if !receipt.inboundTransferred {
			a.abandonInbound(receipt)
		}
	}()
	// The durable write can block. Recheck mutable actor and workspace access
	// after it returns, before any command or queue side effect.
	if !sessionActorAllowed(p, copy.SessionKey, copy.UserID) || !e.activeSessionOwned(e.sessions, copy.SessionKey) {
		_ = e.replayClaims.finishStrictReceipt(receipt.id, DeliveryNotApplicable)
		return ErrInboundUnavailable
	}
	// The claim remains UNKNOWN if processing is interrupted after this point.
	// It must never be released for a retry that could duplicate a side effect.
	e.handleMessage(p, &copy)
	return nil
}

// CancelInbound records a terminal in-process withdrawal. Its ID tombstone
// prevents a second Admit of the same provider delivery in this Engine.
func (e *Engine) CancelInbound(token *InboundAdmission) error {
	if e.admissions == nil || token == nil || token.owner != e.admissions {
		return errors.Join(ErrInboundUnavailable, ErrInboundLease)
	}
	return e.admissions.cancel(token)
}
