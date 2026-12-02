package core

import (
	"log/slog"
	"strings"
)

// displayModeFinal is [display] mode = "final": a turn sends nothing but its
// final answer -- no instant reply, streaming card, preview, progress card,
// thinking or tool message, reply footer, and no system notices such as the
// auto-compress or idle-reset announcements (the ones whose loss costs the
// user something go through warnNotice and are logged at Warn). Errors are
// still reported and permission prompts still ask. Unlike "quiet", text the
// agent wrote before its last tool call or thinking block is not part of the
// answer. Typing indicators and the TypingIndicatorDone "done" reaction are
// reactions on the user's message, not messages, and are kept: on WPS the
// done step is what removes the busy reaction, so suppressing it would
// leave the message marked busy, and on DingTalk it only fires when
// done_emoji is configured.
const displayModeFinal = "final"

// finalOutput reports whether the project is in final output mode.
func (e *Engine) finalOutput() bool {
	return e.display.Mode == displayModeFinal
}

// noticeAgentStartupWarning labels an agent's startup warning in the
// final-mode log line. The warning text comes from the agent, so it has no
// message key of its own; this is a log label, not an i18n message.
const noticeAgentStartupWarning MsgKey = "agent_startup_warning"

// notice sends a system notice (not an answer) unless the project is in
// final output mode, where only answers reach the chat. There it logs the
// notice's message key at Debug, never the notice text, like warnNotice.
func (e *Engine) notice(p Platform, replyCtx any, kind MsgKey, content string) {
	if e.finalOutput() {
		slog.Debug("final output: system notice not sent", "notice", string(kind))
		return
	}
	e.send(p, replyCtx, content)
}

// warnNotice is notice for a notice whose loss costs the user something --
// a fresh session started instead of the resumed one, a background tool
// call that was refused. Final output mode does not send it either, but
// logs it at Warn with the session key, the notice's message key and the
// caller's attrs (never the notice text) so it stays visible in the logs.
func (e *Engine) warnNotice(p Platform, replyCtx any, sessionKey string, kind MsgKey, content string, attrs ...any) {
	if e.finalOutput() {
		slog.Warn("final output: notice not sent to the chat",
			append([]any{"session_key", sessionKey, "notice", string(kind)}, attrs...)...)
		return
	}
	e.send(p, replyCtx, content)
}

// finalTurnText picks a turn's answer in final output mode: the result
// event's text when the agent reports one, else the last text segment that
// has any text. segmentStarts holds the index into textParts at which each
// tool call or thinking block started a new segment, in order. clean (nil:
// none) filters the result and each whole segment before it is judged
// empty -- applied to the joined segment, so an agent footer that arrived
// split across several text chunks is recognised -- and the cleaned text is
// what is returned. Narration before a tool call is not part of the
// answer, but a tool call or thinking block with no text after it, or with
// only an agent footer after it, does not erase the answer before it (a
// turn ending "answer, thinking, footer, end" answers with the answer, not
// "(empty response)"). Agents such as Codex and Kimi never put the answer
// in the result event, so for them the segments are the only source.
func finalTurnText(resultContent string, textParts []string, segmentStarts []int, clean func(string) string) string {
	if clean == nil {
		clean = func(s string) string { return s }
	}
	if result := clean(resultContent); strings.TrimSpace(result) != "" {
		return result
	}
	end := len(textParts)
	for i := len(segmentStarts) - 1; i >= -1; i-- {
		start := 0
		if i >= 0 {
			start = segmentStarts[i]
		}
		if start < 0 || start > end {
			continue
		}
		if segment := clean(strings.Join(textParts[start:end], "")); strings.TrimSpace(segment) != "" {
			return segment
		}
		end = start
	}
	return ""
}

// lastFinalSegment is the part of textParts after the last tool call or
// thinking block recorded in segmentStarts: the segment a final-mode text
// chunk arriving now belongs to.
func lastFinalSegment(textParts []string, segmentStarts []int) []string {
	for i := len(segmentStarts) - 1; i >= 0; i-- {
		if start := segmentStarts[i]; start >= 0 && start <= len(textParts) {
			return textParts[start:]
		}
	}
	return textParts
}

