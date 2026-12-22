package core

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type silentEmptyPlatform struct{ stubPlatformEngine }

func (p *silentEmptyPlatform) ReconstructReplyCtx(string) (any, error) { return "ctx", nil }

func TestExecuteHeartbeat_SilentEmptyResponse(t *testing.T) {
	for _, silent := range []bool{true, false} {
		p := &silentEmptyPlatform{stubPlatformEngine{n: "test"}}
		e := NewEngine("test", &resultAgent{session: newResultAgentSession("")}, []Platform{p}, "", LangEnglish)
		defer e.cancel()
		key := "test:heartbeat-empty"
		if err := e.ExecuteHeartbeat(key, "check", silent); err != nil {
			t.Fatal(err)
		}
		session := e.sessions.GetOrCreateActive(key)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if silent && session.HistoryLen() >= 1 && !session.Busy() {
				break
			}
			if !silent && session.HistoryLen() >= 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if session.Busy() {
			t.Fatal("heartbeat result did not complete")
		}
		messages := p.getSent()
		if silent {
			if len(messages) != 0 {
				t.Fatalf("silent heartbeat sent %v", messages)
			}
			for _, h := range session.GetHistory(10) {
				if h.Role == "assistant" && strings.TrimSpace(h.Content) == "NO_REPLY" {
					t.Fatalf("silent heartbeat persisted synthetic NO_REPLY: %+v", h)
				}
			}
			continue
		}
		if session.HistoryLen() < 2 {
			t.Fatal("heartbeat result did not complete")
		}
		if len(messages) < 2 || !strings.Contains(strings.ToLower(strings.Join(messages, " ")), "empty response") {
			t.Fatalf("visible heartbeat omitted empty response: %v", messages)
		}
	}
}

func TestExecuteCronJob_SilentEmptyResponse(t *testing.T) {
	for _, silent := range []bool{true, false} {
		store, err := NewCronStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		p := &stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "discord"}}
		e := NewEngine("test", &resultAgent{session: newResultAgentSession("")}, []Platform{p}, "", LangEnglish)
		defer e.cancel()
		e.cronScheduler = NewCronScheduler(store)
		job := &CronJob{ID: "empty", SessionKey: "discord:channel:user", Prompt: "check", Silent: &silent}
		if err := store.Add(job); err != nil {
			t.Fatal(err)
		}
		if err := e.ExecuteCronJob(job); err != nil {
			t.Fatal(err)
		}
		messages := p.getSent()
		if silent {
			if len(messages) != 0 {
				t.Fatalf("silent cron sent %v", messages)
			}
			for _, h := range e.sessions.GetOrCreateActive("discord:channel:user").GetHistory(10) {
				if h.Role == "assistant" && strings.TrimSpace(h.Content) == "NO_REPLY" {
					t.Fatalf("silent cron persisted synthetic NO_REPLY: %+v", h)
				}
			}
		}
		if !silent && (len(messages) < 2 || !strings.Contains(strings.ToLower(strings.Join(messages, " ")), "empty response")) {
			t.Fatalf("visible cron omitted empty response: %v", messages)
		}
	}
}

func TestExecuteCronJob_SilentMissingResultStillReturnsEmptyResponse(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	silent := true
	p := &stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "discord"}}
	e := NewEngine("test", &retryCronAgent{alwaysEmpty: true}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.cronScheduler = NewCronScheduler(store)
	job := &CronJob{ID: "crash", SessionKey: "discord:channel:user", Prompt: "check", Silent: &silent}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	err = e.ExecuteCronJob(job)
	if !errors.Is(err, ErrCronEmptyResponse) {
		t.Fatalf("ExecuteCronJob err = %v, want %v", err, ErrCronEmptyResponse)
	}
}
