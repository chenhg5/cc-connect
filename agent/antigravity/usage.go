package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type agyUsageResponse struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					Name      string    `json:"name"`
					Window    string    `json:"window"`
					Remaining *float64  `json:"remaining_fraction"`
					ResetAt   time.Time `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// SkipReplyFooterUsage keeps this separate CLI invocation out of the reply path.
func (a *Agent) SkipReplyFooterUsage() bool { return true }

func (a *Agent) GetUsage(ctx context.Context) (*core.UsageReport, error) {
	a.mu.RLock()
	args := append([]string(nil), a.cliExtraArgs...)
	args = append(args, "--output-format=json", "-p", "/usage")
	cmd := exec.CommandContext(ctx, a.cmd, args...)
	cmd.Dir = a.workDir
	cmd.Env = core.MergeEnv(core.MergeEnv(os.Environ(), a.configEnv), a.providerEnvLocked())
	a.mu.RUnlock()
	cmd.WaitDelay = time.Second

	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("run Antigravity /usage: %w", err)
	}
	var response agyUsageResponse
	if err := json.Unmarshal(output, &response); err != nil {
		return nil, fmt.Errorf("decode Antigravity /usage response")
	}
	if response.Status != "SUCCESS" || response.Command.Name != "usage" {
		return nil, fmt.Errorf("antigravity CLI did not return a /usage report")
	}

	now := time.Now()
	report := &core.UsageReport{Provider: "antigravity", ShowAllBuckets: true}
	for _, group := range response.Command.Data.Groups {
		bucket := core.UsageBucket{Name: group.Name}
		for _, quota := range group.Buckets {
			if quota.Remaining == nil || *quota.Remaining < 0 || *quota.Remaining > 1 {
				continue
			}
			window := core.UsageWindow{Name: quota.Name, UsedPercent: int(math.Round(100 * (1 - *quota.Remaining)))}
			switch quota.Window {
			case "5h":
				window.WindowSeconds = 5 * 60 * 60
			case "weekly":
				window.WindowSeconds = 7 * 24 * 60 * 60
			}
			if quota.ResetAt.After(now) {
				window.ResetAtUnix = quota.ResetAt.Unix()
				window.ResetAfterSeconds = int(quota.ResetAt.Sub(now).Seconds())
			}
			bucket.Windows = append(bucket.Windows, window)
		}
		if len(bucket.Windows) > 0 {
			report.Buckets = append(report.Buckets, bucket)
		}
	}
	if len(report.Buckets) == 0 {
		return nil, fmt.Errorf("antigravity CLI reported no quota windows")
	}
	return report, nil
}
