package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestGetSessionHistory_GeminiSavedConversation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workDir := t.TempDir()
	chats := filepath.Join(home, ".gemini", "tmp", geminiProjectSlug(workDir), "chats")
	if err := os.MkdirAll(chats, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"01-subagent.json":     `{"sessionId":"target","kind":"subagent","messages":[{"type":"user","content":"internal"}]}`,
		"02-conversation.json": `{"sessionId":"target","messages":[{"type":"user","content":"first"},{"type":"gemini","content":[{"text":"answer one"},{"text":"answer two"}]},{"type":"user","content":"  latest question  "},{"type":"gemini","content":" latest answer "}]}`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(chats, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &Agent{workDir: workDir}
	history, err := a.GetSessionHistory(context.Background(), "target", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Role != "user" || history[0].Content != "latest question" || history[1].Role != "assistant" || history[1].Content != "latest answer" {
		t.Fatalf("recent Gemini history = %#v", history)
	}
}

// sanitizeFileName mirrors the logic in geminiSession.Send for file name sanitization.
func sanitizeFileName(fileName string, index int) string {
	fname := filepath.Base(fileName)
	if fname == "" || fname == "." || fname == ".." {
		fname = fmt.Sprintf("cc-connect-file-%d", index)
	}
	return fname
}

func TestSanitizeFileName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		index    int
		wantSafe bool
		want     string
	}{
		{"normal file", "report.pdf", 0, true, "report.pdf"},
		{"path traversal", "../../etc/passwd", 0, true, "passwd"},
		{"deep traversal", "../../../tmp/evil.sh", 1, true, "evil.sh"},
		{"absolute path", "/etc/shadow", 0, true, "shadow"},
		{"empty name", "", 2, true, "cc-connect-file-2"},
		{"dot only", ".", 3, true, "cc-connect-file-3"},
		{"double dot", "..", 4, true, "cc-connect-file-4"},
		{"subdir file", "subdir/file.txt", 0, true, "file.txt"},
		{"slash path", "dir/subdir/evil.dll", 0, true, "evil.dll"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeFileName(tt.input, tt.index)
			if tt.want != "" && got != tt.want {
				t.Errorf("sanitizeFileName(%q, %d) = %q, want %q", tt.input, tt.index, got, tt.want)
			}
			if strings.Contains(got, "..") || strings.Contains(got, "/") {
				t.Errorf("sanitizeFileName(%q, %d) = %q — still contains path traversal chars", tt.input, tt.index, got)
			}
		})
	}
}

// drainEvents reads all events from the channel until it blocks for the given timeout.
func drainEvents(ch <-chan core.Event, timeout time.Duration) []core.Event {
	var events []core.Event
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, evt)
		case <-time.After(timeout):
			return events
		}
	}
}

func TestHandleMessage_DeltaEmitsEventTextImmediately(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	// Delta message should emit EventText immediately
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "Hello ",
		"delta":   true,
	})
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "world!",
		"delta":   true,
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0].Type != core.EventText || events[0].Content != "Hello " {
		t.Errorf("event 0: expected EventText 'Hello ', got %v %q", events[0].Type, events[0].Content)
	}
	if events[1].Type != core.EventText || events[1].Content != "world!" {
		t.Errorf("event 1: expected EventText 'world!', got %v %q", events[1].Type, events[1].Content)
	}

	// No pending messages should be buffered
	if len(gs.pendingMsgs) != 0 {
		t.Errorf("expected 0 pending messages, got %d", len(gs.pendingMsgs))
	}
}

func TestHandleMessage_NonDeltaBuffered(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	// Non-delta message should be buffered (no immediate event)
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "Thinking about this...",
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 0 {
		t.Fatalf("expected 0 immediate events for non-delta message, got %d", len(events))
	}
	if len(gs.pendingMsgs) != 1 || gs.pendingMsgs[0] != "Thinking about this..." {
		t.Errorf("expected 1 pending message, got %v", gs.pendingMsgs)
	}
}

func TestHandleMessage_NonDeltaFlushedAsThinkingOnToolUse(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	// Buffer a non-delta message
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "Let me check...",
	})

	// tool_use should flush it as thinking
	gs.handleEvent(map[string]any{
		"type":      "tool_use",
		"tool_name": "shell",
		"tool_id":   "t1",
		"parameters": map[string]any{
			"command": "ls",
		},
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0].Type != core.EventThinking || events[0].Content != "Let me check..." {
		t.Errorf("event 0: expected EventThinking, got %v %q", events[0].Type, events[0].Content)
	}
	if events[1].Type != core.EventToolUse {
		t.Errorf("event 1: expected EventToolUse, got %v", events[1].Type)
	}
}

