package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func meterSessionForTest(t *testing.T, resume string) *antigravitySession {
	t.Helper()
	s, err := newAntigravitySession(context.Background(), "agy", nil, t.TempDir(), "gemini-3.8-flash", "", "yolo", resume, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestAntigravityChildLogsDeduplicateAndSurviveRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "child.jsonl")
	line := `{"id":"msg1","type":"gemini","model":"child-model","tokens":{"input":100,"cached":90,"output":20,"thoughts":5}}` + "\n"
	if err := os.WriteFile(path, []byte(line+line), 0o600); err != nil {
		t.Fatal(err)
	}
	var info agySubagentInfo
	if err := json.Unmarshal([]byte(`{"subagents":[{"conversation_id":"child","log_uri":`+strconv.Quote(path)+`}]}`), &info); err != nil {
		t.Fatal(err)
	}
	s := meterSessionForTest(t, "")
	s.trackSubagentLogs("parent", &info)
	event := s.turnUsageEvent("parent", agyUsage{InputTokens: 200, OutputTokens: 30})
	if sc := event.Sidechain; sc == nil || sc.InputTokens != 10 || sc.OutputTokens != 25 || sc.CacheReadInputTokens != 90 || sc.ByModel["child-model"].OutputTokens != 25 {
		t.Fatalf("bad child usage: %+v", sc)
	}
	if event.UsageIncomplete {
		t.Fatal("available child log marked incomplete")
	}
	if next := s.turnUsageEvent("parent", agyUsage{InputTokens: 200, OutputTokens: 30}); next.Sidechain != nil || next.InputTokens != 0 {
		t.Fatalf("history rebilled: %+v", next)
	}
	line += `{"id":"msg2","type":"gemini","model":"child-model","tokens":{"input":7,"output":8}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	resumed := meterSessionForTest(t, "parent")
	next := resumed.turnUsageEvent("parent", agyUsage{InputTokens: 210, OutputTokens: 35})
	if next.InputTokens != 10 || next.OutputTokens != 5 || next.Sidechain == nil || next.Sidechain.InputTokens != 7 || next.Sidechain.OutputTokens != 8 {
		t.Fatalf("restart usage: %+v", next)
	}
}

func TestAntigravityResumedAggregateWithoutBaselineIsNotBilled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := meterSessionForTest(t, "old-session")
	event := s.turnUsageEvent("old-session", agyUsage{InputTokens: 900000, OutputTokens: 10000})
	if event.InputTokens != 0 || event.OutputTokens != 0 || !event.UsageIncomplete {
		t.Fatalf("old history charged or missing baseline hidden: %+v", event)
	}
}

func TestAntigravityResumedTurnUsesCurrentStepUsage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := meterSessionForTest(t, "old-session")
	s.turnSteps = map[int]agyUsage{4: {InputTokens: 278, CacheReadTokens: 30214, OutputTokens: 4}}
	event := s.turnUsageEvent("old-session", agyUsage{InputTokens: 30662, CacheReadTokens: 30214, OutputTokens: 8})
	if event.InputTokens != 278 || event.CacheReadInputTokens != 30214 || event.OutputTokens != 4 || event.UsageIncomplete {
		t.Fatalf("current step lost: %+v", event)
	}
}

func TestAntigravityMissingChildLogDoesNotPretendUsageIsComplete(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := meterSessionForTest(t, "")
	s.prepareUsageMeter("parent")
	s.usageMeter.TrackSource("child", filepath.Join(t.TempDir(), "absent.jsonl"))
	event := s.turnUsageEvent("parent", agyUsage{InputTokens: 10})
	if !event.UsageIncomplete || event.Sidechain != nil {
		t.Fatalf("missing child log hidden: %+v", event)
	}
}

func TestAntigravityTranscriptWithBothRecordShapesCountsOneView(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "child.jsonl")
	// The same request seen twice under different ids: the native record and
	// its stream view. Only one of them may be billed.
	transcript := `{"id":"native-1","type":"gemini","model":"child-model","tokens":{"input":100,"cached":90,"output":20,"thoughts":5}}` + "\n" +
		`{"type":"assistant","message":{"id":"msg-1","model":"child-model","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":25,"cache_read_input_tokens":90}}}` + "\n"
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	s := meterSessionForTest(t, "")
	requests, err := s.readUsageTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %+v, want the stream view only", requests)
	}
	if got := requests["msg-1"].tokens; got.InputTokens != 10 || got.OutputTokens != 25 || got.CacheReadInputTokens != 90 {
		t.Fatalf("stream view usage = %+v", got)
	}
}

func TestAntigravityChildHighWaterMarksSurviveSessionIDTransition(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(t.TempDir(), "child.jsonl")
	msg1 := `{"id":"msg1","type":"gemini","model":"child-model","tokens":{"input":100,"cached":60,"output":20,"thoughts":5}}` + "\n"
	if err := os.WriteFile(path, []byte(msg1), 0o600); err != nil {
		t.Fatal(err)
	}
	var info agySubagentInfo
	if err := json.Unmarshal([]byte(`{"subagents":[{"conversation_id":"child","log_uri":`+strconv.Quote(path)+`}]}`), &info); err != nil {
		t.Fatal(err)
	}

	s := meterSessionForTest(t, "")
	s.trackSubagentLogs("", &info)
	first := s.turnUsageEvent("", agyUsage{InputTokens: 50, OutputTokens: 10})
	if sc := first.Sidechain; sc == nil || sc.InputTokens != 40 || sc.CacheReadInputTokens != 60 || sc.OutputTokens != 25 || sc.ReasoningOutputTokens != 5 {
		t.Fatalf("first turn child usage = %+v", sc)
	}

	// Once chat-file recovery supplies the real session ID, previously billed
	// child requests must not be billed a second time.
	second := s.turnUsageEvent("parent", agyUsage{InputTokens: 60, OutputTokens: 15})
	if second.Sidechain != nil {
		t.Fatalf("child usage rebilled after session ID transition: %+v", second.Sidechain)
	}

	// Subsequent growth is billed once and persisted under the known session ID.
	msg2 := `{"id":"msg2","type":"gemini","model":"child-model","tokens":{"input":12,"output":8}}` + "\n"
	if err := os.WriteFile(path, []byte(msg1+msg2), 0o600); err != nil {
		t.Fatal(err)
	}
	resumed := meterSessionForTest(t, "parent")
	third := resumed.turnUsageEvent("parent", agyUsage{InputTokens: 70, OutputTokens: 20})
	if sc := third.Sidechain; sc == nil || sc.InputTokens != 12 || sc.OutputTokens != 8 {
		t.Fatalf("resumed child delta = %+v, want only msg2", sc)
	}

	// A lower pending in-memory mark must not lower an already-persisted mark.
	higherPath := filepath.Join(t.TempDir(), "higher.jsonl")
	msgHigher := `{"id":"msg1","type":"gemini","model":"child-model","tokens":{"input":100,"cached":60,"output":20,"thoughts":5}}` + "\n"
	msgLower := `{"id":"msg1","type":"gemini","model":"child-model","tokens":{"input":50,"cached":20,"output":10,"thoughts":2}}` + "\n"
	if err := os.WriteFile(higherPath, []byte(msgLower), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"subagents":[{"conversation_id":"child","log_uri":`+strconv.Quote(higherPath)+`}]}`), &info); err != nil {
		t.Fatal(err)
	}
	mergeSession := meterSessionForTest(t, "")
	mergeSession.trackSubagentLogs("", &info)
	if ev := mergeSession.turnUsageEvent("", agyUsage{}); ev.Sidechain == nil || ev.Sidechain.InputTokens != 30 {
		t.Fatalf("pending lower child usage = %+v", ev.Sidechain)
	}
	if err := os.WriteFile(higherPath, []byte(msgHigher), 0o600); err != nil {
		t.Fatal(err)
	}
	if ev := mergeSession.turnUsageEvent("parent", agyUsage{InputTokens: 70, OutputTokens: 20}); ev.Sidechain != nil {
		t.Fatalf("persisted child high-water mark was lowered: %+v", ev.Sidechain)
	}
}

