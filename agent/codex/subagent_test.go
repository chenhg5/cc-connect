package codex

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func subagentNotification(s *appServerSession, method, params string) {
	s.handleNotification(method, json.RawMessage(params))
}

func subagentEvents(events chan core.Event) []core.Event {
	var out []core.Event
	for len(events) > 0 {
		out = append(out, <-events)
	}
	return out
}

func TestAppServerSubagents_SeparateProgressAndParentAnswer(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 64), currentTurn: "parent-turn"}
	s.threadID.Store("parent")
	subagentNotification(s, "item/completed", `{"threadId":"parent","turnId":"parent-turn","item":{"type":"agentMessage","text":"Parent answer"}}`)
	subagentNotification(s, "thread/started", `{"thread":{"id":"child","agentNickname":"Scout","agentRole":"explorer","preview":"Find the bug","source":{"subAgent":{"thread_spawn":{"parent_thread_id":"parent","depth":1}}}}}`)
	subagentNotification(s, "turn/started", `{"threadId":"child","turn":{"id":"child-turn"}}`)
	subagentNotification(s, "item/completed", `{"threadId":"child","turnId":"child-turn","item":{"type":"reasoning","summary":["Inspecting code"]}}`)
	subagentNotification(s, "item/started", `{"threadId":"child","turnId":"child-turn","item":{"type":"commandExecution","command":"rg bug"}}`)
	subagentNotification(s, "item/completed", `{"threadId":"child","turnId":"child-turn","item":{"type":"agentMessage","text":"Found the bug"}}`)
	subagentNotification(s, "thread/tokenUsage/updated", `{"threadId":"child","tokenUsage":{"last":{"totalTokens":999},"total":{"totalTokens":999},"modelContextWindow":1000}}`)
	subagentNotification(s, "turn/completed", `{"threadId":"child","turn":{"id":"child-turn","status":"completed"}}`)
	subagentNotification(s, "thread/status/changed", `{"threadId":"child","status":{"type":"idle"}}`)
	if s.currentTurn != "parent-turn" || len(s.pendingMsgs) != 1 || s.pendingMsgs[0] != "Parent answer" {
		t.Fatalf("child changed parent turn: turn=%q messages=%v", s.currentTurn, s.pendingMsgs)
	}
	if s.context != nil {
		t.Fatalf("child replaced parent context: %+v", s.context)
	}
	subagentNotification(s, "turn/completed", `{"threadId":"parent","turn":{"id":"parent-turn","status":"completed"}}`)
	events := subagentEvents(s.events)
	if len(events) != 7 {
		t.Fatalf("got %d events, want 5 subagent events, parent text and result: %+v", len(events), events)
	}
	for i, phase := range []core.SubagentPhase{core.SubagentStarted, core.SubagentStep, core.SubagentStep, core.SubagentStep, core.SubagentFinished} {
		if events[i].Type != core.EventSubagent || events[i].Subagent.ID != "child" || events[i].Subagent.Phase != phase {
			t.Fatalf("event %d = %+v, want child %s", i, events[i], phase)
		}
	}
	if e := events[0].Subagent; e.Title != "Scout" || e.Kind != "explorer" || e.Prompt != "Find the bug" || !e.Background {
		t.Fatalf("start metadata = %+v", e)
	}
	if e := events[2].Subagent.Step; e.Tool != "Bash" || e.Text != "rg bug" {
		t.Fatalf("tool step = %+v", e)
	}
	if events[5].Type != core.EventText || events[5].Content != "Parent answer" || events[6].Type != core.EventResult {
		t.Fatalf("parent answer = %+v", events[5:])
	}
}

