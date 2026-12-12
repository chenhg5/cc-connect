package core

import (
	"strings"
	"testing"
)

type strictTeamPlatform struct {
	stubPlatformEngine
	shared bool
	nav    UserAwareCardNavigationHandler
}

func (p *strictTeamPlatform) SessionIsShared(string) bool { return p.shared }
func (p *strictTeamPlatform) SessionActorAllowed(key, actor string) bool {
	if actor == "" || !strings.HasPrefix(key, p.Name()+":") {
		return false
	}
	return p.shared || strings.HasSuffix(key, ":"+actor)
}
func (p *strictTeamPlatform) SetUserAwareCardNavigationHandler(h UserAwareCardNavigationHandler) {
	p.nav = h
}

func TestSessionActorPolicy_CardUsesAuthenticatedClicker(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("team", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetAdminFrom("bob") // Admin identity alone never grants another person's card.
	e.initPlatformCapabilities(p)
	for _, actor := range []string{"bob", ""} {
		for _, action := range []string{"nav:/list", "nav:/history", "act:/delete-mode submit"} {
			card := p.nav(action, "test:room:alice", actor)
			if card == nil || !strings.Contains(card.RenderText(), e.i18n.T(MsgCardRequesterOnly)) {
				t.Fatalf("foreign/missing clicker %q rendered %q: %#v", actor, action, card)
			}
		}
	}
	card := p.nav("nav:/help", "other:room:alice", "alice")
	if card == nil || !strings.Contains(card.RenderText(), e.i18n.T(MsgCardRequesterOnly)) {
		t.Fatal("actual adapter must reject keys from a different transport")
	}
}

func TestSessionActorPolicy_SharedSessionManagementIsUnavailable(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
	e := NewEngine("team", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	for _, command := range []string{"list", "switch", "history", "delete", "search", "name", "current"} {
		p.clearSent()
		e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:shared", UserID: "alice", Content: "/" + command + " 1", ReplyCtx: "ctx"})
		if !strings.Contains(strings.Join(p.getSent(), "\n"), e.i18n.T(MsgSessionCommandsShared)) {
			t.Fatalf("shared /%s was not refused", command)
		}
		card := e.handleCardNavForUser("nav:/"+command, "test:shared", "alice")
		if card == nil || !strings.Contains(card.RenderText(), e.i18n.T(MsgSessionCommandsShared)) {
			t.Fatalf("shared card %s was not refused", command)
		}
	}
}

func TestSessionActorPolicy_PermissionRequiresPromptOwner(t *testing.T) {
	for _, answer := range []string{"allow", "deny", "allow all"} {
		t.Run(answer, func(t *testing.T) {
			p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
			e := NewEngine("team", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			as := &recordingAgentSession{}
			pending := &pendingPermission{RequestID: "request", ActorID: "alice", Resolved: make(chan struct{})}
			state := &interactiveState{agentSession: as, pending: pending}
			e.interactiveStates["test:shared"] = state
			if !e.handlePendingPermission(p, &Message{SessionKey: "test:shared", UserID: "bob", ReplyCtx: "ctx"}, answer, "test:shared") {
				t.Fatal("foreign permission response fell through as an agent prompt")
			}
			if as.calls != 0 || state.pending != pending || state.approveAll {
				t.Fatal("foreign user changed the permission state")
			}
			e.handlePendingPermission(p, &Message{SessionKey: "test:shared", UserID: "alice", ReplyCtx: "ctx"}, "allow", "test:shared")
			if as.calls != 1 || state.pending != nil {
				t.Fatal("requester's own response was not accepted")
			}
		})
	}
}

func TestSessionActorPolicy_MissingOwnerDeniedForStrictAdapters(t *testing.T) {
	p := &strictTeamPlatform{}
	for _, actor := range []string{"", "alice"} {
		if promptActorAllowed(p, "", actor) {
			t.Fatal("ownerless strict-adapter prompt must not be approved")
		}
	}
}

func TestSessionActorPolicy_ConsentDoesNotFollowAnotherActor(t *testing.T) {
	state := &interactiveState{currentActorID: "alice", approveAll: true}
	state.setTurnActorLocked("alice")
	if !state.approveAll {
		t.Fatal("same requester's session consent should remain effective")
	}
	state.setTurnActorLocked("bob")
	if state.approveAll || state.currentActorID != "bob" {
		t.Fatal("session consent leaked to another actor")
	}
}

func TestSessionActorPolicy_AsyncQuestionRequiresCapturedOwner(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
	e := NewEngine("team", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	state := &interactiveState{currentActorID: "alice"}
	e.interactiveStates["test:shared"] = state
	e.showAsyncUserInput(state, p, "ctx", Event{RequestID: "question", Questions: []UserQuestion{{Question: "Choose"}}})
	if state.pendingUserInput == nil || state.pendingUserInput.actorID != "alice" {
		t.Fatal("async question did not capture the task requester")
	}
	_, handled := e.handleAsyncUserInput(p, &Message{SessionKey: "test:shared", UserID: "bob", ReplyCtx: "ctx"}, "other person's answer", "test:shared", e.sessions)
	if !handled || state.pendingUserInput.answers[0] != "" {
		t.Fatal("another user answered an async question")
	}
}

func TestSessionActorPolicy_PrivateMessageUsesAuthenticatedActor(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("team", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:room:alice", UserID: "bob", Content: "/list", ReplyCtx: "ctx"})
	if got := strings.Join(p.getSent(), "\n"); !strings.Contains(got, e.i18n.T(MsgCardRequesterOnly)) {
		t.Fatalf("foreign message bypassed the adapter's actor policy: %q", got)
	}
}
