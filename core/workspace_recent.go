package core

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// workspaceChoiceID fits callback limits even for long or quoted directory
// names. It is a reference, not authorization: selection resolves it again
// against this conversation's current effective binding history.
func workspaceChoiceID(path string) string {
	sum := sha256.Sum256([]byte(path))
	return fmt.Sprintf("%x", sum[:16])
}

func (e *Engine) recentWorkspaces(msg *Message) []string {
	if !e.multiWorkspace || e.workspaceBindings == nil {
		return nil
	}
	// Browsing metadata must not validate/unbind the current directory: it
	// can be missing while an earlier workspace is still a valid recovery.
	b, _ := e.workspaceBindings.LookupEffective("project:"+e.name, e.effectiveWorkspaceChannelKey(msg))
	if b == nil {
		return nil
	}
	paths := []string{b.Workspace}
	seen := map[string]bool{b.Workspace: true}
	for i := len(b.PreviousWorkspaces) - 1; i >= 0; i-- {
		path := b.PreviousWorkspaces[i]
		if path != "" && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

func (e *Engine) replyRecentWorkspaces(p Platform, msg *Message) {
	paths := e.recentWorkspaces(msg)
	if len(paths) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgWsNoBinding))
		return
	}
	title := e.i18n.Tf(MsgWsRecentTitle, e.name)
	cb := NewCard().Title(title, "turquoise")
	var text strings.Builder
	text.WriteString(title)
	var buttons [][]ButtonOption
	for i, path := range paths {
		marker := "◻"
		if i == 0 {
			marker = "▶"
		}
		command := "/workspace switch " + workspaceChoiceID(path)
		row := fmt.Sprintf("%s %s\n%s", marker, path, command)
		label := fmt.Sprintf("#%d", i+1)
		cb.ListItem(row, label, "cmd:"+command)
		text.WriteString("\n\n" + row)
		buttons = append(buttons, []ButtonOption{{Text: label, Data: "cmd:" + command}})
	}
	hint := e.i18n.T(MsgWsRecentHint)
	cb.Note(hint)
	e.addRecoveryButtons(cb, msg.UserID)
	if supportsCards(p) {
		e.replyWithCard(p, msg.ReplyCtx, cb.Build())
		return
	}
	text.WriteString("\n\n" + hint)
	e.replyWithButtons(p, msg.ReplyCtx, text.String(), buttons)
}

// cmd: actions re-enter ordinary command dispatch, preserving actor, disabled
// command and administrator checks. Browsing never enables Web or issues a token.
func (e *Engine) recoveryButtons(userID string) []CardButton {
	commands := []string{"list", "current", "status", "history"}
	if e.multiWorkspace {
		commands = append(commands, "workspace recent")
	}
	if e.isAdmin(userID) {
		commands = append(commands, "diff", "web")
	}
	disabled := e.disabledCmdsFor(userID)
	var buttons []CardButton
	for _, command := range commands {
		if !disabled[strings.Fields(command)[0]] {
			buttons = append(buttons, DefaultBtn("/"+command, "cmd:/"+command))
		}
	}
	return buttons
}

func (e *Engine) recoveryHint(userID string) string {
	if userID == "" {
		return ""
	}
	var commands []string
	for _, button := range e.recoveryButtons(userID) {
		commands = append(commands, button.Text)
	}
	return e.i18n.Tf(MsgRecoveryHint, strings.Join(commands, " · "))
}

func (e *Engine) addRecoveryButtons(cb *CardBuilder, userID string) *CardBuilder {
	// A legacy session owner is display metadata, not an authenticated actor.
	if userID == "" {
		return cb
	}
	buttons := e.recoveryButtons(userID)
	for len(buttons) > 0 {
		n := min(3, len(buttons))
		cb.Buttons(buttons[:n]...)
		buttons = buttons[n:]
	}
	return cb
}
