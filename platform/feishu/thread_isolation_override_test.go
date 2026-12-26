package feishu

import (
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestThreadIsolationOverrideChats_InvertsEnabledSettingForSelectedChats(t *testing.T) {
	messages := make(chan *core.Message, 2)
	p := newGroupReplyAllTestPlatform(t, "feishu", map[string]any{
		"thread_isolation":                true,
		"thread_isolation_override_chats": []any{" oc_flat ", ""},
		"group_reply_all_chats":           []string{"oc_flat", "oc_threaded"},
	}, func(_ core.Platform, msg *core.Message) { messages <- msg })

	sendGroupHistoryText(t, p, "m-flat", "ou_alice", "flat message", "oc_flat", "", false)
	flat := awaitGroupHistoryMessage(t, messages)
	flatCtx, ok := flat.ReplyCtx.(replyContext)
	if !ok {
		t.Fatalf("flat ReplyCtx = %T, want replyContext", flat.ReplyCtx)
	}
	if flat.SessionKey != "feishu:oc_flat:ou_alice" {
		t.Fatalf("flat SessionKey = %q, want non-thread user session", flat.SessionKey)
	}
	if p.shouldReplyInThread(flatCtx) {
		t.Fatal("excluded chat should not reply in a thread")
	}

	sendGroupHistoryText(t, p, "m-threaded", "ou_alice", "threaded message", "oc_threaded", "", false)
	threaded := awaitGroupHistoryMessage(t, messages)
	threadedCtx, ok := threaded.ReplyCtx.(replyContext)
	if !ok {
		t.Fatalf("threaded ReplyCtx = %T, want replyContext", threaded.ReplyCtx)
	}
	if threaded.SessionKey != "feishu:oc_threaded:root:m-threaded" {
		t.Fatalf("threaded SessionKey = %q, want root session", threaded.SessionKey)
	}
	if !p.shouldReplyInThread(threadedCtx) {
		t.Fatal("unlisted chat should retain thread replies")
	}
}

func TestThreadIsolationOverrideChats_InvertsDisabledSettingForSelectedChats(t *testing.T) {
	p := newGroupReplyAllTestPlatform(t, "feishu", map[string]any{
		"thread_isolation":                false,
		"thread_isolation_override_chats": "oc_threaded, oc_other",
	}, nil)
	if !p.threadIsolationForChat("oc_threaded") || !p.threadIsolationForChat("oc_other") {
		t.Fatal("CSV entries should enable thread isolation when the global setting is disabled")
	}
	if p.threadIsolationForChat("oc_flat") {
		t.Fatal("unlisted chat should retain disabled thread isolation")
	}

	threaded := p.makeSessionKey(&larkim.EventMessage{
		ChatType: stringPtr("group"), MessageId: stringPtr("m-threaded"),
	}, "oc_threaded", "ou_alice")
	if threaded != "feishu:oc_threaded:root:m-threaded" {
		t.Fatalf("overridden SessionKey = %q, want root session", threaded)
	}
	flat := p.makeSessionKey(&larkim.EventMessage{
		ChatType: stringPtr("group"), MessageId: stringPtr("m-flat"),
	}, "oc_flat", "ou_alice")
	if flat != "feishu:oc_flat:ou_alice" {
		t.Fatalf("ordinary SessionKey = %q, want non-thread user session", flat)
	}
	threadedCtx := replyContext{messageID: "m-threaded", chatID: "oc_threaded", sessionKey: threaded}
	if !p.shouldReplyInThread(threadedCtx) {
		t.Fatal("selected chat should reply in a thread when the global setting is disabled")
	}
	if channelKey, ok := p.ChannelKeyFromSessionKey(threaded); !ok || channelKey != "oc_threaded:topic:m-threaded" {
		t.Fatalf("ChannelKeyFromSessionKey = %q, %v; want topic binding", channelKey, ok)
	}
}

func TestThreadIsolationOverrideChats_RejectsInvalidConfig(t *testing.T) {
	for _, raw := range []any{true, 123, []any{"oc_flat", 123}} {
		_, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
			"app_id": "cli_test", "app_secret": "secret_test", "thread_isolation_override_chats": raw,
		})
		if err == nil || !strings.Contains(err.Error(), "thread_isolation_override_chats") {
			t.Errorf("raw %T: error = %v, want thread_isolation_override_chats configuration error", raw, err)
		}
	}
}