func TestAntigravityPartialDoneStepsReconcileWithAggregateGrowth(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := meterSessionForTest(t, "")

	// Turn 1 establishes a known aggregate baseline.
	first := s.turnUsageEvent("parent", agyUsage{InputTokens: 100, OutputTokens: 20, ThinkingTokens: 5})
	if first.InputTokens != 100 || first.OutputTokens != 20 || first.ReasoningOutputTokens != 5 || first.UsageIncomplete {
		t.Fatalf("turn 1 usage = %+v", first)
	}

	// Turn 2 aggregate grows by net input 150, cache read 150, output 70, reasoning 20,
	// while only one partial DONE step reports net input 100, cache read 150, output 40, reasoning 10.
	s.turnSteps = map[int]agyUsage{
		2: {InputTokens: 250, CacheReadTokens: 150, OutputTokens: 40, ThinkingTokens: 10},
	}
	second := s.turnUsageEvent("parent", agyUsage{InputTokens: 400, CacheReadTokens: 150, OutputTokens: 90, ThinkingTokens: 25})
	if second.InputTokens != 150 || second.CacheReadInputTokens != 150 || second.OutputTokens != 70 || second.ReasoningOutputTokens != 20 || second.UsageIncomplete {
		t.Fatalf("reconciled turn 2 usage = %+v, want input=150 cache=150 output=70 reasoning=20 complete", second)
	}

	// Replaying the same aggregate must not bill any of it again.
	replay := s.turnUsageEvent("parent", agyUsage{InputTokens: 400, CacheReadTokens: 150, OutputTokens: 90, ThinkingTokens: 25})
	if replay.InputTokens != 0 || replay.CacheReadInputTokens != 0 || replay.OutputTokens != 0 || replay.ReasoningOutputTokens != 0 {
		t.Fatalf("replayed aggregate rebilled: %+v", replay)
	}
}
