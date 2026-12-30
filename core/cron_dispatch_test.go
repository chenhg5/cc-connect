package core

import (
	"testing"
	"time"
)

func newConcurrentCronTest(t *testing.T) *CronScheduler {
	t.Helper()
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	cs.SetMaxConcurrent(2)
	return cs
}

func startCronDispatchTest(t *testing.T, cs *CronScheduler) {
	t.Helper()
	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cs.Stop)
}

func waitForCronDispatchState(t *testing.T, cs *CronScheduler, message string, ready func(*cronDispatch) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		cs.mu.RLock()
		ok := ready(cs.concurrent)
		cs.mu.RUnlock()
		if ok {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal(message)
		}
	}
}

func checkCronProbeNotStarted(t *testing.T, gate *cronDispatchGate) {
	t.Helper()
	select {
	case <-gate.entered:
		t.Fatal("queued execution started before it could be admitted")
	default:
	}
}

func TestCronScheduler_QueuesAtCapacity(t *testing.T) {
	cs := newConcurrentCronTest(t)
	a, b, c := newCronDispatchGate(), newCronDispatchGate(), newCronDispatchGate()
	addCronDispatchProbe(t, cs, "first", a)
	addCronDispatchProbe(t, cs, "second", b)
	addCronDispatchProbe(t, cs, "third", c)
	startCronDispatchTest(t, cs)
	releaseA := releaseCronProbe(t, a)
	releaseCronProbe(t, b)
	releaseCronProbe(t, c)

	makeCronProbeDue(cs, "first")
	makeCronProbeDue(cs, "second")
	waitForCronProbe(t, a.entered, "first did not start")
	waitForCronProbe(t, b.entered, "second did not start")

	makeCronProbeDue(cs, "third")
	waitForCronDispatchState(t, cs, "third did not queue at capacity", func(d *cronDispatch) bool {
		return d.active == 2 && len(d.queue) == 1
	})
	checkCronProbeNotStarted(t, c)
	releaseA()
	waitForCronProbe(t, c.entered, "queued job was not dispatched after capacity freed")
}

func TestCronScheduler_SkipsDuplicateScheduledAndManualTriggers(t *testing.T) {
	cs := newConcurrentCronTest(t)
	gate := newCronDispatchGate()
	addCronDispatchProbe(t, cs, "first", gate)
	release := releaseCronProbe(t, gate)
	if err := cs.RunJobNow("first"); err != nil {
		t.Fatal(err)
	}
	waitForCronProbe(t, gate.entered, "manual job did not start")

	// Force another due tick through the regular dispatch path and observe
	// that the entry advanced while the first run remained in flight.
	cs.mu.Lock()
	due := time.Now().Add(-time.Second)
	cs.entries["first"].nextRun = due
	cs.mu.Unlock()
	cs.fireDueJobs()
	if err := cs.RunJobNow("first"); err != nil {
		t.Fatal(err)
	}
	cs.mu.RLock()
	active, jobs, queued := cs.concurrent.active, len(cs.concurrent.jobs), len(cs.concurrent.queue)
	advanced := cs.entries["first"].prevRun.Equal(due)
	cs.mu.RUnlock()
	if !advanced || active != 1 || jobs != 1 || queued != 0 {
		t.Fatalf("duplicate dispatch state: advanced=%v active=%d jobs=%d queued=%d", advanced, active, jobs, queued)
	}
	release()
	waitForCronDispatchState(t, cs, "completed job retained its lease", func(d *cronDispatch) bool {
		return d.active == 0 && len(d.jobs) == 0
	})
}

type cronSequencePlatform struct {
	stubPlatformEngine
	gates chan *cronDispatchGate
}

func (p *cronSequencePlatform) ReconstructReplyCtx(key string) (any, error) {
	return (<-p.gates).ReconstructReplyCtx(key)
}

func TestCronScheduler_SameResolvedSessionDoesNotConsumeOtherCapacity(t *testing.T) {
	cs := newConcurrentCronTest(t)
	a, b, c := newCronDispatchGate(), newCronDispatchGate(), newCronDispatchGate()
	platform := &cronSequencePlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, gates: make(chan *cronDispatchGate, 2)}
	platform.gates <- a
	platform.gates <- b
	close(platform.gates)
	engine := NewEngine("shared", &stubAgent{}, []Platform{platform}, "", LangEnglish)
	t.Cleanup(engine.cancel)
	cs.RegisterEngine("shared", engine)
	// Both raw keys resolve to the same project session.
	for _, job := range []*CronJob{
		{ID: "first", Project: "shared", SessionKey: "test:room:actor"},
		{ID: "second", Project: "shared", SessionKey: "workspace:test:room:actor"},
	} {
		job.Enabled, job.Mute, job.CronExpr, job.Prompt = true, true, "0 0 1 1 *", "dispatch probe"
		if err := cs.AddJob(job); err != nil {
			t.Fatal(err)
		}
	}
	addCronDispatchProbe(t, cs, "independent", c)
	startCronDispatchTest(t, cs)
	releaseA := releaseCronProbe(t, a)
	releaseCronProbe(t, b)
	releaseCronProbe(t, c)

	makeCronProbeDue(cs, "first")
	waitForCronProbe(t, a.entered, "first did not start")
	makeCronProbeDue(cs, "second")
	waitForCronDispatchState(t, cs, "same-session job did not queue", func(d *cronDispatch) bool {
		return d.active == 1 && len(d.queue) == 1
	})
	checkCronProbeNotStarted(t, b)

	makeCronProbeDue(cs, "independent")
	waitForCronProbe(t, c.entered, "same-session waiter blocked the independent job")
	checkCronProbeNotStarted(t, b)
	releaseA()
	waitForCronProbe(t, b.entered, "same-session job did not start after its predecessor returned")
}

