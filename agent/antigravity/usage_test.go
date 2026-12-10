package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseAgyUsage(t *testing.T) {
	out := "Gemini Models\tWeekly Limit Remaining\t72%\t2026-12-14T12:17:05Z\n" +
		"Gemini Models\tFive Hour Limit Remaining\t1%\t2026-12-09T14:01:16Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t0%\t2026-12-14T14:38:52Z\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\tdisabled\t\n"
	now := mustParseTime(t, "2026-12-09T13:00:00Z")

	report := parseAgyUsage(out, now)
	if report == nil {
		t.Fatal("parseAgyUsage returned nil")
	}
	if report.Provider != "antigravity" {
		t.Fatalf("Provider = %q, want antigravity", report.Provider)
	}
	if len(report.Buckets) != 2 {
		t.Fatalf("buckets = %+v, want 2", report.Buckets)
	}

	gemini := report.Buckets[0]
	if gemini.Name != "Gemini Models" {
		t.Fatalf("first bucket = %q", gemini.Name)
	}
	if !gemini.Allowed || gemini.LimitReached {
		t.Fatalf("gemini flags = allowed:%v limitReached:%v", gemini.Allowed, gemini.LimitReached)
	}
	if len(gemini.Windows) != 2 {
		t.Fatalf("gemini windows = %+v, want 2", gemini.Windows)
	}
	weekly, fiveHour := gemini.Windows[0], gemini.Windows[1]
	if weekly.WindowSeconds != 7*24*60*60 || weekly.UsedPercent != 28 {
		t.Fatalf("weekly window = %+v", weekly)
	}
	if weekly.ResetAtUnix != mustParseTime(t, "2026-12-14T12:17:05Z").Unix() {
		t.Fatalf("weekly reset = %d", weekly.ResetAtUnix)
	}
	if fiveHour.WindowSeconds != 5*60*60 || fiveHour.UsedPercent != 99 {
		t.Fatalf("five-hour window = %+v", fiveHour)
	}
	if fiveHour.ResetAfterSeconds != 61*60+16 {
		t.Fatalf("five-hour resetAfter = %d, want 3676", fiveHour.ResetAfterSeconds)
	}

	gpt := report.Buckets[1]
	if !gpt.LimitReached {
		t.Fatalf("gpt bucket should be at its limit: %+v", gpt)
	}
	if len(gpt.Windows) != 1 {
		t.Fatalf("disabled window should be omitted, got %+v", gpt.Windows)
	}
}

func TestParseAgyUsage_RejectsGarbage(t *testing.T) {
	if report := parseAgyUsage("usage: agy usage\n", mustParseTime(t, "2026-12-09T13:00:00Z")); report != nil {
		t.Fatalf("parseAgyUsage = %+v, want nil", report)
	}
}

func TestGetUsage_RunsAgyUsageThroughConfiguredCommand(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "agy")
	body := "#!/bin/sh\n" +
		"for last; do :; done\n" +
		"[ \"$last\" = usage ] || exit 1\n" +
		"printf 'Gemini Models\\tWeekly Limit Remaining\\t72%%\\t2026-12-14T12:17:05Z\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cmd: script, activeIdx: -1}
	report, err := a.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if len(report.Buckets) != 1 || report.Buckets[0].Windows[0].UsedPercent != 28 {
		t.Fatalf("report = %+v", report)
	}
}

func TestGetUsage_PropagatesCommandFailure(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "agy")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cmd: script, activeIdx: -1}
	if _, err := a.GetUsage(context.Background()); err == nil {
		t.Fatal("GetUsage succeeded, want error")
	}
}

func mustParseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
