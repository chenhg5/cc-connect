package core

import (
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// A result has the same information on every transport. A short answer can
// carry actions, while longer answers use the existing code-aware splitter.
type backgroundResult struct {
	title, color, question, body, actions string
	id                                    int
}

func (e *Engine) backgroundResult(id int, status LaneStatus, question, response, errText string, elapsed time.Duration) backgroundResult {
	heading, color := MsgBgDoneHeading, "green"
	body := strings.TrimSpace(response)
	switch status {
	case LaneStatusInterrupted:
		heading, color = MsgBgInterruptedHeading, "orange"
		body = strings.TrimSpace(e.i18n.T(MsgBgInterruptedHint) + "\n\n" + body)
	case LaneStatusFailed:
		heading, color = MsgBgFailedHeading, "red"
		detail := strings.TrimSpace(HTTPErrorMessage(errText))
		if detail != "" && !strings.Contains(body, detail) {
			body = strings.TrimSpace(detail + "\n\n" + body)
		}
		if body == "" {
			body = e.i18n.T(MsgBgFailureEmpty)
		}
	default:
		if body == "" {
			body = e.i18n.T(MsgBgResultEmpty)
		}
	}
	title := e.i18n.Tf(heading, id)
	if elapsed > 0 {
		title += " · " + e.i18n.Tf(MsgBgDuration, e.backgroundDuration(elapsed))
	}
	question = truncateRunes(truncateLaneQuestion(question), 80)
	if question == "" {
		question = e.i18n.T(MsgBgUnknownQuestion)
	}
	return backgroundResult{
		id: id, title: title, color: color, question: e.i18n.Tf(MsgBgResultQuestion, question), body: body,
		actions: e.i18n.Tf(MsgBgResultActions, id),
	}
}

func (r backgroundResult) text() string {
	return r.title + "\n" + r.question + "\n\n" + r.body + "\n\n" + r.actions
}

func (e *Engine) sendBackgroundResult(p Platform, replyCtx any, workspace string, r backgroundResult) error {
	text := r.text()
	cs, cards := p.(CardSender)
	bs, buttons := p.(InlineButtonSender)
	if (cards || buttons) && len([]rune(text)) <= maxPlatformMessageLen {
		if err := e.waitOutgoing(p); err != nil {
			return err
		}
		card := NewCard().Title(r.title, r.color).Note(r.question).Divider().Markdown(r.body).
			Buttons(PrimaryBtn(e.i18n.T(MsgBgContinueButton), fmt.Sprintf("cmd:/foreground %d", r.id)),
				DefaultBtn(e.i18n.T(MsgBgDetailsButton), fmt.Sprintf("cmd:/background show %d", r.id))).Build()
		var err error
		if cards {
			err = cs.SendCard(e.ctx, replyCtx, e.renderCardForPlatformWorkspace(p, card, workspace))
		} else {
			body := r.title + "\n" + r.question + "\n\n" + r.body
			err = bs.SendWithButtons(e.ctx, replyCtx, e.renderOutgoingContentForWorkspace(p, body, workspace), card.CollectButtons())
		}
		if err == nil || deliveryOutcomeForSend(err) == DeliveryUnknown {
			return err
		}
		slog.Warn("background result: interactive delivery rejected, using text", "error", SafeError(err))
	}
	return sendChunksWithStatusFooterErr(e.ctx, p, replyCtx, text, "", func(pp Platform, rc any, chunk string) error {
		return e.sendWithErrorForWorkspace(pp, rc, chunk, workspace)
	})
}

// deliverBackgroundCompletion claims a single terminal notification per turn.
// A cancelled turn and a late duplicate EventResult must stay silent.
func (e *Engine) deliverBackgroundCompletion(state *interactiveState, sessions *SessionManager, session *Session, response string, isSilent bool, status LaneStatus, errText string) {
	if state == nil {
		return
	}
	state.mu.Lock()
	if state.stoppedByUser || state.completionDelivered {
		state.mu.Unlock()
		return
	}
	state.completionDelivered = true
	id, question := max(1, state.laneID), state.currentQuestion
	base, key := state.baseSessionKey, state.laneKey
	p, rc, workspace := state.platform, state.replyCtx, state.workspaceDir
	taskKey, msgID := state.currentTaskSessionKey, state.currentMessageID
	hookCtx := e.ctx
	if state.turnHooks != nil {
		hookCtx = state.turnHooks.ctx
	}
	state.mu.Unlock()

	finished := time.Now()
	var elapsed time.Duration
	if sessions != nil {
		if l := sessions.LaneByKey(key); l != nil && !l.StartedAt.IsZero() {
			elapsed = finished.Sub(l.StartedAt)
		}
	}
	if strings.TrimSpace(question) == "" {
		question = lastUserQuestionFromSession(session)
	}
	if isSilent {
		response = ""
	}
	result := e.backgroundResult(id, status, question, response, errText, elapsed)
	outcome := DeliveryFailed
	if p != nil {
		err := e.sendBackgroundResult(p, rc, workspace, result)
		// Only retry a definite rejection. A timeout or partial send can
		// already have left a visible copy in the chat.
		if recon, ok := p.(ReplyContextReconstructor); ok && deliveryOutcomeForSend(err) == DeliveryFailed {
			if fresh, rebuildErr := recon.ReconstructReplyCtx(BaseKeyForLaneKey(base)); rebuildErr == nil {
				err = e.sendBackgroundResult(p, fresh, workspace, result)
			} else {
				slog.Warn("background result: cannot refresh reply context", "lane", id, "error", SafeError(rebuildErr))
			}
		}
		outcome = deliveryOutcomeForSend(err)
		if err == nil {
			e.hooks.EmitContext(hookCtx, HookEvent{Event: HookEventMessageSent, SessionKey: base, Platform: p.Name(), Content: result.text()})
		} else {
			slog.Warn("background result: delivery unsuccessful", "lane", id, "delivery", outcome, "error", SafeError(err))
		}
	}
	if taskKey != "" && msgID != "" {
		if err := e.taskStatuses.MarkDelivery(taskKey, msgID, outcome); err != nil {
			slog.Warn("background result: cannot persist delivery", "session", taskKey, "msg_id", msgID, "error", err)
		}
	}
	if sessions != nil && key != "" {
		state.mu.Lock()
		waiting := state.pendingUserInput != nil
		state.mu.Unlock()
		sessions.finishLane(key, status, HTTPErrorMessage(errText), outcome, finished, waiting)
	}
	slog.Info("background completion", "lane", id, "session", base, "status", status, "delivery", outcome, "response_len", len(response))
}
