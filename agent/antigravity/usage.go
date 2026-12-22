package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const agyUsageTimeout = 20 * time.Second

var _ core.ReplyFooterUsageOptOut = (*Agent)(nil)

// SkipReplyFooterUsage keeps this separate CLI invocation out of the reply path.
func (a *Agent) SkipReplyFooterUsage() bool { return true }

// GetUsage reports the account quotas agy prints for `agy usage`: one bucket
// per model family, each with its five-hour and weekly windows. Windows the CLI
// reports as disabled are omitted because a disabled quota has no meaningful
// percentage or reset time.
func (a *Agent) GetUsage(ctx context.Context) (*core.UsageReport, error) {
	a.mu.RLock()
	cmdName := a.cmd
	// Use the same command line as turns and capability probes so wrappers
	// such as "timeout 3600 agy" reach the real CLI.
	args := append(append([]string(nil), a.cliExtraArgs...), "usage")
	env := core.MergeEnv(os.Environ(), append(append([]string(nil), a.configEnv...), a.providerEnvLocked()...))
	a.mu.RUnlock()

	if cmdName == "" {
		return nil, fmt.Errorf("antigravity: no agy command configured")
	}

	ctx, cancel := context.WithTimeout(ctx, agyUsageTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, cmdName, args...)
	cmd.Env = env
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if msg := redactAgyStderr(string(exitErr.Stderr), env); msg != "" {
				return nil, fmt.Errorf("antigravity: agy usage: %s (%w)", msg, err)
			}
		}
		return nil, fmt.Errorf("antigravity: agy usage: %w", err)
	}

	report := parseAgyUsage(string(out), time.Now())
	if report == nil || len(report.Buckets) == 0 {
		return nil, fmt.Errorf("antigravity: agy usage: no quota windows reported")
	}
	return report, nil
}

// parseAgyUsage reads the tab-separated `agy usage` output:
//
//	Gemini Models\tWeekly Limit Remaining\t72%\t2026-12-14T12:17:05Z
//	Gemini Models\tFive Hour Limit Remaining\t1%\t2026-12-09T14:01:16Z
//	Claude and GPT models\tFive Hour Limit Remaining\tdisabled\t
//
// The percentage is what remains, while core.UsageWindow stores what was used.
func parseAgyUsage(out string, now time.Time) *core.UsageReport {
	report := &core.UsageReport{Provider: "antigravity", ShowAllBuckets: true}
	byName := make(map[string]int)

	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) < 3 {
			continue
		}
		bucketName := strings.TrimSpace(fields[0])
		windowName := strings.TrimSpace(fields[1])
		remainingText := strings.TrimSpace(fields[2])
		if bucketName == "" || windowName == "" || remainingText == "" {
			continue
		}
		remaining, ok := parseAgyPercent(remainingText)
		if !ok {
			continue
		}

		idx, found := byName[bucketName]
		if !found {
			idx = len(report.Buckets)
			byName[bucketName] = idx
			report.Buckets = append(report.Buckets, core.UsageBucket{Name: bucketName, Allowed: true})
		}
		bucket := &report.Buckets[idx]

		window := core.UsageWindow{
			Name:        windowName,
			UsedPercent: 100 - remaining,
		}
		if window.UsedPercent < 0 {
			window.UsedPercent = 0
		}
		if window.UsedPercent > 100 {
			window.UsedPercent = 100
		}
		window.WindowSeconds = agyWindowSeconds(windowName)
		if len(fields) > 3 {
			if resetAt, err := time.Parse(time.RFC3339, strings.TrimSpace(fields[3])); err == nil {
				window.ResetAtUnix = resetAt.Unix()
				if after := resetAt.Sub(now); after > 0 {
					window.ResetAfterSeconds = int(after.Seconds())
				}
			}
		}
		if remaining == 0 {
			bucket.LimitReached = true
		}
		bucket.Windows = append(bucket.Windows, window)
	}

	if len(report.Buckets) == 0 {
		return nil
	}
	return report
}

func parseAgyPercent(text string) (int, bool) {
	text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	value, err := strconv.Atoi(text)
	if err != nil || value < 0 || value > 100 {
		return 0, false
	}
	return value, true
}

func agyWindowSeconds(name string) int {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "five hour"), strings.Contains(lower, "5 hour"), strings.Contains(lower, "5h"):
		return 5 * 60 * 60
	case strings.Contains(lower, "weekly"), strings.Contains(lower, "seven day"), strings.Contains(lower, "7 day"), strings.Contains(lower, "7d"):
		return 7 * 24 * 60 * 60
	default:
		return 0
	}
}
