package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

var _ core.DesktopCardPlatform = (*interactivePlatform)(nil)

func (p *interactivePlatform) SetDesktopCardHandler(h func(core.DesktopClick) *core.Card) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.desktopCardHandler = h
}

func (p *interactivePlatform) SendDesktopCard(ctx context.Context, rc any, card *core.Card) (core.DesktopCardRef, error) {
	var ref core.DesktopCardRef
	r, ok := rc.(replyContext)
	if !ok || !p.DesktopOwner(&core.Message{UserID: p.desktopOwner, ReplyCtx: r, SessionKey: r.sessionKey}) {
		return ref, fmt.Errorf("%s: private card requires owner", p.tag())
	}
	body, err := json.Marshal(renderDesktopCard(card))
	if err != nil {
		return ref, fmt.Errorf("%s: marshal desktop card: %w", p.tag(), err)
	}
	err = p.createMessageWithReceipt(ctx, r.chatID, r.receiveIDType, larkim.MsgTypeInteractive, string(body), "send desktop card", uuid.NewString(), &ref)
	if err == nil {
		slog.Info(p.tag() + ": desktop card delivered")
	}
	return ref, err
}

// Never put text from a project, prompt or answer through the card markdown
// interpreter. In particular, content that looks like a mention stays literal.
func renderDesktopCard(card *core.Card) map[string]any {
	return renderCardMapMode(card, "", true)
}

func desktopSearchForm(button core.CardButton) map[string]any {
	return map[string]any{
		"tag": "form", "name": "desktop_search",
		"elements": []map[string]any{
			{"tag": "input", "name": "query", "placeholder": plainText(button.Text), "required": true, "max_length": 100},
			{"tag": "button", "name": "desktop_submit", "type": "primary", "text": plainText(button.Text),
				"form_action_type": "submit", "value": map[string]string{"action": button.Value}},
		},
	}
}

func (p *Platform) onDesktopCard(event *callback.CardActionTriggerEvent, actor, chatID, msgID, token string) (*callback.CardActionTriggerResponse, error) {
	if actor != p.desktopOwner || actor == "" {
		return nil, nil
	}
	toast := func(key core.MsgKey, kind string) *callback.CardActionTriggerResponse {
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{Type: kind, Content: p.localize(key, "/pc")}}
	}
	p.mu.RLock()
	handle := p.desktopCardHandler
	p.mu.RUnlock()
	if handle == nil || chatID == "" || msgID == "" || token == "" {
		slog.Warn(p.tag()+": invalid desktop callback", "handler_ready", handle != nil, "has_chat", chatID != "", "has_message", msgID != "", "has_token", token != "")
		return toast(core.MsgDesktopCallbackUnavailable, "warning"), nil
	}
	query, _ := event.Event.Action.FormValue["query"].(string)
	click := core.DesktopClick{Ref: core.DesktopCardRef{ChatID: chatID, MessageID: msgID}, Actor: actor, Token: token, Query: query}
	slog.Info(p.tag() + ": desktop callback received")
	done := make(chan *core.Card, 1)
	go func() { done <- handle(click) }()
	select {
	case card := <-done:
		if card == nil {
			slog.Info(p.tag() + ": desktop callback expired or rejected")
			return toast(core.MsgDesktopExpired, "warning"), nil
		}
		// Update the clicked message through the API to get an explicit
		// acknowledgement even on clients that ignore raw callback updates.
		go p.updateDesktopCard(click.Ref, card)
		return toast(core.MsgDesktopRefresh, "info"), nil
	case <-time.After(cardNavTimeout):
		slog.Info(p.tag() + ": desktop query pending")
		go func() {
			if card := <-done; card != nil {
				p.updateDesktopCard(click.Ref, card)
			}
		}()
		return toast(core.MsgDesktopRefresh, "info"), nil
	}
}

func (p *Platform) updateDesktopCard(ref core.DesktopCardRef, card *core.Card) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body, err := json.Marshal(renderDesktopCard(card))
	if err == nil {
		err = p.patchCard(ctx, ref.MessageID, string(body))
	}
	if err == nil {
		slog.Info(p.tag() + ": desktop card update acknowledged")
		return
	}
	slog.Warn(p.tag() + ": desktop card refresh failed, sending private text")
	// Only a validated engine response can reach this point. No new actions
	// or retries of the underlying desktop command are issued here.
	text, err := json.Marshal(map[string]string{"text": card.RenderText()})
	if err == nil {
		fallback, cancelFallback := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancelFallback()
		err = p.createMessageWithReceipt(fallback, ref.ChatID, "chat_id", larkim.MsgTypeText, string(text), "desktop text fallback", uuid.NewString(), nil)
	}
	if err != nil {
		slog.Warn(p.tag() + ": desktop text fallback failed")
	}
}

// A personal menu contains an actor ID but no chat ID. Never infer a DM from
// stored per-actor keys, which are also used in group conversations.
func (p *Platform) PrivateMenuKey(actor string) string {
	if actor == "" || actor != p.desktopOwner {
		return ""
	}
	return p.Name() + ":" + actor + ":" + actor
}

func (p *Platform) PrivateChatKey(actor string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if actor == "" || actor != p.desktopOwner || p.ownerChat == "" {
		return ""
	}
	return p.Name() + ":" + p.ownerChat + ":" + actor
}

func (p *Platform) rememberPrivateChat(actor, chat string) {
	if actor == "" || actor != p.desktopOwner || chat == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ownerChat = chat
}

func (p *Platform) resolveOwnerChat(actor string) (string, error) {
	p.mu.RLock()
	chat := p.ownerChat
	p.mu.RUnlock()
	if chat != "" {
		return chat, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	body, err := json.Marshal(map[string]string{"text": p.localize(core.MsgDesktopLink, "…")})
	if err != nil {
		return "", fmt.Errorf("marshal menu receipt: %w", err)
	}
	var ref core.DesktopCardRef
	if err := p.createMessageWithReceipt(ctx, actor, "open_id", larkim.MsgTypeText, string(body), "link private menu", uuid.NewString(), &ref); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ownerChat != "" && p.ownerChat != ref.ChatID {
		return "", fmt.Errorf("conflicting private destination")
	}
	p.ownerChat = ref.ChatID
	return ref.ChatID, nil
}
