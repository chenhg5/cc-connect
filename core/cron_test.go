package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

func TestIssue1959_MutedCronDeliveryIsAuditedWithoutContent(t *testing.T) {
	logs := &synchronizedLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(previous)

	inner := &stubPlatformEngine{n: "test"}
	muted := &mutePlatform{Platform: inner, kind: "cron", jobID: "job-1", sessionKey: "test:ch1"}
	const content = "SECRET_CRON_CONTENT"
	if err := muted.Reply(context.Background(), "ctx", content); err != nil {
		t.Fatal(err)
	}
	if err := muted.Send(context.Background(), "ctx", content); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if strings.Count(got, "delivery suppressed by mute") != 2 || !strings.Contains(got, "bytes=19") ||
		!strings.Contains(got, "job=job-1") || !strings.Contains(got, "session_key=test:ch1") {
		t.Fatalf("mute audit missing delivery count or size: %q", got)
	}
	if strings.Contains(got, content) {
		t.Fatalf("mute audit exposed message content: %q", got)
	}
}

func TestCronStore_MuteToggle(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	job := &CronJob{
		ID:         "test1",
		Project:    "proj",
		SessionKey: "test:ch1",
		CronExpr:   "0 6 * * *",
		Prompt:     "hello",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	if store.Get("test1").Mute {
		t.Error("new job should not be muted")
	}

	if !store.SetMute("test1", true) {
		t.Error("SetMute should return true for existing job")
	}
	if !store.Get("test1").Mute {
		t.Error("job should be muted after SetMute(true)")
	}

	newState, ok := store.ToggleMute("test1")
	if !ok {
		t.Error("ToggleMute should return ok=true for existing job")
	}
	if newState {
		t.Error("ToggleMute should have toggled mute to false")
	}

	newState, ok = store.ToggleMute("test1")
	if !ok || !newState {
		t.Error("ToggleMute should toggle back to true")
	}

	if store.SetMute("nonexistent", true) {
		t.Error("SetMute should return false for nonexistent job")
	}
	_, ok = store.ToggleMute("nonexistent")
	if ok {
		t.Error("ToggleMute should return ok=false for nonexistent job")
	}
}

func TestCronStore_MutePersistence(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	job := &CronJob{
		ID: "persist1", Project: "proj", SessionKey: "test:ch1",
		CronExpr: "0 6 * * *", Prompt: "hello", Enabled: true, CreatedAt: time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if !store.SetMute("persist1", true) {
		t.Fatal("SetMute should return true")
	}

	store2, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	j := store2.Get("persist1")
	if j == nil {
		t.Fatal("job not found after reload")
	}
	if !j.Mute {
		t.Error("mute flag should persist after reload")
	}
}

func TestMutePlatform_DiscardMessages(t *testing.T) {
	inner := &stubPlatformEngine{n: "test"}
	mp := &mutePlatform{Platform: inner}

	if err := mp.Reply(context.Background(), "ctx", "hello"); err != nil {
		t.Errorf("Reply should return nil, got %v", err)
	}
	if err := mp.Send(context.Background(), "key", "world"); err != nil {
		t.Errorf("Send should return nil, got %v", err)
	}

	if len(inner.getSent()) != 0 {
		t.Errorf("mutePlatform should discard messages, got %v", inner.getSent())
	}

	if mp.Name() != "test" {
		t.Errorf("mutePlatform should delegate Name(), got %q", mp.Name())
	}
}

func TestCronJob_MuteField(t *testing.T) {
	job := &CronJob{ID: "m1", Mute: false}
	if job.Mute {
		t.Error("default should be not muted")
	}
	job.Mute = true
	if !job.Mute {
		t.Error("should be muted after setting")
	}
}

func TestCronExprToHuman_BasicCases(t *testing.T) {
	tests := []struct {
		expr string
		lang Language
		want string
	}{
		{"0 6 * * *", LangEnglish, "Daily at 06:00"},
		{"0 6 * * *", LangChinese, "每天 06:00"},
		{"30 14 * * 1", LangEnglish, "Every Monday at 14:30"},
		// Step expressions
		{"*/5 * * * *", LangEnglish, "Every 5 min"},
		{"*/5 * * * *", LangChinese, "每5分钟"},
		{"*/30 * * * *", LangChinese, "每30分钟"},
		{"*/15 * * * *", LangJapanese, "15分ごと"},
		{"0 */2 * * *", LangEnglish, "Every 2 h (:00)"},
		{"0 */2 * * *", LangChinese, "每2小时 (:00)"},
		{"30 */6 * * *", LangEnglish, "Every 6 h (:30)"},
		// Regular cases still work
		{"0 0 1 * *", LangEnglish, "Monthly, day 1, 00:00"},
		{"0 0 1 * *", LangChinese, "每月1日 00:00"},
	}
	for _, tt := range tests {
		got := CronExprToHuman(tt.expr, tt.lang)
		if got != tt.want {
			t.Errorf("CronExprToHuman(%q, %v) = %q, want %q", tt.expr, tt.lang, got, tt.want)
		}
	}
}

func TestRenderCronCard_WithButtons(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Add(&CronJob{
		ID: "j1", Project: "test", SessionKey: "test:ch1",
		CronExpr: "0 6 * * *", Prompt: "daily task", Enabled: true,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(&CronJob{
		ID: "j2", Project: "test", SessionKey: "test:ch1",
		CronExpr: "0 12 * * *", Prompt: "noon task", Enabled: false, Mute: true,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	scheduler := NewCronScheduler(store)
	e.cronScheduler = scheduler

	card := e.renderCronCard("test:ch1", "")
	if card == nil {
		t.Fatal("card should not be nil")
	}

	hasButtons := card.HasButtons()
	if !hasButtons {
		t.Error("card should have interactive buttons")
	}

	allBtns := card.CollectButtons()
	var allValues []string
	for _, row := range allBtns {
		for _, btn := range row {
			allValues = append(allValues, btn.Data)
		}
	}

	found := map[string]bool{
		"disable j1": false,
		"enable j2":  false,
		"mute j1":    false,
		"unmute j2":  false,
		"delete j1":  false,
		"delete j2":  false,
	}
	for _, v := range allValues {
		for key := range found {
			if strings.Contains(v, key) {
				found[key] = true
			}
		}
	}
	for key, ok := range found {
		if !ok {
			t.Errorf("expected button containing %q not found in card buttons: %v", key, allValues)
		}
	}

	text := card.RenderText()
	if !strings.Contains(text, "[mute]") {
		t.Error("muted job should show [mute] tag in card text")
	}
}

func TestRenderCronCard_HasHint(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Add(&CronJob{
		ID: "h1", Project: "test", SessionKey: "test:ch1",
		CronExpr: "0 6 * * *", Prompt: "task", Enabled: true,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	scheduler := NewCronScheduler(store)
	e.cronScheduler = scheduler

	card := e.renderCronCard("test:ch1", "")
	text := card.RenderText()
	if !strings.Contains(text, "/cron add") || !strings.Contains(text, "/cron mute") {
		t.Errorf("card should contain command hints, got:\n%s", text)
	}
}

func TestExecuteCardAction_CronActions(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Add(&CronJob{
		ID: "act1", Project: "test", SessionKey: "test:ch1",
		CronExpr: "0 6 * * *", Prompt: "task", Enabled: true,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	scheduler := NewCronScheduler(store)
	e.cronScheduler = scheduler
	scheduler.RegisterEngine("test", e)
	if err := scheduler.Start(); err != nil {
		t.Fatal(err)
	}
	defer scheduler.Stop()

	e.executeCardAction("/cron", "disable act1", "test:ch1")
	j := store.Get("act1")
	if j.Enabled {
		t.Error("job should be disabled after card action")
	}

	e.executeCardAction("/cron", "enable act1", "test:ch1")
	j = store.Get("act1")
	if !j.Enabled {
		t.Error("job should be re-enabled after card action")
	}

	e.executeCardAction("/cron", "mute act1", "test:ch1")
	j = store.Get("act1")
	if !j.Mute {
		t.Error("job should be muted after card action")
	}

	e.executeCardAction("/cron", "unmute act1", "test:ch1")
	j = store.Get("act1")
	if j.Mute {
		t.Error("job should be unmuted after card action")
	}

	e.executeCardAction("/cron", "delete act1", "test:ch1")
	if store.Get("act1") != nil {
		t.Error("job should be deleted after card action")
	}
}

func TestCmdCronMute_TextCommand(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Add(&CronJob{
		ID: "txt1", Project: "test", SessionKey: "test:ch1",
		CronExpr: "0 6 * * *", Prompt: "task", Enabled: true,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	scheduler := NewCronScheduler(store)
	e.cronScheduler = scheduler

	msg := &Message{SessionKey: "test:ch1", UserID: "u1", ReplyCtx: "ctx"}

	e.cmdCronMute(p, msg, []string{"txt1"}, true)
	if !store.Get("txt1").Mute {
		t.Error("job should be muted via text command")
	}
	sent := p.getSent()
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "🔇") {
		t.Errorf("should reply with muted confirmation, got: %v", sent)
	}

	e.cmdCronMute(p, msg, []string{"txt1"}, false)
	if store.Get("txt1").Mute {
		t.Error("job should be unmuted via text command")
	}
	sent = p.getSent()
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "🔔") {
		t.Errorf("should reply with unmuted confirmation, got: %v", sent)
	}

	e.cmdCronMute(p, msg, []string{"nonexistent"}, true)
	sent = p.getSent()
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "not found") {
		t.Errorf("should reply with not found for bad id, got: %v", sent)
	}
}

func TestCronStore_JobsPath(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	expected := filepath.Join(dir, "crons", "jobs.json")
	if store.path != expected {
		t.Errorf("store path = %q, want %q", store.path, expected)
	}
}

func TestCronScheduler_RunJobNow_DisabledJobStillRuns(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("manual run complete")
	agent := &resultAgent{session: agentSession}

	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	defer e.cancel()
	e.cronScheduler = scheduler
	scheduler.RegisterEngine("test", e)

	job := &CronJob{
		ID:          "manual1",
		Project:     "test",
		SessionKey:  "discord:channel-1:user-1",
		CronExpr:    "0 6 * * *",
		Prompt:      "summarize activity",
		Description: "Disabled daily summary",
		Enabled:     false,
		CreatedAt:   time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	if err := scheduler.RunJobNow("manual1"); err != nil {
		t.Fatalf("RunJobNow() error = %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sent := platform.getSent()
		if len(sent) >= 2 {
			if sent[0] != "⏰ Disabled daily summary" {
				t.Fatalf("sent[0] = %q, want cron start notice", sent[0])
			}
			if !strings.Contains(sent[1], "manual run complete") || !strings.Contains(sent[1], "manual1") {
				t.Fatalf("sent[1] = %q, want identified final result", sent[1])
			}
			found, lastRunSet, lastErr := cronJobRunStatus(store, "manual1")
			if !found {
				t.Fatal("expected stored job")
			}
			if !lastRunSet {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			if lastErr != "" {
				t.Fatalf("LastError = %q, want empty", lastErr)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for manual run messages, sent=%v", platform.getSent())
}

func TestCronScheduler_RunJobNow_NotFound(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	err = scheduler.RunJobNow("missing")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("RunJobNow() error = %v, want not found", err)
	}
}

func TestCronScheduler_RunJobNow_ProjectMissingFailsSynchronously(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	job := &CronJob{
		ID:         "missing-project",
		Project:    "ghost",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "0 6 * * *",
		Prompt:     "hello",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	err = scheduler.RunJobNow("missing-project")
	if err == nil || !errors.Is(err, ErrCronProjectNotFound) || !strings.Contains(err.Error(), `"ghost"`) {
		t.Fatalf("RunJobNow() error = %v, want missing project", err)
	}
}

func TestCronScheduler_RunJobNow_UsesSnapshot(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("snapshot complete")
	agent := &resultAgent{session: agentSession}

	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	defer e.cancel()
	e.cronScheduler = scheduler
	scheduler.RegisterEngine("test", e)

	job := &CronJob{
		ID:          "snapshot1",
		Project:     "test",
		SessionKey:  "discord:channel-1:user-1",
		CronExpr:    "0 6 * * *",
		Prompt:      "original prompt",
		Description: "Original description",
		Enabled:     true,
		CreatedAt:   time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	if err := scheduler.RunJobNow("snapshot1"); err != nil {
		t.Fatalf("RunJobNow() error = %v", err)
	}
	if !store.Update("snapshot1", "prompt", "mutated prompt") {
		t.Fatal("Update(prompt) returned false")
	}
	if !store.Update("snapshot1", "description", "Mutated description") {
		t.Fatal("Update(description) returned false")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sent := platform.getSent()
		if len(sent) >= 2 {
			if sent[0] != "⏰ Original description" {
				t.Fatalf("sent[0] = %q, want original description", sent[0])
			}
			if len(agentSession.sentPrompts) != 1 || !strings.Contains(agentSession.sentPrompts[0], "original prompt") {
				t.Fatalf("agent prompts = %#v, want original prompt", agentSession.sentPrompts)
			}
			if strings.Contains(agentSession.sentPrompts[0], "mutated prompt") {
				t.Fatalf("agent prompt used mutated value: %#v", agentSession.sentPrompts)
			}
			found, lastRunSet, _ := cronJobRunStatus(store, "snapshot1")
			if !found {
				t.Fatal("expected stored job")
			}
			if !lastRunSet {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for snapshot run, sent=%v", platform.getSent())
}

func cronJobRunStatus(store *CronStore, id string) (found bool, lastRunSet bool, lastErr string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, job := range store.jobs {
		if job.ID == id {
			return true, !job.LastRun.IsZero(), job.LastError
		}
	}
	return false, false, ""
}

type cronRunResult struct {
	id  string
	err error
}

func awaitCronRun(t *testing.T, completed <-chan cronRunResult, id string) {
	t.Helper()
	select {
	case result := <-completed:
		if result.id != id {
			t.Fatalf("completed cron job %q, want %q", result.id, id)
		}
		if result.err != nil {
			t.Fatalf("cron job %q failed: %v", id, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("cron job %q did not complete persistence", id)
	}
}

func TestCronJob_ExecutionTimeout(t *testing.T) {
	j := &CronJob{}
	if got := j.ExecutionTimeout(); got != defaultCronJobTimeout {
		t.Errorf("nil TimeoutMins: got %v, want %v", got, defaultCronJobTimeout)
	}
	zero := 0
	j.TimeoutMins = &zero
	if got := j.ExecutionTimeout(); got != 0 {
		t.Errorf("TimeoutMins=0: got %v, want 0", got)
	}
	five := 5
	j.TimeoutMins = &five
	if got := j.ExecutionTimeout(); got != 5*time.Minute {
		t.Errorf("TimeoutMins=5: got %v", got)
	}
}

func TestCronScheduler_AddJob_InvalidSessionMode(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	err = cs.AddJob(&CronJob{
		ID: "x1", Project: "p", SessionKey: "test:1:1",
		CronExpr: "0 6 * * *", Prompt: "hi", SessionMode: "bogus",
	})
	if err == nil {
		t.Fatal("expected error for invalid session_mode")
	}
}

func TestCronJob_UsesNewSessionPerRun(t *testing.T) {
	for _, mode := range []string{"new_per_run", "new-per-run", "NEW_PER_RUN"} {
		j := &CronJob{SessionMode: mode}
		if !j.UsesNewSessionPerRun() {
			t.Errorf("UsesNewSessionPerRun(%q) = false", mode)
		}
	}
	j := &CronJob{SessionMode: "reuse"}
	if j.UsesNewSessionPerRun() {
		t.Error("reuse should not use new session per run")
	}
}

func TestCronJob_JSONLegacyUnmarshal(t *testing.T) {
	raw := `{"id":"1","project":"p","session_key":"t:1:1","cron_expr":"0 6 * * *","prompt":"x","enabled":true}`
	var j CronJob
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		t.Fatal(err)
	}
	if j.SessionMode != "" {
		t.Errorf("legacy JSON: SessionMode = %q, want empty", j.SessionMode)
	}
	if j.TimeoutMins != nil {
		t.Errorf("legacy JSON: TimeoutMins = %v, want nil", j.TimeoutMins)
	}
}

func TestCronScheduler_AddJob_NegativeTimeoutMins(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	n := -1
	err = cs.AddJob(&CronJob{
		ID: "t1", Project: "p", SessionKey: "test:1:1",
		CronExpr: "0 6 * * *", Prompt: "hi", TimeoutMins: &n,
	})
	if err == nil {
		t.Fatal("expected error for negative timeout_mins")
	}
}

// TestCronScheduler_AddJob_EmptySessionKey verifies that AddJob refuses to
// persist a job without a session_key. Without this guard, ExecuteCronJob
// later fails at fire-time with `platform "" not found for session ""`,
// leaving an unrunnable job lingering in the store.
func TestCronScheduler_AddJob_EmptySessionKey(t *testing.T) {
	for _, tt := range []struct {
		name       string
		sessionKey string
	}{
		{"empty", ""},
		{"whitespace", "   "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewCronStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			cs := NewCronScheduler(store)
			err = cs.AddJob(&CronJob{
				ID: "j1", Project: "p", SessionKey: tt.sessionKey,
				CronExpr: "0 6 * * *", Prompt: "hi",
			})
			if err == nil {
				t.Fatalf("expected error for empty session_key, got nil")
			}
			if !strings.Contains(err.Error(), "session_key") {
				t.Errorf("error %q should mention session_key", err.Error())
			}
			if jobs := store.List(); len(jobs) != 0 {
				t.Errorf("store should be empty after rejected AddJob, got %d job(s)", len(jobs))
			}
		})
	}
}

func TestCronScheduler_AddJob_NormalizesSessionMode(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	job := &CronJob{
		ID: "n1", Project: "p", SessionKey: "test:1:1",
		CronExpr: "0 6 * * *", Prompt: "hi", SessionMode: "new-per-run",
	}
	if err := cs.AddJob(job); err != nil {
		t.Fatal(err)
	}
	if job.SessionMode != "new_per_run" {
		t.Errorf("SessionMode = %q, want new_per_run", job.SessionMode)
	}
}

// TestCronScheduler_AddJob_PreservesReuseOverride is a regression test for a
// bug where AddJob normalized SessionMode="reuse" to "" before storage, which
// then made cs.UsesNewSession fall back to the global default — silently
// flipping an explicit reuse override into new_per_run. The job should retain
// the explicit "reuse" intent end-to-end.
func TestCronScheduler_AddJob_PreservesReuseOverride(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	cs.SetDefaultSessionMode("new_per_run")

	job := &CronJob{
		ID: "r1", Project: "p", SessionKey: "test:1:1",
		CronExpr: "0 6 * * *", Prompt: "hi", SessionMode: "reuse",
	}
	if err := cs.AddJob(job); err != nil {
		t.Fatal(err)
	}
	if job.SessionMode != "reuse" {
		t.Errorf("after AddJob, SessionMode = %q, want \"reuse\"", job.SessionMode)
	}
	if cs.UsesNewSession(job) {
		t.Error("explicit reuse must override global new_per_run, but UsesNewSession returned true")
	}
}

func TestCronScheduler_UsesNewSession_GlobalDefault(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)

	// Test 1: global default is "new_per_run", job has no session_mode set
	cs.SetDefaultSessionMode("new_per_run")
	job := &CronJob{SessionMode: ""}
	if !cs.UsesNewSession(job) {
		t.Error("global new_per_run + job empty: expected UsesNewSession=true")
	}

	// Test 2: per-job "reuse" overrides global "new_per_run"
	job.SessionMode = "reuse"
	if cs.UsesNewSession(job) {
		t.Error("global new_per_run + job reuse: expected UsesNewSession=false")
	}

	// Test 3: per-job "new_per_run" overrides global default (reuse)
	cs.SetDefaultSessionMode("")
	job.SessionMode = "new_per_run"
	if !cs.UsesNewSession(job) {
		t.Error("global reuse + job new_per_run: expected UsesNewSession=true")
	}

	// Test 4: both global and job are default (reuse)
	job.SessionMode = ""
	if cs.UsesNewSession(job) {
		t.Error("global reuse + job empty: expected UsesNewSession=false")
	}
}

func TestCronStore_MarkRun(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	job := &CronJob{
		ID:         "markrun-test",
		Project:    "proj",
		SessionKey: "test:ch1",
		CronExpr:   "0 6 * * *",
		Prompt:     "hello",
		Enabled:    true,
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	// MarkRun should update LastRun
	before := time.Now()
	store.MarkRun("markrun-test", nil)
	after := time.Now()

	updated := store.Get("markrun-test")
	if updated.LastRun.IsZero() {
		t.Error("LastRun should be set after MarkRun")
	}
	if updated.LastRun.Before(before) || updated.LastRun.After(after) {
		t.Error("LastRun should be between before and after MarkRun call")
	}
}

func TestCronStore_ListByProject(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Add jobs for different projects
	jobs := []*CronJob{
		{ID: "j1", Project: "proj1", SessionKey: "s1", CronExpr: "0 6 * * *", Prompt: "p1"},
		{ID: "j2", Project: "proj1", SessionKey: "s2", CronExpr: "0 7 * * *", Prompt: "p2"},
		{ID: "j3", Project: "proj2", SessionKey: "s3", CronExpr: "0 8 * * *", Prompt: "p3"},
	}
	for _, j := range jobs {
		j.Enabled = true
		if err := store.Add(j); err != nil {
			t.Fatal(err)
		}
	}

	list := store.ListByProject("proj1")
	if len(list) != 2 {
		t.Errorf("ListByProject(proj1) = %d jobs, want 2", len(list))
	}

	list2 := store.ListByProject("proj2")
	if len(list2) != 1 {
		t.Errorf("ListByProject(proj2) = %d jobs, want 1", len(list2))
	}

	list3 := store.ListByProject("nonexistent")
	if len(list3) != 0 {
		t.Errorf("ListByProject(nonexistent) = %d jobs, want 0", len(list3))
	}
}

// TestCronScheduler_UpdateJob_EnabledNonBoolPreservesSchedule verifies that
// passing a non-bool value for the "enabled" field is rejected up-front and
// does NOT silently leave the scheduled cron entry removed. Before this fix,
// UpdateJob removed the entry before delegating to store.Update, so a type
// mismatch left the job marked Enabled but with no scheduled tick — the only
// recovery was a daemon restart.
func TestCronScheduler_UpdateJob_EnabledNonBoolPreservesSchedule(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)

	job := &CronJob{
		ID: "e1", Project: "p", SessionKey: "test:1:1",
		CronExpr: "0 6 * * *", Prompt: "hi", Enabled: true,
	}
	if err := cs.AddJob(job); err != nil {
		t.Fatal(err)
	}

	cs.mu.RLock()
	_, scheduledBefore := cs.entries[job.ID]
	cs.mu.RUnlock()
	if !scheduledBefore {
		t.Fatal("precondition: enabled job should be scheduled after AddJob")
	}

	// String "true" instead of bool true — what a misbehaving HTTP/management
	// API client could send.
	if err := cs.UpdateJob(job.ID, "enabled", "true"); err == nil {
		t.Fatal("UpdateJob with non-bool enabled value should return an error")
	}

	cs.mu.RLock()
	_, scheduledAfter := cs.entries[job.ID]
	cs.mu.RUnlock()
	if !scheduledAfter {
		t.Fatal("schedule was removed even though update failed; job will never fire again")
	}

	stored := store.Get(job.ID)
	if stored == nil || !stored.Enabled {
		t.Fatalf("stored job state should be unchanged on validation error, got %+v", stored)
	}
}

// TestCronScheduler_StartStopClean ensures Start/Stop are paired and the
// runLoop goroutine exits promptly, leaving no leaked timer or goroutine.
func TestCronScheduler_StartStopClean(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		cs.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return within 2s")
	}

	// A second Stop on an already-stopped scheduler must be a no-op.
	cs.Stop()
}

// TestCronScheduler_FiresDueJob verifies the runLoop actually fires jobs
// whose nextRun has elapsed. This is the baseline that confirms the
// sleep-recovery path can find work to do once the loop wakes.
func TestCronScheduler_FiresDueJob(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("fired")
	agent := &resultAgent{session: agentSession}

	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	defer e.cancel()

	cs := NewCronScheduler(store)
	e.cronScheduler = cs
	cs.RegisterEngine("test", e)

	job := &CronJob{
		ID:         "due",
		Project:    "test",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "* * * * *",
		Prompt:     "go",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	defer cs.Stop()

	// Backdate nextRun to stand in for "system slept past the scheduled
	// time". The next runLoop wake-up (≤ maxCronTimerSpan) must catch up
	// and fire the job. Order matters: do this AFTER Start so Start's
	// own scheduleJob call doesn't overwrite nextRun back into the future.
	cs.mu.Lock()
	if entry, ok := cs.entries[job.ID]; ok {
		entry.nextRun = time.Now().Add(-time.Hour)
	} else {
		cs.mu.Unlock()
		t.Fatal("entry not present after Start")
	}
	cs.mu.Unlock()
	cs.signalWakeUp()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, lastRunSet, _ := cronJobRunStatus(store, job.ID); lastRunSet {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job did not fire within 2s; sent=%v", platform.getSent())
}

// TestCronScheduler_SleepRecovery_PastDueFiresImmediately exercises the
// recovery path: when runLoop wakes and finds entries whose nextRun is in
// the past (e.g., system just resumed from sleep), the loop fires them on
// the same iteration without waiting for the next interval.
//
// We can't actually put the test process to sleep, but we can backdate
// nextRun by a large amount — that's exactly the post-sleep state we need
// the loop to handle.
func TestCronScheduler_SleepRecovery_PastDueFiresImmediately(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	cs := NewCronScheduler(store)
	dispatched := make(chan string, 1)
	cs.dispatchJob = func(job *CronJob, manual bool) {
		if !manual {
			dispatched <- job.ID
		}
	}

	job := &CronJob{
		ID:         "recover",
		Project:    "test",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "0 6 * * *", // 6 AM daily; irrelevant — we backdate
		Prompt:     "go",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	defer cs.Stop()

	// Wait long enough for the loop to be in its idle wait (1 hour).
	// Then backdate nextRun to simulate "system just woke after 8h".
	cs.mu.Lock()
	entry, ok := cs.entries[job.ID]
	if !ok {
		cs.mu.Unlock()
		t.Fatal("entry missing")
	}
	backdated := time.Now().Add(-8 * time.Hour)
	entry.nextRun = backdated
	cs.mu.Unlock()
	cs.signalWakeUp()

	select {
	case id := <-dispatched:
		if id != job.ID {
			t.Fatalf("dispatched job %q, want %q", id, job.ID)
		}
	case <-time.After(maxCronTimerSpan + 5*time.Second):
		t.Fatal("past-due job was not dispatched after wake-up")
	}
	cs.Stop() // joins fireDueJobs, including the schedule advancement
	cs.mu.RLock()
	prevRun, nextRun := entry.prevRun, entry.nextRun
	cs.mu.RUnlock()
	if !prevRun.Equal(backdated) || !nextRun.After(backdated) {
		t.Fatalf("schedule did not advance: prev=%v next=%v backdated=%v", prevRun, nextRun, backdated)
	}
}

// TestCronScheduler_AddJobDuringRunWakesLoop verifies that AddJob called
// while runLoop is sleeping correctly wakes the loop and starts the new
// schedule on the next tick. Without the wakeUp signal, the loop would
// wait out its full idle hour before noticing the new entry.
func TestCronScheduler_AddJobDuringRunWakesLoop(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("late-add")
	agent := &resultAgent{session: agentSession}

	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	defer e.cancel()

	cs := NewCronScheduler(store)
	e.cronScheduler = cs
	cs.RegisterEngine("test", e)

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	defer cs.Stop()

	// Add a job that should fire "very soon" — but it's already past
	// due, so the loop must wake up and fire it on the next tick.
	job := &CronJob{
		ID:         "late-add",
		Project:    "test",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "* * * * *",
		Prompt:     "go",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	cs.mu.Lock()
	cs.entries[job.ID] = &cronEntry{
		jobID:    job.ID,
		schedule: mustParseStandardForTest(t, job.CronExpr),
		nextRun:  time.Now().Add(-time.Second), // already due
	}
	cs.mu.Unlock()
	cs.signalWakeUp()

	deadline := time.Now().Add(timingTestBudget(maxCronTimerSpan) + 5*time.Second)
	for time.Now().Before(deadline) {
		if len(platform.getSent()) >= 2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("late-added job did not fire within %v", timingTestBudget(maxCronTimerSpan)+5*time.Second)
}

// TestCronScheduler_RemoveJobDuringRunPreventsFire verifies that calling
// RemoveJob mid-flight removes the schedule and prevents the runLoop from
// firing the deleted job.
func TestCronScheduler_RemoveJobDuringRunPreventsFire(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("should-not-run")
	agent := &resultAgent{session: agentSession}

	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	defer e.cancel()

	cs := NewCronScheduler(store)
	e.cronScheduler = cs
	cs.RegisterEngine("test", e)

	job := &CronJob{
		ID:         "ghost",
		Project:    "test",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "* * * * *",
		Prompt:     "go",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	// Pre-populate entries with a past-due nextRun so the loop tries to
	// fire it on the next tick. We then call RemoveJob BEFORE Start so
	// the loop never sees the entry.
	cs.mu.Lock()
	cs.entries[job.ID] = &cronEntry{
		jobID:    job.ID,
		schedule: mustParseStandardForTest(t, job.CronExpr),
		nextRun:  time.Now().Add(-time.Second),
	}
	cs.mu.Unlock()

	cs.RemoveJob(job.ID)

	// After RemoveJob the entry must be gone and the store must reflect
	// the deletion. The job no longer exists in either place, so even
	// if the loop ran it would have nothing to schedule.
	cs.mu.RLock()
	_, stillThere := cs.entries[job.ID]
	cs.mu.RUnlock()
	if stillThere {
		t.Fatal("RemoveJob did not remove entry from cs.entries")
	}
	if store.Get(job.ID) != nil {
		t.Fatal("RemoveJob did not remove job from store")
	}

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	defer cs.Stop()

	// A short poll is enough: if the entry was removed before Start, the
	// loop has nothing to schedule. We don't need to wait maxCronTimerSpan
	// because the absence of an entry is a structural invariant, not a
	// timing race. (The FiresDueJob test verifies the positive case.)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if sent := platform.getSent(); len(sent) > 0 {
			t.Fatalf("removed job fired anyway; sent=%v", sent)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestCronScheduler_DisableJobStopsFiring verifies DisableJob removes the
// schedule from entries and the runLoop won't fire it on subsequent ticks.
func TestCronScheduler_DisableJobStopsFiring(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("should-not-run")
	agent := &resultAgent{session: agentSession}

	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	defer e.cancel()

	cs := NewCronScheduler(store)
	e.cronScheduler = cs
	cs.RegisterEngine("test", e)

	job := &CronJob{
		ID:         "off",
		Project:    "test",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "* * * * *",
		Prompt:     "go",
		Enabled:    true,
		CreatedAt:  time.Now(),
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	// Start with a past-due entry. The loop will try to fire it on the
	// next tick. We then call DisableJob; the loop's signal handler
	// must drop the entry before firing it.
	cs.mu.Lock()
	cs.entries[job.ID] = &cronEntry{
		jobID:    job.ID,
		schedule: mustParseStandardForTest(t, job.CronExpr),
		nextRun:  time.Now().Add(-time.Second),
	}
	cs.mu.Unlock()

	if err := cs.Start(); err != nil {
		t.Fatal(err)
	}
	defer cs.Stop()

	if err := cs.DisableJob(job.ID); err != nil {
		t.Fatal(err)
	}

	cs.mu.RLock()
	_, stillScheduled := cs.entries[job.ID]
	cs.mu.RUnlock()
	if stillScheduled {
		t.Fatal("DisableJob should remove entry from cs.entries")
	}

	// Short poll: any fire would happen within ~maxCronTimerSpan, but
	// structurally the entry is gone, so we don't need to wait the
	// full cap. 1s is plenty for a goroutine to race ahead of us.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if sent := platform.getSent(); len(sent) > 0 {
			t.Fatalf("disabled job fired anyway; sent=%v", sent)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestCronScheduler_MultipleJobsAllFire verifies that when several entries
// are due at the same time (e.g., all due after a long sleep), fireDueJobs
// iterates every entry and advances each schedule independently.
//
// We invoke fireDueJobs directly so the test doesn't depend on the agent
// session plumbing (which sends the result through the engine). The check
// we care about — every due entry's nextRun is updated — is purely a
// scheduler-level invariant.
func TestCronScheduler_MultipleJobsAllFire(t *testing.T) {
	dir := t.TempDir()
	store, err := NewCronStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)

	const n = 3
	dispatched := make(map[string]int, n)
	cs.dispatchJob = func(job *CronJob, manual bool) {
		if manual {
			t.Errorf("scheduled job %q dispatched as manual", job.ID)
		}
		dispatched[job.ID]++
	}
	ids := make([]string, n)
	priorRuns := make(map[string]time.Time, n)
	for i := 0; i < n; i++ {
		job := &CronJob{
			ID:         fmt.Sprintf("multi%d", i),
			Project:    "test",
			SessionKey: "test:ch1",
			CronExpr:   "* * * * *",
			Prompt:     "go",
			Enabled:    true,
			CreatedAt:  time.Now(),
		}
		if err := store.Add(job); err != nil {
			t.Fatal(err)
		}
		ids[i] = job.ID

		priorRuns[job.ID] = time.Now().Add(-time.Hour)
		cs.entries[job.ID] = &cronEntry{
			jobID:    job.ID,
			schedule: mustParseStandardForTest(t, job.CronExpr),
			nextRun:  priorRuns[job.ID],
		}
	}

	// Fire directly so dispatch and schedule advancement are both observed
	// without involving Engine execution or a platform reply.
	beforeFire := time.Now()
	cs.fireDueJobs()

	// Every entry's nextRun should now be in the future (the schedule
	// has been advanced past the past-due state).
	for _, id := range ids {
		if dispatched[id] != 1 {
			t.Errorf("job %s dispatched %d times, want 1", id, dispatched[id])
		}
		cs.mu.RLock()
		e, ok := cs.entries[id]
		cs.mu.RUnlock()
		if !ok {
			t.Fatalf("entry %s missing after fireDueJobs", id)
		}
		if !e.prevRun.Equal(priorRuns[id]) {
			t.Errorf("entry %s: prevRun=%v, want %v", id, e.prevRun, priorRuns[id])
		}
		if !e.nextRun.After(beforeFire) || !e.nextRun.After(e.prevRun) {
			t.Errorf("entry %s: prevRun=%v nextRun=%v, want advancement past %v", id, e.prevRun, e.nextRun, beforeFire)
		}
	}
}

func mustParseStandardForTest(t *testing.T, expr string) cron.Schedule {
	t.Helper()
	s, err := cron.ParseStandard(expr)
	if err != nil {
		t.Fatalf("cron.ParseStandard(%q) failed: %v", expr, err)
	}
	return s
}

// TestCronTimeout_StopsOnlyExactRun is the regression test for two concurrent
// cron runs under the same SessionKey: only the run that timed out may be
// cancelled, the sibling run must survive. The previous prefix-scan fix stopped
// both.
func TestCronTimeout_StopsOnlyExactRun(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, nil, "", LangEnglish)
	defer e.cancel()

	p := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	base := "discord:channel-1:user-1"
	timedOut := base + "#cron:s1"
	sibling := base + "#cron:s2"
	e.interactiveMu.Lock()
	e.interactiveStates[timedOut] = &interactiveState{platform: p, replyCtx: "ctx", eventsNeedResync: true}
	e.interactiveStates[sibling] = &interactiveState{platform: p, replyCtx: "ctx", eventsNeedResync: true}
	e.interactiveMu.Unlock()

	if !stopCronRun(e, CronRunHandle{TurnKey: timedOut, RunSessionKey: base}) {
		t.Fatal("stopCronRun returned false for the timed-out run")
	}

	e.interactiveMu.Lock()
	_, timedOutAlive := e.interactiveStates[timedOut]
	_, siblingAlive := e.interactiveStates[sibling]
	e.interactiveMu.Unlock()
	if timedOutAlive {
		t.Error("timed-out run's state still present")
	}
	if !siblingAlive {
		t.Error("sibling cron run under the same SessionKey was stopped")
	}
}

// TestCronTimeout_WorkDirRunDoesNotStopInteractiveTurn covers the second gate
// blocker: in multi-workspace mode the run key is
// "<workDir>:<sessionKey>#cron:<sid>", which the old bare-key prefix scan
// missed. It then fell back to the bare session key and stopped an unrelated
// interactive turn instead. The exact run handle stops the run and leaves the
// interactive turn alone.
func TestCronTimeout_WorkDirRunDoesNotStopInteractiveTurn(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, nil, "", LangEnglish)
	defer e.cancel()

	p := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "slack"},
	}
	base := "slack:C1:U1"
	runKey := "/ws/project:" + base + "#cron:s7"
	interactiveKey := base
	e.interactiveMu.Lock()
	e.interactiveStates[runKey] = &interactiveState{platform: p, replyCtx: "ctx", eventsNeedResync: true}
	e.interactiveStates[interactiveKey] = &interactiveState{platform: p, replyCtx: "ctx", eventsNeedResync: true}
	e.interactiveMu.Unlock()

	handle := CronRunHandle{TurnKey: runKey, RunSessionKey: base, WorkspaceDir: "/ws/project"}
	if !stopCronRun(e, handle) {
		t.Fatal("stopCronRun returned false for the workspace-prefixed run")
	}

	e.interactiveMu.Lock()
	_, runAlive := e.interactiveStates[runKey]
	_, interactiveAlive := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if runAlive {
		t.Error("workspace-prefixed cron run state still present")
	}
	if !interactiveAlive {
		t.Error("unrelated interactive turn on the bare session key was stopped")
	}
}

// blockingCronSession is an agent session whose turn blocks (it never emits an
// EventResult) until Close is called. Liveness is atomic so a turn loop reading
// Alive() does not race the engine's async Close under -race.
type blockingCronSession struct {
	events chan Event
	alive  atomic.Bool
	once   sync.Once
}

func newBlockingCronSession() *blockingCronSession {
	s := &blockingCronSession{events: make(chan Event, 1)}
	s.alive.Store(true)
	return s
}

func (s *blockingCronSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	return nil
}
func (s *blockingCronSession) RespondPermission(string, PermissionResult) error { return nil }
func (s *blockingCronSession) Events() <-chan Event                             { return s.events }
func (s *blockingCronSession) CurrentSessionID() string                         { return "cron-block" }
func (s *blockingCronSession) Alive() bool                                      { return s.alive.Load() }
func (s *blockingCronSession) Close() error {
	s.once.Do(func() {
		s.alive.Store(false)
		close(s.events)
	})
	return nil
}

// TestExecuteCronRun_TimeoutCancelsRunAndUnwinds drives the real timeout wiring
// end to end: a blocking agent turn times out, its exact turn is cancelled from
// the handle carried out of run creation, and the run goroutine unwinds within
// the bounded wait (asserted by elapsed << cronStopWait).
func TestExecuteCronRun_TimeoutCancelsRunAndUnwinds(t *testing.T) {
	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	e := NewEngine("test", &resultAgent{session: newBlockingCronSession()}, []Platform{platform}, "", LangEnglish)
	defer e.cancel()

	job := &CronJob{ID: "job-timeout", SessionKey: "discord:channel-1:user-1", Prompt: "long task"}

	start := time.Now()
	err := executeCronRun(&CronScheduler{}, e, job, true, nil, 100*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("executeCronRun() error = %v, want timeout", err)
	}
	if elapsed >= cronStopWait {
		t.Fatalf("executeCronRun() waited %v; the run goroutine never unwound", elapsed)
	}

	e.interactiveMu.Lock()
	var live int
	for k := range e.interactiveStates {
		if strings.Contains(k, "#cron:") {
			live++
		}
	}
	e.interactiveMu.Unlock()
	if live != 0 {
		t.Errorf("cron turn states still live after timeout: %d", live)
	}
}

// cron edit <id> session_mode reuse must be accepted, like cron add (#2514).
func TestCronScheduler_UpdateJob_AcceptsReuseSessionMode(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCronScheduler(store)
	job := &CronJob{ID: "r1", Project: "p", SessionKey: "test:1:1", CronExpr: "0 6 * * *", Prompt: "hi", Enabled: true, SessionMode: "new_per_run"}
	if err := cs.AddJob(job); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"reuse", "new-per-run", "reuse"} {
		if err := cs.UpdateJob(job.ID, "session_mode", v); err != nil {
			t.Fatalf("UpdateJob(session_mode=%q) error = %v", v, err)
		}
	}
	if got := store.Get(job.ID); got == nil || got.UsesNewSessionPerRun() {
		t.Fatalf("after setting reuse, job = %+v; want a reuse job", got)
	}
	if err := cs.UpdateJob(job.ID, "session_mode", "sometimes"); err == nil {
		t.Fatal("UpdateJob accepted an unknown session_mode")
	}
}
