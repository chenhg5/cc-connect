package codebuddy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTranscript writes a synthetic ~/.codebuddy/projects/<key>/<id>.jsonl.
func writeTranscript(t *testing.T, configHome, key, sessionID string, lines []string) string {
	t.Helper()
	dir := filepath.Join(configHome, "projects", key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestListSessions(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	key := encodeProjectKey(workDir)
	writeTranscript(t, home, key, "sess-1", []string{
		`{"type":"user","timestamp":"2026-10-24T10:00:00Z","message":{"role":"user","content":"first user hello"}}`,
		`{"type":"assistant","timestamp":"2026-10-24T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}`,
	})
	writeTranscript(t, home, key, "sess-2", []string{
		`{"type":"custom-title","customTitle":"my custom title"}`,
		`{"type":"user","timestamp":"2026-10-24T11:00:00Z","message":{"role":"user","content":"ignored"}}`,
		`{"type":"user","timestamp":"2026-10-24T11:00:01Z","message":{"role":"user","content":"ignored2"}}`,
	})

	sessions, err := listSessions(home, workDir)
	if err != nil {
		t.Fatalf("listSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions: %+v", len(sessions), sessions)
	}
	// sess-2 modified later → first.
	if sessions[0].ID != "sess-2" || sessions[1].ID != "sess-1" {
		t.Errorf("order wrong: %+v", sessions)
	}
	if sessions[0].Summary != "my custom title" {
		t.Errorf("custom title lost: %q", sessions[0].Summary)
	}
	if sessions[0].MessageCount != 2 {
		t.Errorf("msg count = %d, want 2", sessions[0].MessageCount)
	}
	if !strings.HasPrefix(sessions[1].Summary, "first user hello") {
		t.Errorf("first-user summary = %q", sessions[1].Summary)
	}
}

func TestListSessions_EmptyProjectReturnsNil(t *testing.T) {
	sessions, err := listSessions(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if sessions != nil {
		t.Errorf("want nil, got %+v", sessions)
	}
}

func TestGetSessionHistory(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	key := encodeProjectKey(workDir)
	writeTranscript(t, home, key, "h-1", []string{
		`{"type":"user","timestamp":"2026-10-24T10:00:00Z","message":{"role":"user","content":"question one"}}`,
		`{"type":"assistant","timestamp":"2026-10-24T10:00:05Z","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{}}]}}`,
		`{"type":"user","timestamp":"2026-10-24T10:00:06Z","message":{"role":"user","content":[{"type":"tool_result","content":"out"}]}}`,
		`{"type":"assistant","timestamp":"2026-10-24T10:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"answer one"}]}}`,
		`{"type":"system","subtype":"keepalive"}`,
		`{"type":"summary","summary":"skip me"}`,
	})

	entries, err := getSessionHistory(home, workDir, "h-1", 10)
	if err != nil {
		t.Fatalf("getSessionHistory: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries: %+v", len(entries), entries)
	}
	if entries[0].Role != "user" || entries[0].Content != "question one" {
		t.Errorf("entry0 = %+v", entries[0])
	}
	if entries[1].Role != "assistant" || entries[1].Content != "answer one" {
		t.Errorf("entry1 = %+v", entries[1])
	}

	// limit trims from the tail.
	entries, err = getSessionHistory(home, workDir, "h-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Content != "answer one" {
		t.Errorf("limit=1 got %+v", entries)
	}
}

func TestGetSessionHistory_RejectsTraversal(t *testing.T) {
	home := t.TempDir()
	if _, err := getSessionHistory(home, t.TempDir(), "../../etc/passwd", 10); err == nil {
		t.Error("traversal session id must be rejected")
	}
}

func TestDeleteSession(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	key := encodeProjectKey(workDir)
	path := writeTranscript(t, home, key, "d-1", []string{
		`{"type":"user","message":{"role":"user","content":"x"}}`,
	})
	if err := deleteSession(home, workDir, "d-1"); err != nil {
		t.Fatalf("deleteSession: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("transcript not deleted")
	}

	if err := deleteSession(home, workDir, "d-1"); err == nil {
		t.Error("second delete should fail (not found)")
	}
	for _, bad := range []string{"../evil", "a/b", ".."} {
		if err := deleteSession(home, workDir, bad); err == nil {
			t.Errorf("delete %q must fail", bad)
		}
	}
}

func TestTailUsageFromTranscript(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	key := encodeProjectKey(workDir)
	writeTranscript(t, home, key, "u-1", []string{
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		`{"type":"assistant","message":{"role":"assistant","usage":{"input_tokens":100,"output_tokens":2,"cache_creation_input_tokens":90,"cache_read_input_tokens":10}}}`,
		`{"type":"assistant","message":{"role":"assistant","usage":{"input_tokens":300,"output_tokens":2,"cache_creation_input_tokens":250,"cache_read_input_tokens":40}}}`,
		`{"type":"result","is_error":false,"usage":{"input_tokens":9999}}`,
	})
	u := tailUsageFromTranscript(filepath.Join(home, "projects", key, "u-1.jsonl"), 256*1024, 0)
	if u == nil {
		t.Fatal("no usage recovered")
	}
	// The LAST assistant per-call figure wins; the result aggregate must not.
	// CB input_tokens is the full prompt (cache inclusive); adding cc/cr would
	// double-count, so UsedTokens must equal input_tokens alone.
	if u.UsedTokens != 300 {
		t.Errorf("UsedTokens = %d, want 300 (CB input_tokens is full prompt, no cache double-count)", u.UsedTokens)
	}
}

func TestFindProjectDir_FallbackScan(t *testing.T) {
	home := t.TempDir()
	workDir := "/some/other/workdir"
	// Write a transcript whose first line carries the cwd, but name the
	// directory differently from the encoded key to exercise the scan.
	dir := filepath.Join(home, "projects", "weird-name")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(map[string]any{"type": "system", "subtype": "init", "cwd": workDir})
	if err := os.WriteFile(filepath.Join(dir, "abc.jsonl"), []byte(string(line)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := findProjectDir(home, workDir)
	if got != dir {
		t.Errorf("findProjectDir = %q, want %q", got, dir)
	}
}

// Regression for /list showing "0 msgs" for every session: the CodeBuddy CLI
// writes messages as {"type":"message","role":"user","content":[...]} with
// role/content at the top level, not {"type":"user","message":{...}}.
func TestListSessions_CodeBuddyMessageFormat(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	key := encodeProjectKey(workDir)
	writeTranscript(t, home, key, "sess-cb", []string{
		`{"type":"session-meta","sessionId":"sess-cb","cwd":"x"}`,
		`{"type":"message","role":"user","timestamp":"2026-10-26T15:00:00.000Z","content":[{"type":"text","text":"first cb user msg"}]}`,
		`{"type":"reasoning","content":[{"type":"reasoning_text","text":"thinking"}]}`,
		`{"type":"message","role":"assistant","timestamp":"2026-10-26T15:00:05.000Z","content":[{"type":"text","text":"cb reply"}]}`,
	})

	sessions, err := listSessions(home, workDir)
	if err != nil {
		t.Fatalf("listSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions: %+v", len(sessions), sessions)
	}
	if sessions[0].MessageCount != 2 {
		t.Errorf("msg count = %d, want 2 (user+assistant top-level message entries)", sessions[0].MessageCount)
	}
	if sessions[0].Summary != "first cb user msg" {
		t.Errorf("first-user summary = %q, want first cb user msg", sessions[0].Summary)
	}
}

func TestGetSessionHistory_CodeBuddyMessageFormat(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	key := encodeProjectKey(workDir)
	writeTranscript(t, home, key, "sess-cb", []string{
		`{"type":"message","role":"user","timestamp":"2026-10-26T15:00:00.000Z","content":[{"type":"text","text":"hi there"}]}`,
		`{"type":"function_call","content":[{"type":"function_call","name":"Bash","arguments":"x"}]}`,
		`{"type":"message","role":"assistant","timestamp":"2026-10-26T15:00:05.000Z","content":[{"type":"text","text":"hello back"}]}`,
	})

	hist, err := getSessionHistory(home, workDir, "sess-cb", 10)
	if err != nil {
		t.Fatalf("getSessionHistory: %v", err)
	}
	if len(hist) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(hist), hist)
	}
	if hist[0].Role != "user" || hist[0].Content != "hi there" {
		t.Errorf("entry 0 = %+v", hist[0])
	}
	if hist[1].Role != "assistant" || hist[1].Content != "hello back" {
		t.Errorf("entry 1 = %+v", hist[1])
	}
}
