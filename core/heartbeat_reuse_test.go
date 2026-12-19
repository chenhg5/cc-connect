package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestHeartbeatScheduler_BusyReuse(t *testing.T) {
	for _, tc := range []struct {
		name         string
		onlyWhenIdle bool
		stop         bool
	}{
		{name: "waits and delivers"},
		{name: "idle only skips", onlyWhenIdle: true},
		{name: "stop cancels wait", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const key = "test:chat:user"
				p := &silentEmptyPlatform{stubPlatformEngine{n: "test"}}
				agentSession := newResultAgentSession("heartbeat result")
				e := NewEngine("test", &resultAgent{session: agentSession}, []Platform{p}, "", LangEnglish)
				defer func() { _ = e.Stop() }()
				hs := NewHeartbeatScheduler("")
				defer hs.Stop()
				hs.Register("test", HeartbeatConfig{
					Enabled: true, SessionKey: key, Prompt: "check", OnlyWhenIdle: tc.onlyWhenIdle,
				}, e, "")

				session := e.sessions.GetOrCreateActive(key)
				gen, locked := session.TryLock()
				if !locked {
					t.Fatal("failed to hold the session busy")
				}
				defer session.Unlock(gen)
				if !hs.TriggerNow("test") {
					t.Fatal("failed to trigger heartbeat")
				}
				synctest.Wait()

				if tc.onlyWhenIdle {
					status := hs.Status("test")
					if status.SkippedBusy != 1 || status.RunCount != 0 || len(p.getSent()) != 0 {
						t.Fatalf("idle-only heartbeat ran while busy: %+v, messages %q", status, p.getSent())
					}
					return
				}
				if status := hs.Status("test"); status.RunCount != 0 {
					t.Fatalf("heartbeat completed while the session was busy: %s", status.LastError)
				}
				if got := p.getSent(); len(got) != 1 || got[0] != "💓 heartbeat" {
					t.Fatalf("expected just a start notice while busy, got %q", got)
				}
				if tc.stop {
					hs.Stop()
					synctest.Wait()
					status := hs.Status("test")
					if status.RunCount != 1 || status.ErrorCount != 1 || !strings.Contains(status.LastError, "shutdown") {
						t.Fatalf("scheduler stop did not cancel waiting heartbeat: %+v", status)
					}
				}
				if !session.ownsBusyLock(gen) {
					t.Fatal("heartbeat released the existing turn's lock")
				}
				session.Unlock(gen)
				time.Sleep(50 * time.Millisecond)
				synctest.Wait()

				got := p.getSent()
				if tc.stop {
					if len(got) != 1 || len(agentSession.sentPrompts) != 0 {
						t.Fatalf("heartbeat ran after scheduler stop: %q", got)
					}
					return
				}
				if len(got) != 2 || !strings.Contains(got[1], "heartbeat result") || len(agentSession.sentPrompts) != 1 {
					t.Fatalf("expected one agent run and one result after the start notice, got %q", got)
				}
				if status := hs.Status("test"); status.RunCount != 1 || status.ErrorCount != 0 {
					t.Fatalf("heartbeat did not complete successfully: %+v", status)
				}
			})
		})
	}
}

func TestExecuteHeartbeat_BusyWaitStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
		want time.Duration
	}{
		{name: "wait limit", want: 5 * time.Second},
		{name: "engine shutdown", stop: true, want: 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const key = "test:chat:user"
				p := &silentEmptyPlatform{stubPlatformEngine{n: "test"}}
				e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
				if !tc.stop {
					defer func() { _ = e.Stop() }()
				}
				session := e.sessions.GetOrCreateActive(key)
				gen, locked := session.TryLock()
				if !locked {
					t.Fatal("failed to hold the session busy")
				}
				defer session.Unlock(gen)
				if tc.stop {
					stopped := make(chan struct{})
					defer func() { <-stopped }()
					go func() {
						defer close(stopped)
						time.Sleep(tc.want)
						_ = e.Stop()
					}()
				}
				start := time.Now()
				err := e.ExecuteHeartbeat(key, "check", true)
				if elapsed := time.Since(start); err == nil || elapsed != tc.want {
					t.Fatalf("busy heartbeat returned %v after %v, want an error after %v", err, elapsed, tc.want)
				}
				if tc.stop && !errors.Is(err, context.Canceled) {
					t.Fatalf("expected engine cancellation, got %v", err)
				}
				if !tc.stop && !strings.Contains(err.Error(), "is busy") {
					t.Fatalf("expected a busy error, got %v", err)
				}
				if !session.ownsBusyLock(gen) || len(p.getSent()) != 0 {
					t.Fatal("waiting heartbeat released the existing lock or sent a message")
				}
			})
		})
	}
}
