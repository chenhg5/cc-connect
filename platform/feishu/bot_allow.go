package feishu

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	defaultBotLoopMaxTurns = 3
	defaultBotLoopWindow   = 60 * time.Second
	maxBotLoopMapEntries   = 1024
)

type botLoopSessionState struct {
	consecutive int
	lastAt      time.Time
}

func isBotSenderType(senderType string) bool {
	s := strings.TrimSpace(senderType)
	return strings.EqualFold(s, "bot") || strings.EqualFold(s, "app")
}

func parseAllowBotsOption(raw any) (string, error) {
	if raw == nil {
		return "", nil
	}
	text, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("must be a string (\"none\", \"*\", or comma-separated bot IDs), got %T", raw)
	}
	return strings.TrimSpace(text), nil
}

func parsePositiveIntOption(opts map[string]any, key string, defaultVal int) (int, error) {
	raw, exists := opts[key]
	if !exists || raw == nil {
		return defaultVal, nil
	}
	var val int64
	switch typed := raw.(type) {
	case int:
		val = int64(typed)
	case int64:
		val = typed
	default:
		return 0, fmt.Errorf("%s must be a positive integer, got %T", key, raw)
	}
	if val <= 0 || val > math.MaxInt32 {
		return 0, fmt.Errorf("%s must be a positive integer, got %d", key, val)
	}
	return int(val), nil
}

// botAllowed reports whether a bot/app sender may trigger the agent.
// In group chats, group_allow_bots[chatID] overrides global allow_bots.
// When neither option is configured, it falls back to allow_from semantics
// for backward compatibility with existing configs.
func (p *Platform) botAllowed(chatType, chatID, senderID string) bool {
	rule := ""
	configured := false
	if chatType == "group" && len(p.groupAllowBots) > 0 {
		if override, ok := p.groupAllowBots[strings.TrimSpace(chatID)]; ok {
			rule = strings.TrimSpace(override)
			configured = true
		}
	}
	if !configured && strings.TrimSpace(p.allowBots) != "" {
		rule = strings.TrimSpace(p.allowBots)
		configured = true
	}
	if !configured {
		effective := p.allowFrom
		if chatType == "group" {
			effective = p.allowFromForChat(chatID)
		}
		return core.AllowList(effective, senderID)
	}
	if strings.EqualFold(rule, "none") || strings.EqualFold(rule, "false") {
		return false
	}
	if rule == "*" {
		return true
	}
	if senderID == "" {
		return false
	}
	return core.AllowList(rule, senderID)
}

func (p *Platform) loopNow() time.Time {
	if p.botLoopNow != nil {
		return p.botLoopNow()
	}
	return time.Now()
}

// allowBotTurn enforces consecutive per-session and sliding-window per-chat
// rate limits on bot-originated messages to prevent ping-pong loops and floods.
func (p *Platform) allowBotTurn(sessionKey, chatID string) bool {
	maxTurns := p.botLoopMaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultBotLoopMaxTurns
	}
	window := p.botLoopWindow
	if window <= 0 {
		window = defaultBotLoopWindow
	}
	chatLimit := maxTurns * 2
	now := p.loopNow()
	cutoff := now.Add(-window)

	p.botLoopMu.Lock()
	defer p.botLoopMu.Unlock()
	if p.botLoopSessions == nil {
		p.botLoopSessions = make(map[string]*botLoopSessionState)
	}
	if p.botLoopChats == nil {
		p.botLoopChats = make(map[string][]time.Time)
	}

	sess := p.botLoopSessions[sessionKey]
	if sess != nil && sess.consecutive >= maxTurns {
		return false
	}

	var recent []time.Time
	for _, ts := range p.botLoopChats[chatID] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	if len(recent) >= chatLimit {
		p.botLoopChats[chatID] = recent
		return false
	}

	if len(p.botLoopSessions) > maxBotLoopMapEntries {
		for k, st := range p.botLoopSessions {
			if k != sessionKey && !st.lastAt.After(cutoff) {
				delete(p.botLoopSessions, k)
			}
		}
	}
	if len(p.botLoopChats) > maxBotLoopMapEntries {
		for k, list := range p.botLoopChats {
			if k == chatID {
				continue
			}
			var kept []time.Time
			for _, ts := range list {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(p.botLoopChats, k)
			} else {
				p.botLoopChats[k] = kept
			}
		}
	}

	if sess == nil {
		sess = &botLoopSessionState{}
		p.botLoopSessions[sessionKey] = sess
	}
	sess.consecutive++
	sess.lastAt = now
	p.botLoopChats[chatID] = append(recent, now)
	return true
}

func (p *Platform) resetBotLoopSession(sessionKey string) {
	p.botLoopMu.Lock()
	delete(p.botLoopSessions, sessionKey)
	p.botLoopMu.Unlock()
}
