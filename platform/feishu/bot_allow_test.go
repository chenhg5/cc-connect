package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func sendTypedEvent(t *testing.T, p *Platform, messageID, userID, senderType, chatType, chatID, rootID, text string, mentioned bool) {
	t.Helper()
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatalf("marshal text: %v", err)
	}
	ev := makeGroupHistoryEvent(t, messageID, userID, "text", string(content), chatID, rootID, mentioned)
	ev.Event.Sender.SenderType = &senderType
	ev.Event.Message.ChatType = &chatType
	if err := p.onMessage(context.Background(), ev); err != nil {
		t.Fatalf("onMessage(%s): %v", messageID, err)
	}
}

func newBotAllowTestPlatform(t *testing.T, options map[string]any, replies *atomic.Int32) (*Platform, chan *core.Message) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","expire":7200,"tenant_access_token":"t-test"}`))
			return
		}
		if strings.Contains(r.URL.Path, "/im/v1/messages/") && strings.HasSuffix(r.URL.Path, "/reply") {
			if replies != nil {
				replies.Add(1)
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"message_id":"om_reply"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	t.Cleanup(srv.Close)

	messages := make(chan *core.Message, 8)
	opts := map[string]any{
		"app_id": "cli_test", "app_secret": "secret_test",
		"domain": srv.URL, "enable_feishu_card": false,
		"allow_from": "ou_owner", "allow_bots": "none",
	}
	for k, v := range options {
		opts[k] = v
	}
	p := newGroupReplyAllTestPlatform(t, "feishu", opts, func(_ core.Platform, msg *core.Message) {
		messages <- msg
	})
	return p, messages
}

func TestFeishuBotAllow_DeniesByDefaultAndAllowsConfiguredGroupSilently(t *testing.T) {
	var replies atomic.Int32
	p, messages := newBotAllowTestPlatform(t, map[string]any{
		"allow_bots":       "none",
		"group_allow_bots": map[string]any{"oc_open": "*", "oc_list": []string{"ou_peer_a"}},
		"peer_bots":        map[string]any{"ou_peer_a": "PeerBotA"},
	}, &replies)

	// Denied in unlisted group: dropped silently without unauthorized reply.
	sendTypedEvent(t, p, "b1", "ou_peer_a", "bot", "group", "oc_other", "om_r1", "@_bot hi", true)
	assertNoGroupHistoryMessage(t, messages)
	if replies.Load() != 0 {
		t.Fatalf("unauthorized bot triggered %d replies, want 0", replies.Load())
	}

	// Denied in P2P as well when global allow_bots = "none".
	sendTypedEvent(t, p, "b2", "ou_peer_a", "app", "p2p", "oc_p2p", "", "hi", false)
	assertNoGroupHistoryMessage(t, messages)
	if replies.Load() != 0 {
		t.Fatalf("unauthorized p2p bot triggered %d replies, want 0", replies.Load())
	}

	// Allowed wildcard group with explicit @bot.
	sendTypedEvent(t, p, "b3", "ou_peer_b", "bot", "group", "oc_open", "om_r2", "@_bot daily mr", true)
	msg := awaitGroupHistoryMessage(t, messages)
	if msg.UserName != "Bot[ou_peer_b]" {
		t.Fatalf("bot UserName = %q, want Bot[ou_peer_b]", msg.UserName)
	}

	// Allowed specific list group resolves peer_bots alias and rejects unlisted bot.
	sendTypedEvent(t, p, "b4", "ou_peer_a", "app", "group", "oc_list", "om_r3", "@_bot hello", true)
	msg = awaitGroupHistoryMessage(t, messages)
	if msg.UserName != "PeerBotA" {
		t.Fatalf("bot UserName = %q, want PeerBotA", msg.UserName)
	}
	sendTypedEvent(t, p, "b5", "ou_peer_c", "bot", "group", "oc_list", "om_r3", "@_bot denied", true)
	assertNoGroupHistoryMessage(t, messages)
	if replies.Load() != 0 {
		t.Fatalf("unlisted bot triggered %d replies, want 0", replies.Load())
	}
}

func TestFeishuBotAllow_SelfTriggerAndUnknownBotOpenIDFailClosed(t *testing.T) {
	p, messages := newBotAllowTestPlatform(t, map[string]any{
		"allow_from":       "*",
		"allow_bots":       "*",
		"group_allow_bots": map[string]any{"oc_open": "*"},
	}, nil)

	// Self-trigger must always be dropped even under wildcard allow_bots/allow_from.
	sendTypedEvent(t, p, "s1", "ou_bot", "bot", "group", "oc_open", "om_r1", "@_bot loop", true)
	sendTypedEvent(t, p, "s2", "ou_bot", "user", "group", "oc_open", "om_r1", "@_bot loop", true)
	assertNoGroupHistoryMessage(t, messages)

	// Unknown botOpenID must fail closed for bot senders.
	p.botOpenID = ""
	sendTypedEvent(t, p, "u1", "ou_peer_a", "bot", "p2p", "oc_p2p", "", "hello", false)
	sendTypedEvent(t, p, "u2", "ou_peer_a", "app", "group", "oc_open", "om_r2", "hello", false)
	assertNoGroupHistoryMessage(t, messages)
}

func TestFeishuBotAllow_RequiresExplicitMentionInGroups(t *testing.T) {
	p, messages := newBotAllowTestPlatform(t, map[string]any{
		"allow_bots":                      "*",
		"group_reply_all":                 true,
		"group_reply_all_chats":           "oc_open",
		"respond_to_at_everyone_and_here": true,
		"solo_chat_reply_all":             true,
		"group_allow_bots":                map[string]any{"oc_open": "*"},
	}, nil)

	sendTypedEvent(t, p, "m1", "ou_peer_a", "bot", "group", "oc_open", "om_r1", "chatter", false)
	sendTypedEvent(t, p, "m2", "ou_peer_a", "bot", "group", "oc_open", "om_r1", "@_all broadcast", false)
	assertNoGroupHistoryMessage(t, messages)

	sendTypedEvent(t, p, "m3", "ou_peer_a", "bot", "group", "oc_open", "om_r1", "@_bot real mention", true)
	awaitGroupHistoryMessage(t, messages)
}

func TestFeishuBotAllow_LoopGuardAndHumanReset(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	p, messages := newBotAllowTestPlatform(t, map[string]any{
		"allow_from":           "ou_owner",
		"allow_bots":           "none",
		"thread_isolation":     true,
		"group_allow_bots":     map[string]any{"oc_open": "*"},
		"bot_loop_max_turns":   3,
		"bot_loop_window_secs": 60,
	}, nil)
	p.botLoopNow = func() time.Time { return now }

	// First 3 consecutive bot turns in the same thread pass; the 4th is blocked.
	for _, id := range []string{"t1", "t2", "t3"} {
		sendTypedEvent(t, p, id, "ou_peer_a", "bot", "group", "oc_open", "om_t1", "@_bot turn", true)
		awaitGroupHistoryMessage(t, messages)
	}
	sendTypedEvent(t, p, "t4", "ou_peer_a", "bot", "group", "oc_open", "om_t1", "@_bot blocked", true)
	assertNoGroupHistoryMessage(t, messages)

	// A human turn in the same thread resets the consecutive counter.
	sendTypedEvent(t, p, "h1", "ou_owner", "user", "group", "oc_open", "om_t1", "@_bot human ok", true)
	awaitGroupHistoryMessage(t, messages)
	sendTypedEvent(t, p, "t5", "ou_peer_a", "bot", "group", "oc_open", "om_t1", "@_bot after reset", true)
	awaitGroupHistoryMessage(t, messages)

	// Chat-wide sliding window limit (maxTurns*2 = 6) blocks bursts across threads.
	sendTypedEvent(t, p, "w1", "ou_peer_a", "bot", "group", "oc_open", "om_t2", "@_bot burst1", true)
	awaitGroupHistoryMessage(t, messages)
	sendTypedEvent(t, p, "w2", "ou_peer_a", "bot", "group", "oc_open", "om_t2", "@_bot burst2", true)
	awaitGroupHistoryMessage(t, messages)
	// Already 6 bot turns inside 60s window (t1,t2,t3,t5,w1,w2); next one is blocked.
	sendTypedEvent(t, p, "w3", "ou_peer_a", "bot", "group", "oc_open", "om_t3", "@_bot burst3", true)
	assertNoGroupHistoryMessage(t, messages)

	// After the window advances past 60s, a fresh thread is admitted again.
	now = now.Add(61 * time.Second)
	sendTypedEvent(t, p, "w4", "ou_peer_a", "bot", "group", "oc_open", "om_t3", "@_bot after window", true)
	awaitGroupHistoryMessage(t, messages)
}

func TestFeishuBotAllow_RejectsInvalidConfig(t *testing.T) {
	for _, tc := range []struct {
		key string
		val any
	}{
		{"allow_bots", true},
		{"group_allow_bots", "ou_peer_a"},
		{"bot_loop_max_turns", 0},
		{"bot_loop_max_turns", "3"},
		{"bot_loop_window_secs", -5},
		{"bot_loop_window_secs", false},
	} {
		opts := map[string]any{"app_id": "cli_test", "app_secret": "secret_test", tc.key: tc.val}
		if _, err := newPlatform("feishu", lark.FeishuBaseUrl, opts); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s=%v: error = %v, want error naming %s", tc.key, tc.val, err, tc.key)
		}
	}
}

func TestFeishuBotAllow_LegacyFallbackWhenUnset(t *testing.T) {
	messages := make(chan *core.Message, 2)
	p := newGroupReplyAllTestPlatform(t, "feishu", map[string]any{
		"allow_from": "*",
	}, func(_ core.Platform, msg *core.Message) { messages <- msg })
	ev := makeGroupHistoryEvent(t, "leg1", "ou_peer_a", "text", `{"text":"@_bot hi"}`, "oc_main", "om_r1", true)
	botType := "bot"
	ev.Event.Sender = &larkim.EventSender{SenderId: ev.Event.Sender.SenderId, SenderType: &botType}
	if err := p.onMessage(context.Background(), ev); err != nil {
		t.Fatalf("onMessage: %v", err)
	}
	awaitGroupHistoryMessage(t, messages)
}
