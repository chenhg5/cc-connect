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

func TestFeishuGroupAllowFrom_StrictSessionActorAllowed(t *testing.T) {
	p := &Platform{
		platformName:  "feishu",
		strictInbound: true,
		allowFrom:     "ou_admin",
		groupAllowFrom: map[string]string{
			"oc_open":  "*",
			"oc_guest": "ou_guest",
		},
	}

	for _, tc := range []struct {
		name, key, actor string
		want             bool
	}{
		{"widened_wildcard_thread", "feishu:oc_open:root:m1", "ou_guest", true},
		{"widened_specific_shared", "feishu:oc_guest", "ou_guest", true},
		{"widened_specific_rejects_other", "feishu:oc_guest", "ou_stranger", false},
		{"unlisted_group_falls_back_to_global", "feishu:oc_other:root:m1", "ou_guest", false},
		{"unlisted_group_allows_global_admin", "feishu:oc_other:root:m1", "ou_admin", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.SessionActorAllowed(tc.key, tc.actor); got != tc.want {
				t.Fatalf("SessionActorAllowed(%q, %q) = %v, want %v", tc.key, tc.actor, got, tc.want)
			}
		})
	}
}

func TestFeishuGroupAllowFrom_StrictAdmissionAdmitsGroupOverride(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitOff)
	h.p.allowFrom = "ou_admin"
	h.p.groupAllowFrom = map[string]string{awChatID: "ou_guest"}

	h.send("ou_guest", "root", "text", `{"text":"@_user_1 hello from group override"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("strict group override send = %q, want root", id)
	}
	<-agent.files
	<-agent.images
	if text := <-agent.texts; !strings.Contains(text, "hello from group override") {
		t.Fatalf("agent text = %q, want group override message", text)
	}
}

func TestFeishuGroupAllowFrom_StrictStagedAttachmentNextFollowUp(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitNext)
	h.p.allowFrom = "ou_admin"
	h.p.groupAllowFrom = map[string]string{awChatID: "ou_guest"}

	h.send("ou_guest", "root", "text", `{"text":"@_user_1 start"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("first send = %q, want root", id)
	}
	<-agent.files
	<-agent.images
	<-agent.texts

	h.send("ou_guest", "file", "file", awFileContent, false, true)
	if !h.p.hasStagedAttachments(awThreadKey, "ou_guest") {
		t.Fatal("expected staged attachment for group-override actor")
	}

	h.send("ou_guest", "followup", "text", `{"text":"please summarize"}`, false, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "followup" {
		t.Fatalf("follow-up send = %q, want followup", id)
	}
	if n := <-agent.files; n != 1 {
		t.Fatalf("claimed staged files = %d, want 1", n)
	}
	<-agent.images
	<-agent.texts
}
