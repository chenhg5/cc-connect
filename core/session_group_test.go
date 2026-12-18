package core

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newGroupTestEngine builds an engine whose user owns three agent sessions,
// newest first: agent-a (ungrouped), agent-b and agent-c (both in "backend").
func newGroupTestEngine(t *testing.T, agent Agent) (*Engine, *stubPlatformEngine, string) {
	t.Helper()
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	userKey := "telegram:chat:user"

	a := e.sessions.GetOrCreateActive(userKey)
	a.SetAgentSessionID("agent-a", "stub")
	b := e.sessions.NewSession(userKey, "b")
	b.SetAgentSessionID("agent-b", "stub")
	e.sessions.SetActiveSessionProject(userKey, "backend")
	c := e.sessions.NewSession(userKey, "c")
	c.SetAgentSessionID("agent-c", "stub")
	e.sessions.SetActiveSessionProject(userKey, "backend")
	if _, err := e.sessions.SwitchSession(userKey, a.ID); err != nil {
		t.Fatal(err)
	}
	return e, p, userKey
}

func groupTestSessions() []AgentSessionInfo {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	return []AgentSessionInfo{
		{ID: "agent-a", Summary: "Loose chat", MessageCount: 1, ModifiedAt: now},
		{ID: "agent-b", Summary: "Fix login", MessageCount: 2, ModifiedAt: now.Add(-time.Minute)},
		{ID: "agent-c", Summary: "Add cache", MessageCount: 3, ModifiedAt: now.Add(-2 * time.Minute)},
	}
}

func TestCmdGroup_SetShowAndClear(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubListAgent{}, []Platform{p}, "", LangEnglish)
	msg := &Message{SessionKey: "telegram:chat:user", ReplyCtx: "ctx"}

	e.cmdGroup(p, msg, nil)
	e.cmdGroup(p, msg, []string{"  my", "  *app*  "})
	e.cmdGroup(p, msg, nil)
	e.cmdGroup(p, msg, []string{"--clear"})
	e.cmdGroup(p, msg, nil)

	want := []string{
		e.i18n.T(MsgGroupNone),
		e.i18n.Tf(MsgGroupSet, "my app"),
		e.i18n.Tf(MsgGroupCurrent, "my app"),
		e.i18n.T(MsgGroupCleared),
		e.i18n.T(MsgGroupNone),
	}
	if len(p.sent) != len(want) {
		t.Fatalf("sent %d replies, want %d: %q", len(p.sent), len(want), p.sent)
	}
	for i := range want {
		if p.sent[i] != want[i] {
			t.Errorf("reply %d = %q, want %q", i, p.sent[i], want[i])
		}
	}
}

func TestSessionProject_PersistsAcrossReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm := NewSessionManager(path)
	s := sm.GetOrCreateActive("u")
	s.SetAgentSessionID("agent-1", "stub")
	sm.SetActiveSessionProject("u", "docs")

	reloaded := NewSessionManager(path)
	byAgent, byLocal := reloaded.SessionProjects("u")
	if byAgent["agent-1"] != "docs" || byLocal[s.ID] != "docs" {
		t.Fatalf("after reload byAgent=%v byLocal=%v, want docs", byAgent, byLocal)
	}
}

func TestSessionProjects_CurrentAgentIDWinsOverPast(t *testing.T) {
	sm := NewSessionManager("")
	old := sm.GetOrCreateActive("u")
	old.mu.Lock()
	old.PastAgentSessionIDs = []string{"agent-x"}
	old.mu.Unlock()
	sm.SetActiveSessionProject("u", "old")
	cur := sm.NewSession("u", "cur")
	cur.SetAgentSessionID("agent-x", "stub")
	sm.SetActiveSessionProject("u", "new")

	byAgent, _ := sm.SessionProjects("u")
	if byAgent["agent-x"] != "new" {
		t.Fatalf("agent-x group = %q, want new", byAgent["agent-x"])
	}
}

