package wecom

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (p *WSPlatform) SetChatWelcomeProvider(provider core.ChatWelcomeProvider) {
	p.chatWelcome.Store(&provider)
}

func (p *WSPlatform) welcomeEligible(frame wsFrame, actor, chatID, chatType, botID, msgType string) bool {
	if p.welcomeDisabled || actor == "" || frame.Headers.ReqID == "" || msgType != "event" || botID != p.botID || !core.AllowList(p.allowFrom, actor) {
		return false
	}
	// enter_chat is a single-chat event; a chatid without single type is a group.
	if chatType != "" && chatType != "single" || chatType == "" && chatID != "" {
		return false
	}
	return p.chatWelcome.Load() != nil
}

func (p *WSPlatform) onChatEntered(frame wsFrame, actor, chatID, chatType, botID, msgType string) {
	base := p.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, 4*time.Second)
	defer cancel()
	p.deliverChatWelcome(ctx, frame, actor, chatID, chatType, botID, msgType)
}

func (p *WSPlatform) deliverChatWelcome(ctx context.Context, frame wsFrame, actor, chatID, chatType, botID, msgType string) {
	if ctx.Err() != nil || !p.welcomeEligible(frame, actor, chatID, chatType, botID, msgType) {
		return
	}
	provider := p.chatWelcome.Load()
	if provider == nil {
		return
	}
	if chatID == "" {
		chatID = actor
	}
	key := fmt.Sprintf("wecom:%s:%s", chatID, actor)
	text := (*provider)(key, actor)
	if text == "" || ctx.Err() != nil {
		return
	}
	if p.welcomeMessage != "" {
		text = p.welcomeMessage
	}
	payload := map[string]any{"cmd": "aibot_respond_welcome_msg", "headers": map[string]string{"req_id": frame.Headers.ReqID}, "body": map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}}
	// Do not wait for an ACK or retry an uncertain welcome outcome.
	if err := p.writeChatWelcome(ctx, payload, chatID); err != nil {
		slog.Warn("wecom-ws: chat welcome failed", "error", err)
	}
}

func (p *WSPlatform) writeChatWelcome(ctx context.Context, payload any, actor string) error {
	permit, err := p.quota.acquire(ctx, quotaTarget{recipient: actor})
	if err != nil {
		return err
	}
	attempted := false
	defer func() { permit.finish(attempted) }()
	// A welcome expires in five seconds; never queue behind a busy socket writer.
	if !p.mu.TryLock() {
		return fmt.Errorf("welcome writer busy")
	}
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.conn == nil {
		return fmt.Errorf("welcome socket disconnected")
	}
	deadline, _ := ctx.Deadline()
	if err := p.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	defer func() { _ = p.conn.SetWriteDeadline(time.Time{}) }()
	attempted = true
	if err := p.conn.WriteJSON(payload); err != nil {
		_ = p.conn.Close() // A timed-out WebSocket writer is unusable; wake the normal reconnect loop.
		return err
	}
	return nil
}
