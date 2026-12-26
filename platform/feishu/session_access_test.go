package feishu

import (
	"context"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestSessionAccessPolicy_AuthenticatedConversation(t *testing.T) {
	for _, platform := range []string{"feishu", "lark"} {
		p := &Platform{platformName: platform}
		for _, tc := range []struct {
			key, actor string
			shared, ok bool
		}{
			{platform + ":chat:ou_alice", "ou_alice", false, true},
			{platform + ":chat:ou_alice", "ou_bob", false, false},
			{platform + ":chat:tenant-user", "tenant-user", false, true},
			{platform + ":chat", "ou_alice", true, true},
			{platform + ":chat:root:message", "ou_alice", true, true},
			{platform + ":chat:thread:thread-id", "ou_alice", true, true},
			{platform + ":chat:root:", "ou_alice", true, false},
			{platform + ":chat:", "ou_alice", true, false},
			{platform + ":chat:ou_alice", "", false, false},
			{"other:chat:ou_alice", "ou_alice", false, false},
		} {
			if got := p.SessionIsShared(tc.key); got != tc.shared {
				t.Errorf("shared(%q) = %v", tc.key, got)
			}
			if got := p.SessionActorAllowed(tc.key, tc.actor); got != tc.ok {
				t.Errorf("actor(%q,%q) = %v", tc.key, tc.actor, got)
			}
		}
	}
}

func TestCardAction_PrivateCardCannotBeBorrowedOrForwarded(t *testing.T) {
	for _, tc := range []struct{ key, actor string }{
		{"feishu:oc_chat:ou_alice", "ou_bob"},
		{"feishu:oc_private:ou_alice", "ou_alice"},
		{"other:oc_chat:ou_alice", "ou_alice"},
	} {
		for _, action := range []string{"nav:/list", "nav:/history", "act:/delete-mode submit", "perm:allow"} {
			p := &Platform{platformName: "feishu", allowFrom: "*"}
			called := false
			p.SetUserAwareCardNavigationHandler(func(_, _, _ string) *core.Card {
				called = true
				return core.NewCard().Markdown("private content").Build()
			})
			event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
				Operator: &callback.Operator{OpenID: tc.actor},
				Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
				Action:   &callback.CallBackAction{Value: map[string]any{"action": action, "session_key": tc.key}},
			}}
			resp, err := p.onCardAction(event)
			if err != nil || resp == nil || resp.Toast == nil || resp.Card != nil || called || len(p.cardActionMsgIDs) != 0 {
				t.Fatalf("foreign card key=%q actor=%q action=%q: response=%#v err=%v dispatched=%v", tc.key, tc.actor, action, resp, err, called)
			}
		}
	}
}

func TestCardAction_PrivateRolesStillUseOwnControls(t *testing.T) {
	p := &Platform{platformName: "feishu"}
	agent := &cardClickerAgent{providers: []core.ProviderConfig{{Name: "a"}, {Name: "b"}}, active: "a", workDir: t.TempDir()}
	e := core.NewEngine("team", agent, nil, "", core.LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	roles := core.NewUserRoleManager()
	roles.Configure("", []core.RoleInput{
		{Name: "admin", UserIDs: []string{"ou_admin"}},
		{Name: "member", UserIDs: []string{"ou_member"}, DisabledCommands: []string{"provider"}},
	})
	e.SetUserRoles(roles)
	e.OnPlatformReady(p)
	for _, user := range []string{"ou_admin", "ou_member"} {
		help := clickPermissionCard(t, p, user, "nav:/help agent", "feishu:oc_shared:"+user)
		if got := permissionCardContains(t, help, "nav:/provider"); got != (user == "ou_admin") {
			t.Fatalf("own controls for %s do not follow its role", user)
		}
	}
}

func TestDesktopOwner_RequiresVerifiedPrivateChatAndSingleOwner(t *testing.T) {
	const actor = "ou_owner"
	p := &Platform{platformName: "feishu", allowFrom: actor, desktopOwner: actor}
	for _, tc := range []struct {
		chat, actor, allow, owner string
		private, want             bool
	}{
		{"oc_dm", actor, actor, actor, true, true},
		{actor, actor, actor, actor, true, true},
		{"oc_group", actor, actor, actor, false, false},
		{"oc_dm", "ou_other", actor, actor, true, false},
		{"oc_dm", actor, "*", actor, true, false},
		{"oc_dm", actor, actor, "", true, false},
		{"oc_dm", actor, "ou_owner,ou_guest", actor, true, false},
	} {
		p.allowFrom, p.desktopOwner = tc.allow, tc.owner
		key := "feishu:" + tc.chat + ":" + tc.actor
		rc := replyContext{desktopPrivate: tc.private, sessionKey: key, chatID: tc.chat}
		msg := &core.Message{UserID: tc.actor, SessionKey: key, ReplyCtx: rc}
		if got := p.DesktopOwner(msg); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
		msg.ReplyCtx = nil
		if p.DesktopOwner(msg) {
			t.Fatal("synthetic message authorized")
		}
	}
}

func TestDesktopPrivateProvenanceSurvivesInboundDispatch(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitOff, time.Minute)
	h.p.allowFrom = "ou_a"
	h.p.desktopOwner = "ou_a"
	h.p.threadIsolation = false
	for _, kind := range []string{"p2p", "group"} {
		ev := &larkim.P2MessageReceiveV1{Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{SenderId: &larkim.UserId{OpenId: stringPtr("ou_a")}, SenderType: stringPtr("user")},
			Message: &larkim.EventMessage{
				ChatId: stringPtr(awChatID), ChatType: stringPtr(kind), MessageId: stringPtr("id_" + kind),
				MessageType: stringPtr("text"), Content: stringPtr(`{"text":"/pc"}`),
			},
		}}
		h.p.groupReplyAll = true
		if err := h.p.onMessage(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		got := h.expect()
		if h.p.DesktopOwner(got) != (kind == "p2p") {
			t.Fatalf("wrong access for %s", kind)
		}
	}
}
