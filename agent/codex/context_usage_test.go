package codex

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExecRolloutSkipsIncompleteContextUsage(t *testing.T) {
	const complete = `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":40},"model_context_window":100}}}`
	for _, tc := range []struct {
		name string
		line string
	}{
		{"missing usage", `{"type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":200}}}`},
		{"missing window", `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":80}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout-fixture.jsonl")
			for _, withPriorUsage := range []bool{false, true} {
				data := tc.line + "\n"
				if withPriorUsage {
					data = complete + "\n" + data
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				got, err := readContextUsageFromRollout(path)
				if err != nil {
					t.Fatal(err)
				}
				if !withPriorUsage && got != nil {
					t.Errorf("incomplete rollout returned usage without an earlier sample: %+v", got)
				}
				if withPriorUsage && (got == nil || got.UsedTokens != 40 || got.ContextWindow != 100) {
					t.Errorf("incomplete rollout replaced earlier complete usage: %+v", got)
				}
			}
		})
	}
}
