package wecom

import "strings"

// Both WeCom transports use personal keys: application callbacks have
// wecom:{user}, while bot WebSocket callbacks have wecom:{chat}:{user}.
func wecomSessionActorAllowed(key, actor string) bool {
	parts := strings.SplitN(key, ":", 3)
	if actor == "" || len(parts) < 2 || parts[0] != "wecom" || parts[1] == "" {
		return false
	}
	return parts[len(parts)-1] == actor
}

func (p *Platform) SessionIsShared(string) bool   { return false }
func (p *WSPlatform) SessionIsShared(string) bool { return false }

func (p *Platform) SessionActorAllowed(key, actor string) bool {
	if p.strictInbound {
		return weComHTTPActorAllowed(p.allowFrom, key, actor)
	}
	return wecomSessionActorAllowed(key, actor)
}

func (p *WSPlatform) SessionActorAllowed(key, actor string) bool {
	if p.strictInbound {
		return weComWSActorAllowed(p.allowFrom, key, actor)
	}
	return wecomSessionActorAllowed(key, actor)
}
