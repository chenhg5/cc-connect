package core

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

type issue1077Agent struct{ *resultAgent }

func (a *issue1077Agent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return []AgentSessionInfo{
		{ID: "result-session", Summary: "completed scheduled brief", ModifiedAt: time.Now()},
		{ID: "interactive-session", Summary: "interactive chat", ModifiedAt: time.Now()},
	}, nil
}

func TestIssue1077_CompletedCronRunHiddenFromListButTranscriptRetained(t *testing.T) {
	p := &silentEmptyPlatform{stubPlatformEngine{n: "test"}}
	agent := &issue1077Agent{resultAgent: &resultAgent{session: newResultAgentSession("brief done")}}
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	e := NewEngine("test", agent, []Platform{p}, storePath, LangEnglish)
	defer e.cancel()
	key := "test:issue1077"
	interactive := e.sessions.GetOrCreateActive(key)
	interactive.SetAgentSessionID("interactive-session", agent.Name())
	e.sessions.Save()
	job := &CronJob{ID: "daily-brief", SessionKey: key, Prompt: "prepare brief", SessionMode: "new_per_run", Mute: true}
	if err := e.ExecuteCronJob(job); err != nil {
		t.Fatal(err)
	}
	listed, err := e.listCommandSessions(agent, e.sessions, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range listed {
		if s.ID == "result-session" {
			t.Fatalf("completed cron transcript leaked into /list: %+v", listed)
		}
	}
	foundInteractive := false
	for _, s := range listed {
		foundInteractive = foundInteractive || s.ID == "interactive-session"
	}
	if !foundInteractive {
		t.Fatalf("interactive chat disappeared from /list: %+v", listed)
	}
	foundTranscript := false
	for _, s := range e.sessions.ListSessions(key) {
		if s.GetAgentSessionID() == "result-session" && s.HistoryLen() >= 2 {
			foundTranscript = true
		}
	}
	if !foundTranscript {
		t.Fatal("completed cron transcript was deleted")
	}
	reloaded := NewSessionManager(storePath)
	foundPersisted := false
	for _, s := range reloaded.ListSessions(key) {
		if s.GetAgentSessionID() == "result-session" && s.HistoryLen() >= 2 && s.HiddenFromList {
			foundPersisted = true
		}
	}
	if !foundPersisted {
		t.Fatal("completed cron transcript or visibility marker was not persisted")
	}
}

func TestIssue1077_ReusedTranscriptIDRemainsVisible(t *testing.T) {
	sm := NewSessionManager("")
	key := "test:reused"
	cron := sm.NewSideSession(key, "cron-daily")
	cron.SetAgentSessionID("reused-id", "stub")
	cron.mu.Lock()
	cron.HiddenFromList = true
	cron.mu.Unlock()
	chat := sm.GetOrCreateActive(key)
	chat.SetAgentSessionID("reused-id", "stub")
	if _, hidden := sm.HiddenAgentSessionIDs()["reused-id"]; hidden {
		t.Fatal("a completed cron hid a transcript reused by an interactive chat")
	}
}