func TestAppServerSubagents_BackgroundWakeAndUnknownThread(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 64)}
	s.threadID.Store("parent")
	// Current Codex emits subAgentActivity items on the parent thread.
	subagentNotification(s, "item/started", `{"threadId":"parent","item":{"type":"subAgentActivity","kind":"started","agentThreadId":"child","agentPath":"/scout"}}`)
	subagentNotification(s, "item/completed", `{"threadId":"parent","item":{"type":"subAgentActivity","kind":"started","agentThreadId":"child","agentPath":"/scout"}}`)
	subagentNotification(s, "item/completed", `{"threadId":"child","item":{"type":"agentMessage","text":"Background report"}}`)
	subagentNotification(s, "turn/completed", `{"threadId":"child","turn":{"id":"one","status":"completed"}}`)
	subagentNotification(s, "turn/started", `{"threadId":"child","turn":{"id":"two"}}`)
	subagentNotification(s, "turn/completed", `{"threadId":"child","turn":{"id":"two","status":"failed","error":{"message":"Tool failed"}}}`)
	subagentNotification(s, "item/completed", `{"threadId":"unrelated","item":{"type":"agentMessage","text":"MUST NOT LEAK"}}`)
	subagentNotification(s, "turn/started", `{"threadId":"unrelated","turn":{"id":"foreign"}}`)
	events := subagentEvents(s.events)
	if len(events) != 5 || s.currentTurn != "" || len(s.pendingMsgs) != 0 {
		t.Fatalf("events=%+v turn=%q messages=%v", events, s.currentTurn, s.pendingMsgs)
	}
	for _, e := range events {
		if e.Type != core.EventSubagent || e.Subagent.ID != "child" {
			t.Fatalf("background event leaked to parent: %+v", e)
		}
	}
	if events[1].Subagent.Step.Text != "Background report" || events[3].Subagent.Phase != core.SubagentStarted || events[4].Subagent.Status != "failed" || events[4].Subagent.Summary != "Tool failed" {
		t.Fatalf("background lifecycle = %+v", events)
	}
}

func TestExecSubagents_CollabStatesPerThread(t *testing.T) {
	s := &codexSession{ctx: context.Background(), events: make(chan core.Event, 32)}
	for _, raw := range []string{
		`{"item":{"type":"collab_tool_call","tool":"spawn_agent","receiver_thread_ids":["a"],"prompt":"Search A","agents_states":{"a":{"status":"running"}}}}`,
		`{"item":{"type":"collab_tool_call","tool":"spawn_agent","receiver_thread_ids":["b"],"prompt":"Search B","agents_states":{"b":{"status":"running"}}}}`,
		`{"item":{"type":"collab_tool_call","tool":"wait","receiver_thread_ids":["a","b"],"agents_states":{"a":{"status":"completed","message":"A report"},"b":{"status":"errored","message":"B failed"}}}}`,
	} {
		var item map[string]any
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			t.Fatal(err)
		}
		s.handleItemCompleted(item)
	}
	events := subagentEvents(s.events)
	if len(events) != 4 {
		t.Fatalf("got %d events, want two cards started and finished: %+v", len(events), events)
	}
	finished := map[string]*core.SubagentEvent{}
	for _, e := range events {
		if e.Type != core.EventSubagent {
			t.Fatalf("non-subagent event: %+v", e)
		}
		if e.Subagent.Phase == core.SubagentFinished {
			finished[e.Subagent.ID] = e.Subagent
		}
	}
	if finished["a"] == nil || finished["a"].Summary != "A report" || finished["b"] == nil || finished["b"].Status != "failed" {
		t.Fatalf("finished cards = %+v", finished)
	}
}

func TestAppServerSubagents_CollabDoesNotFinishOnSpawnAndTracksNestedThreads(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 64)}
	s.threadID.Store("parent")
	subagentNotification(s, "item/completed", `{"threadId":"parent","item":{"type":"collabAgentToolCall","tool":"spawnAgent","status":"completed","receiverThreadIds":["child"],"prompt":"Inspect","agentsStates":{"child":{"status":"running"}}}}`)
	subagentNotification(s, "thread/started", `{"thread":{"id":"grandchild","parentThreadId":"child","agentNickname":"Nested"}}`)
	subagentNotification(s, "item/completed", `{"threadId":"grandchild","item":{"type":"agentMessage","text":"Nested report"}}`)
	subagentNotification(s, "item/completed", `{"threadId":"parent","item":{"type":"collabAgentToolCall","tool":"wait","receiverThreadIds":["child"],"agentsStates":{"child":{"status":"completed","message":"Report"}}}}`)
	events := subagentEvents(s.events)
	if len(events) != 4 || events[0].Subagent.Phase != core.SubagentStarted || events[1].Subagent.ID != "grandchild" || events[2].Subagent.Step.Text != "Nested report" || events[3].Subagent.Summary != "Report" {
		t.Fatalf("collaboration events = %+v", events)
	}
}

