package core

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A completed, B still running, C in the foreground. Pulling A back must
// not turn C into a second background task when the cap is one.
func TestBackground_FgEnforcesNetActiveLimit(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 1)
	sm := e.sessions
	sm.GetOrCreateActive(key).AddHistory("user", "A")
	_, b, err := sm.RotateForeground(key, key, "default", LaneStatusRunning, "A", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	sm.SetLaneStatus(key, LaneStatusCompleted, "")
	_, c, err := sm.RotateForeground(key, b.Key, "default", LaneStatusRunning, "B", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	s := sm.ActiveSession(c.Key)
	gen, _ := s.TryLock()
	defer s.Unlock(gen)
	sm.SetLaneStatus(c.Key, LaneStatusRunning, "")
	st := &interactiveState{agentSession: newReviewRecordingSession("C"), currentQuestion: "C", laneKey: c.Key,
		baseSessionKey: key, busySession: s, pending: &pendingPermission{Resolved: make(chan struct{})}}
	e.interactiveStates[c.Key] = st
	send("/fg 1")
	if sm.ForegroundLane(key).Key != c.Key || st.backgroundState() {
		t.Fatalf("over-limit switch changed foreground or muted C: %v", p.getSent())
	}
	waitForSentContaining(t, p, "limit reached", time.Second)
	send("/fg 2")
	if sm.ForegroundLane(key).Key != b.Key || !st.backgroundState() || sm.LaneByKey(c.Key).Status != LaneStatusWaitingPermission {
		t.Fatalf("active swap must preserve pending permission: %v, %+v", p.getSent(), sm.LaneByKey(c.Key))
	}
}

func TestBackground_ArchivedLaneSurvivesRestartAndSwitch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	const key = "test:archive"
	sm := NewSessionManager("")
	for i := 1; i <= maxLaneRecords+1; i++ {
		k := LaneKeyForID(key, i)
		s := sm.GetOrCreateActive(k)
		s.SetAgentSessionID(fmt.Sprintf("session-%d", i), "stub")
		s.AddHistory("user", fmt.Sprintf("original question %d", i))
		s.AddHistory("assistant", fmt.Sprintf("saved answer %d", i))
		if _, _, err := sm.RotateForeground(key, k, "default", LaneStatusRunning, "work", "", 3); err != nil {
			t.Fatal(err)
		}
		sm.SetLaneStatus(k, LaneStatusCompleted, "")
	}
	if sm.LaneCount(key) > maxLaneRecords || sm.LaneByID(key, 1) != nil {
		t.Fatal("expected the oldest entry to leave the bounded index")
	}
	sm.storePath = path
	sm.Save()
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, path, LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	reviewSend(e, p, "test:other", "other", "/bg show 1")
	if strings.Contains(strings.Join(p.getSent(), ""), "saved answer") {
		t.Fatal("another chat could read archive")
	}
	reviewSend(e, p, key, "archive", "/fg 1")
	got := e.sessions.ForegroundLane(key)
	if got.ID != 1 || e.sessions.ActiveSession(got.Key).GetAgentSessionID() != "session-1" {
		t.Fatalf("archived lane not restored: %+v, %v", got, p.getSent())
	}
	reviewSend(e, p, key, "archive", "/history")
	waitForSentContaining(t, p, "saved answer 1", time.Second)
}

func TestBackground_EmptyForegroundDropsOnlyUnusedSession(t *testing.T) {
	e, _, _, key, send := newBackgroundTestEngine(t, 3)
	e.sessions.GetOrCreateActive(key).AddHistory("user", "keep this conversation")
	_, fresh, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "first", "", 3)
	if err != nil {
		t.Fatal(err)
	}
	send("/fg 1")
	if e.sessions.ActiveSession(fresh.Key) != nil {
		t.Fatal("empty background session still allocated")
	}
	send("/fg 2")
	if e.sessions.ForegroundLane(key).Key != fresh.Key {
		t.Fatal("cannot return to the empty foreground")
	}
	if e.sessions.ActiveSession(key).HistoryLen() != 1 {
		t.Fatal("nonempty conversation removed")
	}
}

