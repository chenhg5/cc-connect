package feishu

import (
	"context"
	"strconv"
	"testing"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/chenhg5/cc-connect/core"
)

func TestOnMessageExtractsStructuredSenderMetadata(t *testing.T) {
	got := make(chan *core.Message, 4)
	p := &Platform{
		platformName: "feishu",
		dedup:        &core.MessageDedup{},
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
	}
	p.userNameCache.Store("ou_user", "Alice")
	p.chatNameCache.Store("oc_p2p", "DM")

	chatType := "p2p"
	senderType := "user"
	msgType := "text"
	content := `{"text":"@_user_1 hi @_user_2"}`
	createTime := strconv.FormatInt(time.Now().Add(time.Minute).UnixMilli(), 10)
	messageID := "om_meta_1"
	chatID := "oc_p2p"
	threadID := "omt_topic_1"
	rootID := "om_root_1"

	err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId: &larkim.UserId{
					OpenId:  strPtr("ou_user"),
					UnionId: strPtr("on_union_user"),
				},
				SenderType: &senderType,
			},
			Message: &larkim.EventMessage{
				MessageId:   strPtr(messageID),
				RootId:      strPtr(rootID),
				ThreadId:    strPtr(threadID),
				ChatId:      strPtr(chatID),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
				Mentions: []*larkim.MentionEvent{
					{
						Key:  strPtr("@_user_1"),
						Id:   &larkim.UserId{OpenId: strPtr("ou_bob"), UnionId: strPtr("on_bob")},
						Name: strPtr("Bob"),
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("onMessage: %v", err)
	}

	select {
	case msg := <-got:
		if msg.UserID != "ou_user" || msg.UnionID != "on_union_user" {
			t.Fatalf("sender ids = (%q, %q), want (ou_user, on_union_user)", msg.UserID, msg.UnionID)
		}
		if msg.ThreadID != threadID || msg.RootID != rootID {
			t.Fatalf("thread/root = (%q, %q), want (%q, %q)", msg.ThreadID, msg.RootID, threadID, rootID)
		}
		if msg.MessageID != messageID {
			t.Fatalf("message = %q, want %q", msg.MessageID, messageID)
		}
		if len(msg.Mentions) != 1 || msg.Mentions[0].ID != "ou_bob" || msg.Mentions[0].UnionID != "on_bob" || msg.Mentions[0].Name != "Bob" {
			t.Fatalf("mentions = %+v", msg.Mentions)
		}
		meta := msg.SenderMeta()
		if meta.Platform != "feishu" || meta.SenderID != "ou_user" || meta.UnionID != "on_union_user" || meta.MessageID != messageID {
			t.Fatalf("SenderMeta = %+v", meta)
		}
		if meta.ChatID != chatID {
			t.Fatalf("meta.ChatID = %q, want %q", meta.ChatID, chatID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for dispatched message")
	}
}

// --- Feishu event -> engine -> PromptMetaSender end-to-end ---

type metaCaptureSession struct {
	events chan core.Event
	metas  chan core.PromptMeta
}

func (s *metaCaptureSession) SendWithMeta(_ string, _ string, _ []core.ImageAttachment, _ []core.FileAttachment, meta core.PromptMeta) error {
	s.metas <- meta
	return nil
}
func (s *metaCaptureSession) Send(string, string, []core.ImageAttachment, []core.FileAttachment) error {
	return nil
}
func (s *metaCaptureSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *metaCaptureSession) Events() <-chan core.Event                             { return s.events }
func (s *metaCaptureSession) CurrentSessionID() string                              { return "meta-sess" }
func (s *metaCaptureSession) Alive() bool                                           { return true }
func (s *metaCaptureSession) Close() error                                          { return nil }

type metaCaptureAgent struct{ sess *metaCaptureSession }

func (a *metaCaptureAgent) Name() string { return "meta-capture" }
func (a *metaCaptureAgent) StartSession(_ context.Context, _ string) (core.AgentSession, error) {
	return a.sess, nil
}
func (a *metaCaptureAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (a *metaCaptureAgent) Stop() error { return nil }

func TestFeishuEventFlowsStructuredMetadataThroughEngine(t *testing.T) {
	sess := &metaCaptureSession{
		events: make(chan core.Event, 4),
		metas:  make(chan core.PromptMeta, 4),
	}
	e := core.NewEngine("feishu-meta-e2e", &metaCaptureAgent{sess: sess}, nil, t.TempDir()+"/sessions.json", core.LangEnglish)
	defer e.Stop()

	p := &Platform{
		platformName: "feishu",
		dedup:        &core.MessageDedup{},
	}
	p.userNameCache.Store("ou_user", "Alice")
	p.chatNameCache.Store("oc_p2p", "DM")
	p.handler = func(pl core.Platform, msg *core.Message) { e.ReceiveMessage(pl, msg) }

	chatType := "p2p"
	senderType := "user"
	msgType := "text"
	content := `{"text":"@_user_1 please check"}`
	createTime := strconv.FormatInt(time.Now().Add(2*time.Minute).UnixMilli(), 10)
	messageID := "om_e2e_1"
	chatID := "oc_p2p"
	threadID := "omt_e2e"
	rootID := "om_e2e_root"

	err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId:   &larkim.UserId{OpenId: strPtr("ou_user"), UnionId: strPtr("on_union_user")},
				SenderType: &senderType,
			},
			Message: &larkim.EventMessage{
				MessageId:   strPtr(messageID),
				RootId:      strPtr(rootID),
				ThreadId:    strPtr(threadID),
				ChatId:      strPtr(chatID),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
				Mentions: []*larkim.MentionEvent{{
					Key:  strPtr("@_user_1"),
					Id:   &larkim.UserId{OpenId: strPtr("ou_bob"), UnionId: strPtr("on_bob")},
					Name: strPtr("Bob"),
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("onMessage: %v", err)
	}

	select {
	case meta := <-sess.metas:
		s := meta.Sender
		if s.Platform != "feishu" || s.SenderID != "ou_user" || s.UnionID != "on_union_user" {
			t.Fatalf("sender = %+v", s)
		}
		if s.ThreadID != threadID || s.RootID != rootID || s.MessageID != messageID || s.ChatID != chatID {
			t.Fatalf("context = %+v", s)
		}
		if len(s.Mentions) != 1 || s.Mentions[0].UnionID != "on_bob" {
			t.Fatalf("mentions = %+v", s.Mentions)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for structured prompt metadata")
	}
}
