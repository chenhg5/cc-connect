package feishu

import (
	"context"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestSessionShareScopeFromOriginalMessage(t *testing.T) {
	for _, tt := range []struct {
		name, chatType, root, audience string
		direct, valid                  bool
	}{
		{"direct", "p2p", "", "", true, true},
		{"main channel", "group", "", "group", false, true},
		{"topic", "group", "root", "group:topic:root", false, true},
		{"missing thread root", "group", "", "", false, false},
		{"plain reply with quote root", "group", "", "group", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newGroupHistoryTestPlatform(nil)
			p.noReplyToTrigger = true // an authorized topic still must use ReplyInThread
			p.threadIsolation = false
			p.userNameCache.Store("owner", "Owner")
			p.chatNameCache.Store("group", "Group")
			withEmptyThreads(t, p)
			delivered := make(chan *core.Message, 1)
			p.handler = func(_ core.Platform, msg *core.Message) { delivered <- msg }
			event := makeGroupHistoryEvent(t, "message", "owner", "text", `{"text":"/session-share audience"}`, "group", tt.root, tt.chatType == "group")
			event.Event.Message.ChatType = strPtr(tt.chatType)
			if tt.name == "missing thread root" {
				event.Event.Message.ThreadId = strPtr("thread")
			}
			if tt.name == "plain reply with quote root" {
				event.Event.Message.RootId = strPtr("quoted")
			}
			if err := p.onMessage(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			select {
			case msg := <-delivered:
				scope, ok := p.SessionShareScope(msg)
				if ok != tt.valid || scope.Direct != tt.direct || scope.Audience != tt.audience {
					t.Fatalf("scope = %+v, valid = %t", scope, ok)
				}
				if ok {
					if scope.SentAtMs <= 0 {
						t.Fatal("scope lacks original provider timestamp")
					}
					rc := scope.ReplyCtx.(replyContext)
					inTopic := tt.root != ""
					body := p.buildReplyMessageReqBody(rc, "text", "{}")
					if p.shouldUseThreadOrReplyAPI(rc) != inTopic || (body.ReplyInThread != nil && *body.ReplyInThread) != inTopic {
						t.Fatal("reply route does not match source topic")
					}
					if rc.messageID != "message" || rc.chatID != "group" || rc.sessionKey != msg.SessionKey {
						t.Fatal("source reply identity changed")
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("adapter did not deliver original message")
			}
		})
	}
}

func TestSessionShareScopeRejectsCardIdentity(t *testing.T) {
	p := &Platform{platformName: "test"}
	const key = "test:direct:owner"
	msg := &core.Message{SessionKey: key, UserID: "owner", ReplyCtx: replyContext{
		chatID: "direct", messageID: "message", sessionKey: key,
	}}
	if scope, ok := p.SessionShareScope(msg); ok {
		t.Fatalf("accepted a synthesized callback: %+v", scope)
	}
}
