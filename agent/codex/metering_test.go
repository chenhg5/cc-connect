package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestMeteredAppServerTurnIncludesDescendantsWithoutChangingParent(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 8), currentTurn: "one"}
	s.threadID.Store("parent")
	s.turnTokens.newThread()
	s.turnTokens.beginTurn()
	root := t.TempDir()
	s.sidechain.begin(root, "parent", false)
	writeChildRollout(t, root, "child", "parent", 3000, 2000, 50)
	s.handleNotification("thread/tokenUsage/updated", json.RawMessage(`{"threadId":"parent","turnId":"one","tokenUsage":{"total":{"inputTokens":20000,"cachedInputTokens":12000,"outputTokens":100},"last":{"inputTokens":20000,"cachedInputTokens":12000,"outputTokens":100}}}`))
	s.completeTurn()
	event := <-s.events
	if event.InputTokens != 8000 || event.OutputTokens != 100 || event.CacheReadInputTokens != 12000 {
		t.Fatalf("parent usage: %+v", event)
	}
	usage := event.BillableUsage()
	if usage.InputTokens != 9000 || usage.OutputTokens != 150 || usage.CacheReadInputTokens != 14000 {
		t.Fatalf("family usage: %+v", usage)
	}
	s.currentTurn = "two"
	s.turnTokens.beginTurn()
	s.completeTurn()
	event = <-s.events
	if event.Sidechain != nil {
		t.Fatalf("child history billed twice: %+v", event)
	}
}
func TestMeteredAppServerResumeExcludesHistoricalTokens(t *testing.T) {
	s := &appServerSession{ctx: context.Background(), events: make(chan core.Event, 8), currentTurn: "one"}
	s.threadID.Store("parent")
	s.handleNotification("thread/tokenUsage/updated", json.RawMessage(`{"threadId":"parent","turnId":"one","tokenUsage":{"total":{"inputTokens":20000,"cachedInputTokens":12000,"outputTokens":100},"last":{"inputTokens":5000,"cachedInputTokens":3000,"outputTokens":20}}}`))
	s.completeTurn()
	event := <-s.events
	if event.InputTokens != 2000 || event.OutputTokens != 20 || event.CacheReadInputTokens != 3000 {
		t.Fatalf("history billed to resumed turn: %+v", event)
	}
}

func TestMeteredAppServerTransportLossReportsTurnUsage(t *testing.T) {
	s := newTransportTestSession(t)
	s.turnTokens.newThread()
	s.turnTokens.beginTurn()
	s.sidechain.begin(t.TempDir(), "thread-1", false)
	stream := `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"total":{"inputTokens":20000,"cachedInputTokens":12000,"outputTokens":100},"last":{"inputTokens":20000,"cachedInputTokens":12000,"outputTokens":100}}}}` + "\n"
	s.wg.Add(1)
	s.readLoop(strings.NewReader(stream))
	var event core.Event
	for found := false; !found; {
		select {
		case event = <-s.events:
			found = event.Type == core.EventError
		default:
			t.Fatal("transport loss did not finish the turn")
		}
	}
	if !errors.Is(event.Error, io.EOF) {
		t.Fatalf("transport loss error = %v", event.Error)
	}
	if event.InputTokens != 8000 || event.OutputTokens != 100 || event.CacheReadInputTokens != 12000 {
		t.Fatalf("turn usage lost with the transport: %+v", event)
	}
}

func TestExecResumeFallbackMetersFreshDescendants(t *testing.T) {
	if root := os.Getenv("CC_CODEX_RESUME_METER_FIXTURE"); root != "" {
		isResume := false
		for _, arg := range os.Args {
			if arg == "resume" {
				isResume = true
				break
			}
		}
		if isResume {
			_, _ = os.Stderr.WriteString("Error: thread/resume: thread/resume failed: unknown thread\n")
			os.Exit(1)
		}
		writeChildRollout(t, root, "new-child", "new-id", 1500, 1000, 40)
		_, _ = os.Stdout.WriteString(`{"type":"thread.started","thread_id":"new-id"}` + "\n")
		_, _ = os.Stdout.WriteString(`{"type":"turn.started"}` + "\n")
		_, _ = os.Stdout.WriteString(`{"type":"item.completed","item":{"type":"agent_message","text":"recovered"}}` + "\n")
		_, _ = os.Stdout.WriteString(`{"type":"turn.completed","usage":{"input_tokens":600,"cached_input_tokens":200,"output_tokens":30}}` + "\n")
		os.Exit(0)
	}

	root := t.TempDir()
	writeChildRollout(t, root, "old-child", "old-id", 9000, 4000, 500)
	cs, err := newCodexSession(context.Background(), os.Args[0], []string{"-test.run=^TestExecResumeFallbackMetersFreshDescendants$", "--"}, t.TempDir(), "gpt-test", "", "suggest", "old-id", "", []string{"CODEX_HOME=" + root, "CC_CODEX_RESUME_METER_FIXTURE=" + root}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	if err := cs.Send("hello", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	var errEvent core.Event
	for {
		select {
		case errEvent = <-cs.Events():
		case <-deadline:
			t.Fatal("timed out waiting for resume error")
		}
		if errEvent.Type == core.EventError {
			break
		}
	}
	if errEvent.ResumeFailure == nil {
		t.Fatalf("expected ResumeFailure on rejected resume, got %+v", errEvent)
	}
	if err := errEvent.ResumeFailure.RetryFresh(); err != nil {
		t.Fatalf("RetryFresh failed: %v", err)
	}

	var result core.Event
	for {
		var ev core.Event
		select {
		case ev = <-cs.Events():
		case <-deadline:
			t.Fatal("timed out waiting for retried result")
		}
		if ev.Type == core.EventError {
			t.Fatalf("unexpected error after retry: %v", ev.Error)
		}
		if ev.Type == core.EventResult && ev.Done {
			result = ev
			break
		}
	}
	if result.SessionID != "new-id" {
		t.Fatalf("session id = %q, want new-id", result.SessionID)
	}
	if result.InputTokens != 400 || result.CacheReadInputTokens != 200 || result.OutputTokens != 30 {
		t.Fatalf("parent usage = %+v", result)
	}
	if result.Sidechain == nil || result.Sidechain.InputTokens != 500 || result.Sidechain.CacheReadInputTokens != 1000 || result.Sidechain.OutputTokens != 40 {
		t.Fatalf("fresh descendant usage missing or leaked old thread: %+v", result.Sidechain)
	}
}