func TestBackground_SharedManagementProtectsTaskOwner(t *testing.T) {
	p := &strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, shared: true}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:group"
	_, _, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "private original question", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	s := newReviewRecordingSession("saved")
	st := &interactiveState{platform: p, agentSession: s, currentActorID: "alice", baseSessionKey: key, laneKey: key}
	st.setBackgroundState(true, 1)
	e.interactiveStates[key] = st
	for _, command := range []string{"/bg", "/bg list", "/background history", "/bg show 1", "/fg 1", "/foreground"} {
		p.clearSent()
		reviewSend(e, p, key, "bob", command)
		if got := strings.Join(p.getSent(), ""); got != e.i18n.T(MsgSessionCommandsShared) {
			t.Fatalf("%s exposed shared management: %q", command, got)
		}
	}
	reviewSend(e, p, key, "bob", "/bg stop 1")
	if !s.Alive() || st.userStopped() || !e.sessions.LaneByID(key, 1).Status.Active() {
		t.Fatal("a different member stopped Alice's task")
	}
	reviewSend(e, p, key, "alice", "/bg stop 1")
	if !st.userStopped() || e.sessions.LaneByID(key, 1).Status != LaneStatusStopped {
		t.Fatal("owner cannot clean up an existing task")
	}
}

func TestBackground_LoweredLimitKeepsRunningTasksAndAllowsExchange(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, -1)
	seedBackgroundConversation(t, e.sessions, key, "finished", LaneStatusCompleted)
	seedBackgroundConversation(t, e.sessions, key, "B", LaneStatusRunning)
	seedBackgroundConversation(t, e.sessions, key, "C", LaneStatusWaitingPermission)
	fg := e.sessions.ForegroundLane(key)
	session := e.sessions.ActiveSession(fg.Key)
	gen, locked := session.TryLock()
	if !locked {
		t.Fatal("test foreground busy")
	}
	defer session.Unlock(gen)
	e.sessions.SetLaneStatus(fg.Key, LaneStatusRunning, "")
	e.SetBackgroundConfig(false, 0)
	send("/fg 1")
	waitForSentContaining(t, p, e.i18n.T(MsgBgDisabled), time.Second)
	if e.sessions.ForegroundLane(key).Key != fg.Key || e.sessions.activeBackground(key) != 2 {
		t.Fatal("disabling the feature must not increase or cancel existing work")
	}
	send("/fg 2")
	if e.sessions.ForegroundLane(key).ID != 2 || e.sessions.activeBackground(key) != 2 {
		t.Fatal("existing active tasks must be swappable")
	}
}

func TestBackground_PrunesAfterAnUnlimitedBurstWithoutLosingPendingQuestions(t *testing.T) {
	sm := NewSessionManager("")
	const key = "test:burst"
	for i := 1; i <= maxLaneRecords+2; i++ {
		seedBackgroundConversation(t, sm, key, fmt.Sprintf("question %d", i), LaneStatusRunning)
	}
	if n := sm.activeBackground(key); n != maxLaneRecords+2 {
		t.Fatalf("archived live tasks: %d", n)
	}
	sm.finishLane(key, LaneStatusCompleted, "", DeliveryDelivered, time.Now(), true)
	for i := 2; i <= maxLaneRecords+2; i++ {
		sm.SetLaneStatus(LaneKeyForID(key, i), LaneStatusStopped, "")
	}
	if n := sm.LaneCount(key); n != maxLaneRecords {
		t.Fatalf("a burst of stopped lanes left %d entries", n)
	}
	if l := sm.LaneByID(key, 1); l == nil || !l.WaitingInput {
		t.Fatal("unanswered async question was archived")
	}
	if old := sm.LaneWithHistory(key, 2); old == nil || !old.Archived || old.Question != "question 2" {
		t.Fatalf("old conversation not recoverable: %+v", old)
	}
}