func TestExecSubagents_StartedUpdatedAndWake(t *testing.T) {
	s := &codexSession{ctx: context.Background(), events: make(chan core.Event, 32)}
	for _, line := range []string{
		`{"type":"item.started","item":{"type":"collab_tool_call","tool":"spawn_agent","receiver_thread_ids":["child"],"prompt":"Task"}}`,
		`{"type":"item.updated","item":{"type":"collab_tool_call","tool":"wait","receiver_thread_ids":["child"],"agents_states":{"child":{"status":"completed","message":"Report"}}}}`,
		`{"type":"item.completed","item":{"type":"collab_tool_call","tool":"wait","receiver_thread_ids":["child"],"agents_states":{"child":{"status":"completed","message":"Report"}}}}`,
		`{"type":"item.completed","item":{"type":"collab_tool_call","tool":"send_input","receiver_thread_ids":["child"],"prompt":"More work","agents_states":{"child":{"status":"running"}}}}`,
	} {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		s.handleEvent(event)
	}
	events := subagentEvents(s.events)
	if len(events) != 3 || events[0].Subagent.Prompt != "Task" || events[1].Subagent.Summary != "Report" || events[2].Subagent.Phase != core.SubagentStarted || events[2].Subagent.Prompt != "More work" {
		t.Fatalf("exec lifecycle = %+v", events)
	}
}

