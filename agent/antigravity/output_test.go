package antigravity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestAgyOutputParser_MapsResponseAndToolSteps(t *testing.T) {
	parser := newAgyOutputParser()

	_, events := parser.parseLine([]byte(`{"event":"init","conversation_id":"session-1"}`))
	if len(events) != 1 || events[0].Type != core.EventText || events[0].SessionID != "session-1" {
		t.Fatalf("init events = %+v, want session ID event", events)
	}

	_, events = parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"agent_response","text_delta":"Working"}}`))
	if len(events) != 0 {
		t.Fatalf("response events = %+v, want buffered text until classification", events)
	}

	_, events = parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"pwd"}}}}`))
	if len(events) != 2 || events[0].Type != core.EventCommentary || events[0].FallbackType != core.EventText || events[0].Content != "Working" || events[1].Type != core.EventToolUse {
		t.Fatalf("tool start events = %+v, want commentary (fallback text) then tool-use", events)
	}
	if events[1].ToolName != "run_command" || events[1].ToolInput != "pwd" {
		t.Fatalf("tool event = %+v, want run_command with pwd input", events[1])
	}

	_, events = parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"pwd"},"output":"/workspace\n"}}}`))
	if len(events) != 1 || events[0].Type != core.EventToolResult {
		t.Fatalf("tool completion events = %+v, want one tool-result event", events)
	}
	if events[0].ToolResult != "/workspace\n" || events[0].ToolStatus != "completed" || events[0].ToolSuccess == nil || !*events[0].ToolSuccess {
		t.Fatalf("tool result = %+v, want successful result", events[0])
	}

	_, events = parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"output":"duplicate"}}}`))
	if len(events) != 1 || events[0].Type != core.EventToolResult {
		t.Fatalf("repeated tool completion events = %+v, want result only", events)
	}

	_, events = parser.parseLine([]byte(`{"event":"result","result":{"conversation_id":"session-1","status":"SUCCESS","response":"Done"}}`))
	if len(events) != 1 || events[0].Type != core.EventText || events[0].Content != "Done" {
		t.Fatalf("final result = %+v, want answer after commentary", events)
	}
}

func TestAgyOutputParser_UsesResultResponseWhenNoDeltas(t *testing.T) {
	parser := newAgyOutputParser()
	recognized, events := parser.parseLine([]byte(`{"event":"result","result":{"status":"SUCCESS","response":"final answer"}}`))
	if !recognized || len(events) != 1 || events[0].Type != core.EventText || events[0].Content != "final answer" {
		t.Fatalf("parsed result = recognized %v, events %+v", recognized, events)
	}
}

func TestAgyOutputParser_PlainTextFallback(t *testing.T) {
	parser := newAgyOutputParser()
	recognized, events := parser.parseLine([]byte("plain response"))
	if recognized || len(events) != 0 {
		t.Fatalf("plain line = recognized %v, events %+v", recognized, events)
	}
}

func TestAgyOutputParser_ClassifiesQuotaExhaustionWithoutConfusingRateLimit(t *testing.T) {
	const secret = "synthetic-provider-detail"
	quotaParser := newAgyOutputParser()
	_, quotaEvents := quotaParser.parseLine([]byte(`{"event":"result","result":{"status":"ERROR","response":"","error":"RESOURCE_EXHAUSTED: Gemini 4 Neon quota exceeded (` + secret + `)"}}`))
	if len(quotaEvents) != 1 || quotaEvents[0].Type != core.EventError {
		t.Fatalf("expected one error event, got %+v", quotaEvents)
	}
	if quotaEvents[0].Metadata["quota_exhausted"] != true || quotaEvents[0].Error.Error() != "quota exhausted" || strings.Contains(quotaEvents[0].Error.Error(), secret) {
		t.Fatalf("expected sanitized quota_exhausted metadata without leaking provider text, got %+v", quotaEvents[0])
	}

	insufficientParser := newAgyOutputParser()
	_, insufficientEvents := insufficientParser.parseLine([]byte(`{"event":"result","result":{"status":"ERROR","response":"","error":"429 Too Many Requests: insufficient quota"}}`))
	if len(insufficientEvents) != 1 || insufficientEvents[0].Type != core.EventError || insufficientEvents[0].Metadata["quota_exhausted"] != true || insufficientEvents[0].Error.Error() != "quota exhausted" {
		t.Fatalf("expected quota_exhausted metadata for 429 insufficient quota, got %+v", insufficientEvents)
	}

	rateParser := newAgyOutputParser()
	_, rateEvents := rateParser.parseLine([]byte(`{"event":"result","result":{"status":"ERROR","response":"","error":"rate_limit_exceeded: too many requests per minute"}}`))
	if len(rateEvents) != 1 || rateEvents[0].Type != core.EventError || rateEvents[0].Metadata["quota_exhausted"] == true {
		t.Fatalf("expected ordinary rate-limit error without quota_exhausted metadata, got %+v", rateEvents)
	}
}

