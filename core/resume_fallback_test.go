package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRelayEventResumeFallbackVisibility(t *testing.T) {
	for _, answer := range []string{"answer", "NO_REPLY", ""} {
		t.Run("reply="+answer, func(t *testing.T) {
			e := newTestEngine()
			t.Cleanup(func() { _ = e.Stop() })
			s := newControllableSession("old")
			e.agent = &controllableAgent{nextSession: s}
			session := e.sessions.GetOrCreateActive("relay:source:test:chat")
			session.SetAgentSessionID("old", e.agent.Name())
			s.events <- Event{Type: EventError, Error: errors.New("resume rejected"), ResumeFailure: &ResumeFailure{SessionID: "old", RetryFresh: func() error {
				if session.GetAgentSessionID() != "" {
					t.Fatal("retained stale binding")
				}
				s.sessionID = "fresh"
				s.events <- Event{Type: EventResult, Content: answer, Done: true}
				return nil
			}}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var visible string
			got, err := e.handleRelay(ctx, "source", "test:chat:user", "hello", func(text string) { visible = text })
			if _, silent := resolveUnsolicitedReply(visible); err != nil || !strings.HasPrefix(got, e.i18n.T(MsgSessionResumeReset)+"\n\n") ||
				(answer == "answer" && got != visible) || (answer != "answer" && !silent && visible != "") {
				t.Fatalf("reply = %q visible = %q err = %v", got, visible, err)
			}
			if session.GetAgentSessionID() != "fresh" || !s.closeFinished.Load() {
				t.Fatal("fresh binding or relay cleanup missing")
			}
		})
	}
}

func TestInteractiveResumeFallbackStopDuringNotice(t *testing.T) {
	e := newTestEngine()
	t.Cleanup(func() { _ = e.Stop() })
	key := "test:chat:user"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID("old", e.agent.Name())
	gen, _ := session.TryLock()
	s := newControllableSession("")
	p := &stopOnResetPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	state := &interactiveState{agentSession: s, platform: p, replyCtx: "ctx", busySession: session}
	e.interactiveStates[key] = state
	p.onReset = func() {
		if !e.stopInteractiveSession(key, p, "ctx") {
			t.Fatal("stop was not accepted")
		}
		select {
		case <-s.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("stop did not close session")
		}
	}
	s.events <- Event{Type: EventError, Error: errors.New("resume rejected"), ResumeFailure: &ResumeFailure{SessionID: "old", RetryFresh: func() error {
		t.Fatal("replayed a stopped prompt")
		return nil
	}}}
	e.processInteractiveEvents(state, session, e.sessions, key, "m", time.Now(), nil, nil, "ctx", gen)
	if sent := p.getSent(); len(sent) != 1 || !strings.Contains(sent[0], "context") {
		t.Fatalf("stop did not win, sent = %q", sent)
	}
}

type stopOnResetPlatform struct {
	stubPlatformEngine
	onReset func()
}

func (p *stopOnResetPlatform) Send(ctx context.Context, target any, text string) error {
	err := p.stubPlatformEngine.Send(ctx, target, text)
	if strings.Contains(text, "context") {
		p.onReset()
	}
	return err
}

func TestClearFailedResumeRejectsStaleWriter(t *testing.T) {
	s := &Session{}
	s.SetAgentSessionID("old", "test")
	old, _ := s.TryLock()
	s.UnlockWithoutUpdate(old)
	current, _ := s.TryLock()
	defer s.UnlockWithoutUpdate(current)
	f := &ResumeFailure{SessionID: "old", RetryFresh: func() error { return nil }}
	if s.clearFailedResume(f, old) {
		t.Fatal("stale writer cleared the binding")
	}
	s.SetAgentSessionID("new", "test")
	if s.clearFailedResume(f, current) || s.GetAgentSessionID() != "new" {
		t.Fatal("late failure cleared a newer binding")
	}
}

func TestRelayResumeFallbackSkipsLateOrCancelledErrors(t *testing.T) {
	for _, mode := range []string{"late", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			e := newTestEngine()
			t.Cleanup(func() { _ = e.Stop() })
			s := newControllableSession("old")
			e.agent = &controllableAgent{nextSession: s}
			session := e.sessions.GetOrCreateActive("relay:source:test:chat")
			session.SetAgentSessionID("old", e.agent.Name())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if mode == "late" {
				s.events <- Event{Type: EventText, Content: "already running"}
			} else {
				cancel()
			}
			s.events <- Event{Type: EventError, Error: errors.New("resume rejected"), ResumeFailure: &ResumeFailure{SessionID: "old", RetryFresh: func() error {
				t.Fatal("replayed a late or cancelled prompt")
				return nil
			}}}
			if _, err := e.HandleRelay(ctx, "source", "test:chat:user", "hello"); err == nil || session.GetAgentSessionID() != "old" {
				t.Fatalf("expected original failure and binding, got %v, %q", err, session.GetAgentSessionID())
			}
		})
	}
}