func TestCronScheduler_ConcurrentStopKeepsActiveLeasesAndClearsQueue(t *testing.T) {
	cs := newConcurrentCronTest(t)
	a, b, c := newCronDispatchGate(), newCronDispatchGate(), newCronDispatchGate()
	addCronDispatchProbe(t, cs, "first", a)
	addCronDispatchProbe(t, cs, "second", b)
	addCronDispatchProbe(t, cs, "third", c)
	startCronDispatchTest(t, cs)
	releaseA := releaseCronProbe(t, a)
	releaseCronProbe(t, b)
	releaseCronProbe(t, c)

	makeCronProbeDue(cs, "first")
	makeCronProbeDue(cs, "second")
	waitForCronProbe(t, a.entered, "first did not start")
	waitForCronProbe(t, b.entered, "second did not start")
	makeCronProbeDue(cs, "third")
	waitForCronDispatchState(t, cs, "third did not reach the queue", func(d *cronDispatch) bool {
		return d.active == 2 && len(d.queue) == 1
	})

	stopped := make(chan struct{})
	go func() {
		cs.Stop()
		close(stopped)
	}()
	waitForCronProbe(t, stopped, "Stop waited for gated executions")
	waitForCronDispatchState(t, cs, "queued job did not leave on shutdown", func(d *cronDispatch) bool {
		return d.active == 2 && len(d.queue) == 0 && len(d.jobs) == 2
	})
	checkCronProbeNotStarted(t, c)
	first := cs.store.snapshot("first")
	if first.LastRun.IsZero() || first.LastError != "job interrupted by shutdown" {
		t.Fatalf("wrong shutdown result: %v, %q", first.LastRun, first.LastError)
	}
	if third := cs.store.snapshot("third"); !third.LastRun.IsZero() {
		t.Fatal("queued job wrote a result without running")
	}

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	makeCronProbeDue(cs, "third")
	waitForCronDispatchState(t, cs, "restart forgot the capacity held by old executions", func(d *cronDispatch) bool {
		return d.active == 2 && len(d.queue) == 1
	})
	releaseA()
	waitForCronProbe(t, c.entered, "restarted scheduler did not reuse capacity after execution finished")
	afterRelease := cs.store.snapshot("first")
	if !afterRelease.LastRun.Equal(first.LastRun) || afterRelease.LastError != first.LastError {
		t.Fatal("late execution result overwrote the recorded interruption")
	}
}

func TestCronScheduler_TimeoutResultIsFinalWhileExecutorDrains(t *testing.T) {
	cs := newConcurrentCronTest(t)
	gate := newCronDispatchGate()
	addCronDispatchProbe(t, cs, "first", gate)
	release := releaseCronProbe(t, gate)
	job := cs.store.snapshot("first")
	resultWritten := make(chan (<-chan struct{}), 1)
	go func() {
		timeout := func() time.Duration { return 20 * time.Millisecond }
		resultWritten <- cs.runCronResult(job, false, cs.quit, timeout, func(*CronJob) error {
			close(gate.entered)
			<-gate.release
			return nil
		})
	}()
	waitForCronProbe(t, gate.entered, "executor did not start")
	var finished <-chan struct{}
	select {
	case finished = <-resultWritten:
	case <-time.After(5 * time.Second):
		t.Fatal("executor did not write timeout result")
	}
	before := cs.store.snapshot(job.ID)
	if before.LastRun.IsZero() || before.LastError != "job timed out after 20ms" {
		t.Fatalf("unexpected timeout result: %v, %q", before.LastRun, before.LastError)
	}
	release()
	waitForCronProbe(t, finished, "executor did not return after release")
	after := cs.store.snapshot(job.ID)
	if !after.LastRun.Equal(before.LastRun) || after.LastError != before.LastError {
		t.Fatal("late completion overwrote the timeout result")
	}
}
