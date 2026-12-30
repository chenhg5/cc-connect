package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func writeWorkflowTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendWorkflowTestLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func collectWorkflowTestEvents() (*sync.Mutex, *[]core.Event, func(core.Event)) {
	var mu sync.Mutex
	var events []core.Event
	emit := func(ev core.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	return &mu, &events, emit
}

func TestWorkflowSubagentsDiscoverStreamAndComplete(t *testing.T) {
	project := t.TempDir()
	transcript := filepath.Join(project, "sess-1.jsonl")
	writeWorkflowTestFile(t, transcript, `{"type":"user"}`+"\n")
	runDir := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_run1")
	writeWorkflowTestFile(t, filepath.Join(runDir, "journal.jsonl"), strings.Join([]string{
		`{"type":"launched"}`,
		`{"type":"started","agentId":"aaa","role":"Code Scout","agentType":"researcher","prompt":"Inspect foo.go"}`,
		`{"type":"started","agentId":"streamed","role":"Already Streamed","agentType":"general-purpose"}`,
	}, "\n")+"\n")
	writeWorkflowTestFile(t, filepath.Join(runDir, "agent-aaa.meta.json"), `{"agentType":"researcher","description":"Inspect foo"}`)
	writeWorkflowTestFile(t, filepath.Join(runDir, "agent-aaa.jsonl"), strings.Join([]string{
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":[{"type":"text","text":"Fallback prompt"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"Checking foo"},{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"foo.go"}}]}}`,
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"package foo"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"Found foo"}]}}`,
	}, "\n")+"\n")
	writeWorkflowTestFile(t, filepath.Join(runDir, "agent-streamed.jsonl"),
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"ignore me"}]}}`+"\n")

	mu, events, emit := collectWorkflowTestEvents()
	wf := newClaudeWorkflowSubagents(
		context.Background(),
		func() string { return transcript },
		func(id string) bool { return id == "streamed" },
		false,
		emit,
	)
	defer wf.close()
	wf.syncNow()

	appendWorkflowTestLines(t, filepath.Join(runDir, "journal.jsonl"),
		`{"type":"completed","agentId":"aaa","status":"completed","summary":"Scout done"}`)
	wf.syncNow()

	mu.Lock()
	snap := append([]core.Event(nil), (*events)...)
	mu.Unlock()

	var summary []string
	for _, ev := range snap {
		if ev.Type != core.EventSubagent || ev.Subagent == nil {
			t.Fatalf("unexpected event: %+v", ev)
		}
		sub := ev.Subagent
		if strings.Contains(sub.ID, "streamed") {
			t.Fatalf("stream-tracked agent must be skipped, got %+v", sub)
		}
		switch sub.Phase {
		case core.SubagentStarted:
			summary = append(summary, "started:"+sub.ID+":"+sub.Kind+":"+sub.Title+":"+sub.Prompt)
		case core.SubagentStep:
			summary = append(summary, "step:"+sub.ID+":"+string(sub.Step.Kind)+":"+sub.Step.Tool+":"+sub.Step.Text)
		case core.SubagentFinished:
			summary = append(summary, "finished:"+sub.ID+":"+sub.Status+":"+sub.Summary)
		}
	}
	want := []string{
		"started:wf:wf_run1:aaa:researcher:Inspect foo:Inspect foo.go",
		"step:wf:wf_run1:aaa:thinking::Checking foo",
		`step:wf:wf_run1:aaa:tool_use:Read:{"file_path":"foo.go"}`,
		"step:wf:wf_run1:aaa:info::Found foo",
		"finished:wf:wf_run1:aaa:completed:Scout done",
	}
	if strings.Join(summary, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events =\n%s\nwant\n%s", strings.Join(summary, "\n"), strings.Join(want, "\n"))
	}
}

func TestWorkflowSubagentsBaselineRunRecordResumeAndSymlinkGuard(t *testing.T) {
	project := t.TempDir()
	transcript := filepath.Join(project, "sess-2.jsonl")
	writeWorkflowTestFile(t, transcript, `{"type":"user"}`+"\n")

	oldRun := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_old")
	writeWorkflowTestFile(t, filepath.Join(oldRun, "journal.jsonl"), `{"type":"started","agentId":"old1"}`+"\n")
	writeWorkflowTestFile(t, filepath.Join(oldRun, "agent-old1.jsonl"), `{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"old text"}]}}`+"\n")
	writeWorkflowTestFile(t, filepath.Join(project, "sess-2", "workflows", "wf_old.json"), `{"status":"completed","agentCount":1}`)

	liveRun := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_live")
	writeWorkflowTestFile(t, filepath.Join(liveRun, "journal.jsonl"), `{"type":"started","agentId":"b1","role":"Worker"}`+"\n")
	writeWorkflowTestFile(t, filepath.Join(liveRun, "agent-b1.jsonl"), `{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"old line"}]}}`+"\n")

	outside := filepath.Join(t.TempDir(), "secret.jsonl")
	writeWorkflowTestFile(t, outside, `{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"SECRET_LEAK"}]}}`+"\n")
	_ = os.Symlink(outside, filepath.Join(liveRun, "agent-evil.jsonl"))

	mu, events, emit := collectWorkflowTestEvents()
	wf := newClaudeWorkflowSubagents(context.Background(), func() string { return transcript }, nil, true, emit)
	defer wf.close()
	wf.syncNow()

	mu.Lock()
	if len(*events) != 0 {
		t.Fatalf("resumed baseline should emit 0 events, got %+v", *events)
	}
	mu.Unlock()

	writeWorkflowTestFile(t, filepath.Join(project, "sess-2", "workflows", "wf_live.json"), `{"status":"killed","agentCount":1}`)
	appendWorkflowTestLines(t, filepath.Join(liveRun, "journal.jsonl"),
		`{"type":"started","agentId":"b1","role":"Worker"}`)
	appendWorkflowTestLines(t, filepath.Join(liveRun, "agent-b1.jsonl"),
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"resumed step"}]}}`)
	wf.syncNow()

	writeWorkflowTestFile(t, filepath.Join(project, "sess-2", "workflows", "wf_live.json"), `{"status":"completed","agentCount":2}`)
	wf.syncNow()

	mu.Lock()
	snap := append([]core.Event(nil), (*events)...)
	mu.Unlock()

	var sawStartedAfterResume, sawResumed, sawFinished bool
	for _, ev := range snap {
		if strings.Contains(ev.Subagent.ID, "evil") || strings.Contains(ev.Subagent.Step.Text, "SECRET_LEAK") {
			t.Fatalf("symlink escaped confinement: %+v", ev)
		}
		if strings.Contains(ev.Subagent.ID, "wf_old") {
			t.Fatalf("old run replayed after baseline: %+v", ev)
		}
		if ev.Subagent.ID == "wf:wf_live:b1" && ev.Subagent.Phase == core.SubagentStarted && !sawResumed {
			sawStartedAfterResume = true
		}
		if ev.Subagent.Phase == core.SubagentStep && ev.Subagent.Step.Text == "resumed step" {
			sawResumed = true
		}
		if ev.Subagent.Phase == core.SubagentFinished && ev.Subagent.ID == "wf:wf_live:b1" && ev.Subagent.Status == "completed" {
			sawFinished = true
		}
	}
	if !sawStartedAfterResume || !sawResumed || !sawFinished {
		t.Fatalf("missing expected resume events: started=%t resumed=%t finished=%t events=%+v", sawStartedAfterResume, sawResumed, sawFinished, snap)
	}
	done := make(chan struct{})
	go func() {
		wf.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wf.close did not return promptly")
	}
}
