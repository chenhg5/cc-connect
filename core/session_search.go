package core

import (
	"fmt"
	"strings"
)

const maxSessionSearchResults = 20

type sessionSearchResult struct {
	id      string
	name    string
	snippet string
}

// searchHistory holds the session lock while matching instead of copying an
// entire transcript. Only a bounded, single-line excerpt leaves the session.
func (s *Session) searchHistory(keyword string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.History) - 1; i >= 0; i-- {
		content := s.History[i].Content
		lower := strings.ToLower(content)
		index := strings.Index(lower, keyword)
		if index < 0 {
			continue
		}
		runes := []rune(content)
		start := len([]rune(lower[:index]))
		end := min(len(runes), start+len([]rune(keyword))+40)
		start = max(0, start-40)
		return strings.Join(strings.Fields(string(runes[start:end])), " ")
	}
	return ""
}

// searchCommandSessions preserves the list's visibility policy. History is
// additionally restricted to this caller's local sessions; backend metadata
// visibility is not permission to read another conversation's transcript.
func searchCommandSessions(candidates []AgentSessionInfo, manager *SessionManager, key, keyword string) []sessionSearchResult {
	owned := make(map[string]*Session)
	for _, s := range manager.ListSessions(key) {
		owned[localSessionPrefix+s.ID] = s
		if id := s.GetAgentSessionID(); id != "" {
			owned[id] = s
		}
	}
	var results []sessionSearchResult
	for _, s := range candidates {
		name := manager.GetSessionName(s.ID)
		if name == "" {
			name = s.Summary
		}
		id := strings.TrimPrefix(s.ID, localSessionPrefix)
		metadataMatch := strings.HasPrefix(strings.ToLower(id), keyword) ||
			strings.Contains(strings.ToLower(name), keyword) ||
			strings.Contains(strings.ToLower(s.Summary), keyword)
		var snippet string
		if local := owned[s.ID]; local != nil {
			snippet = local.searchHistory(keyword)
		}
		if metadataMatch || snippet != "" {
			results = append(results, sessionSearchResult{
				id: s.ID, name: truncateRunes(strings.Join(strings.Fields(name), " "), 80), snippet: snippet,
			})
		}
	}
	return results
}

// cmdSearch searches visible session metadata and this caller's saved history.
// It does not invoke an agent, load backend transcripts or change active state.
func (e *Engine) cmdSearch(p Platform, msg *Message, args []string) {
	keyword := strings.TrimSpace(strings.Join(args, " "))
	if keyword == "" {
		if supportsInlineUX(p) && e.promptForSearch(p, msg) {
			return
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSearchUsage))
		return
	}
	agent, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgWsResolutionError, err))
		return
	}
	laneKey := e.messageLaneKey(msg)
	candidates, err := e.listCommandSessions(agent, sessions, laneKey)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSearchError, err))
		return
	}
	results := searchCommandSessions(candidates, sessions, laneKey, strings.ToLower(keyword))
	if len(results) == 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSearchNoResult, keyword)+"\n"+e.i18n.T(MsgSearchScope))
		return
	}
	title := e.i18n.Tf(MsgSearchResult, len(results), keyword)
	cb := NewCard().Title(title, "turquoise")
	var text strings.Builder
	text.WriteString(title)
	var buttons [][]ButtonOption
	inlineUX := supportsInlineUX(p)
	for i, r := range results[:min(len(results), maxSessionSearchResults)] {
		name := r.name
		if name == "" {
			name = e.i18n.T(MsgListEmptySummary)
		}
		command := "/switch " + sessionPickerQuery(sessions, r.id)
		row := fmt.Sprintf("%d. %s", i+1, name)
		if !inlineUX {
			row += "\n" + command
		}
		if r.snippet != "" {
			row += "\n“" + r.snippet + "”"
		}
		text.WriteString("\n\n" + row)
		cb.ListItem(row, fmt.Sprintf("#%d", i+1), "act:"+command)
		if b, ok := btnIfFits(fmt.Sprintf("#%d %s", i+1, truncateRunes(name, 30)), "cmd:"+command); ok {
			buttons = append(buttons, []ButtonOption{b})
		}
	}
	hint := e.i18n.T(MsgSearchScope) + "\n" + e.i18n.T(MsgSearchHint)
	if inlineUX {
		hint = e.i18n.T(MsgSearchScope) + "\n" + e.i18n.T(MsgListButtonHint)
	}
	if len(results) > maxSessionSearchResults {
		hint += "\n" + e.i18n.Tf(MsgSearchMore, maxSessionSearchResults, len(results))
	}
	cb.Note(hint)
	if supportsCards(p) {
		e.replyWithCard(p, msg.ReplyCtx, cb.Build())
		return
	}
	text.WriteString("\n\n" + hint)
	e.replyWithButtons(p, msg.ReplyCtx, text.String(), buttons)
}
