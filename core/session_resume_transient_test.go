package core

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestTransientResumeFailure_PreservesSessionID(t *testing.T) {
	e := newTestEngine()
	t.Cleanup(func() { _ = e.Stop() })

	var calls []string
	e.agent = &controllableAgent{
		startSessionFn: func(_ context.Context, sessionID string) (AgentSession, error) {
			calls = append(calls, sessionID)
			return nil, fmt.Errorf("resume timed out: %w", ErrSessionResumeTransient)
		},
	}

	const key = "test:chat:user"
	const savedID = "saved-session-123"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID(savedID, e.agent.Name())
	p := &stubPlatformEngine{n: "test"}

	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, key, key)
	if state == nil || state.agentSession != nil || !errors.Is(state.startErr, ErrSessionResumeTransient) {
		t.Fatalf("expected placeholder state with transient startErr, got %+v", state)
	}
	if len(calls) != 1 || calls[0] != savedID {
		t.Fatalf("expected single resume attempt with %q and no fresh fallback, got calls=%v", savedID, calls)
	}
	if got := session.GetAgentSessionID(); got != savedID {
		t.Fatalf("expected saved session ID %q preserved, got %q", savedID, got)
	}
}

func TestPermanentResumeFailure_StillFallsBackToFreshSession(t *testing.T) {
	e := newTestEngine()
	t.Cleanup(func() { _ = e.Stop() })

	var calls []string
	fresh := newControllableSession("fresh-session-456")
	e.agent = &controllableAgent{
		startSessionFn: func(_ context.Context, sessionID string) (AgentSession, error) {
			calls = append(calls, sessionID)
			if sessionID != "" {
				return nil, errors.New("session not found")
			}
			return fresh, nil
		},
	}

	const key = "test:chat:user"
	const savedID = "stale-session-123"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID(savedID, e.agent.Name())
	p := &stubPlatformEngine{n: "test"}

	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, key, key)
	if state == nil || state.agentSession == nil {
		t.Fatalf("expected fresh fallback session, got %+v", state)
	}
	if len(calls) != 2 || calls[0] != savedID || calls[1] != "" {
		t.Fatalf("expected [resume, fresh] calls, got %v", calls)
	}
	if got := session.GetAgentSessionID(); got != "fresh-session-456" {
		t.Fatalf("expected fresh session ID %q persisted after fallback, got %q", "fresh-session-456", got)
	}
}

func TestRelayTransientResumeFailure_PreservesSessionID(t *testing.T) {
	e := newTestEngine()
	t.Cleanup(func() { _ = e.Stop() })

	var calls []string
	e.agent = &controllableAgent{
		startSessionFn: func(_ context.Context, sessionID string) (AgentSession, error) {
			calls = append(calls, sessionID)
			return nil, fmt.Errorf("relay resume timed out: %w", context.DeadlineExceeded)
		},
	}

	const relayKey = "relay:source:test:chat"
	const savedID = "relay-saved-789"
	session := e.sessions.GetOrCreateActive(relayKey)
	session.SetAgentSessionID(savedID, e.agent.Name())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := e.handleRelay(ctx, "source", "test:chat:user", "hello", nil)
	if err == nil {
		t.Fatal("expected relay error on transient resume failure")
	}
	if len(calls) != 1 || calls[0] != savedID {
		t.Fatalf("expected single relay resume attempt with %q and no fresh fallback, got calls=%v", savedID, calls)
	}
	if got := session.GetAgentSessionID(); got != savedID {
		t.Fatalf("expected relay saved session ID %q preserved, got %q", savedID, got)
	}
}