func TestCmdList_GroupsSessionsAndSwitchUsesSameNumbers(t *testing.T) {
	e, p, userKey := newGroupTestEngine(t, &stubListAgent{sessions: groupTestSessions()})

	e.cmdList(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, nil)
	if len(p.sent) != 1 {
		t.Fatalf("sent = %d, want 1", len(p.sent))
	}
	out := p.sent[0]
	order := []string{"📁 **backend**", "**1.** Fix login", "**2.** Add cache", "📁 Ungrouped", "**3.** Loose chat"}
	pos := -1
	for _, part := range order {
		i := strings.Index(out, part)
		if i <= pos {
			t.Fatalf("%q missing or out of order in /list:\n%s", part, out)
		}
		pos = i
	}

	e.cmdSwitch(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"2"})
	if got := e.sessions.GetOrCreateActive(userKey).GetAgentSessionID(); got != "agent-c" {
		t.Fatalf("/switch 2 activated %q, want agent-c (row 2 of /list)", got)
	}
}

func TestCmdList_NoGroupsKeepsPlainList(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubListAgent{sessions: groupTestSessions()}, []Platform{p}, "", LangEnglish)
	userKey := "telegram:chat:user"
	a := e.sessions.GetOrCreateActive(userKey)
	a.SetAgentSessionID("agent-a", "stub")
	b := e.sessions.NewSession(userKey, "b")
	b.SetAgentSessionID("agent-b", "stub")

	e.cmdList(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, nil)
	if len(p.sent) != 1 || strings.Contains(p.sent[0], "📁") {
		t.Fatalf("/list without groups should have no group headers:\n%q", p.sent)
	}
	if !strings.Contains(p.sent[0], "**1.** Loose chat") {
		t.Fatalf("/list order changed without groups:\n%s", p.sent[0])
	}
}

func TestCmdDeleteAndName_UseGroupedNumbers(t *testing.T) {
	agent := &stubDeleteAgent{stubListAgent: stubListAgent{sessions: groupTestSessions()}}
	e, p, userKey := newGroupTestEngine(t, agent)

	e.cmdName(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"3", "renamed"})
	if got := e.sessions.GetSessionName("agent-a"); got != "renamed" {
		t.Fatalf("/name 3 named agent-a %q; /list row 3 is agent-a", got)
	}

	e.cmdDelete(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"1"})
	if len(agent.deleted) != 1 || agent.deleted[0] != "agent-b" {
		t.Fatalf("/delete 1 deleted %v, want [agent-b] (row 1 of /list)", agent.deleted)
	}
}

func TestRenderListCard_GroupHeadersAndButtonsFollowGroupedOrder(t *testing.T) {
	e, _, userKey := newGroupTestEngine(t, &stubListAgent{sessions: groupTestSessions()})

	card, err := e.renderListCard(userKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	text := card.RenderText()
	for _, part := range []string{"📁 **backend**", "📁 Ungrouped"} {
		if !strings.Contains(text, part) {
			t.Fatalf("card missing %q:\n%s", part, text)
		}
	}
	if i, j := strings.Index(text, "Fix login"), strings.Index(text, "Loose chat"); i < 0 || j < 0 || i > j {
		t.Fatalf("card rows not in grouped order:\n%s", text)
	}
}

// A session made with /new that has not talked to the agent yet is listed
// from local state. Once it is grouped it sits inside its group, so every
// number-addressed command must count it the way /list does.
func TestNumberedCommands_CountGroupedLocalSessionLikeList(t *testing.T) {
	agent := &stubDeleteAgent{stubListAgent: stubListAgent{sessions: groupTestSessions()}}
	e, p, userKey := newGroupTestEngine(t, agent)
	draft := e.sessions.NewSession(userKey, "draft")
	e.sessions.SetActiveSessionProject(userKey, "backend")
	if _, err := e.sessions.SwitchSession(userKey, e.sessions.ListSessions(userKey)[0].ID); err != nil {
		t.Fatal(err)
	}

	e.cmdList(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, nil)
	out := p.sent[len(p.sent)-1]
	pos := -1
	for _, part := range []string{"**1.** Fix login", "**2.** Add cache", "**3.** draft", "**4.** Loose chat"} {
		i := strings.Index(out, part)
		if i <= pos {
			t.Fatalf("%q missing or out of order in /list:\n%s", part, out)
		}
		pos = i
	}

	e.cmdName(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"4", "loose"})
	if got := e.sessions.GetSessionName("agent-a"); got != "loose" {
		t.Fatalf("/name 4 should name agent-a (row 4 of /list), got name %q", got)
	}
	e.cmdName(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"3", "plan"})
	if got := draft.GetName(); got != "plan" {
		t.Fatalf("/name 3 should rename the local draft, got %q", got)
	}

	e.cmdDelete(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"3"})
	if len(agent.deleted) != 0 {
		t.Fatalf("/delete 3 (a local draft) must not delete an agent session, deleted %v", agent.deleted)
	}
	if e.sessions.FindByID(draft.ID) != nil {
		t.Fatalf("/delete 3 should delete the local draft, reply %q", p.sent[len(p.sent)-1])
	}
	e.cmdDelete(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"2"})
	if len(agent.deleted) != 1 || agent.deleted[0] != "agent-c" {
		t.Fatalf("/delete 2 deleted %v, want [agent-c]", agent.deleted)
	}
}

