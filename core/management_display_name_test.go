package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type mgmtListAgent struct {
	stubAgent
	sessions  []AgentSessionInfo
	listCalls atomic.Int32
}

func (a *mgmtListAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	a.listCalls.Add(1)
	return a.sessions, nil
}

func newDisplayNameTestServer(t *testing.T, agent Agent) (*httptest.Server, *Engine) {
	t.Helper()
	e := NewEngine("test-project", agent, nil, "", LangEnglish)
	mgmt := NewManagementServer(0, "tok", nil)
	mgmt.RegisterEngine("test-project", e)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/", mgmt.wrap(mgmt.handleProjectRoutes))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, e
}

func mgmtListNames(t *testing.T, ts *httptest.Server) []string {
	t.Helper()
	r := mgmtGet(t, ts.URL+"/api/v1/projects/test-project/sessions", "tok")
	if !r.OK {
		t.Fatalf("sessions list failed: %s", r.Error)
	}
	var data struct {
		Sessions []struct {
			Name string `json:"name"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(r.Data, &data); err != nil {
		t.Fatalf("unmarshal sessions list: %v", err)
	}
	names := make([]string, 0, len(data.Sessions))
	for _, s := range data.Sessions {
		names = append(names, s.Name)
	}
	return names
}

func mgmtDetailName(t *testing.T, ts *httptest.Server, id string) string {
	t.Helper()
	r := mgmtGet(t, ts.URL+"/api/v1/projects/test-project/sessions/"+id, "tok")
	if !r.OK {
		t.Fatalf("session detail failed: %s", r.Error)
	}
	var detail struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(r.Data, &detail); err != nil {
		t.Fatalf("unmarshal session detail: %v", err)
	}
	return detail.Name
}

func TestMgmt_Sessions_DisplayNamePriority(t *testing.T) {
	agent := &mgmtListAgent{
		sessions: []AgentSessionInfo{{ID: "agent-1", Summary: "native\n  title"}},
	}
	ts, e := newDisplayNameTestServer(t, agent)

	s := e.sessions.GetOrCreateActive("user1")
	s.SetName("local name")
	s.SetAgentSessionID("agent-1", "stub")

	// No /name yet: the agent's native title wins over the cc-connect name,
	// collapsed onto one line.
	if got := mgmtListNames(t, ts); len(got) != 1 || got[0] != "native title" {
		t.Fatalf("list names = %q, want [native title]", got)
	}
	if got := mgmtDetailName(t, ts, s.ID); got != "native title" {
		t.Fatalf("detail name = %q, want native title", got)
	}

	// A name set with /name wins everywhere, same as /current in chat.
	e.sessions.SetSessionName("agent-1", "custom name")
	if got := mgmtListNames(t, ts); len(got) != 1 || got[0] != "custom name" {
		t.Fatalf("list names = %q, want [custom name]", got)
	}
	if got := mgmtDetailName(t, ts, s.ID); got != "custom name" {
		t.Fatalf("detail name = %q, want custom name", got)
	}
}

func TestMgmt_Sessions_DisplayNameFallsBackToSessionName(t *testing.T) {
	agent := &mgmtListAgent{
		// A session cc-connect never recorded: its title must not be used.
		sessions: []AgentSessionInfo{{ID: "foreign", Summary: "someone else"}},
	}
	ts, e := newDisplayNameTestServer(t, agent)

	started := e.sessions.GetOrCreateActive("user1")
	started.SetName("started")
	started.SetAgentSessionID("agent-1", "stub")
	fresh := e.sessions.GetOrCreateActive("user2")
	fresh.SetName("fresh")

	if got := mgmtDetailName(t, ts, started.ID); got != "started" {
		t.Fatalf("detail name = %q, want started", got)
	}
	if got := mgmtDetailName(t, ts, fresh.ID); got != "fresh" {
		t.Fatalf("detail name = %q, want fresh", got)
	}
	for _, name := range mgmtListNames(t, ts) {
		if name == "someone else" {
			t.Fatalf("list leaked an untracked agent session title: %q", name)
		}
	}
}

func TestMgmt_Sessions_CachesAgentSessionListing(t *testing.T) {
	agent := &mgmtListAgent{
		sessions: []AgentSessionInfo{{ID: "agent-1", Summary: "native title"}},
	}
	ts, e := newDisplayNameTestServer(t, agent)

	s := e.sessions.GetOrCreateActive("user1")
	s.SetAgentSessionID("agent-1", "stub")

	// List then detail within the TTL: one agent-side listing serves both.
	mgmtListNames(t, ts)
	if got := mgmtDetailName(t, ts, s.ID); got != "native title" {
		t.Fatalf("detail name = %q, want native title", got)
	}
	if got := agent.listCalls.Load(); got != 1 {
		t.Fatalf("ListSessions calls within TTL = %d, want 1", got)
	}

	// Once the cached listing expires the next request lists again.
	e.mgmtAgentSessionsMu.Lock()
	e.mgmtAgentSessionsAt = time.Now().Add(-2 * managementAgentSessionsTTL)
	e.mgmtAgentSessionsMu.Unlock()
	if got := mgmtDetailName(t, ts, s.ID); got != "native title" {
		t.Fatalf("detail name after expiry = %q, want native title", got)
	}
	if got := agent.listCalls.Load(); got != 2 {
		t.Fatalf("ListSessions calls after expiry = %d, want 2", got)
	}
}
