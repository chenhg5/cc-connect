package main

import (
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/config"
)

func TestSubagentCardsV2Defaults(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	tests := []struct {
		name string
		v    *bool
		want bool
	}{
		{"default", nil, true},
		{"on", boolPtr(true), true},
		{"off", boolPtr(false), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Display.SubagentCardsV2 = tt.v
			if got := subagentCardsV2(cfg); got != tt.want {
				t.Fatalf("subagentCardsV2 = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWaitingTickerIntervalClamps(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name string
		ms   *int
		want time.Duration
	}{
		{"default", nil, 5 * time.Second},
		{"disabled", intPtr(0), 0},
		{"negative", intPtr(-1), 0},
		{"below_min", intPtr(1), time.Second},
		{"at_min", intPtr(1000), time.Second},
		{"normal", intPtr(5000), 5 * time.Second},
		{"at_max", intPtr(60000), time.Minute},
		{"above_max", intPtr(120000), time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Display.WaitingTickerMs = tt.ms
			if got := waitingTickerInterval(cfg); got != tt.want {
				t.Fatalf("waitingTickerInterval = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSubagentResultDigestChars(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name string
		n    *int
		want int
	}{
		{"default", nil, 2000},
		{"full", intPtr(0), 0},
		{"negative_falls_back", intPtr(-1), 2000},
		{"normal", intPtr(5000), 5000},
		{"at_max", intPtr(8000), 8000},
		{"above_max", intPtr(999999), 8000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Display.SubagentResultDigestChars = tt.n
			if got := subagentResultDigestChars(cfg); got != tt.want {
				t.Fatalf("subagentResultDigestChars = %d, want %d", got, tt.want)
			}
		})
	}
}
