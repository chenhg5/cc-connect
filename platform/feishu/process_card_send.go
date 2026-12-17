package feishu

import (
	"context"
	"fmt"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// sendProcessCardMessage sends the reference message that points at a process
// card entity and returns the message ID (used to delete the message when a
// turn ends silent).
func (p *Platform) sendProcessCardMessage(ctx context.Context, rc replyContext, content string) (string, error) {
	if p.shouldUseThreadOrReplyAPI(rc) {
		return p.replyMessageWithID(ctx, rc, larkim.MsgTypeInteractive, content)
	}
	return p.createMessageWithID(ctx, rc.chatID, rc.receiveIDType, larkim.MsgTypeInteractive, content, "send process card")
}

func (p *Platform) replyMessageWithID(ctx context.Context, rc replyContext, msgType, content string) (string, error) {
	replyUUID := uuid.NewString()
	req := larkim.NewReplyMessageReqBuilder().
		MessageId(rc.messageID).
		Body(p.buildReplyMessageReqBodyWithUUID(rc, msgType, content, replyUUID)).
		Build()
	var messageID string
	err := p.withTransientRetry(ctx, "reply", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "reply", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Reply(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: reply api call: %w", p.tag(), err)
			}
			if !resp.Success() {
				if resp.Code == 2200 {
					return fmt.Errorf("%s: reply failed code=%d msg=%s: %w", p.tag(), resp.Code, resp.Msg, core.ErrMaybeDelivered)
				}
				return fmt.Errorf("%s: reply failed code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
			}
			if resp.Data != nil && resp.Data.MessageId != nil {
				messageID = *resp.Data.MessageId
			}
			return nil
		})
	})
	return messageID, err
}

func (p *Platform) createMessageWithID(ctx context.Context, chatID, receiveIDType, msgType, content, op string) (string, error) {
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(createMessageReceiveIDType(receiveIDType)).
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType(msgType).
			Content(content).
			Build()).
		Build()
	var messageID string
	err := p.withTransientRetry(ctx, op, func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, op, func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Create(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: %s api call: %w", p.tag(), op, err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: %s failed code=%d msg=%s", p.tag(), op, resp.Code, resp.Msg)
			}
			if resp.Data != nil && resp.Data.MessageId != nil {
				messageID = *resp.Data.MessageId
			}
			return nil
		})
	})
	return messageID, err
}

// deleteMessageByID deletes a bot-sent message (used to keep a NO_REPLY turn
// invisible when a live process card was already created eagerly).
func (p *Platform) deleteMessageByID(ctx context.Context, messageID string) error {
	if messageID == "" {
		return nil
	}
	req := larkim.NewDeleteMessageReqBuilder().MessageId(messageID).Build()
	return p.withTransientRetry(ctx, "delete process card", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "delete process card", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Delete(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: delete process card api call: %w", p.tag(), err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: delete process card failed code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
			}
			return nil
		})
	})
}
