package core

import "strings"

func (e *Engine) commentaryMessagesEnabled() bool {
	return e.display.CommentaryMessages != nil && *e.display.CommentaryMessages
}

func (e *Engine) commentaryEventType(kind EventType) EventType {
	if kind == EventCommentary && !e.commentaryMessagesEnabled() {
		return EventThinking
	}
	return kind
}

// relayCommentary sends a complete user-facing update as a new message. Card
// edits do not notify users, so these updates must bypass progress aggregation
// and remain separate from the final answer, even when thinking is hidden.
// relayCommentary sends a complete user-facing update as a new message. Card
// edits do not notify users, so these updates must bypass progress aggregation
// and remain separate from the final answer, even when thinking is hidden.
// It reports whether a standalone commentary message was sent.
func (e *Engine) relayCommentary(p Platform, replyCtx any, content, workspaceDir string) bool {
	if !e.commentaryMessagesEnabled() {
		return false
	}
	if e.display.HideAgentFooter {
		content = stripAgentFooterLines(content)
	}
	if isSilentReply(content) {
		return false
	}
	content, _ = stripTrailingSilent(content)
	content = strings.TrimSpace(content)
	if content == "" || isEllipsisOnly(content) {
		return false
	}
	for _, chunk := range SplitMessageCodeFenceAware(content, maxPlatformMessageLen) {
		e.sendForWorkspace(p, replyCtx, chunk, workspaceDir)
	}
	return true
}
