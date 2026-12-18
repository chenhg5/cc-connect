package core

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// hangingAgentSession accepts the prompt and never finishes the turn, like
// a long-running cron job.
type hangingAgentSession struct {
	*resultAgentSession
	sent chan struct{}
}

func (s *hangingAgentSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	select {
	case s.sent <- struct{}{}:
	default:
	}
	return nil
}

// Stop must not wait for a running job to finish (#2313): shutdown would
// otherwise block for the rest of the job and hit the service stop timeout.
func TestCronScheduler_StopDoesNotWaitForRunningJob(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	platform := &stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "discord"}}
	session := &hangingAgentSession{resultAgentSession: newResultAgentSession(""), sent: make(chan struct{}, 1)}
	e := NewEngine("test", &resultAgent{session: session}, []Platform{platform}, "", LangEnglish)
	defer e.cancel()

	cs := NewCronScheduler(store)
	e.cronScheduler = cs
	cs.RegisterEngine("test", e)
	job := &CronJob{ID: "long", Project: "test", SessionKey: "discord:channel-1:user-1",
		CronExpr: "* * * * *", Prompt: "go", Enabled: true, CreatedAt: time.Now()}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	cs.mu.Lock()
	cs.entries[job.ID].nextRun = time.Now().Add(-time.Minute)
	cs.mu.Unlock()
	cs.signalWakeUp()

	select {
	case <-session.sent:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not start")
	}

	stopped := make(chan struct{})
	go func() {
		cs.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked on the running job")
	}

	got := store.Get(job.ID)
	if got == nil || !strings.Contains(got.LastError, "shutdown") {
		t.Fatalf("LastError = %q, want the run marked as interrupted by shutdown", got.LastError)
	}
}

// cronWorkspaceStoreFiles returns the per-workspace session store files
// sitting beside the engine's own store.
func cronWorkspaceStoreFiles(t *testing.T, storeDir, engineName string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(storeDir, engineName+"_ws_*.json"))
	if err != nil {
		t.Fatalf("glob workspace stores: %v", err)
	}
	return matches
}

// blockingReconstructPlatform pauses inside ReconstructReplyCtx until the
// test releases it — the stand-in for a cron job that is in flight but paused
// before turn admission when Stop runs.
type blockingReconstructPlatform struct {
	stubPlatformEngine
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingReconstructPlatform(name string) *blockingReconstructPlatform {
	return &blockingReconstructPlatform{
		stubPlatformEngine: stubPlatformEngine{n: name},
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
	}
}

func (p *blockingReconstructPlatform) ReconstructReplyCtx(sessionKey string) (any, error) {
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return "rctx", nil
}

// TestCronJobAfterStopCreatesNoWorkspaceStore covers the simple half of the
// Stop-barrier hole: a cron job that only fires after shutdown completed must
// be refused before it can build a workspace SessionManager. Without the
// fence the job falls through to processInteractiveMessageWith (which rejects
// the turn at admission), but the preparation side effects — workspace agent
// creation and the first sessions.Save — already happened, and Save's
// MkdirAll recreates the persistence directory Stop just flushed.
func TestCronJobAfterStopCreatesNoWorkspaceStore(t *testing.T) {
	agentName := "test-cron-stop-after"
	registerWorkspaceStoreAgent(t, agentName)

	storeDir := t.TempDir()
	platform := &stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := NewEngine("test", &sendWorkDirAgent{name: agentName}, []Platform{platform},
		filepath.Join(storeDir, "sessions.json"), LangEnglish)

	if err := e.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	job := &CronJob{ID: "late", Project: "test", SessionKey: "test:channel-1:user-1",
		Prompt: "go", WorkDir: t.TempDir(), Mute: true, Enabled: true, CreatedAt: time.Now()}
	err := e.ExecuteCronJob(job)
	if err == nil {
		t.Fatal("ExecuteCronJob after Stop succeeded, want a shutdown rejection")
	}
	if !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("ExecuteCronJob error = %q, want it to name the shutdown", err)
	}
	if files := cronWorkspaceStoreFiles(t, storeDir, "test"); len(files) != 0 {
		t.Fatalf("workspace stores created after Stop: %v", files)
	}
}

// TestCronJobResumedAfterStopCreatesNoWorkspaceStore reproduces the exact
// race the bounded drain cannot cover: the job goroutine is already inside
// ExecuteCronJob (so it is not a late invocation) but paused before turn
// admission — here inside reply-context reconstruction. Stop runs to
// completion in the meantime, closing every store its sweep can see. When the
// job resumes, workspace-store creation must be fenced and the persistence
// directory must not come back.
func TestCronJobResumedAfterStopCreatesNoWorkspaceStore(t *testing.T) {
	agentName := "test-cron-stop-resume"
	registerWorkspaceStoreAgent(t, agentName)

	storeDir := t.TempDir()
	platform := newBlockingReconstructPlatform("test")
	e := NewEngine("test", &sendWorkDirAgent{name: agentName}, []Platform{platform},
		filepath.Join(storeDir, "sessions.json"), LangEnglish)

	job := &CronJob{ID: "paused", Project: "test", SessionKey: "test:channel-1:user-1",
		Prompt: "go", WorkDir: t.TempDir(), Mute: true, Enabled: true, CreatedAt: time.Now()}

	jobDone := make(chan error, 1)
	go func() { jobDone <- e.ExecuteCronJob(job) }()

	select {
	case <-platform.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("cron job did not reach reply-context reconstruction")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- e.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return while the cron job was paused")
	}

	// The repro: teardown removes the persistence directory after Stop.
	if err := os.RemoveAll(storeDir); err != nil {
		t.Fatalf("remove store dir: %v", err)
	}

	close(platform.release)
	select {
	case err := <-jobDone:
		if err != nil {
			t.Logf("resumed cron job returned error (accepted): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resumed cron job did not finish")
	}

	if _, err := os.Stat(storeDir); !os.IsNotExist(err) {
		entries, _ := os.ReadDir(storeDir)
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("persistence directory recreated after Stop (contents: %v)", names)
	}
}
