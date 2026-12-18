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
