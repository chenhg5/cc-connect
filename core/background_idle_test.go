package core

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestBackgroundIdle_ClosesOnlyResumableBackgroundByDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestEngine()
		defer e.cancel()
		newState := func(key, id string, background bool) *interactiveState {
			s := e.sessions.GetOrCreateActive(key)
			s.SetAgentSessionID(id, "stub")
			state := &interactiveState{agentSession: newReviewRecordingSession(id), busySession: s, laneKey: key}
			state.setBackgroundState(background, 1)
			e.interactiveStates[key] = state
			e.scheduleAgentSessionIdleClose(key, state)
			return state
		}
		bg := newState("test:bg", "resume-id", true)
		newState("test:fg", "active-id", false)
		newState("test:unbound", "", true)
		synctest.Wait()
		time.Sleep(14 * time.Minute)
		if e.lookupInteractiveState("test:bg") == nil {
			t.Fatal("background session closed before 15 minutes")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if e.lookupInteractiveState("test:bg") != nil {
			t.Fatal("idle background process still attached after 15 minutes")
		}
		if bg.busySession.GetAgentSessionID() != "resume-id" {
			t.Fatal("idle close cleared the saved agent session ID")
		}
		for _, key := range []string{"test:fg", "test:unbound"} {
			if e.lookupInteractiveState(key) == nil {
				t.Fatalf("default timeout closed %s", key)
			}
		}
	})
}

func TestBackgroundIdle_RechecksWorkBeforeClosing(t *testing.T) {
	for name, addWork := range map[string]func(*interactiveState){
		"busy":     func(s *interactiveState) { s.busySession.TryLock() },
		"approval": func(s *interactiveState) { s.pending = &pendingPermission{} },
		"question": func(s *interactiveState) { s.pendingUserInput = &pendingUserInput{} },
		"queue":    func(s *interactiveState) { s.pendingMessages = []queuedMessage{{}} },
		"dispatch": func(s *interactiveState) { s.queuedDispatch = &queuedMessage{platform: &stubPlatformEngine{n: "test"}} },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newTestEngine()
				defer e.cancel()
				e.SetAgentSessionIdleTimeout(time.Minute)
				const key = "test:pending"
				state := &interactiveState{agentSession: newReviewRecordingSession("id"), busySession: &Session{}}
				e.interactiveStates[key] = state
				e.scheduleAgentSessionIdleClose(key, state)
				synctest.Wait()
				state.mu.Lock()
				addWork(state)
				state.mu.Unlock()
				time.Sleep(time.Minute)
				synctest.Wait()
				if e.lookupInteractiveState(key) != state {
					t.Fatalf("closed session with %s work", name)
				}
			})
		})
	}
}

func TestBackgroundIdle_GracefulStopStillReapsProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestEngine()
		defer e.cancel()
		const key = "test:stopped"
		live := newControllableSession("saved")
		live.cancelTurnFn = func() error { return nil }
		session := e.sessions.GetOrCreateActive(key)
		session.SetAgentSessionID("saved", "stub")
		session.TryLock()
		state := &interactiveState{agentSession: live, busySession: session, laneKey: key, pendingUserInput: &pendingUserInput{}}
		state.setBackgroundState(true, 1)
		e.interactiveStates[key] = state
		if !e.stopInteractiveSession(key, nil, nil) || session.Busy() || state.pendingUserInput != nil {
			t.Fatal("turn not cancelled")
		}
		synctest.Wait()
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if !live.closeFinished.Load() || e.lookupInteractiveState(key) != nil {
			t.Fatal("gracefully stopped background task pinned its process")
		}
	})
}

func TestBackgroundIdle_ForegroundSwitchAndResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const key = "test:resume"
		p := &stubPlatformEngine{n: "test"}
		var starts []string
		agent := &controllableAgent{startSessionFn: func(_ context.Context, id string) (AgentSession, error) {
			starts = append(starts, id)
			s := newCUJAgentSession()
			s.id = "saved"
			if len(starts) == 1 {
				s.id = "saved-A"
				s.delayMs = 100
			}
			return s, nil
		}}
		e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
		e.SetBackgroundConfig(true, 3)
		defer e.cancel()
		send := func(text string) {
			reviewSend(e, p, key, "u", text)
			synctest.Wait()
		}
		send("A")
		send("/bg")
		time.Sleep(time.Second)
		synctest.Wait()
		if lane := e.sessions.LaneByID(key, 1); lane == nil || lane.Status != LaneStatusCompleted {
			t.Fatalf("background task did not finish: %+v", lane)
		}
		send("B")
		send("/fg 1")
		time.Sleep(16 * time.Minute)
		synctest.Wait()
		if e.lookupInteractiveState(key) == nil {
			t.Fatal("switch to foreground did not cancel the background timer")
		}
		if e.lookupInteractiveState(LaneKeyForID(key, 2)) != nil {
			t.Fatal("leaving an idle foreground did not schedule close")
		}
		send("/fg 2")
		send("continue B")
		if len(starts) != 3 || starts[2] != "saved" {
			t.Fatalf("agent starts = %q, expected a resume after idle close", starts)
		}
	})
}

func TestBackgroundIdle_ExplicitTimeoutAndReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestEngine()
		defer e.cancel()
		const key = "test:reload"
		state := &interactiveState{
			agentSession: newReviewRecordingSession("saved"),
			busySession:  &Session{AgentSessionID: "saved"},
		}
		state.setBackgroundState(true, 1)
		e.interactiveStates[key] = state
		e.scheduleAgentSessionIdleClose(key, state)
		e.SetAgentSessionIdleTimeout(0)
		synctest.Wait()
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if e.lookupInteractiveState(key) == nil {
			t.Fatal("explicit zero did not opt out of background cleanup")
		}
		e.SetAgentSessionIdleTimeout(time.Minute)
		synctest.Wait()
		e.ResetAgentSessionIdleTimeout()
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if e.lookupInteractiveState(key) == nil {
			t.Fatal("reload left the previous explicit timer active")
		}
		time.Sleep(13 * time.Minute)
		synctest.Wait()
		if e.lookupInteractiveState(key) != nil {
			t.Fatal("removing the project setting did not restore background cleanup")
		}
	})
}

func TestBackgroundIdle_UnsolicitedWorkKeepsProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestEngine()
		defer e.cancel()
		const key = "test:unsolicited"
		live := newReviewRecordingSession("saved")
		session := e.sessions.GetOrCreateActive(key)
		session.SetAgentSessionID("saved", "stub")
		state := &interactiveState{agentSession: live, busySession: session, platform: e.platforms[0]}
		state.setBackgroundState(true, 1)
		e.interactiveStates[key] = state
		e.startIdleUnsolicitedReader(state, session, e.sessions, key, "")
		live.events <- Event{Type: EventToolUse, ToolName: "Read"}
		synctest.Wait()
		time.Sleep(16 * time.Minute)
		synctest.Wait()
		if !live.Alive() {
			t.Fatal("process closed during an unsolicited turn")
		}
		live.events <- Event{Type: EventResult, Done: true, Content: "complete"}
		synctest.Wait()
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if live.Alive() {
			t.Fatal("unsolicited completion did not re-arm idle close")
		}
	})
}
