package core

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

// ManagedPermissionCardSender returns authenticated, request-scoped permission
// callbacks and permits the conversation's authorized participants to use them.
type ManagedPermissionCardSender interface {
	CardSender
	SupportsManagedPermissionCards() bool
}

type permissionReviewPolicy struct {
	approvers map[string]struct{}
	timeout   time.Duration
}

type permissionReview struct {
	policy   *permissionReviewPolicy
	platform Platform
	deadline time.Time
	decision chan string
}

// SetPermissionReview replaces the project policy. A zero timeout disables it.
func (e *Engine) SetPermissionReview(approvers []string, timeout time.Duration) {
	if timeout <= 0 {
		e.permissionReview.Store(nil)
		return
	}
	members := make(map[string]struct{}, len(approvers))
	for _, approver := range approvers {
		members[approver] = struct{}{}
	}
	e.permissionReview.Store(&permissionReviewPolicy{approvers: members, timeout: timeout})
}

func (p *permissionReviewPolicy) allows(platform Platform, actor string) bool {
	if actor == "" {
		return false
	}
	_, ok := p.approvers[platform.Name()+":"+actor]
	return ok
}

func (e *Engine) acceptPermissionReview(p Platform, msg *Message, pending *pendingPermission, scoped bool, action string) bool {
	review := pending.review
	if review.platform != p || !msg.IsPermissionResponse || !scoped ||
		(action != "allow" && action != "deny") || !time.Now().Before(review.deadline) ||
		e.permissionReview.Load() != review.policy ||
		!review.policy.allows(p, msg.UserID) || !sessionActorAllowed(p, msg.SessionKey, msg.UserID) {
		return true
	}
	select {
	case review.decision <- action:
	default:
	}
	return true
}

func managedPermissionDenial() PermissionResult {
	return PermissionResult{Behavior: "deny", Message: "No authorized approval was received for this action."}
}

func (e *Engine) deliverPermissionReview(ctx context.Context, p Platform, replyCtx any, pending *pendingPermission, toolInput string) error {
	sender, ok := p.(ManagedPermissionCardSender)
	if !ok || !sender.SupportsManagedPermissionCards() {
		return ErrNotSupported
	}
	approverOnPlatform := false
	for approver := range pending.review.policy.approvers {
		if strings.HasPrefix(approver, p.Name()+":") {
			approverOnPlatform = true
			break
		}
	}
	if !approverOnPlatform {
		return ErrNotSupported
	}
	if e.outgoingRL != nil {
		if err := e.outgoingRL.Wait(ctx, p.Name()); err != nil {
			return err
		}
	}
	body := e.i18n.Tf(MsgPermCardBody, pending.ToolName, toolInput)
	e.hooks.Emit(HookEvent{
		Event: HookEventPermissionRequested, Platform: p.Name(),
		Content: body, Extra: map[string]any{"tool_name": pending.ToolName},
	})
	extra := map[string]string{"perm_request_id": pending.CallbackID}
	card := NewCard().Title(e.i18n.T(MsgPermCardTitle), "orange").Markdown(body).
		ButtonsEqual(
			CardButton{Text: e.i18n.T(MsgPermBtnAllow), Type: "primary", Value: "perm:allow", Extra: extra},
			CardButton{Text: e.i18n.T(MsgPermBtnDeny), Type: "danger", Value: "perm:deny", Extra: extra},
		).
		Note(e.i18n.Tf(MsgPermissionReviewDeadline, pending.review.deadline.UTC().Format(time.RFC3339))).Build()
	return sender.SendCard(ctx, replyCtx, e.renderCardForPlatform(p, card))
}

func (e *Engine) waitForPermissionReview(
	state *interactiveState, session AgentSession, p Platform, replyCtx any, pending *pendingPermission,
	toolInput string, turnDeadline <-chan time.Time, stop <-chan struct{},
) (turnExpired, stopped bool) {
	review := pending.review
	ctx, cancel := context.WithDeadline(e.ctx, review.deadline)
	defer cancel()
	result := managedPermissionDenial()
	if err := e.deliverPermissionReview(ctx, p, replyCtx, pending, toolInput); err != nil {
		slog.Warn("approval card unavailable", "platform", p.Name(), "error", err)
	} else {
		select {
		case action := <-review.decision:
			if action == "allow" && ctx.Err() == nil && time.Now().Before(review.deadline) &&
				e.permissionReview.Load() == review.policy {
				result = PermissionResult{Behavior: "allow", UpdatedInput: pending.ToolInput}
			}
		case <-turnDeadline:
			turnExpired = true
		case <-stop:
			stopped = true
		case <-ctx.Done():
		}
	}

	if !turnExpired {
		select {
		case <-turnDeadline:
			turnExpired = true
		default:
		}
	}

	// Invalidate the card before writing the single response to the agent.
	state.mu.Lock()
	stopped = stopped || state.stopped || state.pending != pending || e.ctx.Err() != nil
	if state.pending == pending {
		state.pending = nil
	}
	state.mu.Unlock()
	pending.resolve()
	if stopped {
		return false, true
	}
	if turnExpired {
		return true, false
	}
	if err := session.RespondPermission(pending.RequestID, result); err != nil {
		slog.Warn("failed to send project approval decision", "error", err)
		return false, true
	}
	if result.Behavior == "allow" {
		e.reply(p, replyCtx, e.i18n.T(MsgPermissionAllowed))
	} else {
		e.reply(p, replyCtx, e.i18n.T(MsgPermissionDenied))
	}
	return false, false
}

// Internal turns without an approval surface deny requests that require review.
func (e *Engine) respondToInternalPermission(session AgentSession, event Event) {
	result := PermissionResult{Behavior: "allow", UpdatedInput: event.ToolInputRaw}
	if e.permissionReview.Load() != nil {
		result = managedPermissionDenial()
	} else if event.PermissionRequiresReview {
		result = PermissionResult{Behavior: "deny", Message: "No interactive permission reviewer is available."}
	}
	if err := session.RespondPermission(event.RequestID, result); err != nil {
		slog.Warn("failed to respond to internal permission request", "error", err)
	}
}
