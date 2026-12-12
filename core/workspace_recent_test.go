package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceRecent_OnlyCurrentConversationAndStableCallbacks(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	msg := &Message{SessionKey: "test:room:user", ChatID: "room", UserID: "user", Platform: "test"}
	key := e.effectiveWorkspaceChannelKey(msg)
	longPath := filepath.Join(t.TempDir(), strings.Repeat("项目'", 30))
	e.workspaceBindings.Bind("project:test", key, "room", longPath)
	current := t.TempDir()
	e.workspaceBindings.Bind("project:test", key, "room", current)
	e.workspaceBindings.Bind("project:test", "test:other", "other", "/private")
	e.replyRecentWorkspaces(p, msg)
	if strings.Contains(p.buttonContent, "/private") || !strings.Contains(p.buttonContent, longPath) || !strings.Contains(p.buttonContent, "▶ "+current) {
		t.Fatalf("workspace list: %s", p.buttonContent)
	}
	if len(p.buttonRows) != 2 || p.buttonRows[1][0].Data != "cmd:/workspace switch "+workspaceChoiceID(longPath) {
		t.Fatalf("callbacks: %+v", p.buttonRows)
	}
	for _, row := range p.buttonRows {
		if len(row[0].Data) > 64 {
			t.Fatal("callback exceeds common platform byte limit")
		}
	}
	if workspaceChoiceID(longPath) == workspaceChoiceID(current) {
		t.Fatal("distinct workspace references collided")
	}
}

// CUJ: browse projects used in this conversation, choose an older one while
// another workspace becomes current, and see the original project's sessions.
func TestCUJ_B14_WorkspacePickerRestoresProjectSessions(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{SessionKey: "test:room:user", ChatID: "room", UserID: "user", Platform: "test"}
	key := e.effectiveWorkspaceChannelKey(msg)
	alpha, beta := t.TempDir(), t.TempDir()
	for path, name := range map[string]string{alpha: "alpha-task", beta: "beta-task"} {
		e.workspaceBindings.Bind("project:test", key, "room", path)
		_, sessions, _, err := e.commandContext(p, msg)
		if err != nil {
			t.Fatal(err)
		}
		sessions.NewSession(msg.SessionKey, name)
	}
	e.workspaceBindings.Bind("project:test", key, "room", beta)
	send := func(command string) string {
		t.Helper()
		p.clearSent()
		copy := *msg
		copy.Content = command
		e.ReceiveMessage(p, &copy)
		return strings.Join(p.getSent(), "\n")
	}
	if got := send("/workspace recent"); !strings.Contains(got, alpha) || !strings.Contains(got, beta) {
		t.Fatalf("recent workspaces: %s", got)
	}
	// A third workspace arrives after the list; IDs keep their original target.
	e.workspaceBindings.Bind("project:test", key, "room", t.TempDir())
	if got := send("/workspace switch " + workspaceChoiceID(alpha)); !strings.Contains(got, "alpha-task") || strings.Contains(got, "beta-task") {
		t.Fatalf("restored project's sessions: %s", got)
	}
	if got := send("/list"); !strings.Contains(got, "alpha-task") || strings.Contains(got, "beta-task") {
		t.Fatalf("list after restoring project: %s", got)
	}
}

func TestWorkspaceRecent_RejectsUnknownAndMissingTargets(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{SessionKey: "test:room:user", ChatID: "room", UserID: "user", Platform: "test"}
	key := e.effectiveWorkspaceChannelKey(msg)
	missing, current := t.TempDir(), t.TempDir()
	e.workspaceBindings.Bind("project:test", key, "room", missing)
	e.workspaceBindings.Bind("project:test", key, "room", current)
	e.workspaceBindings.Bind("project:test", "test:other", "other", "/private")
	e.handleWorkspaceCommand(p, msg, []string{"switch", workspaceChoiceID("/private")})
	if got := strings.Join(p.getSent(), "\n"); !strings.Contains(got, e.i18n.T(MsgWsRecentExpired)) {
		t.Fatalf("cross-conversation target: %s", got)
	}
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	p.clearSent()
	e.handleWorkspaceCommand(p, msg, []string{"switch", workspaceChoiceID(missing)})
	if got := strings.Join(p.getSent(), "\n"); !strings.Contains(got, e.i18n.Tf(MsgWsRouteNotFound, missing)) {
		t.Fatalf("missing target: %s", got)
	}
	if b := e.workspaceBindings.Lookup("project:test", key); b.Workspace != current {
		t.Fatalf("rejected selection changed binding: %s", b.Workspace)
	}
}

func TestRecoveryNavigation_PreservesPrivilegesAndDisabledCommands(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetAdminFrom("admin")
	webQueried := false
	e.SetWebStatusFunc(func() string { webQueried = true; return "http://localhost:9820" })
	for _, user := range []string{"admin", "member", ""} {
		card := e.renderStatusCard("test:room:"+user, user)
		commands := make(map[string]bool)
		for _, element := range card.Elements {
			if actions, ok := element.(CardActions); ok {
				if len(actions.Buttons) > 3 {
					t.Fatalf("too many controls in one row: %d", len(actions.Buttons))
				}
				for _, button := range actions.Buttons {
					commands[button.Value] = true
				}
			}
		}
		if commands["cmd:/diff"] != (user == "admin") || commands["cmd:/web"] != (user == "admin") {
			t.Fatalf("privileged navigation for %q: %v", user, commands)
		}
		if !commands["cmd:/list"] || !commands["cmd:/history"] {
			t.Fatalf("missing recovery navigation: %v", commands)
		}
	}
	if webQueried {
		t.Fatal("status navigation should not access or enable Web")
	}
	e.SetDisabledCommands([]string{"web", "history"})
	for _, button := range e.recoveryButtons("admin") {
		if button.Value == "cmd:/web" || button.Value == "cmd:/history" {
			t.Fatalf("advertised disabled command: %s", button.Value)
		}
	}
}

func TestWorkspaceRecent_SwitchDoesNotBypassDisabledList(t *testing.T) {
	e := newTestEngineWithMultiWorkspaceAgent(t, t.TempDir())
	t.Cleanup(func() { _ = e.Stop() })
	p := &stubPlatformEngine{n: "test"}
	msg := &Message{SessionKey: "test:room:user", ChatID: "room", UserID: "user", Platform: "test"}
	path := t.TempDir()
	e.workspaceBindings.Bind("project:test", e.effectiveWorkspaceChannelKey(msg), "room", path)
	_, sessions, _, err := e.commandContext(p, msg)
	if err != nil {
		t.Fatal(err)
	}
	sessions.NewSession(msg.SessionKey, "should-not-be-listed")
	e.SetDisabledCommands([]string{"list"})
	msg.Content = "/workspace switch " + workspaceChoiceID(path)
	e.ReceiveMessage(p, msg)
	if got := p.getSent(); len(got) != 1 || strings.Contains(strings.Join(got, "\n"), "should-not-be-listed") {
		t.Fatalf("workspace selection bypassed the disabled list command: %v", got)
	}
}