func TestAgyExtractStderrErrorLineAvoidsInformationalFalsePositive(t *testing.T) {
	infoThenErr := "Info: weekly quota resets on Monday 08:00 UTC\nError: connection reset by peer"
	if isAgyQuotaExhaustion(extractAgyStderrErrorLine(infoThenErr)) {
		t.Fatalf("informational stderr + non-quota failure triggered quota exhaustion")
	}

	infoThenQuota := "Info: retrying\nRESOURCE_EXHAUSTED: quota exceeded"
	if !isAgyQuotaExhaustion(extractAgyStderrErrorLine(infoThenQuota)) {
		t.Fatalf("trailing quota error was not recognized")
	}

	jsonLine := "warning line\n{\"error\":\"429 Too Many Requests: insufficient quota\"}\n"
	if !isAgyQuotaExhaustion(extractAgyStderrErrorLine(jsonLine)) {
		t.Fatalf("trailing JSON quota error was not recognized")
	}
}

func TestAgyOutputParser_UpdateStepsProgressAndResultFallback(t *testing.T) {
	parser := newAgyOutputParser()
	parser.stepProgress = true

	_, ev1 := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Inspect config","status":"in_progress"},{"title":"Run tests","status":"pending"}]}}}}`))
	if len(ev1) != 2 || ev1[0].Type != core.EventText || ev1[0].Content != "📋 0/2\n🔄 Inspect config" || ev1[1].Type != core.EventToolUse || ev1[1].ToolName != "update_steps" {
		t.Fatalf("step 1 events = %+v, want synthetic progress then tool_use", ev1)
	}

	_, ev2 := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Inspect config","status":"done"},{"title":"Run tests","status":"in_progress"}]}}}}`))
	if len(ev2) != 2 || ev2[0].Type != core.EventText || ev2[0].Content != "📋 1/2\n✅ Inspect config\n🔄 Run tests" || ev2[1].Type != core.EventToolUse {
		t.Fatalf("step 2 events = %+v, want incremental progress then tool_use", ev2)
	}

	// All done suppresses synthetic closeout.
	_, ev3 := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Inspect config","status":"done"},{"title":"Run tests","status":"done"}]}}}}`))
	if len(ev3) != 1 || ev3[0].Type != core.EventToolUse {
		t.Fatalf("all-done step events = %+v, want tool_use only", ev3)
	}

	// Result response is still emitted when only synthetic progress was surfaced.
	_, evRes := parser.parseLine([]byte(`{"event":"result","result":{"status":"SUCCESS","response":"All checks passed."}}`))
	if len(evRes) != 1 || evRes[0].Type != core.EventText || evRes[0].Content != "All checks passed." {
		t.Fatalf("result events = %+v, want final response text", evRes)
	}
}

