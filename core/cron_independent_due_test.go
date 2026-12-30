package core

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// cronDispatchGate observes the real execution path before any external I/O.
type cronDispatchGate struct {
	stubPlatformEngine
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
}

func (p *cronDispatchGate) ReconstructReplyCtx(string) (any, error) {
	close(p.entered)
	<-p.release
	close(p.exited)
	return nil, errors.New("end synthetic dispatch probe")
}

func newCronDispatchGate() *cronDispatchGate {
	return &cronDispatchGate{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
		exited:             make(chan struct{}),
	}
}

func addCronDispatchProbe(t *testing.T, cs *CronScheduler, id string, gate *cronDispatchGate) {
	t.Helper()
	engine := NewEngine(id, &stubAgent{}, []Platform{gate}, "", LangEnglish)
	t.Cleanup(engine.cancel)
	cs.RegisterEngine(id, engine)
	job := &CronJob{
		ID:         id,
		Project:    id,
		SessionKey: "test:synthetic-" + id + ":actor",
		CronExpr:   "0 0 1 1 *",
		Prompt:     "dispatch probe",
		Enabled:    true,
		Mute:       true,
	}
	if err := cs.AddJob(job); err != nil {
		t.Fatal(err)
	}
}

func makeCronProbeDue(cs *CronScheduler, id string) {
	cs.mu.Lock()
	cs.entries[id].nextRun = time.Now().Add(-time.Second)
	cs.mu.Unlock()
	cs.signalWakeUp()
}

func waitForCronProbe(t *testing.T, done <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(message)
	}
}

func TestCronScheduler_IndependentDueJobStartsWhileFirstIsRunning(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	if configurable, ok := any(cs).(interface{ SetMaxConcurrent(int) }); ok {
		configurable.SetMaxConcurrent(2)
	}
	first := newCronDispatchGate()
	second := newCronDispatchGate()
	close(second.release)
	addCronDispatchProbe(t, cs, "first", first)
	addCronDispatchProbe(t, cs, "second", second)

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	var releaseFirst sync.Once
	t.Cleanup(func() {
		releaseFirst.Do(func() { close(first.release) })
		cs.Stop()
	})

	makeCronProbeDue(cs, "first")
	waitForCronProbe(t, first.entered, "first due job never entered the dispatch gate")

	makeCronProbeDue(cs, "second")
	select {
	case <-second.entered:
		select {
		case <-first.exited:
			t.Fatal("first job left its gate before the second started")
		default:
		}
		t.Log("second due job entered while the first job was still gated")
		return
	case <-time.After(time.Second):
		releaseFirst.Do(func() { close(first.release) })
	}

	waitForCronProbe(t, second.entered, "second due job never started, even after opening the first job's gate")
	t.Fatal("second due job started only after the first job's gate was opened")
}

func TestCronScheduler_StopReturnsWhileExecutionIsStillGated(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	gate := newCronDispatchGate()
	addCronDispatchProbe(t, cs, "gated", gate)

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	t.Cleanup(func() {
		release.Do(func() { close(gate.release) })
		cs.Stop()
	})

	makeCronProbeDue(cs, "gated")
	waitForCronProbe(t, gate.entered, "due job never entered the dispatch gate")
	stopped := make(chan struct{})
	go func() {
		cs.Stop()
		close(stopped)
	}()
	waitForCronProbe(t, stopped, "scheduler did not stop while the execution gate was held")
	select {
	case <-gate.exited:
		t.Fatal("execution exited before the test opened its gate")
	default:
		t.Log("scheduler Stop returned while the engine call was still gated")
	}
	release.Do(func() { close(gate.release) })
	waitForCronProbe(t, gate.exited, "execution did not leave the gate after release")
}

func releaseCronProbe(t *testing.T, gate *cronDispatchGate) func() {
	t.Helper()
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	t.Cleanup(release)
	return release
}

func TestCronScheduler_DefaultLimitKeepsSerialDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit bool
	}{
		{name: "omitted"},
		{name: "one", explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewCronStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cs := NewCronScheduler(store)
			if tc.explicit {
				if configurable, ok := any(cs).(interface{ SetMaxConcurrent(int) }); ok {
					configurable.SetMaxConcurrent(1)
				} else {
					t.Log("baseline has no setting; checking its serial path")
				}
			}
			a, b := newCronDispatchGate(), newCronDispatchGate()
			addCronDispatchProbe(t, cs, "first", a)
			addCronDispatchProbe(t, cs, "second", b)
			done := make(chan struct{})
			cs.afterRun = func(id string, _ error) {
				if id == "second" {
					close(done)
				}
			}
			if err := cs.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cs.Stop)
			releaseA := releaseCronProbe(t, a)
			releaseB := releaseCronProbe(t, b)

			makeCronProbeDue(cs, "first")
			waitForCronProbe(t, a.entered, "first due job never started")
			makeCronProbeDue(cs, "second")
			select {
			case <-b.entered:
				t.Fatal("second due job started while the first job was still gated")
			case <-time.After(150 * time.Millisecond):
			}
			releaseA()
			waitForCronProbe(t, b.entered, "second due job did not start after the first was released")
			releaseB()
			waitForCronProbe(t, done, "second due job did not write its result")
			t.Log("second due job started after the first was released")
		})
	}
}

// The default path hands off the live store job. An edit after lookup and
// before reading the job must remain visible at that handoff.
func TestCronScheduler_DefaultDueDispatchObservesEditAfterLookup(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	addCronDispatchProbe(t, cs, "first", newCronDispatchGate())
	called := false
	cs.dispatchJob = func(job *CronJob, manual bool) {
		called = true
		if manual || !store.Update(job.ID, "prompt", "edited prompt") {
			t.Fatal("could not edit the due job at dispatch")
		}
		if job.Prompt != "edited prompt" {
			t.Fatalf("due job prompt = %q, want edit made after lookup", job.Prompt)
		}
	}
	makeCronProbeDue(cs, "first")
	cs.fireDueJobs()
	if !called {
		t.Fatal("due job did not reach dispatch")
	}
}
