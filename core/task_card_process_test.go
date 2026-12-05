package core

import (
	"fmt"
	"strings"
	"testing"
)

func newProcessTestCard(t *testing.T) (*turnCard, *taskCardStubPlatform) {
	t.Helper()
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	e.display.ThinkingMaxLen = 80
	e.display.ToolResultMaxLen = 160
	e.display.ToolResultMessages = true
	e.display.CardMaxRows = 40
	e.display.CardMaxBytes = 20000
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	return tc, p
}

func TestTurnCardAppendThinkingAndToolResult(t *testing.T) {
	tc, _ := newProcessTestCard(t)

	tc.AppendThinking(strings.Repeat("思", 100))
	tc.AppendToolStep("Bash", "node scripts/check.js", "toolu_1")
	tc.CompleteToolStep("toolu_1", "Bash", "hello\nworld", true, true)

	tc.mu.Lock()
	rows := append([]CardCollapsibleRow(nil), tc.process...)
	tc.mu.Unlock()
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want thinking + tool", len(rows))
	}
	if rows[0].Name != "✦" || rows[0].Status != "" {
		t.Fatalf("thinking row = %+v", rows[0])
	}
	if got := len([]rune(rows[0].Text)); got > 83 { // 80 + "..."
		t.Fatalf("thinking row len = %d, want concise", got)
	}
	if rows[1].Name != "Bash" || rows[1].Status != "done" {
		t.Fatalf("tool row = %+v", rows[1])
	}
	if !strings.Contains(rows[1].Text, "↳ hello") {
		t.Fatalf("tool row = %q, want the result digest", rows[1].Text)
	}
}

func TestTurnCardParallelToolResultsMatchByID(t *testing.T) {
	tc, _ := newProcessTestCard(t)

	// Identical commands, different tool_use ids: both calls must keep a row.
	tc.AppendToolStep("Bash", "same command", "toolu_a")
	tc.AppendToolStep("Bash", "same command", "toolu_b")
	tc.CompleteToolStep("toolu_b", "Bash", "B result", true, true)
	tc.CompleteToolStep("toolu_a", "Bash", "A result", true, true)

	tc.mu.Lock()
	rows := append([]CardCollapsibleRow(nil), tc.process...)
	tc.mu.Unlock()
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	if !strings.Contains(rows[0].Text, "A result") || strings.Contains(rows[0].Text, "B result") {
		t.Fatalf("row A = %q, result attached to the wrong parallel call", rows[0].Text)
	}
	if !strings.Contains(rows[1].Text, "B result") || strings.Contains(rows[1].Text, "A result") {
		t.Fatalf("row B = %q, result attached to the wrong parallel call", rows[1].Text)
	}
}

func TestTurnCardProcessBudgetTrimsOldest(t *testing.T) {
	tc, _ := newProcessTestCard(t)
	tc.e.display.CardMaxRows = 10
	tc.e.display.CardMaxBytes = 8000

	for i := 0; i < 12; i++ {
		// Unique names: AppendToolStep dedupes consecutive identical rows, and
		// this test needs twelve real rows to exercise the caps.
		tc.AppendToolStep(fmt.Sprintf("Bash-%02d", i), strings.Repeat("命", 60), "")
	}
	tc.mu.Lock()
	if tc.droppedProcess != 2 {
		t.Fatalf("dropped = %d, want 2 from the row cap", tc.droppedProcess)
	}
	// Force the byte budget far below the remaining rows: the body alone is
	// larger than the whole soft budget.
	tc.body = strings.Repeat("答", 4000) // ~12KB of CJK
	card := tc.buildCardLocked()
	rows := len(tc.process)
	dropped := tc.droppedProcess
	tc.mu.Unlock()

	if rows < 1 {
		t.Fatal("want at least one row so the overflow counter has a panel")
	}
	if dropped <= 2 {
		t.Fatalf("dropped = %d, want byte-budget trimming beyond the row cap", dropped)
	}
	panel := cardPanelFromCard(card)
	if panel == nil {
		t.Fatal("want a process panel")
	}
	if len(panel.Rows) == 0 || !strings.Contains(panel.Rows[0].Text, "前面还有") {
		t.Fatalf("panel rows = %+v, want the overflow row first", panel.Rows)
	}
}

func TestSummarizeProcessSnippetShortensPaths(t *testing.T) {
	longPath := "/Users/qitmac001665/Repository/PersonalWork/cc-connect/core/task_card.go:730"
	got := summarizeProcessSnippet(longPath+" 命中 3 条", 160)
	if strings.Contains(got, "/Users/qitmac001665/Repository") {
		t.Fatalf("snippet kept the full path: %q", got)
	}
	if !strings.Contains(got, "…/core/task_card.go") {
		t.Fatalf("snippet = %q, want the shortened tail", got)
	}

	// Short/relative paths and ordinary text stay untouched.
	if got := summarizeProcessSnippet("core/task_card.go:730 命中 3 条", 160); !strings.Contains(got, "core/task_card.go:730") {
		t.Fatalf("short path was mangled: %q", got)
	}
}

func TestTurnCardAttachmentNote(t *testing.T) {
	tc, _ := newProcessTestCard(t)
	tc.AppendToolStep("Bash", "cmd", "toolu_1")
	tc.SetAttachmentNote("cc-connect-process-20261205_100000.md")
	tc.Finish(taskCardDone, "")

	tc.mu.Lock()
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	found := false
	for _, el := range card.Elements {
		if note, ok := el.(CardNote); ok && strings.Contains(note.Text, "cc-connect-process-20261205_100000.md") {
			found = true
		}
	}
	if !found {
		t.Fatal("finished card must point at the process attachment")
	}
}

func cardPanelFromCard(card *Card) *CardCollapsible {
	if card == nil {
		return nil
	}
	for _, el := range card.Elements {
		if panel, ok := el.(CardCollapsible); ok {
			return &panel
		}
	}
	return nil
}
