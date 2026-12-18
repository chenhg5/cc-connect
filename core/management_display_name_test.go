package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// A name given in a management POST is an explicit choice, so a native title
// that appears later must not replace it. /name still wins, as in chat.
func TestMgmt_Sessions_PostedNameKeptOverNativeTitle(t *testing.T) {
	agent := &mgmtListAgent{
		sessions: []AgentSessionInfo{{ID: "agent-1", Summary: "native title"}},
	}
	ts, e := newDisplayNameTestServer(t, agent)

	r := mgmtPost(t, ts.URL+"/api/v1/projects/test-project/sessions", "tok",
		map[string]string{"session_key": "user1", "name": "Release notes"})
	if !r.OK {
		t.Fatalf("create session failed: %s", r.Error)
	}
	s := e.sessions.GetOrCreateActive("user1")
	s.SetAgentSessionID("agent-1", "stub") // the session has now talked to the agent

	if got := mgmtListNames(t, ts); len(got) != 1 || got[0] != "Release notes" {
		t.Fatalf("list names = %q, want [Release notes]", got)
	}
	if got := mgmtDetailName(t, ts, s.ID); got != "Release notes" {
		t.Fatalf("detail name = %q, want Release notes", got)
	}

	e.sessions.SetSessionName("agent-1", "custom name")
	if got := mgmtDetailName(t, ts, s.ID); got != "custom name" {
		t.Fatalf("detail name after /name = %q, want custom name", got)
	}
}

func TestSession_ManagementNameSurvivesReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm := NewSessionManager(path)
	sm.GetOrCreateActive("user1").SetManagementName("Release notes")
	sm.Save()

	reloaded := NewSessionManager(path)
	name, fromManagement := reloaded.GetOrCreateActive("user1").managementName()
	if name != "Release notes" || !fromManagement {
		t.Fatalf("after reload name=%q fromManagement=%v, want Release notes/true", name, fromManagement)
	}

	// Any later non-management rename drops the mark.
	s := reloaded.GetOrCreateActive("user1")
	s.SetName("other")
	if _, fromManagement := s.managementName(); fromManagement {
		t.Fatal("SetName kept the management mark")
	}
}

// A snapshot written before names recorded their source must not let the
// native title replace a name the user set through management after upgrade.
// Placeholder and auto names still give way to the title.
func TestMgmt_Sessions_LegacySnapshotKeepsStoredName(t *testing.T) {
	agent := &mgmtListAgent{sessions: []AgentSessionInfo{
		{ID: "agent-1", Summary: "native one"},
		{ID: "agent-2", Summary: "native two"},
		{ID: "agent-3", Summary: "native three"},
		{ID: "agent-4", Summary: "native four"},
		{ID: "agent-5", Summary: "native five"},
	}}
	ts, e := newDisplayNameTestServer(t, agent)
	path := filepath.Join(t.TempDir(), "sessions.json")
	// s4 was created on demand (implicit) and later named explicitly; s5 is
	// an implicit session that was never named.
	legacy := `{"sessions":{
		"s1":{"id":"s1","name":"Release notes","agent_session_id":"agent-1"},
		"s2":{"id":"s2","name":"default","agent_session_id":"agent-2"},
		"s3":{"id":"s3","name":"chat · bob","name_auto":true,"agent_session_id":"agent-3"},
		"s4":{"id":"s4","name":"Design review","implicit":true,"agent_session_id":"agent-4"},
		"s5":{"id":"s5","name":"","implicit":true,"agent_session_id":"agent-5"}},
		"active_session":{"user1":"s1"},"user_sessions":{"user1":["s1","s2","s3","s4","s5"]},
		"counter":5,"past_id_tracking":true,"version":2}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	e.sessions = NewSessionManager(path)

	for id, want := range map[string]string{"s1": "Release notes", "s2": "native two", "s3": "native three", "s4": "Design review", "s5": "native five"} {
		if got := mgmtDetailName(t, ts, id); got != want {
			t.Fatalf("%s: detail name = %q, want %q", id, got, want)
		}
	}

	// Saved again, the snapshot is tracked and the mark survives a reload.
	e.sessions.Save()
	reloaded := NewSessionManager(path)
	reloaded.mu.RLock()
	marked := map[string]bool{"s1": true, "s2": false, "s3": false, "s4": true, "s5": false}
	for id, want := range marked {
		if _, from := reloaded.sessions[id].managementName(); from != want {
			reloaded.mu.RUnlock()
			t.Fatalf("%s: management mark after re-save = %v, want %v", id, from, want)
		}
	}
	reloaded.mu.RUnlock()

	// Through the API on the reloaded manager too.
	e.sessions = reloaded
	for id, want := range map[string]string{"s1": "Release notes", "s4": "Design review", "s5": "native five"} {
		if got := mgmtDetailName(t, ts, id); got != want {
			t.Fatalf("after reload %s: detail name = %q, want %q", id, got, want)
		}
	}
}

// blockingListAgent's listing never finishes on its own; it only returns when
// its context is cancelled, and records that it was.
type blockingListAgent struct {
	stubAgent
	started   chan struct{}
	cancelled chan error
}

func (a *blockingListAgent) ListSessions(ctx context.Context) ([]AgentSessionInfo, error) {
	close(a.started)
	<-ctx.Done()
	a.cancelled <- ctx.Err()
	return []AgentSessionInfo{{ID: "agent-1", Summary: "late title"}}, nil
}

// The native-title scan runs under the request's deadline: when the request
// times out the scan is cancelled and the response uses the local name.
func TestMgmt_SessionDetail_TitleScanFollowsRequestDeadline(t *testing.T) {
	agent := &blockingListAgent{started: make(chan struct{}), cancelled: make(chan error, 1)}
	e := NewEngine("test-project", agent, nil, "", LangEnglish)
	mgmt := NewManagementServer(0, "tok", nil)
	mgmt.RegisterEngine("test-project", e)
	s := e.sessions.GetOrCreateActive("user1")
	s.SetName("local name")
	s.SetAgentSessionID("agent-1", "stub")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/test-project/sessions/"+s.ID, nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	start := time.Now()
	mgmt.wrap(mgmt.handleProjectRoutes)(rec, req)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("detail waited %v for a stuck title scan", elapsed)
	}

	var resp mgmtResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	var detail struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Name != "local name" {
		t.Fatalf("detail name = %q, want the local fallback", detail.Name)
	}

	select {
	case err := <-agent.cancelled:
		if err == nil {
			t.Fatal("scan context ended without an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("title scan was not cancelled with the request")
	}

	// A listing that only returned because it was cancelled is not cached.
	e.mgmtAgentSessionsMu.Lock()
	cached := !e.mgmtAgentSessionsAt.IsZero()
	e.mgmtAgentSessionsMu.Unlock()
	if cached {
		t.Fatal("cancelled listing was cached")
	}
}
