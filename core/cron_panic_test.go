package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type panickingCronPlatform struct{ stubCronReplyTargetPlatform }

func (*panickingCronPlatform) Send(context.Context, any, string) error {
	panic("test platform send panic")
}

type disconnectedCronPlatform struct{ stubCronReplyTargetPlatform }

func (*disconnectedCronPlatform) Send(context.Context, any, string) error {
	return errors.New("qq: not connected")
}

func TestCronSchedulerRecordsDisconnectedPlatformAsFailed(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	platform := &disconnectedCronPlatform{stubCronReplyTargetPlatform: stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "qq"}}}
	engine := NewEngine("test", &stubAgent{}, []Platform{platform}, "", LangEnglish)
	defer func() { _ = engine.Stop() }()
	scheduler := NewCronScheduler(store)
	scheduler.RegisterEngine("test", engine)
	completed := make(chan error, 1)
	scheduler.afterRun = func(_ string, runErr error) { completed <- runErr }
	job := &CronJob{ID: "disconnected-job", Project: "test", SessionKey: "qq:channel:user", Prompt: "work", Enabled: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.RunJobNow(job.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-completed:
		if err == nil || !strings.Contains(err.Error(), "cron start notification") || !strings.Contains(err.Error(), "qq: not connected") {
			t.Fatalf("run result = %v, want disconnected delivery failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected job did not finish")
	}
	stored := store.Get(job.ID)
	if stored == nil || stored.LastRun.IsZero() || !strings.Contains(stored.LastError, "qq: not connected") {
		t.Fatalf("persisted result = %+v, want disconnected delivery failure", stored)
	}
}

func TestCronSchedulerRecordsPanickingJobAndKeepsRunning(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	platform := &panickingCronPlatform{stubCronReplyTargetPlatform: stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "discord"}}}
	engine := NewEngine("test", &stubAgent{}, []Platform{platform}, "", LangEnglish)
	defer func() { _ = engine.Stop() }()
	scheduler := NewCronScheduler(store)
	scheduler.RegisterEngine("test", engine)
	completed := make(chan error, 2)
	scheduler.afterRun = func(_ string, runErr error) { completed <- runErr }
	job := &CronJob{ID: "panic-job", Project: "test", SessionKey: "discord:channel:user", CronExpr: "* * * * *", Prompt: "work", Enabled: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := scheduler.RunJobNow(job.ID); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-completed:
			if err == nil || !strings.Contains(err.Error(), "failed unexpectedly") {
				t.Fatalf("attempt %d result = %v, want friendly failure", attempt, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("attempt %d did not finish after platform panic", attempt)
		}
		stored := store.Get(job.ID)
		if stored == nil || stored.LastRun.IsZero() || !strings.Contains(stored.LastError, "failed unexpectedly") || strings.Contains(stored.LastError, "test platform send panic") {
			t.Fatalf("attempt %d persisted result = %+v, want friendly failure without panic detail", attempt, stored)
		}
	}
}

func TestCronSchedulerObserverPanicMarksJobFailed(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)
	scheduler.afterRun = func(string, error) { panic("test observer panic") }
	job := &CronJob{ID: "observer-panic", Project: "missing", SessionKey: "discord:channel:user", Enabled: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	scheduler.runJob(job, false)
	stored := store.Get(job.ID)
	if stored == nil || !strings.Contains(stored.LastError, "failed unexpectedly") || strings.Contains(stored.LastError, "test observer panic") {
		t.Fatalf("persisted result after observer panic = %+v, want friendly failure", stored)
	}
}
