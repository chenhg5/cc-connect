package core

import (
	"fmt"
	"log/slog"
	"slices"
	"sync"
)

// cronTarget is resolved before claiming capacity. Reuse targets are tied to
// their actual session manager and lane, even across aliases of a stored key.
type cronTarget struct {
	platform     Platform
	sessionKey   string
	agent        Agent
	sessions     *SessionManager
	workspaceDir string
	lane         *Lane
	newSession   bool
}

type cronLane struct {
	sessions *SessionManager
	key      string
}

type cronDispatchRequest struct {
	ready   chan struct{}
	quit    <-chan struct{}
	lane    cronLane
	granted bool
}

// cronDispatch is protected by CronScheduler.mu. It allows at most one
// pending or active run per job. Active jobs retain their lease through
// timeout and shutdown until execution has returned.
type cronDispatch struct {
	limit  int
	active int
	jobs   map[string]struct{}
	lanes  map[cronLane]struct{}
	queue  []*cronDispatchRequest
	writes *sync.WaitGroup
}

// SetMaxConcurrent enables parallel cron dispatch for limits above one.
// Configure it before using the scheduler.
func (cs *CronScheduler) SetMaxConcurrent(limit int) {
	if limit <= 1 {
		cs.concurrent = nil
		return
	}
	cs.concurrent = &cronDispatch{
		limit:  limit,
		jobs:   make(map[string]struct{}),
		lanes:  make(map[cronLane]struct{}),
		writes: &sync.WaitGroup{},
	}
	cs.quit = make(chan struct{})
}

func cronDispatchStopped(quit <-chan struct{}) bool {
	select {
	case <-quit:
		return true
	default:
		return false
	}
}

func (cs *CronScheduler) queueCronRun(job *CronJob, manual bool) error {
	if !manual && !job.Enabled {
		return nil
	}
	cs.mu.Lock()
	dispatch, quit := cs.concurrent, cs.quit
	_, duplicate := dispatch.jobs[job.ID]
	stopped := cronDispatchStopped(quit)
	if !duplicate && !stopped {
		dispatch.jobs[job.ID] = struct{}{}
	}
	engine := cs.engines[job.Project]
	cs.mu.Unlock()
	if stopped {
		slog.Info("cron: dispatch skipped during shutdown", "id", job.ID, "manual", manual)
		return ErrCronSchedulerStopped
	}
	if duplicate {
		slog.Info("cron: duplicate trigger skipped", "id", job.ID, "manual", manual)
		return nil
	}
	go cs.dispatchCronRun(job, manual, engine, quit)
	return nil
}

func (cs *CronScheduler) dispatchCronRun(job *CronJob, manual bool, engine *Engine, quit <-chan struct{}) {
	var request *cronDispatchRequest
	defer func() {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		dispatch := cs.concurrent
		delete(dispatch.jobs, job.ID)
		dispatch.release(request)
		dispatch.grant()
	}()

	target, err := cs.prepareCronTarget(job, engine)
	for {
		var queued, admitted bool
		request, queued, admitted = cs.awaitCronTurn(job.ID, manual, target.dispatchLane(), quit)
		if !admitted || cronDispatchStopped(quit) {
			return
		}
		if !queued || target == nil || target.sessions == nil {
			break
		}
		// A foreground switch or a reaped workspace may have changed the
		// target while this job was waiting. Use the current target and
		// relinquish admission if it now belongs to a different lane.
		target, err = cs.prepareCronTarget(job, engine)
		if target.dispatchLane() == request.lane {
			break
		}
		cs.mu.Lock()
		cs.concurrent.release(request)
		cs.concurrent.grant()
		cs.mu.Unlock()
		request = nil
	}

	if !manual {
		current := cs.store.snapshot(job.ID)
		if current == nil || !current.Enabled {
			return
		}
	}

	cs.mu.Lock()
	if cronDispatchStopped(quit) {
		cs.mu.Unlock()
		return
	}
	writes := cs.concurrent.writes
	writes.Add(1)
	cs.mu.Unlock()

	var finished <-chan struct{}
	if err != nil {
		cs.finishRun(job.ID, err)
		slog.Error("cron: could not prepare run", "id", job.ID, "manual", manual, "error", err)
	} else {
		finished = cs.runCronResult(job, manual, quit, job.ExecutionTimeout, func(attempt *CronJob) error {
			return engine.executeCronJob(attempt, target)
		})
	}
	writes.Done()
	if finished != nil {
		// The scheduler can stop after writing the result, but a restarted
		// scheduler still observes this job, lane and slot as occupied.
		<-finished
	}
}

func (cs *CronScheduler) awaitCronTurn(id string, manual bool, lane cronLane, quit <-chan struct{}) (*cronDispatchRequest, bool, bool) {
	request := &cronDispatchRequest{ready: make(chan struct{}), quit: quit, lane: lane}
	cs.mu.Lock()
	if cronDispatchStopped(quit) {
		cs.mu.Unlock()
		slog.Info("cron: queued run canceled by shutdown", "id", id, "manual", manual)
		return nil, false, false
	}
	dispatch := cs.concurrent
	dispatch.queue = append(dispatch.queue, request)
	dispatch.grant()
	queued := !request.granted
	cs.mu.Unlock()
	if queued {
		slog.Info("cron: waiting for capacity or session", "id", id, "manual", manual)
	}
	select {
	case <-request.ready:
		return request, queued, true
	case <-quit:
		slog.Info("cron: queued run canceled by shutdown", "id", id, "manual", manual)
		return request, queued, false
	}
}

func (target *cronTarget) dispatchLane() cronLane {
	if target == nil || target.lane == nil {
		return cronLane{}
	}
	return cronLane{sessions: target.sessions, key: target.lane.Key}
}

func (cs *CronScheduler) prepareCronTarget(job *CronJob, engine *Engine) (*cronTarget, error) {
	if engine == nil {
		return nil, fmt.Errorf("%w: %q", ErrCronProjectNotFound, job.Project)
	}
	if engine.shutdownAdmissionClosed() {
		return nil, fmt.Errorf("cron job %q rejected: engine shutting down", job.ID)
	}
	platform, sessionKey, err := engine.cronPlatform(job.SessionKey)
	if err != nil {
		return nil, err
	}
	target := &cronTarget{platform: platform, sessionKey: sessionKey}
	if !job.IsShellJob() {
		target.agent, target.sessions, target.workspaceDir = engine.cronWorkspace(platform, sessionKey, job.WorkDir)
		target.newSession = cs.UsesNewSession(job)
		if !target.newSession {
			target.lane = target.sessions.ForegroundLane(sessionKey)
		}
	}
	return target, nil
}

func (d *cronDispatch) grant() {
	for d.active < d.limit {
		i := slices.IndexFunc(d.queue, func(r *cronDispatchRequest) bool {
			_, laneBusy := d.lanes[r.lane]
			return !laneBusy && !cronDispatchStopped(r.quit)
		})
		if i < 0 {
			return
		}
		r := d.queue[i]
		d.queue = slices.Delete(d.queue, i, i+1)
		d.active++
		if r.lane.sessions != nil {
			d.lanes[r.lane] = struct{}{}
		}
		r.granted = true
		close(r.ready)
	}
}

func (d *cronDispatch) release(r *cronDispatchRequest) {
	if r == nil {
		return
	}
	if r.granted {
		d.active--
		delete(d.lanes, r.lane)
	} else {
		d.queue = slices.DeleteFunc(d.queue, func(waiting *cronDispatchRequest) bool { return waiting == r })
	}
}
