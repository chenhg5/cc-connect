package core

import (
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
)

type pendingUserInput struct {
	id         string
	actorID    string
	quoteID    string
	questions  []UserQuestion
	answers    []string
	current    int
	responding bool
}

func (pending *pendingUserInput) matches(parts []string) bool {
	qIdx, qErr := strconv.Atoi(parts[2])
	option, optErr := strconv.Atoi(parts[3])
	return qErr == nil && qIdx == pending.current && optErr == nil &&
		option >= 1 && option <= len(pending.questions[pending.current].Options)
}

func (e *Engine) showAsyncUserInput(state *interactiveState, p Platform, replyCtx any, event Event) {
	if event.RequestID == "" || len(event.Questions) == 0 {
		return
	}
	pending := &pendingUserInput{
		// Agent request IDs may repeat across processes and can exceed the
		// platform callback limit. Only the engine needs this prompt binding.
		id:        rand.Text(),
		questions: event.Questions,
		quoteID:   questionQuoteID(p, replyCtx),
		answers:   make([]string, len(event.Questions)),
	}
	state.mu.Lock()
	pending.actorID = state.currentActorID
	state.pendingUserInput = pending
	state.mu.Unlock()
	e.sendLaneQuestion(state, p, replyCtx, pending.questions, 0, pending.id, pending.quoteID)
}

// The prefix is rendered only. Agents expect the original question text as
// the key in a multi-step answer. The trailing ids mirror sendAskQuestionPrompt:
// the first scopes button callbacks, the second requests a quoteable prompt.
func (e *Engine) sendLaneQuestion(state *interactiveState, p Platform, replyCtx any, questions []UserQuestion, index int, ids ...string) {
	if state.backgroundState() {
		laneID := state.laneIDSnapshot()
		questions = append([]UserQuestion(nil), questions...)
		questions[index].Question = e.i18n.Tf(MsgBgQuestionPrefix, laneID, laneID) + "\n\n" + questions[index].Question
	}
	e.sendAskQuestionPrompt(p, replyCtx, questions, index, ids...)
}

// The period distinguishes these IDs from the random async input tokens.
const syncQuestionPrefix = "s."

func syncQuestionID(p *pendingPermission) string {
	if p.CallbackID == "" {
		return ""
	}
	return syncQuestionPrefix + p.CallbackID
}

// An async option belongs to a unique prompt in the same platform chat.
func (e *Engine) findAsyncUserInputState(baseKey, id string) *interactiveState {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	for key, state := range e.interactiveStates {
		if state == nil {
			continue
		}
		state.mu.Lock()
		sameChat := state.baseSessionKey == baseKey || (state.baseSessionKey == "" && key == baseKey)
		found := sameChat && !state.stopped && state.pendingUserInput != nil && state.pendingUserInput.id == id
		state.mu.Unlock()
		if found {
			return state
		}
	}
	return nil
}

