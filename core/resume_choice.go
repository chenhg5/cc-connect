package core

import (
	"crypto/rand"
	"strings"
	"time"
	"weak"
)

// ResumeChoicePlatform opts into one-shot cmd: callbacks for unsent messages.
// Only enable this when callbacks carry the clicker's identity and topic.
type ResumeChoicePlatform interface {
	InlineButtonSender
	SupportsResumeChoices() bool
}

func supportsResumeChoices(p Platform) bool {
	rp, ok := p.(ResumeChoicePlatform)
	return ok && rp.SupportsResumeChoices()
}

// ResumeChoicePrefix identifies the private callback command in inline keyboards.
const ResumeChoicePrefix = "/_resume_choice "

// Stored only on the failed interactive state. Replacing that state (including
// /switch or another turn) invalidates every button on the previous prompt.
type resumeChoice struct {
	token     string
	backendID string
	original  Message
}

func (e *Engine) offerResumeChoice(p Platform, msg *Message, state *interactiveState, session *Session) {
	token := rand.Text()
	state.mu.Lock()
	state.resumeChoice = &resumeChoice{token: token, backendID: session.GetAgentSessionID(), original: Message{
		SessionKey: msg.SessionKey, UserID: msg.UserID, Platform: msg.Platform,
		Content: msg.Content, ExtraContent: msg.ExtraContent, QuotedContent: msg.QuotedContent,
		Images: msg.Images, Files: msg.Files, Audio: msg.Audio, Location: msg.Location, FromVoice: msg.FromVoice,
	}}
	state.mu.Unlock()
	// Avoid retaining attachments indefinitely in an idle chat.
	ref := weak.Make(state)
	time.AfterFunc(10*time.Minute, func() {
		state := ref.Value()
		if state == nil {
			return
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if c := state.resumeChoice; c != nil && c.token == token {
			state.resumeChoice = nil
		}
	})
	text := e.i18n.T(MsgResumeChoice)
	if detail, kind := e.agentErrorReply(state.startErr); kind == "thread_writer_conflict" {
		text = detail + "\n" + text
	}
	button := func(key MsgKey, action string) ButtonOption {
		return ButtonOption{Text: e.i18n.T(key), Data: "cmd:" + ResumeChoicePrefix + action + " " + token}
	}
	row := []ButtonOption{button(MsgResumeRetry, "retry")}
	if !e.disabledCmdsFor(msg.UserID)["new"] && !sharedSessionCommand(p, msg.SessionKey, "new") {
		row = append(row, button(MsgResumeFresh, "new"))
	}
	e.replyWithButtons(p, msg.ReplyCtx, text, [][]ButtonOption{row, {button(MsgResumeDiscard, "cancel")}})
}

// Claim the original input and reserve the destination turn together. Never
// resolve an old callback against whichever session happens to be active now.
func (e *Engine) claimResumeChoice(key string, sm *SessionManager, msg *Message, action, token string) (*resumeChoice, *Session, uint64) {
	e.interactiveMu.Lock()
	defer e.interactiveMu.Unlock()
	state := e.interactiveStates[key]
	if state == nil {
		return nil, nil, 0
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	c := state.resumeChoice
	if c == nil || c.token != token || c.original.UserID != msg.UserID || c.original.SessionKey != msg.SessionKey || c.original.Platform != msg.Platform {
		return nil, nil, 0
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s := sm.sessions[sm.activeSession[e.messageLaneKey(msg)]]
	if s == nil || s != state.busySession || s.GetAgentSessionID() != c.backendID {
		return nil, nil, 0
	}
	state.resumeChoice = nil
	if action == "cancel" {
		return c, nil, 0
	}
	gen, ok := s.TryLock()
	if !ok {
		return nil, nil, 0
	}
	if action == "new" {
		s.UnlockWithoutUpdate(gen)
		s = sm.createLocked(e.messageLaneKey(msg), "")
		gen, _ = s.TryLock()
		sm.saveLocked()
	}
	return c, s, gen
}

func (e *Engine) handleResumeChoice(p Platform, msg *Message, content, key, workspace string, sm *SessionManager, agent Agent) {
	action, token, _ := strings.Cut(strings.TrimPrefix(content, ResumeChoicePrefix), " ")
	if !supportsResumeChoices(p) || (action != "retry" && action != "new" && action != "cancel") ||
		!e.activeSessionOwned(sm, e.messageLaneKey(msg)) || (action == "new" && (e.disabledCmdsFor(msg.UserID)["new"] || sharedSessionCommand(p, msg.SessionKey, "new"))) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgResumeExpired))
		return
	}
	choice, s, gen := e.claimResumeChoice(key, sm, msg, action, token)
	if choice == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgResumeExpired))
		return
	}
	if action == "cancel" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgResumeDiscarded))
		return
	}
	// Use the callback's new delivery identity. The failed task stays terminal.
	msg.Content = choice.original.Content
	msg.Images, msg.Files = choice.original.Images, choice.original.Files
	msg.Audio, msg.Location = choice.original.Audio, choice.original.Location
	msg.ExtraContent, msg.QuotedContent = choice.original.ExtraContent, choice.original.QuotedContent
	msg.FromVoice = choice.original.FromVoice
	if msg.MessageID != "" && !e.taskStatuses.TransitionForActor(msg.SessionKey, msg.MessageID, msg.UserID, TaskReceived) {
		s.Unlock(gen)
		return
	}
	if action == "new" && msg.strictLegacyClaimed && e.admissions != nil {
		e.admissions.resetGenerationWith(msg.SessionKey, nil)
	}
	s.TouchUserActivity()
	e.noteUserMessageAccepted(key, msg.UserMessageTimeMs)
	runMessageAccepted(msg)
	go e.processInteractiveMessageWith(p, msg, s, agent, sm, key, workspace, msg.SessionKey, e.messageLaneKey(msg), gen)
}
