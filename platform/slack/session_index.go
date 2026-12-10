package slack

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
	"github.com/slack-go/slack"
)

const (
	sessionIndexHeaderPrefix  = "📌 *Active Sessions*"
	sessionIndexMaxBytes      = 3400
	sessionIndexMaxMetaLookup = 25
	sessionIndexMetaWorkers   = 6
)

type slackThreadMeta struct {
	trigger   string
	permalink string
}

// parseSlackThreadSessionKey parses "slack:<channel>:t:<threadTS>" keys.
func parseSlackThreadSessionKey(key string) (channel, threadTS string, ok bool) {
	rest, found := strings.CutPrefix(key, "slack:")
	if !found {
		return "", "", false
	}
	ch, ts, found := strings.Cut(rest, ":t:")
	if !found || ch == "" || ts == "" {
		return "", "", false
	}
	return ch, ts, true
}

// SyncSessionIndex maintains one pinned, in-place-updated active-session index
// message per Slack channel/DM when pin_session_index is enabled. On restart it
// backfills thread root labels (e.g., `/switch 14`) and permalinks via Slack
// Web API, adopts any existing pinned dashboard if not yet recorded, and
// updates in place without spamming.
func (p *Platform) SyncSessionIndex(
	ctx context.Context,
	entries []core.ThreadSessionEntry,
	pinnedMsgTS map[string]string,
	savePinned func(channel, ts string),
) {
	if p == nil || !p.pinSessionIndex || p.client == nil || len(entries) == 0 {
		return
	}

	byChannel := make(map[string][]core.ThreadSessionEntry)
	for _, entry := range entries {
		ch, _, ok := parseSlackThreadSessionKey(entry.SessionKey)
		if !ok {
			continue
		}
		byChannel[ch] = append(byChannel[ch], entry)
	}
	if len(byChannel) == 0 {
		return
	}

	p.indexMu.Lock()
	defer p.indexMu.Unlock()
	if p.threadMetaCache == nil {
		p.threadMetaCache = make(map[string]slackThreadMeta)
	}
	if p.lastIndexText == nil {
		p.lastIndexText = make(map[string]string)
	}
	if p.pinnedVerified == nil {
		p.pinnedVerified = make(map[string]bool)
	}

	homeDir, _ := os.UserHomeDir()
	botID := p.botUserID

	channels := make([]string, 0, len(byChannel))
	for ch := range byChannel {
		channels = append(channels, ch)
	}
	sort.Strings(channels)

	for _, ch := range channels {
		if ctx.Err() != nil {
			return
		}
		list := byChannel[ch]
		sort.Slice(list, func(i, j int) bool {
			if !list[i].UpdatedAt.Equal(list[j].UpdatedAt) {
				return list[i].UpdatedAt.After(list[j].UpdatedAt)
			}
			return list[i].SessionKey > list[j].SessionKey
		})

		metas := p.resolveChannelThreadMetasLocked(ctx, ch, list)
		if ctx.Err() != nil {
			slog.Warn("slack: session index sync timed out", "channel", ch, "error", ctx.Err())
			return
		}

		text := formatSlackSessionIndex(list, metas, homeDir)
		if text == "" {
			continue
		}

		pinnedTS := pinnedMsgTS[ch]
		if pinnedTS == "" {
			if foundTS := p.findExistingPinnedIndex(ctx, ch, botID); foundTS != "" {
				pinnedTS = foundTS
				p.pinnedVerified[ch] = true
				if savePinned != nil {
					savePinned(ch, pinnedTS)
				}
			}
		}

		if pinnedTS != "" && p.lastIndexText[ch] == text {
			p.ensureSessionIndexPinnedLocked(ctx, ch, pinnedTS)
			continue
		}

		if pinnedTS != "" {
			_, _, _, err := p.client.UpdateMessageContext(ctx, ch, pinnedTS, slack.MsgOptionText(text, false))
			if err == nil {
				p.lastIndexText[ch] = text
				p.ensureSessionIndexPinnedLocked(ctx, ch, pinnedTS)
				continue
			}
			errStr := err.Error()
			if !strings.Contains(errStr, "message_not_found") && !strings.Contains(errStr, "cant_update_message") {
				slog.Warn("slack: pinned session index update failed", "channel", ch, "error", err)
				continue
			}
			delete(p.pinnedVerified, ch)
		}

		_, newTS, err := p.client.PostMessageContext(ctx, ch, slack.MsgOptionText(text, false))
		if err != nil {
			slog.Warn("slack: failed to post session index", "channel", ch, "error", err)
			continue
		}
		p.lastIndexText[ch] = text
		delete(p.pinnedVerified, ch)
		if savePinned != nil {
			savePinned(ch, newTS)
		}
		p.ensureSessionIndexPinnedLocked(ctx, ch, newTS)
	}
}

func (p *Platform) ensureSessionIndexPinnedLocked(ctx context.Context, ch, ts string) {
	if ts == "" || p.pinnedVerified[ch] {
		return
	}
	if err := p.client.AddPinContext(ctx, ch, slack.ItemRef{Channel: ch, Timestamp: ts}); err != nil {
		if !strings.Contains(err.Error(), "already_pinned") {
			slog.Warn("slack: posted session index but failed to pin (add pins:write scope to auto-pin)",
				"channel", ch, "ts", ts, "error", err)
			return
		}
	} else {
		slog.Info("slack: pinned session index", "channel", ch, "ts", ts)
	}
	p.pinnedVerified[ch] = true
}

