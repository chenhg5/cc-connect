package feishu

import (
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func TestFeishuGroupAllowFrom_OverridesGlobalAllowFrom(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  any
	}{
		{"csv_string", map[string]any{"oc_allowed": " ou_alice "}},
		{"string_array", map[string]any{"oc_allowed": []string{"ou_alice", ""}}},
		{"toml_array", map[string]any{"oc_allowed": []any{"ou_alice"}}},
		{"go_string_map", map[string]string{"oc_allowed": "ou_alice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := make(chan *core.Message, 4)
			p := newGroupReplyAllTestPlatform(t, "feishu", map[string]any{
				"allow_from":            "*",
				"group_reply_all_chats": "oc_allowed,oc_main",
				"group_allow_from":      tc.raw,
			}, func(_ core.Platform, msg *core.Message) { messages <- msg })

			// Restricted group: owner passes, other user is dropped.
			sendGroupHistoryText(t, p, "m1", "ou_alice", "owner msg", "oc_allowed", "", false)
			if msg := awaitGroupHistoryMessage(t, messages); msg.Content != "owner msg" {
				t.Fatalf("owner msg = %q", msg.Content)
			}
			sendGroupHistoryText(t, p, "m2", "ou_other", "unauthorized msg", "oc_allowed", "", false)
			assertNoGroupHistoryMessage(t, messages)

			// Unlisted group: falls back to global allow_from = "*".
			sendGroupHistoryText(t, p, "m3", "ou_other", "open group msg", "oc_main", "", false)
			if msg := awaitGroupHistoryMessage(t, messages); msg.Content != "open group msg" {
				t.Fatalf("open group msg = %q", msg.Content)
			}
		})
	}
}

func TestFeishuGroupAllowFrom_CanWidenGlobalAllowFrom(t *testing.T) {
	messages := make(chan *core.Message, 2)
	p := newGroupReplyAllTestPlatform(t, "feishu", map[string]any{
		"allow_from":            "ou_alice",
		"group_reply_all_chats": "oc_allowed,oc_main",
		"group_allow_from":      map[string]any{"oc_allowed": "*"},
	}, func(_ core.Platform, msg *core.Message) { messages <- msg })

	sendGroupHistoryText(t, p, "m1", "ou_other", "widened group", "oc_allowed", "", false)
	if msg := awaitGroupHistoryMessage(t, messages); msg.Content != "widened group" {
		t.Fatalf("widened group msg = %q", msg.Content)
	}
	sendGroupHistoryText(t, p, "m2", "ou_other", "still restricted", "oc_main", "", false)
	assertNoGroupHistoryMessage(t, messages)
}

func TestFeishuGroupAllowFrom_EnforcedOnCardActions(t *testing.T) {
	messages := make(chan *core.Message, 2)
	p := newGroupReplyAllTestPlatform(t, "feishu", map[string]any{
		"allow_from":       "*",
		"group_allow_from": map[string]any{"oc_allowed": "ou_alice"},
	}, func(_ core.Platform, msg *core.Message) { messages <- msg })

	makeCardEvent := func(chatID, userID string) *callback.CardActionTriggerEvent {
		return &callback.CardActionTriggerEvent{
			Event: &callback.CardActionTriggerRequest{
				Operator: &callback.Operator{OpenID: userID},
				Context:  &callback.Context{OpenChatID: chatID, OpenMessageID: "om_1"},
				Action:   &callback.CallBackAction{Value: map[string]any{"action": "cmd:/status"}},
			},
		}
	}

	if _, err := p.onCardAction(makeCardEvent("oc_allowed", "ou_other")); err != nil {
		t.Fatalf("onCardAction unauthorized: %v", err)
	}
	assertNoGroupHistoryMessage(t, messages)

	if _, err := p.onCardAction(makeCardEvent("oc_allowed", "ou_alice")); err != nil {
		t.Fatalf("onCardAction authorized: %v", err)
	}
	if msg := awaitGroupHistoryMessage(t, messages); msg.Content != "/status" {
		t.Fatalf("authorized card action content = %q, want /status", msg.Content)
	}
}

func TestFeishuGroupAllowFrom_RejectsInvalidConfig(t *testing.T) {
	for _, raw := range []any{
		"ou_alice",
		123,
		[]string{"ou_alice"},
		map[string]any{"oc_allowed": 123},
		map[string]any{"oc_allowed": []any{"ou_alice", 456}},
	} {
		_, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
			"app_id":           "cli_test",
			"app_secret":       "secret_test",
			"group_allow_from": raw,
		})
		if err == nil || !strings.Contains(err.Error(), "group_allow_from") {
			t.Errorf("raw %T: error = %v, want group_allow_from configuration error", raw, err)
		}
	}
}
