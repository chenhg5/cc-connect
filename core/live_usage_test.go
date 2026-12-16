package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLiveUsage_DeduplicatesSendersAndExcludesLaterAutomatedTurns(t *testing.T) {
	m := NewManagementServer(0, "", nil)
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
	m.handleLiveUsage(w, httptest.NewRequest(http.MethodGet, "/api/v1/usage/live", nil))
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