func TestAgyOutputParser_UpdateStepsSkipsWhenModelSpokeAndDedupsFailures(t *testing.T) {
	parser := newAgyOutputParser()
	parser.stepProgress = true

	_, _ = parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Starting now."}}`))
	_, ev1 := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":"[{\"title\":\"Step A\",\"status\":\"in_progress\"},{\"title\":\"Step B\",\"status\":\"pending\"}]"}}}}`))
	if len(ev1) != 2 || ev1[0].Type != core.EventCommentary || ev1[0].Content != "Starting now." || ev1[1].Type != core.EventToolUse {
		t.Fatalf("expected commentary then tool_use without synthetic progress when model spoke, got %+v", ev1)
	}

	// Duplicate snapshot should emit only tool_use.
	_, evDup := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Step A","status":"in_progress"},{"title":"Step B","status":"pending"}]}}}}`))
	if len(evDup) != 2 || evDup[0].Type != core.EventText || evDup[0].Content != "📋 0/2\n🔄 Step A" {
		t.Fatalf("first silent update_steps = %+v, want progress", evDup)
	}
	_, evDup2 := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":4,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Step A","status":"in_progress"},{"title":"Step B","status":"pending"}]}}}}`))
	if len(evDup2) != 1 || evDup2[0].Type != core.EventToolUse {
		t.Fatalf("duplicate snapshot = %+v, want tool_use only", evDup2)
	}

	// Failed step is surfaced cleanly.
	_, evFail := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":5,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Step A","status":"failed"},{"title":"Step B","status":"pending"}]}}}}`))
	if len(evFail) != 2 || evFail[0].Type != core.EventText || evFail[0].Content != "📋 0/2\n❌ Step A" {
		t.Fatalf("failed step events = %+v, want failure progress", evFail)
	}
}

func TestAgyOutputParser_UpdateStepsProgressIsOffByDefault(t *testing.T) {
	parser := newAgyOutputParser()

	_, events := parser.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"update_steps","tool_info":{"name":"update_steps","parameters":{"steps":[{"title":"Inspect config","status":"in_progress"},{"title":"Run tests","status":"pending"}]}}}}`))
	if len(events) != 1 || events[0].Type != core.EventToolUse || events[0].ToolName != "update_steps" {
		t.Fatalf("events = %+v, want tool_use only when step progress is not enabled", events)
	}
}

func TestAgyOutputParser_CommentaryBeforeToolDoesNotEnterFinalAnswer(t *testing.T) {
	p := newAgyOutputParser()
	for _, delta := range []string{"Checking ", "the build"} {
		line, _ := json.Marshal(map[string]any{"event": "step_update", "step_update": map[string]any{"step_index": 0, "state": "ACTIVE", "step_type": "agent_response", "text_delta": delta}})
		_, events := p.parseLine(line)
		if len(events) != 0 {
			t.Fatalf("unclassified response entered final text before tool boundary: %+v", events)
		}
	}
	_, events := p.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}`))
	if len(events) != 2 || events[0].Type != core.EventCommentary || events[0].FallbackType != core.EventText || events[0].Content != "Checking the build" || events[1].Type != core.EventToolUse {
		t.Fatalf("tool boundary = %+v, want coalesced commentary (fallback text) before tool", events)
	}
	_, events = p.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"Build passed"}}`))
	if len(events) != 0 {
		t.Fatalf("answer should wait for classification: %+v", events)
	}
	_, events = p.parseLine([]byte(`{"event":"result","result":{"status":"SUCCESS","response":"Build passed"}}`))
	if len(events) != 1 || events[0].Type != core.EventText || events[0].Content != "Build passed" {
		t.Fatalf("final response = %+v, want final text without commentary", events)
	}
}

func TestAgyOutputParser_ResultFallbackAfterCommentary(t *testing.T) {
	p := newAgyOutputParser()
	_, _ = p.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"Working"}}`))
	_, _ = p.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","tool_name":"run_command"}}`))
	_, events := p.parseLine([]byte(`{"event":"result","result":{"status":"SUCCESS","response":"Final answer"}}`))
	if len(events) != 1 || events[0].Type != core.EventText || events[0].Content != "Final answer" {
		t.Fatalf("result-only final answer lost after commentary: %+v", events)
	}
}