// agentText applies the display's filters to text the agent emitted -- an
// EventText chunk, a result body or a joined segment: with
// hide_agent_footer (forced on by final mode) its model/token status footer
// lines go. The foreground turn and the background reader both run agent
// text through it before buffering it, picking the answer or judging
// NO_REPLY, so a footer can neither leak on one path nor turn a silent
// NO_REPLY turn into a message.
func (e *Engine) agentText(text string) string {
	if e.display.HideAgentFooter {
		return stripAgentFooterLines(text)
	}
	return text
}

// finalAnswer is a final-mode turn's answer on every path -- the foreground
// result and channel-close paths and the background result and
// partial-flush paths: finalTurnText with agentText as the per-segment
// filter.
func (e *Engine) finalAnswer(resultContent string, textParts []string, segmentStarts []int) string {
	return finalTurnText(resultContent, textParts, segmentStarts, e.agentText)
}

// unsolicitedReplyText is the text a background turn delivers (before
// NO_REPLY handling). The result and partial-flush paths of the background
// reader share it so they cannot drift apart.
//
// In final mode it is the final-mode answer. Otherwise it is the full
// accumulated text, else the result body, footers removed either way:
// event.Content only holds the last assistant segment, and unlike the
// foreground reader this path never streams mid-turn text, so preferring
// textParts cannot double-deliver.
// Parts that are exactly the bare NO_REPLY marker are dropped before
// joining: a marker-only final part would otherwise fuse with the text
// before it (Join adds no separator) and defeat silentReplyTrailingRe's
// boundary match, relaying the literal marker to the platform.
func (e *Engine) unsolicitedReplyText(resultContent string, textParts []string, segmentStarts []int) string {
	if e.finalOutput() {
		parts, starts := dropSilentParts(textParts, segmentStarts, true, e.agentText)
		if len(parts) < len(textParts) && isSilentReply(e.agentText(resultContent)) {
			// The result repeats a marker that followed text in its own
			// segment: that text is the answer, as on the foreground path.
			resultContent = ""
		}
		return e.finalAnswer(resultContent, parts, starts)
	}
	parts, _ := dropSilentParts(textParts, nil, false, e.agentText)
	if len(parts) > 0 {
		return e.agentText(strings.Join(parts, ""))
	}
	return e.agentText(resultContent)
}

// dropSilentParts removes the parts of textParts that are exactly the bare
// NO_REPLY marker and shifts segmentStarts (indexes into textParts at which
// a tool call or thinking block started a new segment) to match. With
// keepSoleMarker, a marker that is the only text of its segment (after
// clean, which removes agent footers that may have arrived split across
// parts) is kept: in final mode such a segment is the answer, and dropping
// the marker would make the narration before the last tool call the answer
// instead of a silent reply.
func dropSilentParts(textParts []string, segmentStarts []int, keepSoleMarker bool, clean func(string) string) ([]string, []int) {
	soleText := func(i int) bool {
		start, end := 0, len(textParts)
		for _, s := range segmentStarts {
			if s <= i && s > start {
				start = s
			}
			if s > i && s < end {
				end = s
			}
		}
		var rest strings.Builder
		for j := start; j < end; j++ {
			if !isSilentReply(textParts[j]) {
				rest.WriteString(textParts[j])
			}
		}
		return strings.TrimSpace(clean(rest.String())) == ""
	}
	parts := make([]string, 0, len(textParts))
	newIndex := make([]int, len(textParts)+1)
	for i, part := range textParts {
		newIndex[i] = len(parts)
		if isSilentReply(part) && (!keepSoleMarker || !soleText(i)) {
			continue
		}
		parts = append(parts, part)
	}
	newIndex[len(textParts)] = len(parts)
	starts := make([]int, 0, len(segmentStarts))
	for _, s := range segmentStarts {
		if s >= 0 && s <= len(textParts) {
			s = newIndex[s]
		}
		starts = append(starts, s)
	}
	return parts, starts
}
