package core

import (
	"fmt"
	"strings"
)

// dirInlinePageSize caps the number of directory history buttons rendered in
// the inline /dir panel.
const dirInlinePageSize = 10

// dirButtonLabel keeps the tail of a path so sibling directories that share a
// basename remain distinguishable on a narrow phone button.
func dirButtonLabel(path string) string {
	r := []rune(path)
	const maxRunes = 26
	if len(r) <= maxRunes {
		return path
	}
	return "…" + string(r[len(r)-maxRunes+1:])
}

// renderDirInlinePanel renders the /dir panel: current directory, recent
// directory buttons, previous/reset actions.
func (e *Engine) renderDirInlinePanel(p Platform, msg *Message, currentDir string) {
	var history []string
	if e.dirHistory != nil {
		history = e.dirHistory.List(e.name)
	}
	var sb strings.Builder
	sb.WriteString(e.i18n.T(MsgDirCardTitle))
	sb.WriteString("\n")
	sb.WriteString(e.i18n.Tf(MsgDirCurrent, currentDir))
	if len(history) == 0 {
		sb.WriteString("\n\n")
		sb.WriteString(e.i18n.T(MsgDirCardEmptyHistory))
	}
	var buttons [][]ButtonOption
	limit := min(len(history), dirInlinePageSize)
	for i := 0; i < limit; i++ {
		dir := history[i]
		marker := "◻"
		if dir == currentDir {
			marker = "▶"
		}
		label := fmt.Sprintf("%s %d. %s", marker, i+1, dirButtonLabel(dir))
		if b, ok := btnIfFits(label, fmt.Sprintf("cmd:/dir %d", i+1)); ok {
			buttons = append(buttons, []ButtonOption{b})
		}
	}
	var actions []ButtonOption
	if len(history) >= 2 {
		actions = appendButton(actions, e.i18n.T(MsgDirCardPrev), "cmd:/dir -")
	}
	actions = appendButton(actions, e.i18n.T(MsgDirCardReset), "cmd:/dir reset")
	if len(actions) > 0 {
		buttons = append(buttons, actions)
	}
	if len(buttons) == 0 {
		e.reply(p, msg.ReplyCtx, sb.String())
		return
	}
	e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
}

// ── /help inline panels ─────────────────────────────────────────────

func (e *Engine) helpSectionLabel(key MsgKey) string {
	section := e.i18n.T(key)
	if idx := strings.IndexByte(section, '\n'); idx >= 0 {
		section = section[:idx]
	}
	return strings.Trim(section, "* ")
}

func (e *Engine) helpCommandText(command string) string {
	return "**" + command + "**  " + e.i18n.T(MsgKey(strings.TrimPrefix(command, "/")))
}

