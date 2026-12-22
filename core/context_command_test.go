package core

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type contextUsageTestSession struct {
	stubAgentSession
	usage *ContextUsage
}

func (s *contextUsageTestSession) GetContextUsage() *ContextUsage {
	if s.usage != nil {
		return s.usage
	}
	return &ContextUsage{UsedTokens: 40, ContextWindow: 100}
}

func TestContextCommandShowsSelectedThreadUsage(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &cujCompactionAgent{enabled: true}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:chat:user"
	live := &contextUsageTestSession{}
	e.sessions.GetOrCreateActive(key).SetAgentSessionID(live.CurrentSessionID(), e.agent.Name())
	e.interactiveStates[key] = &interactiveState{agentSession: live, platform: p}

	e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), Content: "/context"})
	out := strings.Join(p.getSent(), "\n")
	if !strings.Contains(out, "40 used") || !strings.Contains(out, "60 remaining") || !strings.Contains(out, "100 capacity") {
		t.Fatalf("/context did not show the selected thread's last usage and window: %q", out)
	}
}

func TestNativeContextCompactionUnsupportedBackendDoesNotSend(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	agent := &cujCompactionAgent{controllableAgent: controllableAgent{}}
	e := NewEngine("test", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	for _, command := range []string{"/compact", "/compress"} {
		e.ReceiveMessage(p, &Message{SessionKey: "test:chat:user", Platform: p.Name(), Content: command})
	}
	out := p.getSent()
	if len(out) != 2 || out[0] != e.i18n.T(MsgContextCompactionUnavailable) || out[1] != out[0] {
		t.Fatalf("expected unsupported responses for both aliases, got %v", out)
	}
}

func TestContextCommandReportsIncompleteAndWrongThreadUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage *ContextUsage
		wrong bool
		want  string
	}{
		{"missing window", &ContextUsage{UsedTokens: 40}, false, "The model window is unavailable"},
		{"missing usage", &ContextUsage{ContextWindow: 100}, false, "Context usage is unavailable"},
		{"different thread", &ContextUsage{UsedTokens: 40, ContextWindow: 100}, true, "usage and model window are unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("test", &cujCompactionAgent{enabled: true}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			live := &contextUsageTestSession{usage: tc.usage}
			const key = "test:chat:user"
			thread := live.CurrentSessionID()
			if tc.wrong {
				thread = "other-fixture-thread"
			}
			e.sessions.GetOrCreateActive(key).SetAgentSessionID(thread, e.agent.Name())
			e.interactiveStates[key] = &interactiveState{agentSession: live, platform: p}

			e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), Content: "/context"})
			out := strings.Join(p.getSent(), "\n")
			if !strings.Contains(out, tc.want) || strings.Contains(out, "40 used, 60 remaining") {
				t.Fatalf("unexpected report for %s: %q", tc.name, out)
			}
		})
	}
}

func TestNativeContextCompactionResumeFailurePreservesThread(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"cannot resume", errors.New("synthetic resume failure")},
		{"resumed wrong thread", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			calls := make(chan string, 4)
			a := &cujCompactionAgent{enabled: true, controllableAgent: controllableAgent{
				startSessionFn: func(_ context.Context, id string) (AgentSession, error) {
					calls <- id
					if tc.err != nil {
						return nil, tc.err
					}
					return &stubAgentSession{}, nil
				},
			}}
			e := NewEngine("test", a, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			registerCUJEngineCleanup(t, e)
			env := &cujEnv{t: t, engine: e, plat: p}
			const thread = "saved-fixture-thread"
			session := env.activeSession("test:fixture-user")
			session.SetAgentSessionID(thread, a.Name())

			env.userSends("fixture-user", "/compact")
			env.waitFor("unavailable thread response", 2*time.Second, func() bool {
				return env.sentContains(e.i18n.T(MsgFailedToStartAgentSession))
			})
			env.waitForSessionIdle(session)
			if len(calls) != 1 || <-calls != thread || session.GetAgentSessionID() != thread ||
				env.sentContains(e.i18n.T(MsgContextCompactionAccepted)) {
				t.Fatalf("resume failure changed thread or accepted compaction: %v", p.getSent())
			}
		})
	}
}
