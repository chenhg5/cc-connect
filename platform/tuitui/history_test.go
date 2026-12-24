package tuitui

import (
	"testing"
	"time"
)

func TestParseRelativeTimeAcceptsRecentWindow(t *testing.T) {
	start, end, ok := parseRelativeTime("last_30_minutes")
	if !ok {
		t.Fatal("last_30_minutes should be accepted")
	}
	if got := end.Sub(start); got != 30*time.Minute {
		t.Fatalf("window = %v, want 30m", got)
	}
}

func TestParseRelativeTimeRejectsOverflowingAmounts(t *testing.T) {
	for _, in := range []string{
		"last_9223372036854775807_minutes",
		"last_9223372036854775807_hours",
		"last_3000000_hours",
		"last_9223372036854775807_days",
		"last_9223372036854775807_months",
		"last_9223372036854775807_years",
	} {
		start, end, ok := parseRelativeTime(in)
		if ok {
			t.Errorf("parseRelativeTime(%q) = (%v, %v, true), want rejected", in, start, end)
		}
	}
}