func TestHandleMessage_NonDeltaFlushedAsTextOnResult(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	// Buffer a non-delta message
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "Here is the result.",
	})

	// result should flush it as text
	gs.handleEvent(map[string]any{
		"type":   "result",
		"status": "success",
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0].Type != core.EventText || events[0].Content != "Here is the result." {
		t.Errorf("event 0: expected EventText, got %v %q", events[0].Type, events[0].Content)
	}
	if events[1].Type != core.EventResult {
		t.Errorf("event 1: expected EventResult, got %v", events[1].Type)
	}
}

func TestHandleMessage_UserMessagesIgnored(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "user",
		"content": "Hello agent",
		"delta":   true,
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 0 {
		t.Fatalf("expected 0 events for user message, got %d", len(events))
	}
}

func TestHandleMessage_EmptyContentIgnored(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "",
		"delta":   true,
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 0 {
		t.Fatalf("expected 0 events for empty content, got %d", len(events))
	}
}

func TestHandleMessage_MixedDeltaAndNonDelta(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	// Simulate a realistic Gemini CLI output sequence:
	// 1. non-delta thinking message
	// 2. tool_use flushes thinking
	// 3. tool_result
	// 4. delta streaming responses
	// 5. result

	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "Let me look at the files.",
	})
	gs.handleEvent(map[string]any{
		"type":       "tool_use",
		"tool_name":  "shell",
		"tool_id":    "t1",
		"parameters": map[string]any{"command": "ls"},
	})
	gs.handleEvent(map[string]any{
		"type":    "tool_result",
		"tool_id": "t1",
		"status":  "success",
		"output":  "file1.txt\nfile2.txt",
	})
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "Here are ",
		"delta":   true,
	})
	gs.handleEvent(map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": "the files.",
		"delta":   true,
	})
	gs.handleEvent(map[string]any{
		"type":   "result",
		"status": "success",
	})

	events := drainEvents(gs.events, 50*time.Millisecond)

	// Expected sequence: EventThinking, EventToolUse, EventToolResult, EventText, EventText, EventResult
	if len(events) != 6 {
		var types []string
		for _, e := range events {
			types = append(types, string(e.Type))
		}
		t.Fatalf("expected 6 events, got %d: %v", len(events), types)
	}

	expects := []struct {
		typ     core.EventType
		content string
	}{
		{core.EventThinking, "Let me look at the files."},
		{core.EventToolUse, ""},
		{core.EventToolResult, ""},
		{core.EventText, "Here are "},
		{core.EventText, "the files."},
		{core.EventResult, ""},
	}

	for i, exp := range expects {
		if events[i].Type != exp.typ {
			t.Errorf("event %d: expected type %v, got %v", i, exp.typ, events[i].Type)
		}
		if exp.content != "" && events[i].Content != exp.content {
			t.Errorf("event %d: expected content %q, got %q", i, exp.content, events[i].Content)
		}
	}
}

func TestHandleInit_StoresSessionID(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	gs.handleEvent(map[string]any{
		"type":       "init",
		"session_id": "abc123",
		"model":      "gemini-2.0-flash",
	})

	if sid := gs.CurrentSessionID(); sid != "abc123" {
		t.Errorf("expected session_id abc123, got %q", sid)
	}

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 1 || events[0].Type != core.EventText {
		t.Errorf("expected 1 EventText from init, got %v", events)
	}
}

func TestHandleError_EmitsEventError(t *testing.T) {
	gs := &geminiSession{
		events: make(chan core.Event, 64),
		ctx:    context.Background(),
	}

	gs.handleEvent(map[string]any{
		"type":     "error",
		"severity": "error",
		"message":  "something broke",
	})

	events := drainEvents(gs.events, 50*time.Millisecond)
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Type != core.EventError {
		t.Errorf("expected EventError, got %v", events[0].Type)
	}
	if !strings.Contains(events[0].Error.Error(), "something broke") {
		t.Errorf("error should contain message, got %v", events[0].Error)
	}
}

