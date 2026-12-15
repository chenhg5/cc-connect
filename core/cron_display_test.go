package core

import (
	"strings"
	"testing"
	"time"
)

// TestCronExprToHuman_TimezonePrefix: robfig/cron accepts a leading
// CRON_TZ=/TZ= field, but CronExprToHuman only understood 5 fields and fell
// back to echoing the raw expression.
func TestCronExprToHuman_TimezonePrefix(t *testing.T) {
	for _, prefix := range []string{"CRON_TZ=", "TZ="} {
		if got := CronExprToHuman(prefix+"Asia/Shanghai 0 15 * * *", LangChinese); got != "每天 15:00" {
			t.Errorf("%s: got %q, want %q", prefix, got, "每天 15:00")
		}
	}
	// A pinned zone is surfaced next to the human text; plain expressions are untouched.
	if got := cronDisplaySchedule("CRON_TZ=Asia/Shanghai 0 15 * * *", LangEnglish); got != "Daily at 15:00 (Asia/Shanghai)" {
		t.Errorf("got %q", got)
	}
	if got := cronDisplaySchedule("0 15 * * *", LangEnglish); got != "Daily at 15:00" {
		t.Errorf("got %q", got)
	}
}

// TestCronDisplay_UsesScheduleTimezone is the regression test for /cron
// output rendering next/last run of a CRON_TZ job in the process-local zone,
// which made "0 15 * * *" (Asia/Shanghai) show up as e.g. 03:00 on a UTC-4
// host. Both the card and the plain-text list must format in the schedule's
// own zone and say which zone that is.
func TestCronDisplay_UsesScheduleTimezone(t *testing.T) {
	// Pick a schedule zone whose offset differs from this process's local zone
	// without changing time.Local while other tests still have timers running.
	var zoneName string
	var loc *time.Location
	var last time.Time
	for _, candidate := range []string{"Asia/Shanghai", "UTC"} {
		candidateLoc, err := time.LoadLocation(candidate)
		if err != nil {
			t.Fatal(err)
		}
		candidateLast := time.Date(2026, 9, 19, 15, 0, 0, 0, candidateLoc)
		_, scheduleOffset := candidateLast.Zone()
		_, localOffset := candidateLast.In(time.Local).Zone()
		if scheduleOffset != localOffset {
			zoneName, loc, last = candidate, candidateLoc, candidateLast
			break
		}
	}
	if loc == nil {
		t.Fatal("no schedule zone differs from local time")
	}

	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	expr := "CRON_TZ=" + zoneName + " 0 15 * * *"
	if err := store.Add(&CronJob{ID: "display", Project: "test", SessionKey: "test:ch1", CronExpr: expr, Prompt: "task", Enabled: true, LastRun: last.In(time.Local)}); err != nil {
		t.Fatal(err)
	}
	e := NewEngine("test", &stubAgent{}, nil, "", LangChinese)
	e.cronScheduler = NewCronScheduler(store)
	if err := e.cronScheduler.AddJob(&CronJob{ID: "next", Project: "test", SessionKey: "test:ch1", CronExpr: expr, Prompt: "next", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if loc := cronDisplayLocation(expr); loc.String() != zoneName {
		t.Fatalf("cronDisplayLocation = %v", loc)
	}
	next := e.cronScheduler.NextRun("next").In(loc)
	if next.Hour() != 15 || next.Minute() != 0 {
		t.Fatalf("next run in schedule zone = %v, want 15:00", next)
	}
	now := time.Now()
	wantNext := "下次执行: " + next.Format(cronTimeFormat(next, now.In(loc)))
	wantLast := last.Format(cronTimeFormat(last, now.In(loc)))
	localLast := last.In(time.Local)
	wrongLast := localLast.Format(cronTimeFormat(localLast, now.In(time.Local)))
	wantSchedule := "每天 15:00 (" + zoneName + ")"

	text := e.renderCronCard("test:ch1", "").RenderText()
	for _, want := range []string{wantSchedule, wantLast, wantNext} {
		if !strings.Contains(text, want) {
			t.Errorf("card missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, wrongLast) {
		t.Errorf("card rendered last run in local zone:\n%s", text)
	}

	p := &stubPlatformEngine{n: "test"}
	e.cmdCronList(p, &Message{SessionKey: "test:ch1"})
	plain := strings.Join(p.getSent(), "\n")
	for _, want := range []string{wantSchedule, wantLast, wantNext} {
		if !strings.Contains(plain, want) {
			t.Errorf("list missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, wrongLast) {
		t.Errorf("list rendered last run in local zone:\n%s", plain)
	}
}
