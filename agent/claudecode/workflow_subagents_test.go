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

func TestWorkflowSubagentsSyncNowSerializesEvents(t *testing.T) {
	project := t.TempDir()
	transcript := filepath.Join(project, "sess-sync.jsonl")
	writeWorkflowTestFile(t, transcript, `{"type":"user"}`+"\n")
	runDir := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_sync")
	writeWorkflowTestFile(t, filepath.Join(runDir, "journal.jsonl"),
		`{"type":"started","agentId":"s1","role":"Race Check"}`+"\n")
	writeWorkflowTestFile(t, filepath.Join(runDir, "agent-s1.jsonl"),
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"step-1"}]}}`+"\n")

	var mu sync.Mutex
	var phases []core.SubagentPhase
	firstStartEntered := make(chan struct{})
	releaseFirstStart := make(chan struct{})
	var once sync.Once
	emit := func(ev core.Event) {
		if ev.Type != core.EventSubagent || ev.Subagent == nil {
			return
		}
		if ev.Subagent.Phase == core.SubagentStarted {
			once.Do(func() {
				close(firstStartEntered)
				<-releaseFirstStart
			})
		}
		mu.Lock()
		phases = append(phases, ev.Subagent.Phase)
		mu.Unlock()
	}

	wf := newClaudeWorkflowSubagents(context.Background(), func() string { return transcript }, nil, false, emit)
	defer wf.close()

	wf.pollSoon()
	select {
	case <-firstStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first SubagentStarted emit")
	}

	writeWorkflowTestFile(t, filepath.Join(project, "sess-sync", "workflows", "wf_sync.json"),
		`{"status":"completed","agentCount":1}`)
	syncDone := make(chan struct{})
	go func() {
		wf.syncNow()
		close(syncDone)
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseFirstStart)

	select {
	case <-syncDone:
	case <-time.After(2 * time.Second):
		t.Fatal("syncNow did not finish promptly")
	}

	mu.Lock()
	got := append([]core.SubagentPhase(nil), phases...)
	mu.Unlock()
	if len(got) != 3 ||
		got[0] != core.SubagentStarted ||
		got[1] != core.SubagentStep ||
		got[2] != core.SubagentFinished {
		t.Fatalf("out-of-order phases = %v, want [started step finished]", got)
	}
}

func TestWorkflowSubagentsLargeFilesBaselineAndEOF(t *testing.T) {
	project := t.TempDir()
	transcript := filepath.Join(project, "sess-big.jsonl")
	writeWorkflowTestFile(t, transcript, `{"type":"user"}`+"\n")

	pad := strings.Repeat("x", 64*1024)
	buildBigAgentLines := func(label string, count int) string {
		var sb strings.Builder
		for i := 0; i < count; i++ {
			sb.WriteString(`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"`)
			sb.WriteString(label)
			sb.WriteString("-")
			sb.WriteString(pad)
			sb.WriteString(`"}]}}`)
			sb.WriteString("\n")
		}
		sb.WriteString(`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"FINAL_`)
		sb.WriteString(label)
		sb.WriteString(`"}]}}`)
		sb.WriteString("\n")
		return sb.String()
	}

	oldRun := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_big_old")
	var oldJournal strings.Builder
	for i := 0; i < 6; i++ {
		oldJournal.WriteString(`{"type":"note","pad":"`)
		oldJournal.WriteString(pad)
		oldJournal.WriteString(`"}`)
		oldJournal.WriteString("\n")
	}
	oldJournal.WriteString(`{"type":"started","agentId":"oldbig"}` + "\n")
	writeWorkflowTestFile(t, filepath.Join(oldRun, "journal.jsonl"), oldJournal.String())
	writeWorkflowTestFile(t, filepath.Join(oldRun, "agent-oldbig.jsonl"), buildBigAgentLines("OLD", 5))
	writeWorkflowTestFile(t, filepath.Join(project, "sess-big", "workflows", "wf_big_old.json"),
		`{"status":"completed","agentCount":1}`)

	mu, events, emit := collectWorkflowTestEvents()
	wf := newClaudeWorkflowSubagents(context.Background(), func() string { return transcript }, nil, true, emit)
	defer wf.close()
	wf.syncNow()

	mu.Lock()
	if len(*events) != 0 {
		t.Fatalf("large pre-resume workflow replayed %d events after baseline", len(*events))
	}
	mu.Unlock()

	liveRun := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_big_live")
	writeWorkflowTestFile(t, filepath.Join(liveRun, "journal.jsonl"), `{"type":"started","agentId":"biglive","role":"Big Live"}`+"\n")
	writeWorkflowTestFile(t, filepath.Join(liveRun, "agent-biglive.jsonl"), buildBigAgentLines("LIVE", 5))
	writeWorkflowTestFile(t, filepath.Join(project, "sess-big", "workflows", "wf_big_live.json"),
		`{"status":"completed","agentCount":1}`)

	wf.mu.Lock()
	chunkEvents, chunkActive, chunkHasMore := wf.pollLocked(false)
	wf.mu.Unlock()
	if !chunkActive || !chunkHasMore {
		t.Fatalf("expected active=true and hasMore=true after first 256 KiB chunk, got active=%t hasMore=%t", chunkActive, chunkHasMore)
	}
	var sawChunkStart bool
	for _, ev := range chunkEvents {
		if ev.Subagent == nil {
			continue
		}
		if ev.Subagent.Phase == core.SubagentStarted {
			sawChunkStart = true
		}
		if ev.Subagent.Phase == core.SubagentFinished {
			t.Fatalf("SubagentFinished emitted prematurely before EOF: %+v", ev.Subagent)
		}
	}
	if !sawChunkStart {
		t.Fatalf("expected SubagentStarted in first chunk, got %+v", chunkEvents)
	}

	wf.syncNow()
	mu.Lock()
	snap := append([]core.Event(nil), (*events)...)
	mu.Unlock()
	var finished *core.SubagentEvent
	var sawFinalStep bool
	for _, ev := range snap {
		if ev.Subagent == nil {
			continue
		}
		if ev.Subagent.ID == "wf:wf_big_old:oldbig" {
			t.Fatalf("pre-resume large agent leaked event: %+v", ev.Subagent)
		}
		if ev.Subagent.Phase == core.SubagentStep && ev.Subagent.Step.Text == "FINAL_LIVE" {
			sawFinalStep = true
		}
		if ev.Subagent.Phase == core.SubagentFinished && ev.Subagent.ID == "wf:wf_big_live:biglive" {
			finished = ev.Subagent
		}
	}
	if !sawFinalStep || finished == nil || finished.Summary != "FINAL_LIVE" {
		t.Fatalf("expected FINAL_LIVE step and summary, sawFinalStep=%t finished=%+v", sawFinalStep, finished)
	}

	lateRun := filepath.Join(workflowSubagentsDir(transcript), "workflows", "wf_meta_late")
	writeWorkflowTestFile(t, filepath.Join(lateRun, "journal.jsonl"), `{"type":"started","agentId":"m1"}`+"\n")
	wf.syncNow()
	writeWorkflowTestFile(t, filepath.Join(lateRun, "agent-m1.meta.json"), `{"agentType":"auditor","description":"Late Meta"}`)
	wf.mu.Lock()
	run := wf.runs["wf_meta_late"]
	if run == nil || run.agents["m1"] == nil {
		wf.mu.Unlock()
		t.Fatal("expected wf_meta_late/m1 to be tracked")
	}
	wf.loadAgentMetaLocked(lateRun, run.agents["m1"])
	gotTitle, gotKind := run.agents["m1"].title, run.agents["m1"].kind
	wf.mu.Unlock()
	if gotTitle != "Late Meta" || gotKind != "auditor" {
		t.Fatalf("meta retry failed: title=%q kind=%q", gotTitle, gotKind)
	}
}
