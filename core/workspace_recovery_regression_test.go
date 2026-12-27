package core

import (
	"os"
	"strings"
	"testing"
)

func TestRecoveryRecentSurvivesMissingCurrentFromReceiveMessage(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	msg := &Message{Platform: "test", SessionKey: "test:room:user", ChatID: "room", UserID: "user", ReplyCtx: "ctx", Content: "/workspace recent"}
	key := e.effectiveWorkspaceChannelKey(msg)
	previous, current := normalizeWorkspacePath(t.TempDir()), normalizeWorkspacePath(t.TempDir())
	e.workspaceBindings.Bind("project:test", key, "room", previous)
	e.workspaceBindings.Bind("project:test", key, "room", current)
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	e.ReceiveMessage(p, msg)
	text := strings.Join(p.getSent(), "\n") + p.buttonContent
	if !strings.Contains(text, previous) {
		t.Fatalf("valid recovery path lost: %q", text)
	}
	binding := e.workspaceBindings.Lookup("project:test", key)
	if binding == nil || len(binding.PreviousWorkspaces) != 1 || binding.PreviousWorkspaces[0] != previous {
		t.Fatalf("history was discarded: %+v", binding)
	}
	next := *msg
	next.Content = "/workspace switch " + workspaceChoiceID(previous)
	e.ReceiveMessage(p, &next)
	if got := e.workspaceBindings.Lookup("project:test", key); got == nil || got.Workspace != previous {
		t.Fatalf("recovery switch did not bind valid previous path: %+v", got)
	}
}

func TestRecoveryCurrentPreservesActorThroughReceiveMessage(t *testing.T) {
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	roles := NewUserRoleManager()
	roles.Configure("", []RoleInput{{Name: "limited", UserIDs: []string{"limited"}, DisabledCommands: []string{"list", "history"}}})
	e.SetUserRoles(roles)
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:room:limited", UserID: "limited", Content: "/current", ReplyCtx: "ctx"})
	if len(p.repliedCards) != 1 {
		t.Fatalf("current cards=%d", len(p.repliedCards))
	}
	for _, element := range p.repliedCards[0].Elements {
		if actions, ok := element.(CardActions); ok {
			for _, button := range actions.Buttons {
				if button.Value == "cmd:/list" || button.Value == "cmd:/history" {
					t.Fatalf("current advertised role-disabled action %q", button.Value)
				}
			}
		}
	}
}

func TestRecoveryRecentPreservesHistoryAfterOrdinaryMessage(t *testing.T) {
	for _, kind := range []string{"missing", "file"} {
		t.Run(kind, func(t *testing.T) {
			e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
			t.Cleanup(func() { _ = e.Stop() })
			p := &stubPlatformEngine{n: "test"}
			msg := &Message{Platform: "test", SessionKey: "test:room:user", ChatID: "room", UserID: "user", ReplyCtx: "ctx"}
			previous, current := normalizeWorkspacePath(t.TempDir()), normalizeWorkspacePath(t.TempDir())
			key := e.effectiveWorkspaceChannelKey(msg)
			e.workspaceBindings.Bind("project:test", key, "room", previous)
			e.workspaceBindings.Bind("project:test", key, "room", current)
			if err := os.Remove(current); err != nil {
				t.Fatal(err)
			}
			if kind == "file" {
				if err := os.WriteFile(current, []byte("not a directory"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			msg.Content = "continue the task"
			e.ReceiveMessage(p, msg)
			binding := e.workspaceBindings.Lookup("project:test", key)
			if binding == nil || len(binding.PreviousWorkspaces) == 0 {
				t.Fatalf("ordinary failure erased recovery history: %+v", binding)
			}
			p.clearSent()
			msg.Content = "/ws recent"
			e.ReceiveMessage(p, msg)
			if got := strings.Join(p.getSent(), "\n"); !strings.Contains(got, previous) {
				t.Fatalf("recent unavailable after current %s: %q", kind, got)
			}
		})
	}
}

func TestRecoveryWorkspaceCommandsRetainDisabledGate(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{Platform: "test", SessionKey: "test:room:user", ChatID: "room", UserID: "user", ReplyCtx: "ctx", Content: "/workspace recent"}
	previous, current := t.TempDir(), t.TempDir()
	key := e.effectiveWorkspaceChannelKey(msg)
	e.workspaceBindings.Bind("project:test", key, "room", previous)
	e.workspaceBindings.Bind("project:test", key, "room", current)
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	e.SetDisabledCommands([]string{"workspace"})
	e.ReceiveMessage(p, msg)
	got := strings.Join(p.getSent(), "\n")
	if !strings.Contains(got, e.i18n.Tf(MsgCommandDisabled, "/workspace")) || strings.Contains(got, previous) {
		t.Fatalf("workspace gate bypassed: %q", got)
	}
	if e.workspaceBindings.Lookup("project:test", key) == nil {
		t.Fatal("blocked command erased binding")
	}
}

func TestRecoveryWorkspaceSwitchRetainsSharedSessionGate(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
	path := normalizeWorkspacePath(t.TempDir())
	msg := &Message{Platform: "test", SessionKey: "test:shared", ChatID: "shared", UserID: "alice", ReplyCtx: "ctx", Content: "/workspace switch " + workspaceChoiceID(path)}
	e.workspaceBindings.Bind("project:test", e.effectiveWorkspaceChannelKey(msg), "shared", path)
	_, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		t.Fatal(err)
	}
	sessions.NewSession(msg.SessionKey, "personal-list-must-stay-hidden")
	e.ReceiveMessage(p, msg)
	got := strings.Join(p.getSent(), "\n")
	if strings.Contains(got, "personal-list-must-stay-hidden") || !strings.Contains(got, e.i18n.T(MsgSessionCommandsShared)) {
		t.Fatalf("switch bypassed shared-session list gate: %q", got)
	}
}

func TestRecoveryCurrentNavigationRetainsClickerRole(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	roles := NewUserRoleManager()
	roles.Configure("", []RoleInput{{Name: "limited", UserIDs: []string{"limited"}, DisabledCommands: []string{"list", "history"}}})
	e.SetUserRoles(roles)
	card := e.handleCardNavForUser("nav:/current", "test:room:limited", "limited")
	if card == nil {
		t.Fatal("missing current card")
	}
	for _, element := range card.Elements {
		if actions, ok := element.(CardActions); ok {
			for _, button := range actions.Buttons {
				if button.Value == "cmd:/list" || button.Value == "cmd:/history" {
					t.Fatalf("navigation lost actor for %q", button.Value)
				}
			}
		}
	}
}