func (p *Platform) resolveChannelThreadMetasLocked(ctx context.Context, ch string, list []core.ThreadSessionEntry) []slackThreadMeta {
	metas := make([]slackThreadMeta, len(list))
	lookupLimit := len(list)
	if lookupLimit > sessionIndexMaxMetaLookup {
		lookupLimit = sessionIndexMaxMetaLookup
	}
	var (
		wg      sync.WaitGroup
		missIdx []int
	)
	sem := make(chan struct{}, sessionIndexMetaWorkers)
	for i := 0; i < lookupLimit; i++ {
		_, ts, _ := parseSlackThreadSessionKey(list[i].SessionKey)
		if m, ok := p.threadMetaCache[ch+":"+ts]; ok {
			metas[i] = m
			continue
		}
		missIdx = append(missIdx, i)
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, threadTS string) {
			defer wg.Done()
			defer func() { <-sem }()
			metas[idx] = p.fetchThreadMeta(ctx, ch, threadTS)
		}(i, ts)
	}
	wg.Wait()
	for _, i := range missIdx {
		if metas[i].trigger != "" || metas[i].permalink != "" {
			_, ts, _ := parseSlackThreadSessionKey(list[i].SessionKey)
			p.threadMetaCache[ch+":"+ts] = metas[i]
		}
	}
	return metas
}

func (p *Platform) fetchThreadMeta(ctx context.Context, ch, threadTS string) slackThreadMeta {
	var meta slackThreadMeta
	hist, err := p.client.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
		ChannelID: ch,
		Latest:    threadTS,
		Oldest:    threadTS,
		Inclusive: true,
		Limit:     1,
	})
	if err == nil && hist != nil && len(hist.Messages) > 0 {
		meta.trigger = cleanIndexTriggerLabel(hist.Messages[0].Text)
	}
	if link, err := p.client.GetPermalinkContext(ctx, &slack.PermalinkParameters{
		Channel: ch,
		Ts:      threadTS,
	}); err == nil {
		meta.permalink = link
	}
	return meta
}

func (p *Platform) findExistingPinnedIndex(ctx context.Context, ch, botID string) string {
	items, _, err := p.client.ListPinsContext(ctx, ch)
	if err != nil {
		return ""
	}
	for _, it := range items {
		if it.Message == nil || !strings.HasPrefix(it.Message.Text, sessionIndexHeaderPrefix) {
			continue
		}
		if botID != "" && it.Message.User != "" && it.Message.User != botID {
			continue
		}
		return it.Message.Timestamp
	}
	return ""
}

func cleanIndexTriggerLabel(raw string) string {
	s := strings.TrimSpace(stripAppMentionText(strings.TrimSpace(raw)))
	for strings.HasPrefix(s, "<@") {
		end := strings.IndexByte(s, '>')
		if end <= 2 {
			break
		}
		s = strings.TrimSpace(s[end+1:])
	}
	if nl := strings.IndexAny(s, "\r\n"); nl >= 0 {
		s = strings.TrimSpace(s[:nl])
	}
	if s == "" {
		return ""
	}
	return truncateRunes(s, 40)
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}

func escapeSlackLinkLabel(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "|", " ")
	return strings.ReplaceAll(s, "*", "")
}

func escapeSlackMrkdwnText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func shortenHomeDir(dir, homeDir string) string {
	if dir == "" || homeDir == "" {
		return dir
	}
	if dir == homeDir {
		return "~"
	}
	if strings.HasPrefix(dir, homeDir+"/") {
		return "~" + dir[len(homeDir):]
	}
	return dir
}

func formatSlackSessionIndex(entries []core.ThreadSessionEntry, metas []slackThreadMeta, homeDir string) string {
	if len(entries) == 0 {
		return ""
	}
	header := fmt.Sprintf("%s (%d)\n", sessionIndexHeaderPrefix, len(entries))
	var b strings.Builder
	b.WriteString(header)

	shown := 0
	for i, e := range entries {
		meta := metas[i]
		trigger := meta.trigger
		if trigger == "" {
			trigger = "Thread"
		}
		label := "*" + escapeSlackLinkLabel(trigger) + "*"
		if meta.permalink != "" {
			label = fmt.Sprintf("<%s|%s>", meta.permalink, label)
		}

		var line1 strings.Builder
		line1.WriteString("\n• ")
		line1.WriteString(label)
		if name := strings.TrimSpace(e.Name); name != "" {
			line1.WriteString(" — *")
			line1.WriteString(escapeSlackLinkLabel(truncateRunes(name, 60)))
			line1.WriteString("*")
		}

		shortID := e.AgentSessionID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		var specs []string
		if shortID != "" {
			specs = append(specs, "`"+escapeSlackMrkdwnText(shortID)+"`")
		}
		if e.Model != "" {
			if e.ReasoningEffort != "" {
				specs = append(specs, "`"+escapeSlackMrkdwnText(e.Model+" ("+e.ReasoningEffort+")")+"`")
			} else {
				specs = append(specs, "`"+escapeSlackMrkdwnText(e.Model)+"`")
			}
		} else if e.ReasoningEffort != "" {
			specs = append(specs, "`"+escapeSlackMrkdwnText(e.ReasoningEffort)+"`")
		}
		if wd := shortenHomeDir(e.WorkDir, homeDir); wd != "" {
			specs = append(specs, "`"+escapeSlackMrkdwnText(wd)+"`")
		}

		block := line1.String()
		if len(specs) > 0 {
			block += "\n  " + strings.Join(specs, " · ")
		}

		if b.Len()+len(block)+64 > sessionIndexMaxBytes && shown > 0 {
			remaining := len(entries) - shown
			fmt.Fprintf(&b, "\n\n_… +%d older thread(s)_", remaining)
			break
		}
		b.WriteString(block)
		shown++
	}
	return b.String()
}

var _ core.SessionIndexPlatform = (*Platform)(nil)
