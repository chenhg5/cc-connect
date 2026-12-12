package core

import (
	"fmt"
	"strings"
	"testing"
)

// Registration -> callback -> rendered card: the key names an administrator's
// session, while the authenticated clicker is independently supplied.
func TestRecoveryCardActionsUseActualActor(t *testing.T) {
	const key = "test:room:u_admin"
	for _, adminFrom := range []string{"u_admin", "*"} {
		for _, actor := range []string{"u_admin", "u_member", ""} {
			for _, action := range []string{"nav:/status", "nav:/current"} {
				t.Run(fmt.Sprintf("admin=%s/actor=%s/%s", adminFrom, actor, action), func(t *testing.T) {
					p := &userAwareCardJourneyPlatform{stubCardPlatform: stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
					e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
					t.Cleanup(func() { _ = e.Stop() })
					e.SetAdminFrom(adminFrom)
					roles := NewUserRoleManager()
					roles.Configure("", []RoleInput{{Name: "admin", UserIDs: []string{"u_admin"}}, {Name: "member", UserIDs: []string{"u_member"}, DisabledCommands: []string{"list", "history"}}})
					e.SetUserRoles(roles)
					e.onPlatformReady(p)
					if p.navigation == nil {
						t.Fatal("user-aware navigation was not registered")
					}
					card := p.navigation(action, key, actor)
					if card == nil {
						t.Fatal("missing read-only recovery card")
					}
					privileged := actor != "" && (actor == "u_admin" || adminFrom == "*")
					for _, value := range []string{"cmd:/diff", "cmd:/web"} {
						_, present := findCardAction(card, value)
						if present != privileged {
							t.Fatalf("%s present=%v, want %v for actual actor", value, present, privileged)
						}
					}
					for _, value := range []string{"cmd:/list", "cmd:/history"} {
						_, present := findCardAction(card, value)
						if present != (actor == "u_admin") {
							t.Fatalf("%s ignored actual actor's role", value)
						}
					}
					if actor == "" {
						for _, element := range card.Elements {
							if row, ok := element.(CardActions); ok {
								for _, button := range row.Buttons {
									if strings.HasPrefix(button.Value, "cmd:") {
										t.Fatalf("actorless card advertised %q", button.Value)
									}
								}
							}
						}
						if action == "nav:/status" && !strings.Contains(card.RenderText(), e.i18n.Tf(MsgStatusUserID, "u_admin")) {
							t.Fatal("legacy read-only identity display was lost")
						}
					} else if _, ok := findCardAction(card, "cmd:/status"); !ok {
						t.Fatal("known actor lost an allowed recovery action")
					}
				})
			}
		}
	}
}

func TestRecoveryLegacyCardCannotAdvertiseSessionOwnerCommands(t *testing.T) {
	for _, action := range []string{"nav:/status", "nav:/stop", "nav:/current"} {
		t.Run(action, func(t *testing.T) {
			p := &reasoningJourneyPlatform{stubCardPlatform: stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			e.SetAdminFrom("*") // Execution still requires an actor for privileged card actions.
			e.onPlatformReady(p)
			card := p.navigation(action, "test:room:u_admin")
			if card == nil {
				t.Fatal("missing legacy read-only view")
			}
			for _, value := range []string{"cmd:/diff", "cmd:/web", "cmd:/history"} {
				if _, ok := findCardAction(card, value); ok {
					t.Fatalf("legacy card advertised %s without a clicker", value)
				}
			}
			if _, ok := findCardAction(card, "nav:/help"); !ok {
				t.Fatal("legacy back navigation was removed")
			}
		})
	}
}

func TestRecoveryAdvertisedCommandsRemainExecutionGated(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetAdminFrom("u_admin")
	setupCalls, statusCalls := 0, 0
	e.SetWebSetupFunc(func() (int, string, bool, error) { setupCalls++; return 12345, "fixture-only", false, nil })
	e.SetWebStatusFunc(func() string { statusCalls++; return "https://example.invalid/fixture" })
	for _, actor := range []string{"u_member", ""} {
		for _, command := range []string{"/diff", "/web", "/web setup", "/web status"} {
			p.clearSent()
			e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:room:u_admin", UserID: actor, Content: command, ReplyCtx: "ctx"})
			cmd := strings.Fields(command)[0]
			want := e.i18n.Tf(MsgAdminRequired, cmd)
			if got := p.getSent(); len(got) != 1 || got[0] != want {
				t.Fatalf("actor=%q %s did not receive the execution-layer denial: %v", actor, command, got)
			}
		}
	}
	if setupCalls != 0 || statusCalls != 0 {
		t.Fatal("blocked Web command reached a side-effect callback")
	}
	// Card action dispatch independently rejects a missing actor, even with
	// wildcard admin configuration. It never substitutes the session owner.
	e.SetAdminFrom("*")
	for _, action := range []string{"nav:/diff", "act:/diff", "nav:/web", "act:/web setup"} {
		card := e.handleCardNav(action, "test:room:u_admin")
		if card == nil || !strings.Contains(card.RenderText(), e.i18n.T(MsgCardActorRequired)) {
			t.Fatalf("actorless %s did not fail closed", action)
		}
	}
}

func TestRecoveryTextActionsUseActualActor(t *testing.T) {
	const key = "test:room:u_admin"
	for _, adminFrom := range []string{"u_admin", "*"} {
		for _, actor := range []string{"u_admin", "u_member", ""} {
			for _, command := range []string{"/status", "/current"} {
				t.Run(fmt.Sprintf("admin=%s/actor=%s/%s", adminFrom, actor, command), func(t *testing.T) {
					p := &stubPlatformEngine{n: "test"}
					e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
					t.Cleanup(func() { _ = e.Stop() })
					e.SetAdminFrom(adminFrom)
					s := e.sessions.NewSession(key, "kept-work")
					s.SetAgentSessionID("kept-provider", e.agent.Name())
					s.AddHistory("user", "kept transcript")
					e.sessions.SetSessionName("kept-provider", "kept-work")
					webQueried := false
					e.SetWebStatusFunc(func() string { webQueried = true; return "fixture-only" })
					e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: actor, Content: command, ReplyCtx: "ctx"})
					messages := p.getSent()
					if len(messages) != 1 {
						t.Fatalf("expected one read-only reply, got %v", messages)
					}
					text := messages[0]
					if !strings.Contains(text, "kept-provider") || !strings.Contains(text, "kept-work") {
						t.Fatalf("lost read-only session body: %s", text)
					}
					if e.sessions.GetOrCreateActive(key) != s || len(s.History) != 1 || s.History[0].Content != "kept transcript" || webQueried {
						t.Fatal("browsing altered the session/transcript or queried Web")
					}
					for _, entry := range []string{"/list", "/history"} {
						if strings.Contains(text, entry) != (actor != "") {
							t.Fatalf("%s visibility ignored actual text actor: %s", entry, text)
						}
					}
					privileged := actor != "" && (actor == "u_admin" || adminFrom == "*")
					for _, entry := range []string{"/diff", "/web"} {
						if strings.Contains(text, entry) != privileged {
							t.Fatalf("%s visibility ignored administrator actor: %s", entry, text)
						}
					}
					if actor == "" && (strings.Contains(text, "Continue your task:") || strings.HasSuffix(text, "\n\n")) {
						t.Fatalf("empty recovery footer was still appended: %q", text)
					}
				})
			}
		}
	}
}
