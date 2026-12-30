package claudecode

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.UsageReporter = (*claudeSession)(nil)

func quotaEvent(fiveHour, sevenDay string) string {
	return fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":{"five_hour":%s,"seven_day":%s}}}`, fiveHour, sevenDay)
}

func quotaWindow(utilization string, reset time.Time, status string) string {
	return fmt.Sprintf(`{"utilization":%s,"resetsAt":%d,"status":%q}`, utilization, reset.Unix(), status)
}

func TestSessionGetUsage_FromRateLimitEvent(t *testing.T) {
	cs := newWindowTestSession(t, "")
	if _, err := cs.GetUsage(context.Background()); err == nil {
		t.Fatal("GetUsage before any quota event must fail so callers can fall back")
	}

	now := time.Now()
	cs.handleReadLoopLine(quotaEvent(
		quotaWindow("0.17", now.Add(3*time.Hour), "allowed"),
		quotaWindow("0.91", now.Add(72*time.Hour), "allowed_warning")))
	report, err := cs.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	got := report.Buckets[0].Windows
	if len(got) != 2 {
		t.Fatalf("windows = %+v, want 2", got)
	}
	if got[0].UsedPercent != 17 || got[0].WindowSeconds != 18000 || got[0].Warning || got[0].ResetAtUnix != now.Add(3*time.Hour).Unix() || got[0].ResetAfterSeconds <= 0 {
		t.Errorf("5h window = %+v", got[0])
	}
	if got[1].UsedPercent != 91 || got[1].WindowSeconds != 604800 || !got[1].Warning {
		t.Errorf("weekly window = %+v", got[1])
	}

	// A later event replaces the snapshot; one without windows keeps it.
	cs.handleReadLoopLine(quotaEvent(
		quotaWindow("0.29", now.Add(3*time.Hour), "allowed"),
		quotaWindow("0.92", now.Add(72*time.Hour), "allowed_warning")))
	cs.handleReadLoopLine(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`)
	report, err = cs.GetUsage(context.Background())
	if err != nil || report.Buckets[0].Windows[0].UsedPercent != 29 {
		t.Fatalf("after update: report = %+v, err = %v", report, err)
	}
}

func TestSessionGetUsage_SkipsExpiredAndIncompleteWindows(t *testing.T) {
	cs := newWindowTestSession(t, "")
	now := time.Now()
	cs.handleReadLoopLine(quotaEvent(
		quotaWindow("0.80", now.Add(-time.Minute), "allowed"),
		quotaWindow("0.32", now.Add(time.Hour), "allowed")))
	report, err := cs.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if w := report.Buckets[0].Windows; len(w) != 1 || w[0].UsedPercent != 32 {
		t.Fatalf("windows = %+v, want only the unexpired weekly window", w)
	}

	cs.handleReadLoopLine(quotaEvent(`{"status":"allowed"}`, `null`))
	if report, err := cs.GetUsage(context.Background()); err == nil {
		t.Fatalf("incomplete windows reported usage: %+v", report)
	}
}
