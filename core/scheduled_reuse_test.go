package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestScheduledReuse_WaitsForBusySession(t *testing.T) {
	const key = "test:chat:user"
	for _, tc := range []struct {
		name string
		run  func(*Engine) error
	}{
		{"cron", func(e *Engine) error {
			return e.ExecuteCronJob(&CronJob{ID: "scheduled", SessionKey: key, Prompt: "check", SessionMode: "reuse"})
		}},
		{"timer", func(e *Engine) error {
			return e.ExecuteTimerJob(&TimerJob{ID: "scheduled", SessionKey: key, Prompt: "check", SessionMode: "reuse"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &silentEmptyPlatform{stubPlatformEngine{n: "test"}}
			e := NewEngine("test", &resultAgent{session: newResultAgentSession("scheduled result")}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })

			session := e.sessions.GetOrCreateActive(key)
			gen, locked := session.TryLock()
			if !locked {
				t.Fatal("failed to hold the session busy")
			}
			done := make(chan error, 1)
			go func() { done <- tc.run(e) }()
			if got := waitForPlatformSend(&p.stubPlatformEngine, 1, time.Second); len(got) != 1 {
				t.Fatalf("expected one start notice, got %q", got)
			}
			select {
			case err := <-done:
				session.Unlock(gen)
				t.Fatalf("job completed while the target was busy: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			session.Unlock(gen)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("job did not complete after the target became idle")
			}
			if got := p.getSent(); len(got) != 2 || !strings.Contains(got[1], "scheduled result") {
				t.Fatalf("expected one start notice and one result, got %q", got)
			}
		})
	}
}

func TestScheduledReuse_StopsWaiting(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			const key = "test:chat:user"
			sm := NewSessionManager("")
			session := sm.GetOrCreateActive(key)
			gen, locked := session.TryLock()
			if !locked {
				t.Fatal("failed to hold the session busy")
			}
			defer session.Unlock(gen)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if canceled {
				go func() {
					time.Sleep(100 * time.Millisecond)
					cancel()
				}()
			}
			start := time.Now()
			_, _, _, err := sm.lockScheduledForeground(ctx, key)
			elapsed := time.Since(start)
			if canceled {
				if !errors.Is(err, context.Canceled) || elapsed != 100*time.Millisecond {
					t.Fatalf("canceled admission returned %v after %v", err, elapsed)
				}
			} else if err == nil || !strings.Contains(err.Error(), "is busy") || elapsed != 5*time.Second {
				t.Fatalf("busy admission returned %v after %v", err, elapsed)
			}
			if !session.ownsBusyLock(gen) {
				t.Fatal("waiting job released the existing turn's lock")
			}
		})
	}
}
