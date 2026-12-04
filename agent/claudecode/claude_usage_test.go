package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClaudeUsageResetErrorOmitsRawInput(t *testing.T) {
	const sentinel = "SENTINEL_RESET_LABEL_CONTENT"
	_, err := parseClaudeUsageResetTime(sentinel, time.Now())
	if err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("unsafe usage reset error: %v", err)
	}
}

func TestPromptActionForScreen_Claude2336FolderTrust(t *testing.T) {
	const prompt = "Quick safety check: Is this a project you created or one you trust?\n"
	const footer = "Enter to confirm · Esc to cancel"
	for _, tc := range []struct {
		name, screen, want string
	}{
		{"no selected in 2.1.330", prompt + "❯ No, exit\n  Yes, I trust this folder\n" + footer, "\x1b[B\r"},
		{"yes selected", prompt + "  No, exit\n❯ Yes, I trust this folder\n" + footer, "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextClaudeUsageProbeAction(tc.screen, &claudeUsageProbeState{}, time.Now()); got != tc.want {
				t.Fatalf("nextClaudeUsageProbeAction() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeClaudeUsageOutput_RendersCursorMoves(t *testing.T) {
	raw := "" +
		"\x1b[?2026h\rSettings:\x1b[1CStatus\x1b[1CConfig\x1b[1CUsage (tab to cycle)\r\n" +
		"\x1b]8;;https://code.claude.com/docs/en/security\aSecurity guide\x1b]8;;\a\r\n" +
		"Current session\r\n" +
		"\x1b[32m1% used\x1b[0m\r\n"

	terminal := newClaudeUsageTerminal()
	terminal.Write([]byte(raw))
	got := normalizeClaudeUsageText(terminal.String())
	if strings.Contains(got, "\x1b") {
		t.Fatalf("sanitizeClaudeUsageOutput still contains escape codes: %q", got)
	}
	if !strings.Contains(got, "Settings: Status Config Usage (tab to cycle)") {
		t.Fatalf("sanitized output missing spaced header: %q", got)
	}
	if !strings.Contains(got, "Security guide") {
		t.Fatalf("sanitized output missing link text: %q", got)
	}
}

func TestParseClaudeUsageReport_Success(t *testing.T) {
	loc := mustLoadLocation(t, "Asia/Seoul")
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, loc)
	text := strings.TrimSpace(`
Current session
1% used
Resets 3:59pm (Asia/Seoul)

Current week (all models)
2% used
Resets Dec 23, 4:59pm (Asia/Seoul)

Extra usage
Extra usage not enabled
`)

	report, err := parseClaudeUsageReport(text, now)
	if err != nil {
		t.Fatalf("parseClaudeUsageReport returned error: %v", err)
	}
	if report.Provider != "claudecode" {
		t.Fatalf("Provider = %q, want claudecode", report.Provider)
	}
	if len(report.Buckets) != 1 {
		t.Fatalf("Buckets = %d, want 1", len(report.Buckets))
	}
	if len(report.Buckets[0].Windows) != 2 {
		t.Fatalf("Windows = %d, want 2", len(report.Buckets[0].Windows))
	}

	session := report.Buckets[0].Windows[0]
	if session.Name != "Current session" {
		t.Fatalf("session.Name = %q", session.Name)
	}
	if session.WindowSeconds != 18000 {
		t.Fatalf("session.WindowSeconds = %d, want 18000", session.WindowSeconds)
	}
	if session.UsedPercent != 1 {
		t.Fatalf("session.UsedPercent = %d, want 1", session.UsedPercent)
	}
	if session.ResetAfterSeconds != 14340 {
		t.Fatalf("session.ResetAfterSeconds = %d, want 14340", session.ResetAfterSeconds)
	}

	week := report.Buckets[0].Windows[1]
	if week.Name != "Current week" {
		t.Fatalf("week.Name = %q", week.Name)
	}
	if week.WindowSeconds != 604800 {
		t.Fatalf("week.WindowSeconds = %d, want 604800", week.WindowSeconds)
	}
	if week.UsedPercent != 2 {
		t.Fatalf("week.UsedPercent = %d, want 2", week.UsedPercent)
	}
	if week.ResetAfterSeconds != 104340 {
		t.Fatalf("week.ResetAfterSeconds = %d, want 104340", week.ResetAfterSeconds)
	}
}

func TestParseClaudeUsageReport_MissingOptionalFields(t *testing.T) {
	loc := mustLoadLocation(t, "Asia/Seoul")
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, loc)
	text := strings.TrimSpace(`
Current session
15% used
Resets 3:00pm (Asia/Seoul)

Current week
47% used
Resets Dec 23, 11:30am (Asia/Seoul)
`)

	report, err := parseClaudeUsageReport(text, now)
	if err != nil {
		t.Fatalf("parseClaudeUsageReport returned error: %v", err)
	}
	if report.Email != "" {
		t.Fatalf("Email = %q, want empty", report.Email)
	}
	if report.AccountID != "" {
		t.Fatalf("AccountID = %q, want empty", report.AccountID)
	}
	if report.UserID != "" {
		t.Fatalf("UserID = %q, want empty", report.UserID)
	}
	if report.Plan != "" {
		t.Fatalf("Plan = %q, want empty", report.Plan)
	}
	if len(report.Buckets) != 1 || len(report.Buckets[0].Windows) != 2 {
		t.Fatalf("unexpected bucket layout: %+v", report.Buckets)
	}
}

func TestParseClaudeUsageReport_UpgradeRequired(t *testing.T) {
	text := "Unknown command: /usage"
	_, err := parseClaudeUsageReport(text, time.Now())
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "upgrade") {
		t.Fatalf("err = %v, want upgrade guidance", err)
	}
}