func (e *Engine) helpInlineTabs(active string) [][]ButtonOption {
	var rows [][]ButtonOption
	var row []ButtonOption
	for _, group := range helpCardGroups() {
		label := e.helpSectionLabel(group.titleKey)
		if group.key == active {
			label = "▶ " + label
		}
		if b, ok := btnIfFits(label, "cmd:/help "+group.key); ok {
			row = append(row, b)
			if len(row) == 2 {
				rows = append(rows, row)
				row = nil
			}
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// replyHelpInline renders the categorized /help panel. Without arguments it
// shows just the category buttons; with a category key it lists that group's
// commands as buttons.
func (e *Engine) replyHelpInline(p Platform, msg *Message, args []string) {
	disabled := e.disabledCmdsFor(msg.UserID)
	groups := helpCardGroups()
	var current *helpCardGroup
	if len(args) > 0 {
		key := strings.ToLower(strings.TrimSpace(args[0]))
		for i := range groups {
			if groups[i].key == key {
				current = &groups[i]
				break
			}
		}
	}
	if current == nil {
		text := e.i18n.T(MsgHelpTitle) + "\n\n" + e.i18n.T(MsgHelpTip)
		e.replyWithButtons(p, msg.ReplyCtx, text, e.helpInlineTabs(""))
		return
	}
	var sb strings.Builder
	sb.WriteString(e.i18n.T(current.titleKey))
	sb.WriteString("\n")
	var commandButtons []ButtonOption
	for _, item := range current.items {
		cmdID := cardActionCommandID(item.command)
		if disabled[cmdID] {
			continue
		}
		if (item.command == "/bg" || item.command == "/fg") && !e.backgroundCommandsAvailable() {
			continue
		}
		sb.WriteString(e.helpCommandText(item.command))
		sb.WriteString("\n")
		// Card actions use "cmd:", "act:" or "nav:" prefixes. Inline UX only
		// speaks the cmd: protocol, so map every prefix to the command that
		// produces the same result (e.g. /switch -> nav:/list -> cmd:/list).
		data := item.action
		for _, prefix := range []string{"act:", "nav:"} {
			if strings.HasPrefix(data, prefix) {
				data = "cmd:" + strings.TrimPrefix(data, prefix)
				break
			}
		}
		if !strings.HasPrefix(data, "cmd:") {
			data = "cmd:" + item.command
		}
		if b, ok := btnIfFits(item.command, data); ok {
			commandButtons = append(commandButtons, b)
		}
	}
	sb.WriteString("\n")
	sb.WriteString(e.i18n.T(MsgHelpTip))
	buttons := e.helpInlineTabs(current.key)
	for i := 0; i < len(commandButtons); i += 2 {
		end := min(i+2, len(commandButtons))
		buttons = append(buttons, commandButtons[i:end])
	}
	if b, ok := btnIfFits(e.i18n.T(MsgCardBack), "cmd:/help"); ok {
		buttons = append(buttons, []ButtonOption{b})
	}
	e.replyWithButtons(p, msg.ReplyCtx, sb.String(), buttons)
}

// ── /cron, /timer, /commands, /alias, /provider, /config panels ─────

func cronJobDesc(j *CronJob) string {
	desc := j.Description
	if desc == "" {
		if j.IsShellJob() {
			desc = "🖥 " + truncateStr(j.Exec, 60)
		} else {
			desc = truncateStr(j.Prompt, 60)
		}
	}
	if j.Mute {
		desc += " [mute]"
	}
	return desc
}

func timerJobDesc(j *TimerJob) string {
	desc := j.Description
	if desc == "" {
		if j.IsShellJob() {
			desc = "🖥 " + truncateStr(j.Exec, 60)
		} else {
			desc = truncateStr(j.Prompt, 60)
		}
	}
	if j.Mute {
		desc += " [mute]"
	}
	return desc
}

func (e *Engine) cronListButtons(jobs []*CronJob) [][]ButtonOption {
	var rows [][]ButtonOption
	for _, j := range jobs {
		var row []ButtonOption
		row = appendButton(row, e.i18n.T(MsgBtnRun), "cmd:/cron exec "+j.ID)
		if j.Enabled {
			row = appendButton(row, e.i18n.T(MsgCronBtnDisable), "cmd:/cron disable "+j.ID)
		} else {
			row = appendButton(row, e.i18n.T(MsgCronBtnEnable), "cmd:/cron enable "+j.ID)
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
		row = nil
		if j.Mute {
			row = appendButton(row, e.i18n.T(MsgCronBtnUnmute), "cmd:/cron unmute "+j.ID)
		} else {
			row = appendButton(row, e.i18n.T(MsgCronBtnMute), "cmd:/cron mute "+j.ID)
		}
		row = appendButton(row, e.i18n.T(MsgCronBtnDelete), "cmd:/cron delete "+j.ID)
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func (e *Engine) timerListButtons(jobs []*TimerJob) [][]ButtonOption {
	var rows [][]ButtonOption
	for _, j := range jobs {
		var row []ButtonOption
		if j.Mute {
			row = appendButton(row, e.i18n.T(MsgTimerBtnUnmute), "cmd:/timer unmute "+j.ID)
		} else {
			row = appendButton(row, e.i18n.T(MsgTimerBtnMute), "cmd:/timer mute "+j.ID)
		}
		row = appendButton(row, e.i18n.T(MsgTimerBtnDelete), "cmd:/timer delete "+j.ID)
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func (e *Engine) commandsListButtons(cmds []*CustomCommand) [][]ButtonOption {
	var rows [][]ButtonOption
	for _, c := range cmds {
		short := truncateRunes(c.Name, 14)
		var row []ButtonOption
		row = appendButton(row, fmt.Sprintf("%s /%s", e.i18n.T(MsgBtnRun), short), "cmd:/commands exec "+c.Name)
		row = appendButton(row, fmt.Sprintf("%s /%s", e.i18n.T(MsgBtnDelete), short), "cmd:/commands del "+c.Name)
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func (e *Engine) aliasListButtons(names []string, aliases map[string]string) [][]ButtonOption {
	var rows [][]ButtonOption
	for _, n := range names {
		short := truncateRunes(n, 16)
		var row []ButtonOption
		row = appendButton(row, fmt.Sprintf("%s %s", e.i18n.T(MsgBtnRun), short), "cmd:"+aliases[n])
		row = appendButton(row, fmt.Sprintf("%s %s", e.i18n.T(MsgBtnDelete), short), "cmd:/alias del "+n)
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func (e *Engine) providerInlineButtons(providers []ProviderConfig, current *ProviderConfig) [][]ButtonOption {
	var rows [][]ButtonOption
	for _, prov := range providers {
		label := prov.Name
		if current != nil && prov.Name == current.Name {
			label = "▶ " + label
		}
		if b, ok := btnIfFits(label, "cmd:/provider switch "+prov.Name); ok {
			rows = append(rows, []ButtonOption{b})
		}
	}
	var row []ButtonOption
	row = appendButton(row, e.i18n.T(MsgBtnRefresh), "cmd:/provider")
	row = appendButton(row, e.i18n.T(MsgBtnClearProvider), "cmd:/provider clear")
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

func (e *Engine) configInlineButtons() [][]ButtonOption {
	items := e.configItems()
	currentMode := ""
	for _, item := range items {
		if item.key == "mode" {
			currentMode = item.getFunc()
		}
	}
	var rows [][]ButtonOption
	var modeRow []ButtonOption
	for _, mode := range []string{"full", "compact", "quiet"} {
		label := mode
		if currentMode == mode {
			label = "▶ " + mode
		}
		if b, ok := btnIfFits(label, "cmd:/config set mode "+mode); ok {
			modeRow = append(modeRow, b)
		}
	}
	if len(modeRow) > 0 {
		rows = append(rows, modeRow)
	}
	for _, item := range items {
		val := item.getFunc()
		if val != "true" && val != "false" {
			continue
		}
		next := "true"
		if val == "true" {
			next = "false"
		}
		label := fmt.Sprintf("%s: %s", item.key, val)
		if b, ok := btnIfFits(label, "cmd:/config set "+item.key+" "+next); ok {
			rows = append(rows, []ButtonOption{b})
		}
	}
	if b, ok := btnIfFits(e.i18n.T(MsgBtnRefresh), "cmd:/config"); ok {
		rows = append(rows, []ButtonOption{b})
	}
	return rows
}