func TestCmdGroup_ClearWithExtraArgsIsUsage(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubListAgent{}, []Platform{p}, "", LangEnglish)
	msg := &Message{SessionKey: "telegram:chat:user", ReplyCtx: "ctx"}

	e.cmdGroup(p, msg, []string{"--clear", "extra"})
	if len(p.sent) != 1 || p.sent[0] != e.i18n.T(MsgGroupUsage) {
		t.Fatalf("reply = %q, want usage", p.sent)
	}
	if s := e.sessions.GetOrCreateActive(msg.SessionKey); s.Project != "" {
		t.Fatalf("label set to %q, want none", s.Project)
	}
}

func TestCmdGroup_RefusedInSharedConversation(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
	e := NewEngine("team", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })

	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:shared", UserID: "alice", Content: "/group backend", ReplyCtx: "ctx"})
	if !strings.Contains(strings.Join(p.getSent(), "\n"), e.i18n.T(MsgSessionCommandsShared)) {
		t.Fatal("shared /group was not refused")
	}
}

// Clearing the label of the session that now holds an agent ID must win over
// a label another session recorded for that ID in PastAgentSessionIDs.
func TestSessionProjects_ClearedCurrentLabelBeatsPast(t *testing.T) {
	sm := NewSessionManager("")
	old := sm.GetOrCreateActive("u")
	old.mu.Lock()
	old.PastAgentSessionIDs = []string{"agent-x"}
	old.mu.Unlock()
	sm.SetActiveSessionProject("u", "old")
	cur := sm.NewSession("u", "cur")
	cur.SetAgentSessionID("agent-x", "stub")
	sm.SetActiveSessionProject("u", "new")
	sm.SetActiveSessionProject("u", "")

	byAgent, byLocal := sm.SessionProjects("u")
	if got, ok := byAgent["agent-x"]; ok {
		t.Fatalf("agent-x group = %q after clearing, want none", got)
	}
	if _, ok := byLocal[cur.ID]; ok {
		t.Fatalf("cleared session still has a local group")
	}

	// A session that never had a label also keeps its agent ID ungrouped.
	sm2 := NewSessionManager("")
	old2 := sm2.GetOrCreateActive("u")
	old2.mu.Lock()
	old2.PastAgentSessionIDs = []string{"agent-y"}
	old2.mu.Unlock()
	sm2.SetActiveSessionProject("u", "old")
	cur2 := sm2.NewSession("u", "cur")
	cur2.SetAgentSessionID("agent-y", "stub")
	if byAgent, _ := sm2.SessionProjects("u"); byAgent["agent-y"] != "" {
		t.Fatalf("agent-y group = %q, want none (its current session is unlabeled)", byAgent["agent-y"])
	}
}