// When Claude Code cannot load usage data, its /usage panel shows an error
// instead of the usage bars. The probe used to keep waiting for bars that never
// appear and failed with a generic timeout; it must report the error right away.
func TestDetectClaudeUsageOutputError_FailedToLoadUsageData(t *testing.T) {
	// The panel as rendered by Claude Code 2.1.318 when its usage request fails.
	screen := strings.TrimSpace(`
Settings Status Config Usage Stats

Session

Total cost: $0.0000
Total duration (API): 0s
Total duration (wall): 5s
Total code changes: 0 lines added, 0 lines removed
Usage: 0 input, 0 output, 0 cache read, 0 cache write

Error: Failed to load usage data

r to retry · Esc to cancel
`)

	err := detectClaudeUsageOutputError(screen, "")
	if err == nil || !strings.Contains(err.Error(), "Failed to load usage data") {
		t.Fatalf("err = %v, want the failed-to-load error", err)
	}
	if _, err := parseClaudeUsageReport(screen, time.Now()); err == nil || !strings.Contains(err.Error(), "could not load usage data") {
		t.Fatalf("parseClaudeUsageReport err = %v, want the failed-to-load error", err)
	}

	// If the usage bars did render, an error elsewhere on the panel must not
	// hide them.
	withBars := screen + "\n\nCurrent session\n19% used\nResets 7:20pm (UTC)\n\nCurrent week (all models)\n16% used\nResets Nov 21, 11am (UTC)"
	if err := detectClaudeUsageOutputError(withBars, ""); err != nil {
		t.Fatalf("err = %v, want nil when usage bars are present", err)
	}
}

func TestParseClaudeUsageReport_LoginRequired(t *testing.T) {
	text := "Please run `claude auth login` to continue."
	_, err := parseClaudeUsageReport(text, time.Now())
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "login") {
		t.Fatalf("err = %v, want login guidance", err)
	}
}

func TestParseClaudeUsageReport_MissingWindowFields(t *testing.T) {
	loc := mustLoadLocation(t, "Asia/Seoul")
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, loc)
	text := strings.TrimSpace(`
Current session
Resets 3:00pm (Asia/Seoul)

Current week
47% used
Resets Dec 23, 11:30am (Asia/Seoul)
`)

	// The weekly block still parses, so it is reported on its own.
	report, err := parseClaudeUsageReport(text, now)
	if err != nil {
		t.Fatalf("parseClaudeUsageReport returned error: %v", err)
	}
	if got := report.Buckets[0].Windows; len(got) != 1 || got[0].Name != "Current week" || got[0].UsedPercent != 47 {
		t.Fatalf("windows = %+v, want only the weekly block", got)
	}

	// With neither block parseable the report fails on the first block.
	_, err = parseClaudeUsageReport("Current session\nResets 3:00pm\nCurrent week\nResets 4pm", now)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "current session") {
		t.Fatalf("err = %v, want current session parse error", err)
	}
}