func TestFormatToolParams(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
		params   map[string]any
		want     string
	}{
		{"shell command", "shell", map[string]any{"command": "ls -la"}, "ls -la"},
		{"Bash command", "Bash", map[string]any{"command": "echo hello"}, "echo hello"},
		{"write file path only", "write_file", map[string]any{"file_path": "/tmp/test.txt"}, "/tmp/test.txt"},
		{"write file with content", "write_file", map[string]any{"file_path": "/tmp/test.txt", "content": "hello world"}, "`/tmp/test.txt`\n```\nhello world\n```"},
		{"write file full content", "write_file", map[string]any{"file_path": "/tmp/test.txt", "content": strings.Repeat("x", 200)}, "`/tmp/test.txt`\n```\n" + strings.Repeat("x", 200) + "\n```"},
		{"read file path", "read_file", map[string]any{"path": "/tmp/test.txt"}, "/tmp/test.txt"},
		{"replace single line", "replace", map[string]any{"file_path": "/tmp/test.go", "old_string": "foo", "new_string": "bar"}, "`/tmp/test.go`\n```diff\n- foo\n+ bar\n```"},
		{"replace with context", "replace", map[string]any{"file_path": "/tmp/test.go", "old_string": "func foo() {\n    return 1\n}", "new_string": "func foo() {\n    return 2\n}"}, "`/tmp/test.go`\n```diff\n  func foo() {\n-     return 1\n+     return 2\n  }\n```"},
		{"list directory path", "list_directory", map[string]any{"path": "/home/user"}, "/home/user"},
		{"list directory dir_path", "list_directory", map[string]any{"dir_path": "/home/user"}, "/home/user"},
		{"web fetch prompt", "web_fetch", map[string]any{"prompt": "https://example.com fetch this page"}, "https://example.com fetch this page"},
		{"web fetch url fallback", "web_fetch", map[string]any{"url": "https://example.com"}, "https://example.com"},
		{"search query", "google_web_search", map[string]any{"query": "golang testing"}, "golang testing"},
		{"activate skill", "activate_skill", map[string]any{"name": "obsidian-markdown"}, "obsidian-markdown"},
		{"search code", "search_code", map[string]any{"query": "func main"}, "func main"},
		{"Grep pattern", "Grep", map[string]any{"pattern": "TODO"}, "TODO"},
		{"grep_search pattern", "grep_search", map[string]any{"pattern": "TODO"}, "TODO"},
		{"glob lowercase", "glob", map[string]any{"pattern": "*.go"}, "*.go"},
		{"save memory", "save_memory", map[string]any{"fact": "user prefers dark mode"}, "user prefers dark mode"},
		{"ask user", "ask_user", map[string]any{"questions": []any{map[string]any{"question": "Which DB?", "header": "DB", "type": "choice"}}}, "Which DB?"},
		{"enter plan mode", "enter_plan_mode", map[string]any{"reason": "complex task"}, "complex task"},
		{"exit plan mode", "exit_plan_mode", map[string]any{"plan_path": "/tmp/plan.md"}, "/tmp/plan.md"},
		{"nil params", "shell", nil, ""},
		{"unknown single key", "custom_tool", map[string]any{"key": "value"}, "key: value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatToolParams(tt.toolName, tt.params)
			if got != tt.want {
				t.Errorf("formatToolParams(%q, %v) = %q, want %q", tt.toolName, tt.params, got, tt.want)
			}
		})
	}
}

