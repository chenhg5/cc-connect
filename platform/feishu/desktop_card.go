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
	if actor != p.desktopOwner || chatID == "" || msgID == "" || token == "" {
		return nil, nil
	}
	p.mu.RLock()
	handle := p.desktopCardHandler
	p.mu.RUnlock()
	if handle == nil {
		return nil, nil
	}
	query, _ := event.Event.Action.FormValue["query"].(string)
	click := core.DesktopClick{Ref: core.DesktopCardRef{ChatID: chatID, MessageID: msgID}, Actor: actor, Token: token, Query: query}
	done := make(chan *core.Card, 1)
	go func() { done <- handle(click) }()
	select {
	case card := <-done:
		if card == nil {
			return nil, nil
		}
		return &callback.CardActionTriggerResponse{Card: &callback.Card{Type: "raw", Data: renderDesktopCard(card)}}, nil
	case <-time.After(cardNavTimeout):
		// Patch only the exact message that was clicked, even if another card
		// in the same private chat has been opened while this request ran.
		go func() {
			card := <-done
			if card == nil {
				return
			}
			body, err := json.Marshal(renderDesktopCard(card))
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				err = p.patchCard(ctx, msgID, string(body))
			}
			if err != nil {
				slog.Warn(p.tag()+": desktop card refresh failed", "error", err)
			}
		}()
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{Type: "info", Content: p.localize(core.MsgDesktopRefresh, "↻")}}, nil
	}
}
