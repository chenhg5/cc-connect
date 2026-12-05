package cloudweb

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestInboundMessagePreservesQueueOnlyAndReplyContext(t *testing.T) {
	p := mustNew(t, map[string]any{"token": "fixture", "transport": "long_poll", "base_url": "http://127.0.0.1"})
	var received *core.Message
	p.handler = func(_ core.Platform, message *core.Message) { received = message }
	for _, queueOnly := range []bool{true, false} {
		raw, err := json.Marshal(map[string]any{"msg_id": fmt.Sprint(queueOnly), "user_id": "test-user", "content": "question", "session_key": "chat:test", "reply_ctx": "reply-id", "queue_only": queueOnly})
		if err != nil {
			t.Fatal(err)
		}
		p.handleMessage(raw)
		if received == nil || received.QueueOnly != queueOnly || received.ReplyCtx.(replyContext).ReplyCtx != "reply-id" {
			t.Fatal("queue-only intent or reply correlation was lost")
		}
	}
}