func TestSlugify(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"cc-connect", "cc-connect"},
		{"Daily", "daily"},
		{"My Project", "my-project"},
		{"hello_world", "hello-world"},
		{"Test.123", "test-123"},
		{"---weird---", "weird"},
		{"", "project"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := slugify(tt.input)
			if got != tt.want {
				t.Errorf("slugify(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSessionMessage_TextContent(t *testing.T) {
	// Test plain string content
	m1 := sessionMessage{Type: "user", RawContent: json.RawMessage(`"hello world"`)}
	if got := m1.textContent(); got != "hello world" {
		t.Errorf("string content: got %q, want %q", got, "hello world")
	}

	// Test array of parts content
	m2 := sessionMessage{Type: "user", RawContent: json.RawMessage(`[{"text":"line 1"},{"text":"line 2"}]`)}
	if got := m2.textContent(); got != "line 1\nline 2" {
		t.Errorf("array content: got %q, want %q", got, "line 1\nline 2")
	}

	// Test empty content
	m3 := sessionMessage{Type: "user", RawContent: nil}
	if got := m3.textContent(); got != "" {
		t.Errorf("nil content: got %q, want empty", got)
	}
}

func TestParseGeminiJSONLSession(t *testing.T) {
	data := []byte(strings.Join([]string{
		`{"sessionId":"66c97d5d-48a6-4386-937d-29dfbe5caaa8","projectHash":"abc","startTime":"2026-05-10T18:32:15.435Z","lastUpdated":"2026-05-10T18:32:15.435Z","kind":"main"}`,
		`{"id":"u1","timestamp":"2026-05-10T18:32:16.508Z","type":"user","content":[{"text":"hello from jsonl"}]}`,
		`{"$set":{"lastUpdated":"2026-05-10T18:32:23.150Z"}}`,
		`{"id":"g1","timestamp":"2026-05-10T18:32:23.150Z","type":"gemini","content":"hi"}`,
	}, "\n"))

	sf, err := parseGeminiJSONLSession(data)
	if err != nil {
		t.Fatalf("parseGeminiJSONLSession() error = %v", err)
	}
	if sf.SessionID != "66c97d5d-48a6-4386-937d-29dfbe5caaa8" {
		t.Fatalf("SessionID = %q", sf.SessionID)
	}
	if sf.Kind != "main" {
		t.Fatalf("Kind = %q", sf.Kind)
	}
	if got := len(sf.Messages); got != 2 {
		t.Fatalf("len(Messages) = %d", got)
	}
	if got := extractSessionSummary(sf); got != "hello from jsonl" {
		t.Fatalf("summary = %q", got)
	}
	if sf.LastUpdated.Format(time.RFC3339) != "2026-05-10T18:32:23Z" {
		t.Fatalf("LastUpdated = %s", sf.LastUpdated.Format(time.RFC3339))
	}
}

func TestParseGeminiJSONLSessionSkipsBrokenLines(t *testing.T) {
	data := []byte(strings.Join([]string{
		`{"sessionId":"s-1","kind":"main"}`,
		`{"id":"u1","type":"user","content":"still here"}`,
		`{"id":"g1","type":"gemini","content":"half writ`,
	}, "\n"))
	sf, err := parseGeminiJSONLSession(data)
	if err != nil {
		t.Fatalf("parseGeminiJSONLSession() error = %v", err)
	}
	if sf.SessionID != "s-1" || len(sf.Messages) != 1 {
		t.Fatalf("got id=%q messages=%d, want s-1 and 1", sf.SessionID, len(sf.Messages))
	}
}

func writeGeminiChat(t *testing.T, workDir, name, content string) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".gemini", "tmp", geminiProjectSlug(workDir), "chats")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestListGeminiSessionsIncludesJSONL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()
	writeGeminiChat(t, workDir, "session-2026-05-10T18-32-aaaa.json",
		`{"sessionId":"old-json","lastUpdated":"2026-05-09T10:00:00Z","messages":[{"type":"user","content":"from json"}]}`)
	writeGeminiChat(t, workDir, "session-2026-05-10T18-33-bbbb.jsonl", strings.Join([]string{
		`{"sessionId":"new-jsonl","startTime":"2026-05-10T18:32:15Z","kind":"main"}`,
		`{"id":"u1","timestamp":"2026-05-10T18:32:16Z","type":"user","content":[{"text":"from jsonl"}]}`,
	}, "\n"))

	sessions, err := listGeminiSessions(workDir)
	if err != nil {
		t.Fatalf("listGeminiSessions() error = %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(sessions), sessions)
	}
	if sessions[0].ID != "new-jsonl" || sessions[0].Summary != "from jsonl" {
		t.Fatalf("first session = %+v, want new-jsonl / from jsonl", sessions[0])
	}
	if sessions[1].ID != "old-json" {
		t.Fatalf("second session = %+v, want old-json", sessions[1])
	}
}

func TestDeleteSessionRemovesJSONLFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()
	path := writeGeminiChat(t, workDir, "session-2026-05-10T18-33-cccc.jsonl",
		`{"sessionId":"to-delete","kind":"main"}`+"\n"+`{"type":"user","content":"bye"}`)

	a := &Agent{workDir: workDir}
	if err := a.DeleteSession(context.Background(), "to-delete"); err != nil {
		t.Fatalf("DeleteSession() error = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("session file still exists: %v", err)
	}
}

func TestGetSessionHistory_JSONLSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()
	writeGeminiChat(t, workDir, "session-2026-05-10T18-34-dddd.jsonl", strings.Join([]string{
		`{"sessionId":"hist-jsonl","kind":"main"}`,
		`{"id":"u1","type":"user","content":"question"}`,
		`{"id":"g1","type":"gemini","content":"answer"}`,
	}, "\n"))

	a := &Agent{workDir: workDir}
	history, err := a.GetSessionHistory(context.Background(), "hist-jsonl", 0)
	if err != nil {
		t.Fatalf("GetSessionHistory() error = %v", err)
	}
	if len(history) != 2 || history[0].Role != "user" || history[0].Content != "question" ||
		history[1].Role != "assistant" || history[1].Content != "answer" {
		t.Fatalf("history = %+v, want question/answer", history)
	}
}

