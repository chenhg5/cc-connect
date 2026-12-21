package core

import (
	"testing"
	"time"
)

func TestCronScheduler_ManualBeforeStartAndAfterRestart(t *testing.T) {
	cs := newConcurrentCronTest(t)
	before, after := newCronDispatchGate(), newCronDispatchGate()
	addCronDispatchProbe(t, cs, "before", before)
	addCronDispatchProbe(t, cs, "after", after)
	t.Cleanup(cs.Stop)
	releaseBefore := releaseCronProbe(t, before)
	releaseAfter := releaseCronProbe(t, after)

	if err := cs.RunJobNow("before"); err != nil {
		t.Fatal(err)
	}
	waitForCronProbe(t, before.entered, "manual job did not start before Start")
	releaseBefore()
	waitForCronDispatchState(t, cs, "manual job did not finish before Start", func(d *cronDispatch) bool {
		return len(d.jobs) == 0
	})

	cs.Stop()
	cs.Stop()
	if err := cs.RunJobNow("after"); err == nil {
		t.Fatal("manual job was accepted after Stop before Start")
	}
	checkCronProbeNotStarted(t, after)
	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cs.RunJobNow("after"); err != nil {
		t.Fatal(err)
	}
	waitForCronProbe(t, after.entered, "manual job did not start after restarting")
	releaseAfter()
	waitForCronDispatchState(t, cs, "manual job did not finish after restarting", func(d *cronDispatch) bool {
		return len(d.jobs) == 0
	})
	cs.Stop()
	if err := cs.RunJobNow("after"); err == nil {
		t.Fatal("manual job was accepted after stopping the running scheduler")
	}
}

func TestCronScheduler_StopBeforeStartWaitsForResultWriteback(t *testing.T) {
	cs := newConcurrentCronTest(t)
	gate := newCronDispatchGate()
	addCronDispatchProbe(t, cs, "first", gate)
	release := releaseCronProbe(t, gate)
	writeback, permit := make(chan struct{}), make(chan struct{})
	cs.afterRun = func(string, error) {
		close(writeback)
		<-permit
	}
	if err := cs.RunJobNow("first"); err != nil {
		t.Fatal(err)
	}
	waitForCronProbe(t, gate.entered, "manual execution did not start")
	stopped := make(chan struct{})
	go func() {
		cs.Stop()
		close(stopped)
	}()
	t.Cleanup(func() {
		close(permit)
		release()
		waitForCronProbe(t, stopped, "Stop did not finish after writeback was released")
		waitForCronDispatchState(t, cs, "manual execution did not release its lease", func(d *cronDispatch) bool {
			return len(d.jobs) == 0
		})
	})

	select {
	case <-writeback:
	case <-stopped:
		t.Fatal("Stop returned before the admitted manual job began writing its result")
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not trigger writeback for the admitted manual job")
	}
	if job := cs.store.snapshot("first"); job.LastRun.IsZero() || job.LastError != "job interrupted by shutdown" {
		t.Fatalf("missing interrupted result: last run %v, error %q", job.LastRun, job.LastError)
	}
	select {
	case <-stopped:
		t.Fatal("Stop returned before the writeback callback finished")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-gate.exited:
		t.Fatal("manual executor returned before its gate was released")
	default:
	}
	t.Log("Stop waited while the manual job's writeback was blocked")
}
