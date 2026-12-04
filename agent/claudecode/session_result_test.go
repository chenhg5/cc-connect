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