func TestReadGeminiSessionFile_JSONEmptyTimestampStillParses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()
	path := writeGeminiChat(t, workDir, "session-old.json",
		`{"sessionId":"old","messages":[{"type":"user","content":"kept","timestamp":""}]}`)

	sf, err := readGeminiSessionFile(path)
	if err != nil {
		t.Fatalf("readGeminiSessionFile() error = %v", err)
	}
	if sf.SessionID != "old" || len(sf.Messages) != 1 {
		t.Fatalf("got id=%q messages=%d, want old and 1", sf.SessionID, len(sf.Messages))
	}
}

func TestParseGeminiJSONLSession_RewrittenMessageReplacesEarlier(t *testing.T) {
	data := []byte(strings.Join([]string{
		`{"sessionId":"s-2","kind":"main"}`,
		`{"id":"u1","type":"user","content":"hi"}`,
		`{"id":"g1","type":"gemini","content":"partial"}`,
		`{"id":"g1","type":"gemini","content":"partial and done","timestamp":""}`,
	}, "\n"))
	sf, err := parseGeminiJSONLSession(data)
	if err != nil {
		t.Fatalf("parseGeminiJSONLSession() error = %v", err)
	}
	if len(sf.Messages) != 2 || sf.Messages[1].textContent() != "partial and done" {
		t.Fatalf("messages = %d, last = %q; want 2 with the rewritten reply", len(sf.Messages), sf.Messages[len(sf.Messages)-1].textContent())
	}
}

func TestComputeLineDiff(t *testing.T) {
	tests := []struct {
		name string
		old  string
		new_ string
		want string
	}{
		{
			"single line fully different",
			"foo", "bar",
			"- foo\n+ bar",
		},
		{
			"common prefix and suffix",
			"func foo() {\n    return 1\n}",
			"func foo() {\n    return 2\n}",
			"  func foo() {\n-     return 1\n+     return 2\n  }",
		},
		{
			"large context ellipsis",
			"a\nb\nc\nd\nold\ne\nf\ng\nh",
			"a\nb\nc\nd\nnew\ne\nf\ng\nh",
			"  ...\n  d\n- old\n+ new\n  e\n  ...",
		},
		{
			"common prefix only",
			"header\nold1\nold2",
			"header\nnew1",
			"  header\n- old1\n- old2\n+ new1",
		},
		{
			"common suffix only",
			"old1\nfooter",
			"new1\nnew2\nfooter",
			"- old1\n+ new1\n+ new2\n  footer",
		},
		{
			"identical",
			"same\nlines",
			"same\nlines",
			"", // prefixLen covers all lines, no diff
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := computeLineDiff(tt.old, tt.new_)
			if got != tt.want {
				t.Errorf("computeLineDiff:\n  old=%q\n  new=%q\n  got=%q\n  want=%q", tt.old, tt.new_, got, tt.want)
			}
		})
	}
}

func TestGeminiSession_ContinueSessionTreatedAsFresh(t *testing.T) {
	s, err := newGeminiSession(context.Background(), "echo", nil, "/tmp", "", "default", core.ContinueSession, nil, 0)
	if err != nil {
		t.Fatalf("newGeminiSession: %v", err)
	}
	defer s.Close()

	if got := s.CurrentSessionID(); got != "" {
		t.Errorf("ContinueSession should be treated as fresh: chatID = %q, want empty", got)
	}
}

// geminiJSONLHistory writes a .jsonl session in the Gemini CLI record format
// and returns its history through GetSessionHistory.
func geminiJSONLHistory(t *testing.T, lines ...string) []core.HistoryEntry {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()
	header := `{"sessionId":"sess-1","projectHash":"ph","startTime":"2026-06-01T10:00:00.000Z","lastUpdated":"2026-06-01T10:00:00.000Z","kind":"main"}`
	writeGeminiChat(t, workDir, "session-2026-06-01T10-00-sess1.jsonl", strings.Join(append([]string{header}, lines...), "\n")+"\n")
	history, err := (&Agent{workDir: workDir}).GetSessionHistory(context.Background(), "sess-1", 0)
	if err != nil {
		t.Fatalf("GetSessionHistory: %v", err)
	}
	return history
}

