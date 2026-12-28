package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLiveUsage_DeduplicatesSendersAndExcludesLaterAutomatedTurns(t *testing.T) {
	m := NewManagementServer(0, "test-token", nil)
	session := &Session{}
	gen, _ := session.TryLock()
	running := &Engine{}
	running.liveStates.Store("chat", &interactiveState{
		liveTurn: liveTurn{session, gen, usageSender{"a", "same-user"}},
	})
	m.RegisterEngine("first", running)
	other := &Engine{}
	other.liveStates.Store("group", &interactiveState{pendingMessages: []queuedMessage{
		{userID: "same-user", msgPlatform: "a", content: "private-content"},
		{userID: "same-user", msgPlatform: "a"},
		{userID: "same-user", msgPlatform: "b"},
	}})
	m.RegisterEngine("second", other)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/usage/live", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	m.buildHandler(http.NewServeMux()).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var resp struct {
		Data liveUsage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := liveUsage{ActiveUsers: 2, RunningUsers: 1, QueuedUsers: 2, RunningRequests: 1, QueuedRequests: 3}
	if resp.Data != want || strings.Contains(w.Body.String(), "same-user") || strings.Contains(w.Body.String(), "private-content") {
		t.Fatalf("unexpected usage response %s", w.Body.String())
	}
	session.Unlock(gen)
	next, _ := session.TryLock()
	defer session.Unlock(next)
	if got := collectLiveUsage([]*Engine{running}); got != (liveUsage{}) {
		t.Fatalf("stale sender counted for a later job: %+v", got)
	}
}

func TestLiveUsage_RealRouterRequiresConfiguredToken(t *testing.T) {
	for _, tc := range []struct {
		name, configured, presented string
		want                        int
	}{
		{"disabled", "", "", http.StatusForbidden},
		{"disabled-with-credential", "", "test-token", http.StatusForbidden},
		{"missing", "test-token", "", http.StatusUnauthorized},
		{"wrong", "test-token", "wrong", http.StatusUnauthorized},
		{"authorized", "test-token", "test-token", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManagementServer(0, tc.configured, nil)
			h := m.buildHandler(http.NewServeMux())
			req := httptest.NewRequest(http.MethodGet, "/api/v1/usage/live", nil)
			if tc.presented != "" {
				req.Header.Set("Authorization", "Bearer "+tc.presented)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
			if tc.want != http.StatusOK && strings.Contains(w.Body.String(), "active_users") {
				t.Fatal("unauthorized response contains usage")
			}
		})
	}
}
