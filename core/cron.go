package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

// CronJob represents a persisted scheduled task.
type CronJob struct {
	ID          string    `json:"id"`
	Project     string    `json:"project"`
	SessionKey  string    `json:"session_key"`
	CronExpr    string    `json:"cron_expr"`
	Prompt      string    `json:"prompt"`
	Exec        string    `json:"exec,omitempty"`     // shell command; mutually exclusive with Prompt
	WorkDir     string    `json:"work_dir,omitempty"` // working directory for exec; empty = agent work_dir
	Description string    `json:"description"`
	Enabled     bool      `json:"enabled"`
	Silent      *bool     `json:"silent,omitempty"`       // suppress start notification; nil = use global default
	Mute        bool      `json:"mute,omitempty"`         // suppress ALL messages (start + result); job runs silently
	SessionMode string    `json:"session_mode,omitempty"` // "" = use global default; "reuse" = share active session; "new_per_run" = fresh session each run
	Mode        string    `json:"mode,omitempty"`         // permission mode override for this job; "" = use project default
	TimeoutMins *int      `json:"timeout_mins,omitempty"` // nil = default 30m wait; 0 = no limit; >0 = minutes
	CreatedAt   time.Time `json:"created_at"`
	LastRun     time.Time `json:"last_run,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
}

// IsShellJob returns true if the job runs a shell command directly.
func (j *CronJob) IsShellJob() bool {
	return j.Exec != ""
}

const defaultCronJobTimeout = 30 * time.Minute

var (
	ErrCronJobNotFound     = errors.New("cron job not found")
	ErrCronProjectNotFound = errors.New("cron project not found")
	// ErrCronEmptyResponse identifies an agent turn without an assistant
	// history entry; only this outcome is eligible for one retry.
	ErrCronEmptyResponse = errors.New("produced an empty response")
)

// ExecutionTimeout returns how long the scheduler waits for the job goroutine to finish.
// nil TimeoutMins uses 30 minutes. *TimeoutMins == 0 means wait without a time limit.
// *TimeoutMins > 0 means that many minutes.
func (j *CronJob) ExecutionTimeout() time.Duration {
	if j.TimeoutMins == nil {
		return defaultCronJobTimeout
	}
	if *j.TimeoutMins <= 0 {
		return 0
	}
	return time.Duration(*j.TimeoutMins) * time.Minute
}

// UsesNewSessionPerRun reports whether each cron run should use a new engine session
// instead of reusing the active session for the session_key.
func (j *CronJob) UsesNewSessionPerRun() bool {
	return NormalizeCronSessionMode(j.SessionMode) == "new_per_run"
}

// NormalizeCronSessionMode maps CLI/API aliases to canonical values
// ("", "reuse", "new_per_run"). The empty string means "unspecified" — the
// scheduler falls back to the global default. "reuse" means the user
// explicitly opted out of new-per-run, and is preserved separately so it can
// override a global default of new_per_run on a per-job basis.
// Returns the original string if unrecognized (caller should validate).
func NormalizeCronSessionMode(s string) string {
	s = strings.TrimSpace(s)
	low := strings.ToLower(s)
	switch low {
	case "":
		return ""
	case "reuse":
		return "reuse"
	case "new_per_run", "new-per-run":
		return "new_per_run"
	default:
		return s
	}
}

func validateCronJob(j *CronJob) error {
	// SessionKey anchors the cron execution to a platform (ExecuteCronJob
	// derives platformName from the prefix before ":"). Without it the job
	// is persisted but fails at fire-time with the unhelpful
	// `platform "" not found for session ""`. Reject it up front so the
	// caller (management API, /cron/add, /cron edit) sees an immediate
	// 400 instead of a job that silently never runs.
	if strings.TrimSpace(j.SessionKey) == "" {
		return fmt.Errorf("session_key is required")
	}
	mode := NormalizeCronSessionMode(j.SessionMode)
	if mode != "" && mode != "reuse" && mode != "new_per_run" {
		return fmt.Errorf("invalid session_mode %q (want reuse, new_per_run, or new-per-run)", j.SessionMode)
	}
	if j.Mode != "" {
		switch j.Mode {
		case "default", "bypassPermissions", "acceptEdits", "plan", "auto", "dontAsk":
		default:
			return fmt.Errorf("invalid mode %q (want default, bypassPermissions, acceptEdits, plan, auto, or dontAsk)", j.Mode)
		}
	}
	if j.TimeoutMins != nil && *j.TimeoutMins < 0 {
		return fmt.Errorf("timeout_mins must be >= 0")
	}
	return nil
}

// CronStore persists cron jobs to a JSON file.
type CronStore struct {
	path string
	mu   sync.Mutex
	jobs []*CronJob
}

func NewCronStore(dataDir string) (*CronStore, error) {
	dir := filepath.Join(dataDir, "crons")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "jobs.json")
	s := &CronStore{path: path}
	s.load()
	return s, nil
}

func (s *CronStore) load() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	if err := json.Unmarshal(data, &s.jobs); err != nil {
		slog.Error("cron: failed to load jobs", "path", s.path, "error", err)
	}
}

func (s *CronStore) save() error {
	data, err := json.MarshalIndent(s.jobs, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWriteFile(s.path, data, 0o644)
}

func (s *CronStore) Add(job *CronJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, job)
	return s.save()
}

func (s *CronStore) Remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, j := range s.jobs {
		if j.ID == id {
			s.jobs = append(s.jobs[:i], s.jobs[i+1:]...)
			if err := s.save(); err != nil {
				slog.Warn("cron: failed to save after remove", "error", err)
			}
			return true
		}
	}
	return false
}

func (s *CronStore) SetEnabled(id string, enabled bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			j.Enabled = enabled
			if err := s.save(); err != nil {
				slog.Warn("cron: failed to save after set enabled", "error", err)
			}
			return true
		}
	}
	return false
}

func (s *CronStore) SetMute(id string, mute bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			j.Mute = mute
			if err := s.save(); err != nil {
				slog.Warn("cron: save after mute toggle", "error", err)
			}
			return true
		}
	}
	return false
}

func (s *CronStore) ToggleMute(id string) (newState bool, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			j.Mute = !j.Mute
			if err := s.save(); err != nil {
				slog.Warn("cron: failed to save after toggle mute", "error", err)
			}
			return j.Mute, true
		}
	}
	return false, false
}

func (s *CronStore) MarkRun(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			j.LastRun = time.Now()
			if err != nil {
				j.LastError = err.Error()
			} else {
				j.LastError = ""
			}
			if saveErr := s.save(); saveErr != nil {
				slog.Warn("cron: failed to save after mark run", "error", saveErr)
			}
			return
		}
	}
}

func (s *CronStore) List() []*CronJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*CronJob, len(s.jobs))
	copy(out, s.jobs)
	return out
}

func (s *CronStore) ListByProject(project string) []*CronJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*CronJob
	for _, j := range s.jobs {
		if j.Project == project {
			out = append(out, j)
		}
	}
	return out
}

func (s *CronStore) ListBySessionKey(sessionKey string) []*CronJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*CronJob
	for _, j := range s.jobs {
		if j.SessionKey == sessionKey {
			out = append(out, j)
		}
	}
	return out
}

func (s *CronStore) Get(id string) *CronJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// Update modifies a specific field of a cron job. Returns false if job not found.
// readOnlyFields contains fields that cannot be modified: id, created_at.
func (s *CronStore) Update(id string, field string, value any) bool {
	readOnlyFields := map[string]bool{"id": true, "created_at": true, "last_run": true, "last_error": true}
	if readOnlyFields[field] {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			if err := updateJobField(j, field, value); err != nil {
				return false
			}
			if saveErr := s.save(); saveErr != nil {
				slog.Warn("cron: failed to save after update", "error", saveErr)
			}
			return true
		}
	}
	return false
}

// updateJobField sets a field on a CronJob by reflection. Returns error for unknown fields.
func updateJobField(job *CronJob, field string, value any) error {
	switch field {
	case "project":
		if v, ok := value.(string); ok {
			job.Project = v
			return nil
		}
	case "session_key":
		if v, ok := value.(string); ok {
			job.SessionKey = v
			return nil
		}
	case "cron_expr":
		if v, ok := value.(string); ok {
			job.CronExpr = v
			return nil
		}
	case "prompt":
		if v, ok := value.(string); ok {
			job.Prompt = v
			return nil
		}
	case "exec":
		if v, ok := value.(string); ok {
			job.Exec = v
			return nil
		}
	case "work_dir":
		if v, ok := value.(string); ok {
			job.WorkDir = v
			return nil
		}
	case "description":
		if v, ok := value.(string); ok {
			job.Description = v
			return nil
		}
	case "enabled":
		if v, ok := value.(bool); ok {
			job.Enabled = v
			return nil
		}
	case "silent":
		if v, ok := value.(bool); ok {
			job.Silent = &v
			return nil
		}
	case "mute":
		if v, ok := value.(bool); ok {
			job.Mute = v
			return nil
		}
	case "session_mode":
		if v, ok := value.(string); ok {
			job.SessionMode = v
			return nil
		}
	case "mode":
		if v, ok := value.(string); ok {
			job.Mode = v
			return nil
		}
	case "timeout_mins":
		if v, ok := value.(float64); ok {
			n := int(v)
			job.TimeoutMins = &n
			return nil
		}
		if v, ok := value.(int); ok {
			job.TimeoutMins = &v
			return nil
		}
	}
	// Fallback: try to set string field via reflection
	if v, ok := value.(string); ok {
		rv := reflect.ValueOf(job).Elem()
		f := rv.FieldByName(toExportedFieldName(field))
		if f.IsValid() && f.Kind() == reflect.String && f.CanSet() {
			f.SetString(v)
			return nil
		}
	}
	return fmt.Errorf("unknown or invalid field: %s", field)
}

// toExportedFieldName converts snake_case to Go exported field name (e.g., "session_key" -> "SessionKey")
func toExportedFieldName(s string) string {
	result := make([]byte, 0, len(s))
	upperNext := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			upperNext = true
			continue
		}
		if upperNext {
			if c >= 'a' && c <= 'z' {
				c -= 32
			}
			upperNext = false
		}
		result = append(result, c)
	}
	return string(result)
}

// maxCronTimerSpan caps the sleep duration between wake-ups so the scheduler
// recovers from system suspend (laptop sleep on macOS/Windows). Without the
// cap, a `time.NewTimer(d)` for the full cron interval (e.g. 8 hours) does not
// fire while the OS is suspended, and once the OS wakes, Go's monotonic clock
// still shows the original duration as "not elapsed" — so the timer fires
// hours late and catch-up never happens.
//
// With the cap, the loop wakes at least every maxCronTimerSpan and on each
// wake-up recomputes the next firing time from `time.Now()`. A job whose
// `nextRun` is already in the past fires immediately on the next iteration,
// so missed ticks during sleep are caught up promptly after wake.
//
// Value is intentionally a private constant: exposing it as a config knob
// would invite users to lower it (cheaper catch-up) at the cost of more idle
// wakeups, which is the wrong default for headless servers. Bug-fix scope.
const maxCronTimerSpan = 30 * time.Second

// cronEntry is one scheduled job's bookkeeping inside CronScheduler.
type cronEntry struct {
	jobID    string
	schedule cron.Schedule
	nextRun  time.Time // next firing time; zero = schedule unsatisfiable
	prevRun  time.Time // last firing time; zero = never fired
}

// CronScheduler runs cron jobs by injecting synthetic messages into engines.
type CronScheduler struct {
	store              *CronStore
	engines            map[string]*Engine // project name → engine
	entries            map[string]*cronEntry
	mu                 sync.RWMutex
	defaultSilent      bool          // global default for suppressing cron start notifications
	defaultSessionMode string        // global default session mode; "" = reuse, "new_per_run" = fresh session each run
	emptyRetryDelay    time.Duration // wait before retrying an empty agent response once
	// Set before starting work, so tests can observe dispatch and completed persistence.
	dispatchJob func(*CronJob, bool)
	afterRun    func(string, error)

	// runLoop plumbing. wakeUp carries a "schedule changed, re-evaluate"
	// signal (buffered 1). stop ends the loop. done closes when the loop
	// returns. running guards Start/Stop against double-init.
	wakeUp  chan struct{}
	stop    chan struct{}
	done    chan struct{}
	running bool
	// quit is closed by Stop so a job that is still running stops being
	// waited on; shutdown must not block until the job finishes (#2313).
	quit chan struct{}
}

func NewCronScheduler(store *CronStore) *CronScheduler {
	return &CronScheduler{
		store:           store,
		engines:         make(map[string]*Engine),
		entries:         make(map[string]*cronEntry),
		emptyRetryDelay: 30 * time.Second,
	}
}

func (cs *CronScheduler) RegisterEngine(name string, e *Engine) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.engines[name] = e
}

func (cs *CronScheduler) SetDefaultSilent(silent bool) {
	cs.defaultSilent = silent
}

func (cs *CronScheduler) SetDefaultSessionMode(mode string) {
	cs.defaultSessionMode = NormalizeCronSessionMode(mode)
}

// IsSilent returns whether the cron job should suppress the start notification.
func (cs *CronScheduler) IsSilent(job *CronJob) bool {
	if job.Silent != nil {
		return *job.Silent
	}
	return cs.defaultSilent
}

// UsesNewSession returns whether the job should create a fresh session per run,
// considering both the job-level setting and the global default.
func (cs *CronScheduler) UsesNewSession(job *CronJob) bool {
	if job.SessionMode != "" {
		return job.UsesNewSessionPerRun()
	}
	return cs.defaultSessionMode == "new_per_run"
}

func (cs *CronScheduler) Start() error {
	cs.mu.Lock()
	if cs.running {
		cs.mu.Unlock()
		return nil
	}
	cs.running = true
	// Buffered so a Stop signal sent before runLoop has started (or
	// during the small window before runLoop reaches its select) is not
	// dropped. Wake-up signaling is also buffered so a flurry of
	// AddJob/RemoveJob collapses to a single re-evaluation.
	cs.wakeUp = make(chan struct{}, 1)
	cs.stop = make(chan struct{}, 1)
	cs.done = make(chan struct{})
	cs.quit = make(chan struct{})
	cs.mu.Unlock()

	jobs := cs.store.List()
	for _, job := range jobs {
		if job.Enabled {
			if err := cs.scheduleJob(job); err != nil {
				slog.Warn("cron: failed to schedule job", "id", job.ID, "error", err)
			}
		}
	}
	go cs.runLoop()
	slog.Info("cron: scheduler started", "jobs", len(jobs))
	return nil
}

// Stop signals the runLoop to exit and waits for it to return. Safe to call
// when Start was never invoked.
func (cs *CronScheduler) Stop() {
	cs.mu.Lock()
	if !cs.running {
		cs.mu.Unlock()
		return
	}
	cs.running = false
	stopCh := cs.stop
	doneCh := cs.done
	close(cs.quit)
	cs.mu.Unlock()

	select {
	case stopCh <- struct{}{}:
	default:
	}
	<-doneCh
}

// stopping reports whether Stop has been called since the last Start.
func (cs *CronScheduler) stopping() bool {
	cs.mu.RLock()
	quit := cs.quit
	cs.mu.RUnlock()
	if quit == nil {
		return false
	}
	select {
	case <-quit:
		return true
	default:
		return false
	}
}

// signalWakeUp nudges the runLoop to re-evaluate the next firing time.
// Non-blocking: if a signal is already pending, the buffered channel absorbs
// the dedup. Safe to call before Start (no-op) and after Stop (no-op).
func (cs *CronScheduler) signalWakeUp() {
	cs.mu.RLock()
	ch := cs.wakeUp
	cs.mu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// runLoop is the scheduler's main goroutine. It computes the earliest
// scheduled job, sleeps at most maxCronTimerSpan, fires any jobs whose
// `nextRun` has elapsed, and repeats.
//
// The bounded sleep is the recovery mechanism for system suspend: a long
// `time.NewTimer` (e.g. hours) would not fire while the OS is asleep and
// Go's monotonic clock wouldn't have advanced, so we'd miss catch-up. The
// cap guarantees we re-check at most every maxCronTimerSpan after wake.
func (cs *CronScheduler) runLoop() {
	defer close(cs.done)
	for {
		// Compute the earliest entry and the next wait duration under
		// the read lock. We must read `earliest.nextRun` while still
		// holding the lock, otherwise concurrent writers (AddJob,
		// UpdateJob, or a backdated test entry) would race the timer
		// computation that runs after the unlock.
		cs.mu.RLock()
		var earliest *cronEntry
		for _, e := range cs.entries {
			if e.nextRun.IsZero() {
				continue
			}
			if earliest == nil || e.nextRun.Before(earliest.nextRun) {
				earliest = e
			}
		}
		var wait time.Duration
		if earliest == nil {
			// No scheduled jobs. Sleep long; we'll be woken by wakeUp
			// when something is added.
			wait = time.Hour
		} else {
			d := time.Until(earliest.nextRun)
			if d < 0 {
				// Already overdue (e.g. system just woke from sleep
				// past the scheduled time). Fire on the next wakeUp
				// tick instead of burning CPU in a tight loop.
				d = 0
			}
			if d > maxCronTimerSpan {
				d = maxCronTimerSpan
			}
			wait = d
		}
		cs.mu.RUnlock()

		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
			cs.fireDueJobs()
		case <-cs.wakeUp:
			timer.Stop()
			// Re-iterate: a job may have been added/removed, or its
			// schedule changed. Recompute earliest.
		case <-cs.stop:
			timer.Stop()
			return
		}
	}
}

// fireDueJobs runs every entry whose nextRun has elapsed and advances their
// nextRun. Jobs whose `Enabled` flag was flipped off since the entry was
// scheduled are silently skipped (runJob re-checks the store).
func (cs *CronScheduler) fireDueJobs() {
	now := time.Now()

	cs.mu.RLock()
	var due []*cronEntry
	for _, e := range cs.entries {
		if !e.nextRun.IsZero() && !e.nextRun.After(now) {
			due = append(due, e)
		}
	}
	cs.mu.RUnlock()

	for _, e := range due {
		if cs.stopping() {
			return
		}
		job := cs.store.Get(e.jobID)
		if job != nil {
			if cs.dispatchJob != nil {
				cs.dispatchJob(job, false)
			} else {
				cs.runJob(job, false)
			}
		}

		// Advance nextRun under the write lock so concurrent
		// AddJob/RemoveJob can't race with the schedule refresh. If
		// the entry was removed mid-fire (job deleted), skip.
		cs.mu.Lock()
		cur, ok := cs.entries[e.jobID]
		if ok && cur == e {
			cur.prevRun = cur.nextRun
			cur.nextRun = cur.schedule.Next(time.Now())
		}
		cs.mu.Unlock()
	}
}

func (cs *CronScheduler) AddJob(job *CronJob) error {
	if err := validateCronJob(job); err != nil {
		return err
	}
	job.SessionMode = NormalizeCronSessionMode(job.SessionMode)
	if _, err := cron.ParseStandard(job.CronExpr); err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", job.CronExpr, err)
	}
	if err := cs.store.Add(job); err != nil {
		return err
	}
	if job.Enabled {
		return cs.scheduleJob(job)
	}
	return nil
}

func (cs *CronScheduler) RemoveJob(id string) bool {
	cs.mu.Lock()
	_, hadEntry := cs.entries[id]
	delete(cs.entries, id)
	cs.mu.Unlock()
	if hadEntry {
		cs.signalWakeUp()
	}
	return cs.store.Remove(id)
}

func (cs *CronScheduler) EnableJob(id string) error {
	if !cs.store.SetEnabled(id, true) {
		return fmt.Errorf("job %q not found", id)
	}
	job := cs.store.Get(id)
	if job != nil {
		return cs.scheduleJob(job)
	}
	return nil
}

func (cs *CronScheduler) DisableJob(id string) error {
	if !cs.store.SetEnabled(id, false) {
		return fmt.Errorf("job %q not found", id)
	}
	cs.mu.Lock()
	_, hadEntry := cs.entries[id]
	delete(cs.entries, id)
	cs.mu.Unlock()
	if hadEntry {
		cs.signalWakeUp()
	}
	return nil
}

// UpdateJob modifies a field of a cron job and reschedules if necessary.
// Returns error if job not found, field is read-only, or value is invalid.
func (cs *CronScheduler) UpdateJob(id string, field string, value any) error {
	job := cs.store.Get(id)
	if job == nil {
		return fmt.Errorf("job %q not found", id)
	}

	// Validate cron expression if updating cron_expr
	if field == "cron_expr" {
		expr, ok := value.(string)
		if !ok {
			return fmt.Errorf("cron_expr must be a string")
		}
		if _, err := cron.ParseStandard(expr); err != nil {
			return fmt.Errorf("invalid cron expression %q: %w", expr, err)
		}
	}

	// Validate mode if updating mode field
	if field == "mode" {
		if v, ok := value.(string); ok && v != "" {
			switch v {
			case "default", "bypassPermissions", "acceptEdits", "plan", "auto", "dontAsk":
			default:
				return fmt.Errorf("invalid mode %q (want default, bypassPermissions, acceptEdits, plan, auto, or dontAsk)", v)
			}
		}
	}

	// Validate session_mode if updating session_mode field
	if field == "session_mode" {
		if v, ok := value.(string); ok && v != "" {
			mode := NormalizeCronSessionMode(v)
			if mode != "" && mode != "reuse" && mode != "new_per_run" {
				return fmt.Errorf("invalid session_mode %q (want reuse, new_per_run, or new-per-run)", v)
			}
		}
	}

	// Validate enabled type up-front. Without this, a non-bool value (e.g. a
	// JSON string "true" from a misbehaving API client) reaches updateJobField
	// only after we've already removed the cron entry below, and store.Update
	// then fails on the type mismatch — leaving the job marked Enabled in the
	// store but never firing again until the daemon restarts.
	if field == "enabled" {
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("enabled must be a boolean")
		}
	}

	// Check if reschedule is needed
	needsReschedule := field == "cron_expr" || field == "enabled"

	if needsReschedule {
		// Drop the entry so the runLoop forgets the old schedule; we
		// re-add it below from the updated job (if still enabled).
		cs.mu.Lock()
		delete(cs.entries, id)
		cs.mu.Unlock()
	}

	// Update the field
	if !cs.store.Update(id, field, value) {
		return fmt.Errorf("failed to update field %q (may be read-only or invalid type)", field)
	}

	// Reschedule if needed
	if needsReschedule {
		updatedJob := cs.store.Get(id)
		if updatedJob != nil && updatedJob.Enabled {
			if err := cs.scheduleJob(updatedJob); err != nil {
				return fmt.Errorf("reschedule failed: %w", err)
			}
		}
	}

	return nil
}

func (cs *CronScheduler) Store() *CronStore {
	return cs.store
}

// NextRun returns the next scheduled run time for a job, or zero if not scheduled.
func (cs *CronScheduler) NextRun(jobID string) time.Time {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	if e, ok := cs.entries[jobID]; ok {
		return e.nextRun
	}
	return time.Time{}
}

func (cs *CronScheduler) scheduleJob(job *CronJob) error {
	schedule, err := cron.ParseStandard(job.CronExpr)
	if err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", job.CronExpr, err)
	}

	cs.mu.Lock()
	// Replace any existing entry for this job (UpdateJob may call us on a
	// cron_expr change; AddJob calls us on first schedule).
	delete(cs.entries, job.ID)
	cs.entries[job.ID] = &cronEntry{
		jobID:    job.ID,
		schedule: schedule,
		nextRun:  schedule.Next(time.Now()),
	}
	cs.mu.Unlock()

	cs.signalWakeUp()
	return nil
}

// RunJobNow triggers a persisted cron job immediately in the background.
// Disabled jobs are allowed to run manually; only scheduled executions enforce Enabled.
func (cs *CronScheduler) RunJobNow(id string) error {
	job := cs.store.Get(id)
	if job == nil {
		return fmt.Errorf("%w: %q", ErrCronJobNotFound, id)
	}
	cs.mu.RLock()
	_, ok := cs.engines[job.Project]
	cs.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrCronProjectNotFound, job.Project)
	}
	snapshot := *job
	go cs.runJob(&snapshot, true)
	return nil
}

func cronJobPanicError(id string, recovered any) error {
	slog.Error("cron: job panic recovered", "id", id, "panic", recovered, "stack", string(debug.Stack()))
	return errors.New("scheduled job failed unexpectedly; check server logs")
}

func (cs *CronScheduler) runJob(job *CronJob, manual bool) {
	if job == nil {
		return
	}
	recorded := false
	defer func() {
		if recovered := recover(); recovered != nil {
			err := cronJobPanicError(job.ID, recovered)
			if !recorded {
				cs.finishRun(job.ID, err)
			} else {
				// finishRun itself may panic after persisting a success (for
				// example in an observer). Do not leave that success recorded.
				cs.store.MarkRun(job.ID, err)
			}
		}
	}()
	if !manual && !job.Enabled {
		return
	}

	cs.mu.RLock()
	engine, ok := cs.engines[job.Project]
	cs.mu.RUnlock()

	if !ok {
		slog.Error("cron: project not found", "job", job.ID, "project", job.Project, "manual", manual)
		err := fmt.Errorf("project %q not found", job.Project)
		recorded = true
		cs.finishRun(job.ID, err)
		return
	}

	slog.Info("cron: executing job", "id", job.ID, "project", job.Project, "manual", manual, "prompt_len", len(job.Prompt))

	cs.mu.RLock()
	quit := cs.quit
	cs.mu.RUnlock()

	err := executeCronRun(cs, engine, job, manual, quit, job.ExecutionTimeout())

	recorded = true
	cs.finishRun(job.ID, err)

	if err != nil {
		slog.Error("cron: job failed", "id", job.ID, "manual", manual, "error", err)
	} else {
		slog.Info("cron: job completed", "id", job.ID, "manual", manual)
	}
}

const (
	// cronStopGrace bounds how long the timeout path waits for a run to report
	// its CronRunHandle after the timeout fired. The handle is reported before
	// the agent turn starts blocking, so this only matters if the timeout races
	// run creation; otherwise the wait ends as soon as the handle arrives.
	cronStopGrace = 2 * time.Second
	// cronStopRegisterGrace is the retry window applied when a reported turn is
	// not yet present in interactiveStates. It closes the few instructions
	// between reporting the handle and the turn registering its state.
	cronStopRegisterGrace = 250 * time.Millisecond
	// cronStopRegisterPoll is the retry interval used within that window.
	cronStopRegisterPoll = 10 * time.Millisecond
	// cronStopWait bounds how long the timeout path waits for the cancelled
	// run's goroutine to unwind before reporting it as still executing.
	cronStopWait = 15 * time.Second
)

// executeCronRun runs one cron invocation under timeout. When the timeout
// elapses first it cancels exactly the turn that invocation started (carried
// out of run creation via CronRunHandle) and waits a bounded time for the run
// goroutine to unwind. A timeout <= 0 waits for completion or shutdown. A nil
// quit channel disables shutdown interruption.
func executeCronRun(cs *CronScheduler, engine *Engine, job *CronJob, manual bool, quit chan struct{}, timeout time.Duration) error {
	done := make(chan error, 1)
	handles := make(chan CronRunHandle, 1)
	go func() {
		var runErr error
		defer func() {
			if recovered := recover(); recovered != nil {
				runErr = cronJobPanicError(job.ID, recovered)
			}
			done <- runErr
		}()
		runErr = engine.ExecuteCronJobWithHandle(job, func(h CronRunHandle) {
			select {
			case handles <- h:
			default:
			}
		})
		if errors.Is(runErr, ErrCronEmptyResponse) {
			slog.Warn("cron: empty response, retrying job once", "id", job.ID, "manual", manual, "delay", cs.emptyRetryDelay)
			timer := time.NewTimer(cs.emptyRetryDelay)
			select {
			case <-timer.C:
			case <-quit:
				timer.Stop()
				runErr = errors.New("job interrupted by shutdown")
				return
			}
			if !manual {
				current := cs.store.Get(job.ID)
				if current == nil || !current.Enabled {
					return
				}
			}
			// The first attempt already sent the start notice.
			retryJob := *job
			silent := true
			retryJob.Silent = &silent
			runErr = engine.ExecuteCronJob(&retryJob)
		}
	}()

	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	select {
	case err := <-done:
		return err
	case <-timeoutCh:
		return stopTimedOutCronRun(engine, job, timeout, handles, done)
	case <-quit:
		return errors.New("job interrupted by shutdown")
	}
}

// stopTimedOutCronRun cancels the single turn whose cron run exceeded timeout
// and waits (bounded) for the run goroutine to unwind. It returns the error the
// scheduler records for the run.
//
// The handle is resolved while the run is created, so only that invocation is
// stopped: concurrent runs under the same session key and turns of other
// sessions or workspaces are left alone. A bare-key fallback does the opposite
// — it misses the actual timed-out run when a workspace prefix or reply-target
// rewrite changed its key, and stops an unrelated interactive turn instead.
func stopTimedOutCronRun(engine *Engine, job *CronJob, timeout time.Duration, handles <-chan CronRunHandle, done <-chan error) error {
	err := fmt.Errorf("job timed out after %v", timeout)

	var handle CronRunHandle
	if !job.IsShellJob() {
		// Agent turns report their handle; shell jobs guard themselves with
		// their own execution context, so waiting for one would only delay the
		// timeout report.
		select {
		case handle = <-handles:
		case <-time.After(cronStopGrace):
		}
	}

	stopped := false
	if handle.TurnKey != "" {
		stopped = stopCronRun(engine, handle)
	}
	slog.Warn("cron: job timed out, cancelled its turn",
		"id", job.ID,
		"stopped", stopped,
		"turn_key", handle.TurnKey,
		"run_session_key", handle.RunSessionKey,
		"workspace", handle.WorkspaceDir,
		"timeout", timeout)

	// Wait, bounded, for the cancelled run to unwind. Without this the
	// scheduler reports the timeout while the turn may still be tearing down,
	// or — if its Close failed — still running.
	select {
	case <-done:
	case <-time.After(cronStopWait):
		closeErr := fmt.Errorf("run still executing %s after its turn was cancelled", cronStopWait)
		slog.Error("cron: timed-out run did not exit after cancellation",
			"id", job.ID, "turn_key", handle.TurnKey, "error", closeErr)
		return fmt.Errorf("%w; %v (turn %q may still be running)", err, closeErr, handle.TurnKey)
	}
	return err
}

// stopCronRun stops exactly the turn identified by handle. The handle is
// reported a few instructions before the turn registers its interactive state,
// so a short bounded retry covers that window without ever addressing another
// turn.
func stopCronRun(engine *Engine, handle CronRunHandle) bool {
	if handle.TurnKey == "" {
		return false
	}
	deadline := time.Now().Add(cronStopRegisterGrace)
	for {
		if engine.stopInteractiveSessionSilently(handle.TurnKey) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(cronStopRegisterPoll)
	}
}

func (cs *CronScheduler) finishRun(id string, runErr error) {
	cs.store.MarkRun(id, runErr)
	if cs.afterRun != nil {
		cs.afterRun(id, runErr)
	}
}

// mutePlatform wraps a Platform and discards all outgoing messages.
// Used for muted cron jobs that should execute without sending chat messages.
type mutePlatform struct {
	Platform
	kind       string
	jobID      string
	sessionKey string
}

func (m *mutePlatform) auditDiscard(content string) {
	slog.Info("scheduled delivery suppressed by mute", "kind", m.kind, "job", m.jobID,
		"session_key", m.sessionKey, "bytes", len(content))
}

func (m *mutePlatform) Reply(_ context.Context, _ any, content string) error {
	m.auditDiscard(content)
	return nil
}

func (m *mutePlatform) Send(_ context.Context, _ any, content string) error {
	m.auditDiscard(content)
	return nil
}

func GenerateCronID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Errorf("generate cron id: %w", err))
	}
	return hex.EncodeToString(b)
}

func truncateStr(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "..."
}

var cronWeekdays = map[Language][7]string{
	LangEnglish:            {"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"},
	LangChinese:            {"周日", "周一", "周二", "周三", "周四", "周五", "周六"},
	LangTraditionalChinese: {"週日", "週一", "週二", "週三", "週四", "週五", "週六"},
	LangJapanese:           {"日曜", "月曜", "火曜", "水曜", "木曜", "金曜", "土曜"},
	LangSpanish:            {"domingo", "lunes", "martes", "miércoles", "jueves", "viernes", "sábado"},
}

var cronMonths = map[Language][13]string{
	LangEnglish:            {"", "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"},
	LangChinese:            {"", "1月", "2月", "3月", "4月", "5月", "6月", "7月", "8月", "9月", "10月", "11月", "12月"},
	LangTraditionalChinese: {"", "1月", "2月", "3月", "4月", "5月", "6月", "7月", "8月", "9月", "10月", "11月", "12月"},
	LangJapanese:           {"", "1月", "2月", "3月", "4月", "5月", "6月", "7月", "8月", "9月", "10月", "11月", "12月"},
	LangSpanish:            {"", "ene", "feb", "mar", "abr", "may", "jun", "jul", "ago", "sep", "oct", "nov", "dic"},
}

func cronLangNames(lang Language) (weekdays [7]string, months [13]string) {
	if w, ok := cronWeekdays[lang]; ok {
		weekdays = w
	} else {
		weekdays = cronWeekdays[LangEnglish]
	}
	if m, ok := cronMonths[lang]; ok {
		months = m
	} else {
		months = cronMonths[LangEnglish]
	}
	return
}

func isZhLikeLang(lang Language) bool {
	return lang == LangChinese || lang == LangTraditionalChinese || lang == LangJapanese
}

// parseStep parses a cron step field like "*/5" and returns (5, true).
func parseStep(field string) (int, bool) {
	if !strings.HasPrefix(field, "*/") {
		return 0, false
	}
	var n int
	if _, err := fmt.Sscanf(field[2:], "%d", &n); err == nil && n > 0 {
		return n, true
	}
	return 0, false
}

// CronExprToHuman converts a standard 5-field cron expression to a human-readable string.
func CronExprToHuman(expr string, lang Language) string {
	fields := strings.Fields(expr)
	if len(fields) == 6 && (strings.HasPrefix(fields[0], "CRON_TZ=") || strings.HasPrefix(fields[0], "TZ=")) {
		fields = fields[1:]
	}
	if len(fields) != 5 {
		return expr
	}
	minute, hour, dom, month, dow := fields[0], fields[1], fields[2], fields[3], fields[4]
	weekdays, months := cronLangNames(lang)
	cjk := isZhLikeLang(lang)
	allWild := dom == "*" && month == "*" && dow == "*"

	// Pure interval: */N * * * * → "Every N minutes"
	if minStep, ok := parseStep(minute); ok && hour == "*" && allWild {
		switch lang {
		case LangChinese:
			return fmt.Sprintf("每%d分钟", minStep)
		case LangTraditionalChinese:
			return fmt.Sprintf("每%d分鐘", minStep)
		case LangJapanese:
			return fmt.Sprintf("%d分ごと", minStep)
		case LangSpanish:
			return fmt.Sprintf("Cada %d min", minStep)
		default:
			return fmt.Sprintf("Every %d min", minStep)
		}
	}

	// Hour interval: M */N * * * → "Every N hours (:MM)"
	if hourStep, ok := parseStep(hour); ok && allWild {
		m := padZero(minute)
		if minute == "*" {
			m = "00"
		}
		switch lang {
		case LangChinese:
			return fmt.Sprintf("每%d小时 (:%s)", hourStep, m)
		case LangTraditionalChinese:
			return fmt.Sprintf("每%d小時 (:%s)", hourStep, m)
		case LangJapanese:
			return fmt.Sprintf("%d時間ごと (:%s)", hourStep, m)
		case LangSpanish:
			return fmt.Sprintf("Cada %d h (:%s)", hourStep, m)
		default:
			return fmt.Sprintf("Every %d h (:%s)", hourStep, m)
		}
	}

	var parts []string

	// Weekday
	if dow != "*" {
		if n, err := strconv.Atoi(dow); err == nil && n >= 0 && n <= 6 {
			if cjk {
				parts = append(parts, weekdays[n])
			} else {
				parts = append(parts, "Every "+weekdays[n])
			}
		} else {
			parts = append(parts, "weekday("+dow+")")
		}
	}

	// Month
	if month != "*" {
		if n, err := strconv.Atoi(month); err == nil && n >= 1 && n <= 12 {
			parts = append(parts, months[n])
		}
	}

	// Day of month
	if dom != "*" {
		if cjk {
			parts = append(parts, dom+"日")
		} else {
			parts = append(parts, "day "+dom)
		}
	}

	// Time
	if hour != "*" && minute != "*" {
		if minStep, ok := parseStep(minute); ok {
			switch lang {
			case LangChinese, LangTraditionalChinese:
				parts = append(parts, fmt.Sprintf("%s时 每%d分钟", padZero(hour), minStep))
			case LangJapanese:
				parts = append(parts, fmt.Sprintf("%s時 %d分ごと", padZero(hour), minStep))
			default:
				parts = append(parts, fmt.Sprintf("hour %s every %d min", padZero(hour), minStep))
			}
		} else {
			parts = append(parts, fmt.Sprintf("%s:%s", padZero(hour), padZero(minute)))
		}
	} else if hour != "*" {
		if cjk {
			parts = append(parts, hour+"時")
		} else {
			parts = append(parts, "hour "+hour)
		}
	} else if minute != "*" {
		if minStep, ok := parseStep(minute); ok {
			switch lang {
			case LangChinese:
				parts = append(parts, fmt.Sprintf("每%d分钟", minStep))
			case LangTraditionalChinese:
				parts = append(parts, fmt.Sprintf("每%d分鐘", minStep))
			case LangJapanese:
				parts = append(parts, fmt.Sprintf("%d分ごと", minStep))
			default:
				parts = append(parts, fmt.Sprintf("every %d min", minStep))
			}
		} else {
			switch lang {
			case LangChinese, LangTraditionalChinese:
				parts = append(parts, "每小时第"+minute+"分")
			case LangJapanese:
				parts = append(parts, "毎時"+minute+"分")
			default:
				parts = append(parts, "minute "+minute+" of every hour")
			}
		}
	}

	// Frequency hint
	if allWild {
		switch lang {
		case LangChinese, LangTraditionalChinese:
			return "每天 " + strings.Join(parts, " ")
		case LangJapanese:
			return "毎日 " + strings.Join(parts, " ")
		case LangSpanish:
			return "Diario " + strings.Join(parts, " ")
		default:
			return "Daily at " + strings.Join(parts, " ")
		}
	}
	if dow != "*" && month == "*" && dom == "*" {
		switch lang {
		case LangChinese, LangTraditionalChinese:
			return "每" + strings.Join(parts, " ")
		case LangJapanese:
			return "毎" + strings.Join(parts, " ")
		default:
			return strings.Join(parts, " at ")
		}
	}
	if dom != "*" && month == "*" && dow == "*" {
		switch lang {
		case LangChinese, LangTraditionalChinese:
			return "每月" + strings.Join(parts, " ")
		case LangJapanese:
			return "毎月" + strings.Join(parts, " ")
		case LangSpanish:
			return "Mensual, " + strings.Join(parts, ", ")
		default:
			return "Monthly, " + strings.Join(parts, ", ")
		}
	}

	if cjk {
		return strings.Join(parts, " ")
	}
	return strings.Join(parts, ", ")
}

func padZero(s string) string {
	if len(s) == 1 {
		return "0" + s
	}
	return s
}

// cronDisplayLocation returns the timezone a schedule is evaluated in: the
// explicit CRON_TZ=/TZ= prefix when present (DST-aware), else local time.
func cronDisplayLocation(expr string) *time.Location {
	if schedule, err := cron.ParseStandard(expr); err == nil {
		if spec, ok := schedule.(*cron.SpecSchedule); ok && spec.Location != nil {
			return spec.Location
		}
	}
	return time.Local
}

// cronDisplaySchedule renders the human-readable schedule, suffixed with the
// timezone name when the expression pins one that differs from local time.
func cronDisplaySchedule(expr string, lang Language) string {
	human := CronExprToHuman(expr, lang)
	if loc := cronDisplayLocation(expr); loc != time.Local {
		human += " (" + loc.String() + ")"
	}
	return human
}
