package claudecode

import "testing"

func TestParseTaskInfoCarriesResult(t *testing.T) {
	got := parseTaskInfo(map[string]any{
		"task_id":   "t1",
		"task_type": "local_agent",
		"status":    "completed",
		"result":    "子Agent报告正文",
	})
	if got.Result != "子Agent报告正文" {
		t.Fatalf("Result = %q, want the task_notification result", got.Result)
	}
	if got.TaskID != "t1" || got.Status != "completed" {
		t.Fatalf("parseTaskInfo lost basic fields: %+v", got)
	}
}

// The CLI (2.1.331) emits task_notification.result as an object with a
// content block list, not as a string.
func TestParseTaskInfoObjectResult(t *testing.T) {
	got := parseTaskInfo(map[string]any{
		"task_id":   "t2",
		"task_type": "local_agent",
		"status":    "completed",
		"result": map[string]any{
			"content": []any{
				map[string]any{"type": "text", "text": "FAST-AGENT-OK"},
			},
			"isError": false,
		},
	})
	if got.Result != "FAST-AGENT-OK" {
		t.Fatalf("Result = %q, want FAST-AGENT-OK", got.Result)
	}
}

func TestParseTaskInfoObjectResultMultipleBlocks(t *testing.T) {
	got := parseTaskInfo(map[string]any{
		"task_id": "t3",
		"result": map[string]any{
			"content": []any{
				map[string]any{"type": "text", "text": "第一段"},
				map[string]any{"type": "image", "source": map[string]any{"data": "..."}},
				map[string]any{"type": "text", "text": "第二段"},
			},
		},
	})
	if got.Result != "第一段\n第二段" {
		t.Fatalf("Result = %q, want text blocks joined by newline", got.Result)
	}
}

func TestParseTaskInfoReportSummaryFallback(t *testing.T) {
	got := parseTaskInfo(map[string]any{
		"task_id":           "t4",
		"status":            "completed",
		"summary":           "子 Agent 的最终报告",
		"summary_is_report": true,
	})
	if got.Result != "子 Agent 的最终报告" {
		t.Fatalf("Result = %q, want summary marked as report", got.Result)
	}

	// A non-report summary must not become the child card body.
	got = parseTaskInfo(map[string]any{
		"task_id": "t5",
		"status":  "completed",
		"summary": "Agent \"x\" finished",
	})
	if got.Result != "" {
		t.Fatalf("Result = %q, want empty for non-report summary", got.Result)
	}
}