func TestAppServerSubagents_CollaborationFlushesParentCommentary(t *testing.T) {
	for _, tc := range []struct{ name, method, item string }{
		{"collabAgentToolCall/started", "item/started", `{"type":"collabAgentToolCall","tool":"spawnAgent","receiverThreadIds":["child"],"prompt":"Inspect"}`},
		{"subAgentActivity/started", "item/started", `{"type":"subAgentActivity","kind":"started","agentThreadId":"child","agentPath":"/scout"}`},
		{"collabAgentToolCall/completed", "item/completed", `{"type":"collabAgentToolCall","tool":"spawnAgent","receiverThreadIds":["child"],"prompt":"Inspect"}`},
		{"subAgentActivity/completed", "item/completed", `{"type":"subAgentActivity","kind":"started","agentThreadId":"child","agentPath":"/scout"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 32), currentTurn: "parent-turn"}
			s.threadID.Store("parent")
			subagentNotification(s, "item/completed", `{"threadId":"parent","item":{"type":"agentMessage","text":"I will delegate"}}`)
			subagentNotification(s, tc.method, `{"threadId":"parent","item":`+tc.item+`}`)
			subagentNotification(s, "item/completed", `{"threadId":"parent","item":{"type":"agentMessage","text":"Final answer"}}`)
			subagentNotification(s, "turn/completed", `{"threadId":"parent","turn":{"id":"parent-turn","status":"completed"}}`)
			events := subagentEvents(s.events)
			if len(events) != 4 || events[0].Type != core.EventThinking || events[0].Content != "I will delegate" || events[1].Type != core.EventSubagent || events[2].Type != core.EventText || events[2].Content != "Final answer" || events[3].Type != core.EventResult {
				t.Fatalf("parent commentary must stay out of the answer: %+v", events)
			}
		})
	}
}

func TestAppServerSubagents_IdleBeforeAuthoritativeCompletion(t *testing.T) {
	for _, status := range []string{"completed", "interrupted", "failed"} {
		t.Run(status, func(t *testing.T) {
			s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 32)}
			s.threadID.Store("parent")
			subagentNotification(s, "thread/started", `{"thread":{"id":"child","parentThreadId":"parent"}}`)
			subagentNotification(s, "thread/status/changed", `{"threadId":"child","status":{"type":"idle"}}`)
			if events := subagentEvents(s.events); len(events) != 1 || events[0].Subagent.Phase != core.SubagentStarted {
				t.Fatalf("idle must not finalize a child before its actual result: %+v", events)
			}
			turn := map[string]any{"id": "child-turn", "status": status}
			if status == "failed" {
				turn["error"] = map[string]any{"message": "Expected failure"}
			}
			raw, err := json.Marshal(map[string]any{"threadId": "child", "turn": turn})
			if err != nil {
				t.Fatal(err)
			}
			s.handleNotification("turn/completed", raw)
			events := subagentEvents(s.events)
			if len(events) != 1 || events[0].Type != core.EventSubagent || events[0].Subagent.Phase != core.SubagentFinished || events[0].Subagent.Status != status {
				t.Fatalf("child must finish with authoritative status %q: %+v", status, events)
			}
			if status == "failed" && events[0].Subagent.Summary != "Expected failure" {
				t.Fatalf("failure summary = %q", events[0].Subagent.Summary)
			}
		})
	}
}

func TestExecSubagents_AllWakeToolSpellingsReopenFinishedCard(t *testing.T) {
	for _, tool := range []string{"sendInput", "send_input", "sendMessage", "send_message", "resumeAgent", "resume_agent", "followupTask", "followup_task"} {
		t.Run(tool, func(t *testing.T) {
			s := &codexSession{ctx: context.Background(), events: make(chan core.Event, 32)}
			for _, item := range []map[string]any{
				{"tool": "spawn_agent", "status": "running", "prompt": "First task"},
				{"tool": "wait", "status": "completed"},
				{"tool": tool, "status": "running", "prompt": "More work"},
			} {
				s.handleCollabItem(map[string]any{
					"tool": item["tool"], "prompt": item["prompt"],
					"receiver_thread_ids": []any{"child"},
					"agents_states":       map[string]any{"child": map[string]any{"status": item["status"]}},
				})
			}
			events := subagentEvents(s.events)
			if len(events) != 3 || events[2].Subagent.Phase != core.SubagentStarted || events[2].Subagent.Prompt != "More work" {
				t.Fatalf("wake must reopen finished card: %+v", events)
			}
		})
	}
}

func TestCodexSubagents_WakeRefreshesNonemptyLabels(t *testing.T) {
	var c codexSubagents
	var events []core.Event
	emit := func(e core.Event) { events = append(events, e) }
	c.start("child", "Old name", "explorer", "First task", emit)
	c.finish("child", "completed", "Done", emit)
	c.start("child", "New name", "worker", "Second task", emit)
	c.finish("child", "completed", "Done", emit)
	c.start("child", "", "", "Third task", emit)
	for _, i := range []int{2, 4} {
		if e := events[i].Subagent; e.Title != "New name" || e.Kind != "worker" {
			t.Fatalf("wake metadata = %+v, want updated labels preserved", e)
		}
	}
}

// TestAppServerSubagents_LaterNameRelabelsLiveCard reproduces the review
// probe: a collaboration item registers the child under its thread ID before
// thread/started brings its nickname and subAgentActivity its agent path. A
// later non-empty name must reach the card instead of being dropped, and in
// the other order the spawn prompt must still reach the card.
func TestAppServerSubagents_LaterNameRelabelsLiveCard(t *testing.T) {
	type start struct{ title, kind, prompt string }
	starts := func(t *testing.T, events []core.Event) []start {
		t.Helper()
		var out []start
		for _, e := range events {
			if e.Type != core.EventSubagent || e.Subagent.ID != "child-1" {
				t.Fatalf("unexpected event: %+v", e)
			}
			if e.Subagent.Phase == core.SubagentStarted {
				out = append(out, start{e.Subagent.Title, e.Subagent.Kind, e.Subagent.Prompt})
			}
		}
		return out
	}
	collab := `{"threadId":"parent","item":{"type":"collabAgentToolCall","tool":"spawnAgent","receiverThreadIds":["child-1"],"prompt":"P: explore the repo","agentsStates":{"child-1":{"status":"running"}}}}`
	threadStarted := `{"thread":{"id":"child-1","parentThreadId":"parent","agentNickname":"explorer","agentRole":"explorer","preview":"explore the repo"}}`
	activity := `{"threadId":"parent","item":{"type":"subAgentActivity","kind":"started","agentThreadId":"child-1","agentPath":"src/explorer"}}`

	t.Run("collab first", func(t *testing.T) {
		s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 32)}
		s.threadID.Store("parent")
		subagentNotification(s, "item/started", collab)
		subagentNotification(s, "item/completed", collab)
		subagentNotification(s, "thread/started", threadStarted)
		subagentNotification(s, "item/completed", activity)
		subagentNotification(s, "item/completed", activity) // repeated: no new event
		got := starts(t, subagentEvents(s.events))
		want := []start{
			{"child-1", "", "P: explore the repo"},
			{"explorer", "explorer", ""},
			{"src/explorer", "explorer", ""},
		}
		if len(got) != len(want) {
			t.Fatalf("starts = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("start %d = %+v, want %+v (all: %+v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("thread/started first", func(t *testing.T) {
		s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 32)}
		s.threadID.Store("parent")
		subagentNotification(s, "thread/started", threadStarted)
		subagentNotification(s, "item/completed", collab)
		subagentNotification(s, "item/completed", activity)
		got := starts(t, subagentEvents(s.events))
		want := []start{
			{"explorer", "explorer", "explore the repo"},
			{"explorer", "explorer", "P: explore the repo"},
			{"src/explorer", "explorer", ""},
		}
		if len(got) != len(want) {
			t.Fatalf("starts = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("start %d = %+v, want %+v (all: %+v)", i, got[i], want[i], got)
			}
		}
	})
}

// A full event queue drops steps, but a subagent's start and finish must
// wait for room: a lost finish leaves its card running forever.
func TestAppServerSubagents_LifecycleSurvivesFullQueue(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 4)}
	s.threadID.Store("parent")
	subagentNotification(s, "thread/started", `{"thread":{"id":"child","parentThreadId":"parent","agentNickname":"Scout"}}`)
	<-s.events // the start
	for len(s.events) < cap(s.events) {
		s.events <- core.Event{Type: core.EventThinking, Content: "queued"}
	}
	// A step is dropped rather than blocking the read loop.
	subagentNotification(s, "item/completed", `{"threadId":"child","item":{"type":"agentMessage","text":"dropped"}}`)
	done := make(chan struct{})
	go func() {
		subagentNotification(s, "turn/completed", `{"threadId":"child","turn":{"id":"t","status":"completed"}}`)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("finish was dropped instead of waiting for room in the queue")
	case <-time.After(20 * time.Millisecond):
	}
	for i := 0; i < cap(s.events); i++ {
		if event := <-s.events; event.Type != core.EventThinking {
			t.Fatalf("queued event %d displaced: %+v", i, event)
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("finish was not delivered once the queue had room")
	}
	events := subagentEvents(s.events)
	if len(events) != 1 || events[0].Type != core.EventSubagent || events[0].Subagent.Phase != core.SubagentFinished || events[0].Subagent.ID != "child" {
		t.Fatalf("after the queue drained got %+v, want only the child's finish", events)
	}
}

// Only the methods the generic handler acts on are probed for a child's
// thread ID; a child's error is still kept away from the parent's turn.
func TestAppServerSubagents_ProbesOnlyThreadScopedMethods(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 8), currentTurn: "parent-turn"}
	s.threadID.Store("parent")
	subagentNotification(s, "thread/started", `{"thread":{"id":"child","parentThreadId":"parent"}}`)
	<-s.events
	delta := json.RawMessage(`{"threadId":"child","turnId":"t","itemId":"i","delta":"partial"}`)
	if s.handleSubagentNotification("item/agentMessage/delta", delta) {
		t.Fatal("a method the generic handler ignores must not be probed")
	}
	subagentNotification(s, "item/agentMessage/delta", string(delta))
	subagentNotification(s, "error", `{"threadId":"child","turnId":"t","error":{"message":"child failed"},"message":"child failed","willRetry":false}`)
	if events := subagentEvents(s.events); len(events) != 0 || s.currentTurn != "parent-turn" {
		t.Fatalf("child notifications reached the parent: events=%+v turn=%q", events, s.currentTurn)
	}
}

func BenchmarkAppServerSubagents_ParentRouting(b *testing.B) {
	s := &appServerSession{}
	s.threadID.Store("parent")
	raw := json.RawMessage(`{"threadId":"parent","item":{"type":"commandExecution","command":"go test ./...","aggregatedOutput":"test output","status":"completed","exitCode":0,"durationMs":100,"metadata":{"nested":[1,2,3]}}}`)
	b.ReportAllocs()
	for b.Loop() {
		if s.handleSubagentNotification("item/completed", raw) {
			b.Fatal("parent event must reach the generic handler")
		}
	}
}
