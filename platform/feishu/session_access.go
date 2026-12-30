package feishu

import (
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// SessionIsShared treats root/thread keys as shared even after configuration
// changes, so an old card cannot turn a shared key into a private identity.
func (p *Platform) SessionIsShared(key string) bool {
	parts := strings.SplitN(key, ":", 3)
	return len(parts) != 3 || parts[2] == "" || strings.HasPrefix(parts[2], "root:") || strings.HasPrefix(parts[2], "thread:")
}

func (p *Platform) SessionActorAllowed(key, actor string) bool {
	parts := strings.SplitN(key, ":", 3)
	if actor == "" || len(parts) < 2 || parts[0] != p.Name() || parts[1] == "" {
		return false
	}
	if p.strictInbound && !core.AllowList(p.allowFromForChat(parts[1]), actor) {
		return false
	}
	if len(parts) == 2 {
		return true // Explicit shared-channel key; commands are gated by core.
	}
	if strings.HasPrefix(parts[2], "root:") || strings.HasPrefix(parts[2], "thread:") {
		return len(strings.SplitN(parts[2], ":", 2)[1]) > 0
	}
	return parts[2] == actor
}

func sessionKeyInChat(key, platform, chatID string) bool {
	parts := strings.SplitN(key, ":", 3)
	return len(parts) >= 2 && parts[0] == platform && parts[1] == chatID
}

// SessionShareScope uses the provider's original chat and thread metadata.
// Thread isolation affects ordinary session keys, so a key alone cannot
// authorize a topic. Card callbacks never carry shareSource.
func (p *Platform) SessionShareScope(msg *core.Message) (core.SessionShareScope, bool) {
	rc, ok := msg.ReplyCtx.(replyContext)
	if !ok || msg.UserID == "" || !sessionKeyInChat(msg.SessionKey, p.Name(), rc.chatID) ||
		rc.sessionKey != msg.SessionKey {
		return core.SessionShareScope{}, false
	}
	switch rc.shareSource {
	case "p2p":
		if p.SessionIsShared(msg.SessionKey) {
			return core.SessionShareScope{}, false
		}
		return core.SessionShareScope{Direct: true, ReplyCtx: rc, SentAtMs: rc.shareSentAtMs}, true
	case "group":
		rc.shareReply = true
		audience := rc.chatID
		if rc.shareParent != "" {
			audience += ":topic:" + rc.shareParent
		}
		return core.SessionShareScope{Audience: audience, ReplyCtx: rc, SentAtMs: rc.shareSentAtMs}, true
	default:
		return core.SessionShareScope{}, false
	}
}
