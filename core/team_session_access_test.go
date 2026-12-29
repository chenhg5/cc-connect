package core

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type teamSessionAgent struct {
	stubDeleteAgent
	historyReads []string
	starts       atomic.Int32
}

func (a *teamSessionAgent) StartSession(context.Context, string) (AgentSession, error) {
	a.starts.Add(1)
	return &stubAgentSession{}, nil
}

func (a *teamSessionAgent) GetSessionHistory(_ context.Context, id string, _ int) ([]HistoryEntry, error) {
	a.historyReads = append(a.historyReads, id)
	return []HistoryEntry{{Role: "user", Content: id + "-private-history", Timestamp: time.Now()}}, nil
}

func newTeamSessionEnv(t *testing.T, platform string) (*Engine, *stubPlatformEngine, *teamSessionAgent, *Message) {
	t.Helper()
	p := &stubPlatformEngine{n: platform}
	a := &teamSessionAgent{stubDeleteAgent: stubDeleteAgent{stubListAgent: stubListAgent{sessions: []AgentSessionInfo{
		{ID: "alice-session", Summary: "Alice private summary", MessageCount: 1},
		{ID: "bob-session", Summary: "Bob private summary", MessageCount: 1},
		{ID: "external-cli", Summary: "Untracked CLI summary", MessageCount: 1},
	}}}}
	e := NewEngine("team", a, []Platform{p}, "", LangEnglish)
	key := func(user string) string { return platform + ":team-chat:" + user }
	e.sessions.GetOrCreateActive(key("alice")).SetAgentSessionID("alice-session", a.Name())
	e.sessions.GetOrCreateActive(key("bob")).SetAgentSessionID("bob-session", a.Name())
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return e, p, a, &Message{Platform: platform, UserID: "alice", SessionKey: key("alice"), ReplyCtx: "ctx"}
}

func TestTeamSessionCommands_PrivateAccess(t *testing.T) {
	for _, platform := range []string{"feishu", "wecom"} {
		for _, command := range []string{"/list", "/search private", "/switch bob-session", "/delete bob-session"} {
			t.Run(platform+command, func(t *testing.T) {
				e, p, agent, msg := newTeamSessionEnv(t, platform)
				msg.Content = command
				e.ReceiveMessage(p, msg)
				visible := strings.Join(p.getSent(), "\n")
				if strings.Contains(visible, "Bob private summary") || strings.Contains(visible, "Untracked CLI summary") {
					t.Errorf("private or untracked summary crossed the conversation boundary: %q", visible)
				}
				if e.sessions.GetOrCreateActive(msg.SessionKey).GetAgentSessionID() != "alice-session" {
					t.Error("foreign switch changed the caller's active session")
				}
				if len(agent.deleted) != 0 {
					t.Errorf("foreign delete reached the agent: %v", agent.deleted)
				}
			})
		}
	}
}

func TestTeamSessionCommands_RejectsAmbiguousActiveBinding(t *testing.T) {
	for _, command := range []string{"/history 10", "/current", "/status", "/name stolen", "ordinary prompt"} {
		t.Run(command, func(t *testing.T) {
			e, p, agent, msg := newTeamSessionEnv(t, "feishu")
			// An old persisted switch referenced another conversation's ID.
			e.sessions.GetOrCreateActive(msg.SessionKey).SetAgentSessionID("bob-session", agent.Name())
			msg.Content = command
			e.ReceiveMessage(p, msg)
			visible := strings.Join(p.getSent(), "\n")
			if len(agent.historyReads) != 0 || agent.starts.Load() != 0 || !strings.Contains(visible, e.i18n.T(MsgSessionOwnershipUnknown)) {
				t.Fatalf("ambiguous old binding was not refused before provider access: %q", visible)
			}
		})
	}
}

func TestTeamSessionCommands_DeleteRechecksOwnershipBeforeProviderCall(t *testing.T) {
	e, _, agent, msg := newTeamSessionEnv(t, "feishu")
	// A previously selected ID has become ambiguous before the destructive call.
	e.sessions.NewSideSession(msg.SessionKey, "old selection").SetAgentSessionID("selected-id", agent.Name())
	e.sessions.NewSideSession("feishu:team-chat:bob", "other owner").SetAgentSessionID("selected-id", agent.Name())
	got := e.deleteSingleSessionReply(msg, agent, &AgentSessionInfo{ID: "selected-id", Summary: "must not disclose"}, e.sessions)
	if got != e.i18n.T(MsgSessionOwnershipUnknown) || len(agent.deleted) != 0 {
		t.Fatal("a stale selected ID reached the provider delete boundary")
	}
}