func TestCmdGroup_ClearDoesNotBringBackOldGroupInList(t *testing.T) {
	sessions := groupTestSessions()
	e, p, userKey := newGroupTestEngine(t, &stubListAgent{sessions: sessions})
	// Session a (holds agent-a) once ran agent-b, which session b now holds.
	a := e.sessions.ListSessions(userKey)[0]
	a.mu.Lock()
	a.PastAgentSessionIDs = []string{"agent-b"}
	a.mu.Unlock()
	e.cmdGroup(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"legacy"})
	b := e.sessions.ListSessions(userKey)[1]
	if _, err := e.sessions.SwitchSession(userKey, b.ID); err != nil {
		t.Fatal(err)
	}
	e.cmdGroup(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, []string{"--clear"})

	e.cmdList(p, &Message{SessionKey: userKey, ReplyCtx: "ctx"}, nil)
	out := p.sent[len(p.sent)-1]
	legacy := strings.Index(out, "📁 **legacy**")
	ungrouped := strings.Index(out, "📁 Ungrouped")
	login := strings.Index(out, "Fix login")
	if legacy < 0 || ungrouped < 0 || login < ungrouped {
		t.Fatalf("cleared agent-b should be listed as ungrouped, not under legacy:\n%s", out)
	}
}

func TestDeleteMode_DeletesLocalDraftLikeDeleteCommand(t *testing.T) {
	agent := &stubDeleteAgent{stubListAgent: stubListAgent{sessions: groupTestSessions()}}
	e, _, userKey := newGroupTestEngine(t, agent)
	draft := e.sessions.NewSession(userKey, "draft")
	if _, err := e.sessions.SwitchSession(userKey, e.sessions.ListSessions(userKey)[0].ID); err != nil {
		t.Fatal(err)
	}

	lines := e.submitDeleteModeSelection(userKey, map[string]struct{}{localSessionPrefix + draft.ID: {}})
	if len(lines) != 1 || lines[0] != fmt.Sprintf(e.i18n.T(MsgDeleteSuccess), "draft") {
		t.Fatalf("delete mode reply = %q, want success for the draft", lines)
	}
	if e.sessions.FindByID(draft.ID) != nil {
		t.Fatal("delete mode left the local draft in place")
	}
	if len(agent.deleted) != 0 {
		t.Fatalf("deleting a local draft called the agent deleter: %v", agent.deleted)
	}
}

func TestCmdDelete_LocalDraftRules(t *testing.T) {
	agent := &stubDeleteAgent{stubListAgent: stubListAgent{sessions: groupTestSessions()}}
	e, p, userKey := newGroupTestEngine(t, agent)
	msg := &Message{SessionKey: userKey, ReplyCtx: "ctx"}
	draft := e.sessions.NewSession(userKey, "draft") // now the active session

	// Rows: 1 agent-b, 2 agent-c (backend), 3 agent-a, 4 draft (ungrouped).
	e.cmdDelete(p, msg, []string{"4"})
	if got := p.sent[len(p.sent)-1]; got != e.i18n.T(MsgDeleteActiveDenied) {
		t.Fatalf("deleting the active draft replied %q, want active-denied", got)
	}
	if e.sessions.FindByID(draft.ID) == nil {
		t.Fatal("active draft was deleted")
	}

	other := e.sessions.ListSessions(userKey)[0]
	if _, err := e.sessions.SwitchSession(userKey, other.ID); err != nil {
		t.Fatal(err)
	}
	e.cmdDelete(p, msg, []string{"2,4"})
	if len(agent.deleted) != 1 || agent.deleted[0] != "agent-c" {
		t.Fatalf("batch delete deleted %v, want [agent-c]", agent.deleted)
	}
	if e.sessions.FindByID(draft.ID) != nil {
		t.Fatalf("batch delete left the draft, reply %q", p.sent[len(p.sent)-1])
	}

	// Another user's draft is never deletable through this user's lane.
	foreign := e.sessions.NewSession("telegram:chat:other", "theirs")
	if err := e.sessions.DeleteLocalDraftIfInactive(foreign.ID, userKey); !errors.Is(err, ErrLocalSessionNotDraft) {
		t.Fatalf("foreign draft delete err = %v, want ErrLocalSessionNotDraft", err)
	}
}