func historyContents(history []core.HistoryEntry) []string {
	out := make([]string, 0, len(history))
	for _, h := range history {
		out = append(out, h.Role+":"+h.Content)
	}
	return out
}

func assertHistory(t *testing.T, history []core.HistoryEntry, want ...string) {
	t.Helper()
	got := historyContents(history)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("history = %q, want %q", got, want)
	}
}

const (
	geminiU1 = `{"id":"u1","timestamp":"2026-06-01T10:00:01.000Z","type":"user","content":[{"text":"first question"}]}`
	geminiG1 = `{"id":"g1","timestamp":"2026-06-01T10:00:02.000Z","type":"gemini","content":"first answer","thoughts":[],"tokens":{"input":10,"output":3,"total":13},"model":"gemini-2.5-pro"}`
	geminiU2 = `{"id":"u2","timestamp":"2026-06-01T10:00:03.000Z","type":"user","content":[{"text":"second question"}]}`
	geminiG2 = `{"id":"g2","timestamp":"2026-06-01T10:00:04.000Z","type":"gemini","content":"second answer","toolCalls":[{"id":"tc1","name":"read_file","args":{},"status":"success","timestamp":"2026-06-01T10:00:04.000Z"}]}`
)

func TestGetSessionHistory_JSONLMessageRewrittenInPlace(t *testing.T) {
	history := geminiJSONLHistory(t, geminiU1,
		`{"id":"g1","timestamp":"2026-06-01T10:00:02.000Z","type":"gemini","content":""}`,
		geminiU2,
		geminiG1, // the streamed answer is re-recorded with the same id later
	)
	assertHistory(t, history, "user:first question", "assistant:first answer", "user:second question")
}

func TestGetSessionHistory_JSONLSetMessagesCheckpointReplacesEarlierMessages(t *testing.T) {
	history := geminiJSONLHistory(t, geminiU1, geminiG1,
		`{"$set":{"lastUpdated":"2026-06-01T10:00:05.000Z","messages":[`+geminiU2+`,`+geminiG2+`]}}`,
		`{"id":"u3","timestamp":"2026-06-01T10:00:06.000Z","type":"user","content":[{"text":"after checkpoint"}]}`,
	)
	assertHistory(t, history, "user:second question", "assistant:second answer", "user:after checkpoint")
}

func TestGetSessionHistory_JSONLPatchUpdatesRemovesAndReorders(t *testing.T) {
	history := geminiJSONLHistory(t, geminiU1, geminiG1, geminiU2, geminiG2,
		`{"$patch":{"updates":[{"id":"g1","content":[{"text":"edited answer"}]}]}}`,
		`{"$patch":{"id":"u1","content":[{"text":"edited question"}]}}`,
		`{"$patch":{"removeIds":["u2"]}}`,
		`{"$patch":{"orderIds":["g2","u1","g1"]}}`,
	)
	assertHistory(t, history, "assistant:second answer", "user:edited question", "assistant:edited answer")
}

func TestGetSessionHistory_JSONLRewindDropsTail(t *testing.T) {
	history := geminiJSONLHistory(t, geminiU1, geminiG1, geminiU2, geminiG2,
		`{"$rewindTo":"u2"}`,
		`{"id":"u2b","timestamp":"2026-06-01T10:00:07.000Z","type":"user","content":[{"text":"retried question"}]}`,
	)
	assertHistory(t, history, "user:first question", "assistant:first answer", "user:retried question")
}

func TestGetSessionHistory_JSONLRewindToUnknownIDClearsHistory(t *testing.T) {
	history := geminiJSONLHistory(t, geminiU1, geminiG1, `{"$rewindTo":"missing"}`)
	assertHistory(t, history)
}

func TestGetSessionHistory_JSONLPatchWithIDIsNotAMessage(t *testing.T) {
	// A $patch record is never read as a message, even next to an "id".
	history := geminiJSONLHistory(t, geminiU1,
		`{"id":"x","type":"user","content":"not a message","$patch":{"id":"u1","content":"patched"}}`,
	)
	assertHistory(t, history, "user:patched")
}