// Unlike a permission request, an async question neither stops the event reader
// nor waits on RespondPermission. Its answer is new user input to the same thread.
func (e *Engine) handleAsyncUserInput(p Platform, msg *Message, content, key string, sessions *SessionManager) (string, bool) {
	// A button for a synchronous question or tool is never free text for
	// another pending async question in the foreground.
	if msg.IsPermissionResponse {
		return content, false
	}
	if _, _, legacy := parseAskQuestionCallback(content); legacy {
		return content, false
	}
	parts := strings.Split(strings.TrimSpace(content), ":")
	callback := len(parts) == 4 && parts[0] == "askq"
	var state *interactiveState
	if callback {
		if strings.HasPrefix(parts[1], syncQuestionPrefix) {
			return content, false
		}
		state = e.findAsyncUserInputState(msg.SessionKey, parts[1])
	} else {
		state = e.lookupInteractiveState(key)
	}
	if state == nil {
		return content, callback
	}
	state.mu.Lock()
	pending := state.pendingUserInput
	if state.stopped || pending == nil || (!callback && (state.pending != nil || state.backgroundState())) ||
		(callback && pending.id != parts[1]) {
		state.mu.Unlock()
		return content, callback
	}
	sharedTurn := state.sharedSessionTurn
	if sharedTurn {
		copy := *msg
		copy.ReplyCtx = state.replyCtx
		msg = &copy
	}
	if !promptActorAllowed(p, pending.actorID, msg.UserID) {
		state.mu.Unlock()
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCardRequesterOnly))
		return content, true
	}
	if pending.responding || strings.TrimSpace(content) == "" || len(msg.Images) > 0 || len(msg.Files) > 0 {
		state.mu.Unlock()
		return content, callback
	}
	index := pending.current
	question := pending.questions[index]
	if !matchesQuestionReply(msg, pending.quoteID, index) {
		state.mu.Unlock()
		return content, false
	}
	if callback {
		if !pending.matches(parts) {
			state.mu.Unlock()
			return content, true
		}
		content = parts[3]
	}
	answer := e.resolveAskQuestionAnswer(question, content)
	pending.answers[index] = answer
	if index+1 < len(pending.questions) {
		pending.current++
		next := pending.current
		state.mu.Unlock()
		if !msg.CardAnswerRendered {
			e.reply(p, msg.ReplyCtx, fmt.Sprintf("✅ %s: **%s**", question.Question, answer))
		}
		e.sendLaneQuestion(state, p, msg.ReplyCtx, pending.questions, next, pending.id, pending.quoteID)
		return content, true
	}
	pending.responding = true
	agentSession := state.agentSession
	agent, workspace, ownerSession := state.agent, state.workspaceDir, state.busySession
	var lines []string
	for i, q := range pending.questions {
		lines = append(lines, q.Question+": "+pending.answers[i])
	}
	prompt := strings.Join(lines, "\n")
	state.mu.Unlock()

	steered := false
	var err error
	answerLaneKey := state.laneKeySnapshot()
	if answerLaneKey == "" {
		answerLaneKey = e.messageLaneKey(msg)
	}
	otherLane := answerLaneKey != "" && answerLaneKey != e.messageLaneKey(msg)
	if otherLane {
		if workspace != "" {
			agent, sessions, err = e.getOrCreateWorkspaceAgent(workspace)
		} else if agent == nil {
			agent = e.agent
		}
		if err != nil || sessions == nil || (ownerSession != nil && sessions.ActiveSession(answerLaneKey) != ownerSession) ||
			!e.activeSessionOwned(sessions, answerLaneKey) {
			state.mu.Lock()
			pending.responding = false
			state.mu.Unlock()
			if err != nil {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, SafeError(err)))
			} else {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionOwnershipUnknown))
			}
			return content, true
		}
	}
	if sender, ok := agentSession.(UserInputSteerer); ok {
		steered, err = sender.SteerUserInput(prompt)
	}
	if sharedTurn && !steered && err == nil {
		// A one-shot shared turn can only accept an in-flight answer.
		// Never dispatch its question text as a new native group prompt.
		state.mu.Lock()
		pending.responding = false
		state.mu.Unlock()
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionShareUnavailable))
		return content, true
	}
	redispatch := !steered && otherLane
	if err == nil && redispatch {
		if !e.canResumeBackgroundInput(sessions, answerLaneKey) {
			state.mu.Lock()
			pending.responding = false
			state.mu.Unlock()
			e.reply(p, msg.ReplyCtx, e.backgroundLimitMessage())
			return content, true
		}
		defer sessions.releaseBackgroundInput(answerLaneKey)
	}
	state.mu.Lock()
	if err != nil {
		pending.responding = false
	} else if state.pendingUserInput == pending {
		state.pendingUserInput = nil
	}
	state.mu.Unlock()
	if err != nil {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf(e.i18n.T(MsgError), err))
		return content, true
	}
	if !msg.CardAnswerRendered {
		e.reply(p, msg.ReplyCtx, fmt.Sprintf("✅ %s: **%s**", question.Question, answer))
	}
	if steered {
		session := ownerSession
		if !sharedTurn {
			session = sessions.GetOrCreateActive(answerLaneKey)
		}
		// A steered reply joins the running turn; /retry cannot replay it.
		session.ClearAgentPrompt()
		session.AddHistoryWithMsgID("user", prompt, msg.MessageID)
		sessions.Save()
		return prompt, true
	}
	// A late answer explicitly continues the conversation that asked it.
	if ownerSession != nil {
		ownerSession.MarkExplicitlyActivated()
	}
	if redispatch {
		msg.LaneKey = answerLaneKey
		msg.LaneID = state.laneIDSnapshot()
		msg.Content = prompt
		interactiveKey := answerLaneKey
		if workspace != "" {
			interactiveKey = workspace + ":" + answerLaneKey
		}
		e.dispatchAgentMessage(p, msg, agent, sessions, interactiveKey, workspace)
		return prompt, true
	}
	// A completed turn uses the ordinary message path, including its busy lock,
	// queue, history persistence and foreground event-reader ownership.
	return prompt, false
}

// A fresh ID distinguishes repeated questions with identical text.
func questionQuoteID(p Platform, replyCtx any) string {
	if policy, ok := p.(QuotedQuestionReplyPolicy); ok && policy.RequiresQuotedQuestionReply(replyCtx) {
		return strings.ToUpper(rand.Text()[:10])
	}
	return ""
}

func questionQuoteMarker(id string, index int) string {
	return fmt.Sprintf("❓ [Q-%s-%d]", id, index+1)
}

func matchesQuestionReply(msg *Message, id string, index int) bool {
	if id == "" {
		return true
	}
	// Only the leading marker in the explicit quote counts, never text
	// copied into the answer or a nested question in a different quote.
	quoted := strings.Join(strings.Fields(msg.QuotedContent), " ")
	return strings.HasPrefix(quoted, questionQuoteMarker(id, index)+" ")
}
