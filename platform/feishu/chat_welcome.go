package feishu

import (
	"context"
	"log/slog"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func (p *Platform) SetChatWelcomeProvider(provider core.ChatWelcomeProvider) {
	p.chatWelcome.Store(&provider)
}

func (p *Platform) onChatEntered(ctx context.Context, event *larkim.P2ChatAccessEventBotP2pChatEnteredV1) error {
	if p.welcomeDisabled || p.groupOnly || event == nil || event.Event == nil || event.Event.OperatorId == nil {
		return nil
	}
	chat, actor := stringValue(event.Event.ChatId), stringValue(event.Event.OperatorId.OpenId)
	if chat == "" || actor == "" || !core.AllowList(p.allowFrom, actor) {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	provider := p.chatWelcome.Load()
	if provider == nil {
		return nil
	}
	deadline, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	key := p.makeSessionKey(nil, chat, actor)
	text := (*provider)(key, actor)
	if text == "" || deadline.Err() != nil {
		return nil
	}
	if p.welcomeMessage != "" {
		text = p.welcomeMessage
	}
	return p.Send(deadline, replyContext{chatID: chat, sessionKey: key}, text)
}

// Bound local welcome workers per adapter; event acknowledgements never wait
// for HTTP or persistent session metadata, and callback floods cannot queue work.
func (p *Platform) queueChatEntered(event *larkim.P2ChatAccessEventBotP2pChatEnteredV1) {
	enteredAt := time.Now()
	if p.welcomeDisabled || p.groupOnly || event == nil || event.Event == nil || event.Event.OperatorId == nil {
		return
	}
	actor, chat := stringValue(event.Event.OperatorId.OpenId), stringValue(event.Event.ChatId)
	if actor == "" || chat == "" || !core.AllowList(p.allowFrom, actor) || p.chatWelcome.Load() == nil {
		return
	}
	p.mu.RLock()
	ctx, stopping := p.welcomeCtx, p.lifecycleStopping
	p.mu.RUnlock()
	if stopping {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if p.welcomeWorkers.Add(1) > 8 {
		p.welcomeWorkers.Add(-1)
		return
	}
	deadline, cancel := context.WithDeadline(ctx, enteredAt.Add(4*time.Second))
	go func() {
		defer cancel()
		defer p.welcomeWorkers.Add(-1)
		if err := p.onChatEntered(deadline, event); err != nil {
			slog.Warn("chat welcome failed", "platform", p.Name(), "error", err)
		}
	}()
}
