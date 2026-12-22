package core

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type contextRoutingAgent struct {
	controllableAgent
	appServer bool
}

func (a *contextRoutingAgent) SupportsNativeContextCompaction() bool { return a.appServer }

func TestContextCommandRoutingAndDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		codex     bool
		appServer bool
	}{
		{name: "other agent"},
		{name: "default exec", codex: true},
		{name: "app server", codex: true, appServer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			live := &contextRoutingSession{cujAgentSession: newCUJAgentSession()}
			live.id = "fixture-thread"
			base := controllableAgent{nextSession: live}
			var agent Agent = &base
			if tc.codex {
				agent = &contextRoutingAgent{controllableAgent: base, appServer: tc.appServer}
			}
			e := NewEngine("test", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			registerCUJEngineCleanup(t, e)
			env := &cujEnv{t: t, engine: e, plat: p}
			const user = "fixture-user"

			if got := slices.ContainsFunc(e.GetAllCommands(), func(c BotCommandInfo) bool {
				return c.Command == "context"
			}); got != tc.appServer {
				t.Errorf("bot menu registers /context = %v, want %v", got, tc.appServer)
			}
			if got := slices.ContainsFunc(e.GetBridgePublishedCommands(), func(c bridgePublishedCommand) bool {
				return c.Name == "context"
			}); got != tc.appServer {
				t.Errorf("bridge publishes /context = %v, want %v", got, tc.appServer)
			}
			card := e.handleCardNavForUser("nav:/help tools", "test:"+user, user)
			if got := strings.Contains(card.RenderText(), "/context"); got != tc.appServer {
				t.Errorf("help card lists /context = %v, want %v", got, tc.appServer)
			}
			if IsBuiltinCommand("/context") || !IsBuiltinCommand("/con") {
				t.Error("global command classification changed for /context or /con")
			}
			env.userSends(user, "/help")
			if got := env.sentContains("/context"); got != tc.appServer {
				t.Errorf("help lists /context = %v, want %v", got, tc.appServer)
			}

			key := env.userSends(user, "initial question")
			env.waitFor("initial reply", 2*time.Second, func() bool { return env.sentContains("ok") })
			env.waitForSessionIdle(env.activeSession(key))
			env.userSends(user, "/context")
			reported := env.sentContains("40 used, 60 remaining, 100 capacity")
			if tc.appServer {
				if !reported || len(live.getSentPrompts()) != 1 {
					t.Errorf("selected thread's usage not reported or /context forwarded")
				}
				t.Logf("selected thread report present = %v", reported)
				return
			}

			unknown := env.sentContains(e.i18n.Tf(MsgUnknownCommand, "/context"))
			if reported || !unknown {
				t.Fatalf("core intercepted /context: usage report = %v, unknown command notice = %v", reported, unknown)
			}
			env.waitFor("forwarded /context", 2*time.Second, func() bool {
				return len(live.getSentPrompts()) == 2
			})
			if got := live.getSentPrompts()[1]; !strings.HasSuffix(got, "/context") {
				t.Fatalf("wrong forwarded prompt: %q", got)
			}
			t.Log("unknown command notice and /context prompt both received")
		})
	}
}

type contextRoutingSession struct{ *cujAgentSession }

func (s *contextRoutingSession) GetContextUsage() *ContextUsage {
	return &ContextUsage{UsedTokens: 40, ContextWindow: 100}
}

func TestContextCommandHonorsDisablePolicy(t *testing.T) {
	for _, disabled := range []string{"context", "*"} {
		t.Run(disabled, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			agent := &contextRoutingAgent{appServer: true}
			e := NewEngine("test", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			registerCUJEngineCleanup(t, e)
			e.SetDisabledCommands([]string{disabled})
			env := &cujEnv{t: t, engine: e, plat: p}

			env.userSends("fixture-user", "/context")
			if !env.sentContains(e.i18n.Tf(MsgCommandDisabled, "/context")) {
				t.Fatalf("context command was not blocked: %v", p.getSent())
			}
			if slices.ContainsFunc(e.GetAllCommands(), func(c BotCommandInfo) bool {
				return c.Command == "context"
			}) || slices.ContainsFunc(e.GetBridgePublishedCommands(), func(c bridgePublishedCommand) bool {
				return c.Name == "context"
			}) {
				t.Fatal("disabled context command is still advertised")
			}
		})
	}
}