func TestAgyOutputParser_LateToolResultDoesNotConsumeFinalAnswer(t *testing.T) {
	p := newAgyOutputParser()
	_, _ = p.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","text_delta":"Final answer"}}`))
	_, events := p.parseLine([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command"}}`))
	for _, event := range events {
		if event.Type == core.EventCommentary {
			t.Fatalf("late tool reclassified final answer: %+v", events)
		}
	}
	events = p.flushResponse(core.EventText)
	if len(events) != 1 || events[0].Content != "Final answer" {
		t.Fatalf("EOF lost final answer: %+v", events)
	}
	if events = p.flushResponse(core.EventText); len(events) != 0 {
		t.Fatalf("EOF duplicated final: %+v", events)
	}
}

func TestAgyOutputParser_ResultEchoOfCommentaryIsNotRedelivered(t *testing.T) {
	for _, tt := range []struct {
		name     string
		response string
	}{
		{"last_commentary", "Working"},
		{"whitespace_variant", "Working\n"},
		{"all_commentary", "Checking build Working"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newAgyOutputParser()
			var delivered []core.Event
			for _, line := range []string{
				`{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"Checking build "}}`,
				`{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","tool_name":"run_command"}}`,
				`{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","text_delta":"Working"}}`,
				`{"event":"step_update","step_update":{"step_index":3,"step_type":"tool","tool_name":"run_command"}}`,
			} {
				_, events := p.parseLine([]byte(line))
				delivered = append(delivered, events...)
			}
			result, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]any{"status": "SUCCESS", "response": tt.response}})
			_, events := p.parseLine(result)
			delivered = append(delivered, events...)
			delivered = append(delivered, p.flushResponse(core.EventText)...)
			var texts []string
			for _, event := range delivered {
				if event.Type == core.EventText || event.Type == core.EventCommentary {
					texts = append(texts, string(event.Type)+":"+event.Content)
				}
			}
			want := []string{"commentary:Checking build ", "commentary:Working"}
			if strings.Join(texts, "|") != strings.Join(want, "|") {
				t.Fatalf("delivered = %q, want %q (result echo must not repeat commentary)", texts, want)
			}
		})
	}
}

func TestAgyOutputParser_ResultEchoOfSeveralNarrationsIsNotRedelivered(t *testing.T) {
	for _, tt := range []struct {
		name      string
		response  string
		delivered bool
	}{
		{"line_break_separator", "Checking build\n\nRunning tests", false},
		{"space_separator", "Checking build Running tests", false},
		{"no_separator", "Checking buildRunning tests", false},
		{"answer_extends_narration", "Checking build\nRunning tests\nAll green", true},
		{"distinct_answer", "Build passed", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newAgyOutputParser()
			var delivered []core.Event
			for _, line := range []string{
				`{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"Checking build"}}`,
				`{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","tool_name":"run_command"}}`,
				`{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","text_delta":"Running tests"}}`,
				`{"event":"step_update","step_update":{"step_index":3,"step_type":"tool","tool_name":"run_command"}}`,
			} {
				_, events := p.parseLine([]byte(line))
				delivered = append(delivered, events...)
			}
			result, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]any{"status": "SUCCESS", "response": tt.response}})
			_, events := p.parseLine(result)
			delivered = append(delivered, events...)
			var texts []string
			for _, event := range delivered {
				if event.Type == core.EventText || event.Type == core.EventCommentary {
					texts = append(texts, string(event.Type)+":"+event.Content)
				}
			}
			want := []string{"commentary:Checking build", "commentary:Running tests"}
			if tt.delivered {
				want = append(want, "text:"+tt.response)
			}
			if strings.Join(texts, "|") != strings.Join(want, "|") {
				t.Fatalf("delivered = %q, want %q", texts, want)
			}
		})
	}
}
