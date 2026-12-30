package claudecode

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// claudeQuotaWindows maps the account windows in rate_limit_event's
// unifiedWindows to the names and lengths the /usage probe already reports.
var claudeQuotaWindows = []struct {
	key     string
	name    string
	seconds int
}{
	{"five_hour", "Current session", claudeUsageSessionWindowSeconds},
	{"seven_day", "Current week", claudeUsageWeekWindowSeconds},
}

var errNoQuotaSnapshot = errors.New("claudecode: session has not reported quota usage")

// storeQuotaWindows keeps the account quota snapshot carried by a
// rate_limit_event. Claude Code sends the event with a session's first response
// and again whenever a value changes, so the latest one stays current. Events
// without unifiedWindows (older CLIs, API-key accounts) leave it untouched.
func (cs *claudeSession) storeQuotaWindows(info map[string]any) {
	unified, ok := info["unifiedWindows"].(map[string]any)
	if !ok {
		return
	}
	var windows []core.UsageWindow
	for _, spec := range claudeQuotaWindows {
		raw, _ := unified[spec.key].(map[string]any)
		used, hasUsed := raw["utilization"].(float64)
		reset, hasReset := raw["resetsAt"].(float64)
		if !hasUsed || !hasReset || used < 0 || reset <= 0 {
			continue
		}
		status, _ := raw["status"].(string)
		windows = append(windows, core.UsageWindow{
			Name:          spec.name,
			UsedPercent:   int(math.Round(min(used, 1) * 100)),
			WindowSeconds: spec.seconds,
			ResetAtUnix:   int64(reset),
			Warning:       status == "allowed_warning" || status == "rejected",
		})
	}
	cs.quotaMu.Lock()
	cs.quotaWindows = windows
	cs.quotaMu.Unlock()
}

// GetUsage implements core.UsageReporter from the quota snapshot the running
// CLI already streamed, without starting the interactive /usage probe. It
// returns an error until a snapshot with an unexpired window is available, so
// callers fall back to the agent-level reporter.
func (cs *claudeSession) GetUsage(context.Context) (*core.UsageReport, error) {
	cs.quotaMu.Lock()
	snapshot := cs.quotaWindows
	cs.quotaMu.Unlock()

	now := time.Now().Unix()
	var windows []core.UsageWindow
	for _, w := range snapshot {
		if w.ResetAtUnix <= now {
			continue // the window has reset since; its percentage is stale
		}
		w.ResetAfterSeconds = int(w.ResetAtUnix - now)
		windows = append(windows, w)
	}
	if len(windows) == 0 {
		return nil, errNoQuotaSnapshot
	}
	return &core.UsageReport{
		Provider: "claudecode",
		Buckets:  []core.UsageBucket{{Name: "Usage", Allowed: true, Windows: windows}},
	}, nil
}
