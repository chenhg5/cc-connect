package core

import (
	"strings"
	"testing"
)

func TestSessionAutoName(t *testing.T) {
	cases := []struct {
		name string
		msg  *Message
		want string
	}{
		{
			name: "group chat joins chat and sender",
			msg:  &Message{UserID: "ou_1", UserName: "Alice", ChatID: "oc_1", ChatName: "Release team"},
			want: "Release team · Alice",
		},
		{
			name: "direct chat type uses the sender",
			msg:  &Message{UserID: "u1", UserName: "Alice", ChatName: "Alice and Bot", ChatType: "p2p"},
			want: "Alice",
		},
		{
			name: "direct chat type falls back to chat name",
			msg:  &Message{UserID: "u1", UserName: "u1", ChatName: "Alice", ChatType: "private"},
			want: "Alice",
		},
		{
			name: "chat name that echoes the chat ID is ignored (Feishu p2p)",
			msg:  &Message{UserID: "ou_1", UserName: "Alice", ChannelID: "oc_dm", ChatName: "oc_dm"},
			want: "Alice",
		},
		{
			name: "sender that echoes the user ID is ignored (lookup failed)",
			msg:  &Message{UserID: "ou_1", UserName: "ou_1", ChatID: "oc_1", ChatName: "Release team"},
			want: "Release team",
		},
		{
			name: "DM where the chat is named after the peer is not duplicated",
			msg:  &Message{UserID: "42", UserName: "alice", ChatName: "Alice"},
			want: "Alice",
		},
		{
			name: "only raw IDs leaves the session unnamed",
			msg:  &Message{UserID: "ou_1", UserName: "ou_1", ChatID: "oc_1", ChatName: "oc_1"},
			want: "",
		},
		{
			name: "whitespace is collapsed",
			msg:  &Message{UserID: "u1", UserName: "  Alice \n Smith ", ChatType: "dm"},
			want: "Alice Smith",
		},
		{name: "nil message", msg: nil, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionAutoName(tc.msg); got != tc.want {
				t.Fatalf("sessionAutoName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionAutoName_TruncatesLongNames(t *testing.T) {
	got := sessionAutoName(&Message{UserID: "u1", UserName: strings.Repeat("名", 200), ChatType: "p2p"})
	if n := len([]rune(got)); n != sessionAutoNameMaxRunes {
		t.Fatalf("auto name has %d runes, want %d: %q", n, sessionAutoNameMaxRunes, got)
	}
}

// Issue #2030: sessions created on demand used to be named with the literal
// placeholder "default". The Web UI renders `name || user_name || id`, so the
// non-empty placeholder hid the sender identity and every session in the
// list was called "default".
func TestGetOrCreateActive_DoesNotNameSessionsDefault(t *testing.T) {
	sm := NewSessionManager("")
	s := sm.GetOrCreateActive("feishu:oc_1:ou_1")
	if got := s.GetName(); got != "" {
		t.Fatalf("GetOrCreateActive() created session named %q, want empty so display layers fall back to the user identity", got)
	}
}

func TestApplyAutoName_OnlyFillsEmptyNames(t *testing.T) {
	sm := NewSessionManager("")
	implicit := sm.GetOrCreateActive("k")
	if !sm.ApplyAutoName(implicit, "Release team · Alice") {
		t.Fatal("ApplyAutoName() did not name an unnamed session")
	}
	if got := implicit.GetName(); got != "Release team · Alice" {
		t.Fatalf("name = %q", got)
	}
	if sm.ApplyAutoName(implicit, "Release team · Bob") {
		t.Fatal("a later sender must not rename an auto-named session")
	}

	named := sm.NewSession("k", "my-task")
	if sm.ApplyAutoName(named, "Release team · Alice") || named.GetName() != "my-task" {
		t.Fatalf("ApplyAutoName() replaced an explicit name: %q", named.GetName())
	}
	if sm.ApplyAutoName(sm.NewSession("k", ""), "   ") {
		t.Fatal("ApplyAutoName() applied a blank name")
	}
}

func TestAutoName_NotBoundToAgentSessionAndOverriddenByName(t *testing.T) {
	sm := NewSessionManager("")
	s := sm.GetOrCreateActive("k")
	sm.ApplyAutoName(s, "Release team · Alice")
	if got := s.PendingAgentSessionName(); got != "" {
		t.Fatalf("PendingAgentSessionName() = %q; an auto name must not replace the agent summary in /list", got)
	}
	s.SetAgentSessionID("agent-1", "test")

	sm.SetSessionName("agent-1", "deploy fix")
	if got := s.GetName(); got != "deploy fix" {
		t.Fatalf("after /name, session name = %q, want the explicit name", got)
	}
	if s.NameAuto {
		t.Fatal("explicit /name must clear the auto-name marker")
	}

	explicit := sm.NewSession("k2", "kept")
	explicit.SetAgentSessionID("agent-2", "test")
	sm.SetSessionName("agent-2", "other")
	if got := explicit.GetName(); got != "kept" {
		t.Fatalf("SetSessionName() rewrote a user-chosen session name: %q", got)
	}
}

func TestPendingAgentSessionName_SkipsPlaceholders(t *testing.T) {
	for _, name := range []string{"", "session", LegacyDefaultSessionName} {
		if got := (&Session{Name: name}).PendingAgentSessionName(); got != "" {
			t.Fatalf("PendingAgentSessionName() for %q = %q, want empty", name, got)
		}
	}
	if got := (&Session{Name: "my-task"}).PendingAgentSessionName(); got != "my-task" {
		t.Fatalf("PendingAgentSessionName() = %q, want my-task", got)
	}
}

func TestAutoNameFields_SurviveRestart(t *testing.T) {
	path := t.TempDir() + "/sessions.json"
	sm := NewSessionManager(path)
	s := sm.GetOrCreateActive("k")
	sm.ApplyAutoName(s, "Alice")

	reloaded := NewSessionManager(path).GetOrCreateActive("k")
	if reloaded.GetName() != "Alice" || !reloaded.NameAuto || !reloaded.Implicit {
		t.Fatalf("reloaded session = {Name:%q NameAuto:%v Implicit:%v}, want auto-named implicit session",
			reloaded.GetName(), reloaded.NameAuto, reloaded.Implicit)
	}
}

// The local-session listing hides sessions that were created on demand and
// never used. That used to key off the "default" placeholder; it must keep
// working with unnamed implicit sessions and with legacy snapshots, while an
// unnamed /new session stays visible (#977).
func TestCmdList_HidesUnusedImplicitSessions(t *testing.T) {
	agent := &stubListAgent{}
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)

	implicit := e.sessions.GetOrCreateActive("plain:implicit")
	legacy := e.sessions.NewSession("plain:legacy", LegacyDefaultSessionName)
	fresh := e.sessions.NewSession("plain:new", "")

	listed := func(key string) []AgentSessionInfo {
		t.Helper()
		got, err := e.listCommandSessions(agent, e.sessions, key)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := listed("plain:implicit"); len(got) != 0 {
		t.Fatalf("unused implicit session %s listed: %#v", implicit.ID, got)
	}
	if got := listed("plain:legacy"); len(got) != 0 {
		t.Fatalf("unused legacy default session %s listed: %#v", legacy.ID, got)
	}
	if got := listed("plain:new"); len(got) != 1 || got[0].ID != localSessionPrefix+fresh.ID {
		t.Fatalf("unnamed /new session must stay listed: %#v", got)
	}
}