func TestParseClaudeUsageReport_UnknownResetTimeDoesNotFail(t *testing.T) {
	loc := mustLoadLocation(t, "America/Los_Angeles")
	now := time.Date(2026, time.March, 30, 11, 0, 0, 0, loc)
	text := strings.TrimSpace(`
Current session
14% used
Resets later today somehow

Current week
33% used
Resets Apr 2, 4pm (America/Los_Angeles)
`)

	report, err := parseClaudeUsageReport(text, now)
	if err != nil {
		t.Fatalf("parseClaudeUsageReport returned error: %v", err)
	}
	if len(report.Buckets) != 1 || len(report.Buckets[0].Windows) != 2 {
		t.Fatalf("unexpected bucket layout: %+v", report.Buckets)
	}
	session := report.Buckets[0].Windows[0]
	if session.UsedPercent != 14 {
		t.Fatalf("session.UsedPercent = %d, want 14", session.UsedPercent)
	}
	if session.ResetAfterSeconds != 0 || session.ResetAtUnix != 0 {
		t.Fatalf("session reset should be unknown, got %+v", session)
	}
}

func TestParseClaudeUsageReport_MissingResetTimeDoesNotFail(t *testing.T) {
	loc := mustLoadLocation(t, "America/Los_Angeles")
	now := time.Date(2026, time.March, 30, 11, 0, 0, 0, loc)
	text := strings.TrimSpace(`
Current session
14% used

Current week
33% used
Resets Apr 2, 4pm (America/Los_Angeles)
`)

	report, err := parseClaudeUsageReport(text, now)
	if err != nil {
		t.Fatalf("parseClaudeUsageReport returned error: %v", err)
	}
	session := report.Buckets[0].Windows[0]
	if session.UsedPercent != 14 {
		t.Fatalf("session.UsedPercent = %d, want 14", session.UsedPercent)
	}
	if session.ResetAfterSeconds != 0 || session.ResetAtUnix != 0 {
		t.Fatalf("session reset should be absent, got %+v", session)
	}
}

func TestParseClaudeUsageResetTime_AllowsWholeHourWithTimezone(t *testing.T) {
	loc := mustLoadLocation(t, "America/Los_Angeles")
	now := time.Date(2026, time.March, 30, 11, 0, 0, 0, loc)

	resetAt, err := parseClaudeUsageResetTime("2pm (America/Los_Angeles)", now)
	if err != nil {
		t.Fatalf("parseClaudeUsageResetTime returned error: %v", err)
	}

	want := time.Date(2026, time.March, 30, 14, 0, 0, 0, loc)
	if !resetAt.Equal(want) {
		t.Fatalf("resetAt = %v, want %v", resetAt, want)
	}
}

func TestParseClaudeUsageResetTime_AllowsMonthDayWholeHour(t *testing.T) {
	loc := mustLoadLocation(t, "America/Los_Angeles")
	now := time.Date(2026, time.March, 30, 11, 0, 0, 0, loc)

	resetAt, err := parseClaudeUsageResetTime("Apr 2, 4pm (America/Los_Angeles)", now)
	if err != nil {
		t.Fatalf("parseClaudeUsageResetTime returned error: %v", err)
	}

	want := time.Date(2026, time.April, 2, 16, 0, 0, 0, loc)
	if !resetAt.Equal(want) {
		t.Fatalf("resetAt = %v, want %v", resetAt, want)
	}
}

func TestAgentGetUsageSmoke(t *testing.T) {
	if os.Getenv("CC_CONNECT_SMOKE_CLAUDE_USAGE") == "" {
		t.Skip("set CC_CONNECT_SMOKE_CLAUDE_USAGE=1 to run")
	}
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skipf("environment not suitable: %v", err)
	}

	a := &Agent{workDir: ".", mode: "plan"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	report, err := a.GetUsage(ctx)
	if err != nil {
		t.Fatalf("GetUsage returned error: %v", err)
	}
	if report == nil || len(report.Buckets) != 1 || len(report.Buckets[0].Windows) != 2 {
		t.Fatal("expected session and weekly usage windows")
	}
	windows := report.Buckets[0].Windows
	t.Logf("current session: %d%%; current week: %d%%", windows[0].UsedPercent, windows[1].UsedPercent)
}

