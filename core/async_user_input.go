package core

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

type pendingUserInput struct {
	id         string
	actorID    string
	questions  []UserQuestion
	answers    []string
	current    int
	responding bool
}

func (e *Engine) showAsyncUserInput(state *interactiveState, p Platform, replyCtx any, event Event) {
	if event.RequestID == "" || len(event.Questions) == 0 {
		return
	}
	pending := &pendingUserInput{
		id:        base64.RawURLEncoding.EncodeToString([]byte(event.RequestID)),
		questions: event.Questions,
		answers:   make([]string, len(event.Questions)),
	}
	state.mu.Lock()
	pending.actorID = state.currentActorID
	state.pendingUserInput = pending
	state.mu.Unlock()
	displayQuestions := pending.questions
	if state.backgroundState() {
		laneID := state.laneIDSnapshot()
		displayQuestions = append([]UserQuestion(nil), pending.questions...)
		if len(displayQuestions) > 0 {
			displayQuestions[0].Question = e.i18n.Tf(MsgBgPermissionPrefix, laneID, laneID) + "\n\n" + displayQuestions[0].Question
		}
	}
	e.sendAskQuestionPrompt(p, replyCtx, displayQuestions, 0, pending.id)
}

func (e *Engine) stateHasPendingUserInputID(state *interactiveState, id string) bool {
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.pendingUserInput != nil && state.pendingUserInput.id == id
}

// findAsyncUserInputState scans live states for the exact pending question id
// embedded in an AskUserQuestion callback. Ids are derived from the agent's
// request id and are unique across lanes.
func (e *Engine) findAsyncUserInputState(excludeKey, id string) *interactiveState {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	for key, state := range e.interactiveStates {
		if key == excludeKey || state == nil {
			continue
		}
		state.mu.Lock()
		match := state.pendingUserInput != nil && state.pendingUserInput.id == id
		state.mu.Unlock()
		if match {
			return state
		}
	}
	return nil
}

// Unlike a permission request, an async question neither stops the event reader
// nor waits on RespondPermission. Its answer is new user input to the same thread.
func (e *Engine) handleAsyncUserInput(p Platform, msg *Message, content, key string, sessions *SessionManager) (string, bool) {
	parts := strings.Split(content, ":")
	callback := len(parts) == 4 && parts[0] == "askq"
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()

	// /bg lanes: an AskUserQuestion card's callback carries the pending id, so
	// it can be routed to the exact background state even when the foreground
	// lane has no pending question.
	if callback && !e.stateHasPendingUserInputID(state, parts[1]) {
		if alt := e.findAsyncUserInputState(key, parts[1]); alt != nil {
			state = alt
		}
	}
	if state == nil {
		return content, callback
	}
	state.mu.Lock()
	pending := state.pendingUserInput
	if pending == nil || (!callback && state.pending != nil) ||
		(callback && pending.id != parts[1]) {
		state.mu.Unlock()
		return content, callback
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
	if callback {
		qIdx, qErr := strconv.Atoi(parts[2])
		option, optErr := strconv.Atoi(parts[3])
		if parts[1] != pending.id || qErr != nil || qIdx != index || optErr != nil || option < 1 || option > len(question.Options) {
			state.mu.Unlock()
			return content, true
		}
		content = strconv.Itoa(option)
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
		e.sendAskQuestionPrompt(p, msg.ReplyCtx, pending.questions, next, pending.id)
		return content, true
	}
	pending.responding = true
	agentSession := state.agentSession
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
	session := sessions.GetOrCreateActive(answerLaneKey)
	if sender, ok := agentSession.(UserInputSteerer); ok {
		steered, err = sender.SteerUserInput(prompt)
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
		session.AddHistory("user", prompt)
		sessions.Save()
		return prompt, true
	}
	// The answer belongs to the lane that asked the question. When that is a
	// background lane (the callback arrived on the foreground lane), re-dispatch
	// the completed answer there so it queues behind the background turn instead
	// of starting a turn in the user's current conversation.
	if answerLaneKey != "" && answerLaneKey != e.messageLaneKey(msg) {
		msg.LaneKey = answerLaneKey
		msg.LaneID = state.laneIDSnapshot()
		msg.Content = prompt
		e.processMessage(p, msg)
		return prompt, true
	}
	// A completed turn uses the ordinary message path, including its busy lock,
	// queue, history persistence and foreground event-reader ownership.
	return prompt, false
}