func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestClaudeUsageProbeWaitsForPromptAndSelectsTrust(t *testing.T) {
	const trustPrompt = "Quick safety check: Is this a project you created or one you trust?\n"
	for _, tc := range []struct{ name, screen, want string }{
		{"no startup output", "", ""},
		{"partial trust dialog", trustPrompt + "❯ No, exit", ""},
		{"no selected", trustPrompt + "❯ No, exit\nYes, I trust this folder", "\x1b[B\r"},
		{"yes selected", trustPrompt + "No, exit\n❯ Yes, I trust this folder", "\r"},
		{"interactive prompt", "❯", "/usage"},
		{"another selection", "❯ Continue", ""},
		{"unquoted Try item", "❯ Try again", ""},
		{"quoted Try item with trailing label", `❯ Try "fix this" (recommended)`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextClaudeUsageProbeAction(tc.screen, &claudeUsageProbeState{}, time.Now()); got != tc.want {
				t.Fatalf("action = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClaudeUsageProbeSubmitsOnlyAfterCommandAppears(t *testing.T) {
	var state claudeUsageProbeState
	now := time.Now()
	for _, tc := range []struct {
		after        time.Duration
		screen, want string
	}{
		{0, `❯ Try "fix a failing test"`, "/usage"},
		{time.Second, `❯ Try "fix a failing test"`, ""},
		{2 * time.Second, "❯ /usag", ""},
		{3 * time.Second, "❯ /usage Show session cost", ""},
		{4 * time.Second, "❯ /usage\n❯ /usage Show session cost", "\r"},
		{5 * time.Second, "❯ /usage", ""},
		{6 * time.Second, "❯", ""},
	} {
		if got := nextClaudeUsageProbeAction(normalizeClaudeUsageText(tc.screen), &state, now.Add(tc.after)); got != tc.want {
			t.Fatalf("action for %q = %q, want %q", tc.screen, got, tc.want)
		}
	}
}

func TestClaudeUsageAbsoluteCursorColumns(t *testing.T) {
	trust := "\x1b]0;window title\x1b\\Quick\x1b[8Gsafety\x1b[15Gcheck:\r\n" +
		"\x1b[2G❯\x1b[4GNo,\x1b[8Gexit\r\n\x1b[4GYes,\x1b[9GI\x1b[11Gtrust\x1b[17Gthis\x1b[22Gfolder\r\n"
	usage := "\x1b[2GCurrent\x1b[10Gsession\r\n\x1b[2G0%\x1b[5Gused\r\n" +
		"\x1b[2GCurrent\x1b[10Gweek\x1b[15G(all\x1b[20Gmodels)\r\n\x1b[2G23%\x1b[6Gused\r\n"
	for _, size := range []int{1, 2, 3, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			render := func(raw string) string {
				terminal := newClaudeUsageTerminal()
				for i := 0; i < len(raw); i += size {
					terminal.Write([]byte(raw[i:min(i+size, len(raw))]))
				}
				return terminal.String()
			}
			screen := normalizeClaudeUsageText(render(trust))
			if strings.Contains(screen, "window title") {
				t.Fatalf("OSC payload leaked into screen: %q", screen)
			}
			if got := nextClaudeUsageProbeAction(screen, &claudeUsageProbeState{}, time.Now()); got != "\x1b[B\r" {
				t.Fatalf("unexpected action %q for screen %q", got, screen)
			}
			report, err := parseClaudeUsageReport(render(usage), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			windows := report.Buckets[0].Windows
			if windows[0].UsedPercent != 0 || windows[1].UsedPercent != 23 {
				t.Fatalf("unexpected windows: %+v", windows)
			}
		})
	}
}

func TestClaudeUsageBlocksAndPartialReports(t *testing.T) {
	for _, tc := range []struct {
		name, screen string
		// want lists "name=percent" for each reported window; empty means the
		// report fails because no block parses.
		want []string
	}{
		{"legacy", "Current session\n25% used\nResets 2pm\nCurrent week (all models)\n50% used\nResets Apr 2, 4pm",
			[]string{"Current session=25", "Current week=50"}},
		{"no resets", "Current session\n0% used\nCurrent week (all models)\n0% used",
			[]string{"Current session=0", "Current week=0"}},
		{"partial redraw", "Current session\n25% used\nResets 2pm\nCurrent week (all models)",
			[]string{"Current session=25"}},
		{"model-only week", "Current session\n25% used\nResets 2pm\nCurrent week (Sonnet only)\n50% used",
			[]string{"Current session=25"}},
		{"out of range session", "Current session\n125% used\nResets 2pm\nCurrent week\n50% used",
			[]string{"Current week=50"}},
		{"week only", "Current week (all models)\n40% used", []string{"Current week=40"}},
		{"suffixed session header", "Current session · resets in 3h\n25% used\nCurrent week (all models)\n50% used",
			[]string{"Current session=25", "Current week=50"}},
		{"suffixed week header", "Current session\n25% used\nCurrent week: all models\n50% used",
			[]string{"Current session=25", "Current week=50"}},
		{"all-models week wins over model block above it",
			"Current session\n25% used\nCurrent week (Opus)\n90% used\nCurrent week (all models)\n50% used",
			[]string{"Current session=25", "Current week=50"}},
		{"word boundary", "Current sessions\n25% used\nCurrent weekly\n50% used", nil},
		{"nothing", "Welcome to Claude Code", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeUsageBlocks(tc.screen); got != len(tc.want) {
				t.Fatalf("claudeUsageBlocks = %d, want %d", got, len(tc.want))
			}
			report, err := parseClaudeUsageReport(tc.screen, time.Now())
			if len(tc.want) == 0 {
				if err == nil {
					t.Fatalf("expected an error, got %+v", report)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range report.Buckets[0].Windows {
				got = append(got, w.Name+"="+strconv.Itoa(w.UsedPercent))
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("windows = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunClaudeUsageProbeReadsFinalPanelBeforePTYCloses(t *testing.T) {
	setClaudeUsageProbeScript(t, "printf 'Current session\\n0%% used\\nCurrent week (all models)\\n23%% used\\n'\n")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	report, err := (&Agent{}).GetUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	windows := report.Buckets[0].Windows
	if windows[0].UsedPercent != 0 || windows[1].UsedPercent != 23 {
		t.Fatalf("unexpected windows: %+v", windows)
	}
}

func TestRunClaudeUsageProbeReportsStderrInsteadOfEIO(t *testing.T) {
	setClaudeUsageProbeScript(t, `printf "Claude Code didn't start because this folder isn't trusted.\n" >&2
exit 1
`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := (&Agent{}).GetUsage(ctx)
	if err == nil || !strings.Contains(err.Error(), "folder isn't trusted") || errors.Is(err, syscall.EIO) {
		t.Fatalf("expected trust error without raw PTY EIO, got %v", err)
	}
}

func TestClaudeUsageRateLimitMessage(t *testing.T) {
	for _, text := range []string{
		"Error: Usage endpoint is rate limited until 7:25am.",
		"✘ The usage page is rate limited until 7:25am.",
	} {
		_, err := parseClaudeUsageReport(text, time.Now())
		if err == nil || !strings.Contains(err.Error(), "try again later") {
			t.Fatalf("rate limit message %q returned %v", text, err)
		}
	}
}

func TestRunClaudeUsageProbeWaitsForDelayedPTYOutput(t *testing.T) {
	setClaudeUsageProbeScript(t, `sleep 0.2
printf 'Current session\n0%% used\n'
sleep 0.2
printf 'Current week (all models)\n23%% used\n'
`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	report, err := (&Agent{}).GetUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Buckets[0].Windows[1].UsedPercent; got != 23 {
		t.Fatalf("weekly usage = %v, want 23", got)
	}
}

func TestRunClaudeUsageProbeReportsStablePartialPanel(t *testing.T) {
	setClaudeUsageProbeScript(t, `printf 'Current session\n25%% used\n'
exec sleep 30
`)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	start := time.Now()
	report, err := (&Agent{}).GetUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("partial panel took %v, want it reported once stable", elapsed)
	}
	if got := report.Buckets[0].Windows; len(got) != 1 || got[0].Name != "Current session" || got[0].UsedPercent != 25 {
		t.Fatalf("windows = %+v, want only the session block", got)
	}
}

func TestRunClaudeUsageProbeReportsPartialPanelAtDeadline(t *testing.T) {
	// Keep redrawing so the partial panel never becomes stable; the deadline
	// must still return the block that parsed instead of a timeout error.
	setClaudeUsageProbeScript(t, `i=0
while :; do
  i=$((i+1))
  printf '\033[2J\033[HCurrent session\n25%% used\nframe %s\n' "$i"
  sleep 0.1
done
`)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	report, err := (&Agent{}).GetUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Buckets[0].Windows; len(got) != 1 || got[0].UsedPercent != 25 {
		t.Fatalf("windows = %+v, want only the session block", got)
	}
}

type fakeClaudeUsagePTY struct {
	claudeUsagePTY
	kills  int
	onKill func()
}

func (p *fakeClaudeUsagePTY) kill() {
	p.kills++
	if p.onKill != nil {
		p.onKill()
	}
}

func TestWaitClaudeUsageProbeCleanupKillsProcessThatOutlivesPTY(t *testing.T) {
	processDone := make(chan struct{})
	readerExited := make(chan struct{})
	close(readerExited)
	p := &fakeClaudeUsagePTY{onKill: func() { close(processDone) }}
	start := time.Now()
	if !waitClaudeUsageProbeCleanup(p, processDone, readerExited, 50*time.Millisecond) {
		t.Fatal("cleanup reported a timeout although the kill stopped the process")
	}
	if p.kills != 1 {
		t.Fatalf("kills = %d, want 1", p.kills)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cleanup took %v", elapsed)
	}
}

func TestWaitClaudeUsageProbeCleanupIsBoundedWhenKillFails(t *testing.T) {
	p := &fakeClaudeUsagePTY{}
	start := time.Now()
	if waitClaudeUsageProbeCleanup(p, make(chan struct{}), make(chan struct{}), 50*time.Millisecond) {
		t.Fatal("cleanup reported success for a process that never exited")
	}
	if p.kills != 1 {
		t.Fatalf("kills = %d, want 1", p.kills)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cleanup took %v, want two bounded waits", elapsed)
	}
}

func TestWaitClaudeUsageProbeCleanupDoesNotKillAnExitedProcess(t *testing.T) {
	processDone := make(chan struct{})
	close(processDone)
	readerExited := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(readerExited)
	}()
	p := &fakeClaudeUsagePTY{}
	if !waitClaudeUsageProbeCleanup(p, processDone, readerExited, time.Second) || p.kills != 0 {
		t.Fatalf("unexpected cleanup result, kills = %d", p.kills)
	}
}

func TestRunClaudeUsageProbeCancellationReapsChildAfterSlowStartup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as a fake claude binary")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("CC_CONNECT_PROBE_TEST_PID_FILE", pidFile)
	// Startup can outlast the old 400ms deadline on a busy runner. Wait for
	// the complete PID record before exercising cancellation and reaping.
	setClaudeUsageProbeScript(t, `sleep 0.6
printf '%s\n' "$$" > "$CC_CONNECT_PROBE_TEST_PID_FILE"
exec sleep 30
`)
	ctx, cancel := context.WithCancel(context.Background())
	var probeErr error
	done := make(chan struct{})
	go func() {
		_, probeErr = (&Agent{}).GetUsage(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("usage probe did not return after cleanup cancellation")
		}
	})
	startup := time.NewTimer(5 * time.Second)
	defer startup.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var raw []byte
	for !strings.HasSuffix(string(raw), "\n") {
		select {
		case <-done:
			t.Fatalf("probe exited before startup handshake: %v", probeErr)
		case <-startup.C:
			t.Fatal("probe did not publish its PID before startup deadline")
		case <-ticker.C:
			var err error
			raw, err = os.ReadFile(pidFile)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("unexpected probe PID %q", raw)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("usage probe did not return after cancellation")
	}
	if !errors.Is(probeErr, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", probeErr)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = process.Release() }()
	if err := process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("probe process was not reaped: %v", err)
	}
}

func setClaudeUsageProbeScript(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as a fake claude binary")
	}
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A probe whose PTY reader finishes before the process exits must still return.
// The reader's single send on readDone used to be consumed by the main loop,
// leaving the deferred cleanup blocked on a second receive forever (#2015).
func TestRunClaudeUsageProbe_ReturnsWhenReaderFinishesFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as a fake claude binary")
	}
	binDir := t.TempDir()
	// Close every descriptor that refers to the PTY, then keep running, so the
	// reader sees the end of the PTY while the process is still alive.
	script := "#!/bin/sh\nexec </dev/null >/dev/null 2>/dev/null\nsleep 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := (&Agent{}).runClaudeUsageProbe(ctx)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error from a probe whose output ended before /usage rendered")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("runClaudeUsageProbe did not return after the PTY reader finished")
	}
}
