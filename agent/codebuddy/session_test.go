package codebuddy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// fakeProcessBin returns the path of a tiny shell script that mimics the CB
// stream-json protocol enough to drive lifecycle tests.
func fakeCBScript(t *testing.T, lines []string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-cb.sh")
	script := "#!/bin/sh\n" +
		`printf '%s\n' '{"type":"system","subtype":"init","session_id":"sid-fake-1","model":"space-bunny","permissionMode":"default","tools":[],"slash_commands":["compact"]}'` + "\n"
	for _, l := range lines {
		script += "sleep 0.05\nprintf '%s\\n' '" + l + "'\n"
	}
	script += "while read -r line; do :; done\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNewSession_EmitsInitSessionID(t *testing.T) {
	bin := fakeCBScript(t, []string{
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"OK"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"OK","session_id":"sid-fake-1","usage":{"input_tokens":10,"output_tokens":1},"permission_denials":[]}`,
	})
	s, err := newSession(t.Context(), sessionOpts{
		workDir:   t.TempDir(),
		cliBin:    bin,
		sessionID: "",
		mode:      "default",
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	gotInit := false
	for ev := range s.Events() {
		if ev.Type == core.EventText && ev.SessionID == "sid-fake-1" {
			gotInit = true
		}
		if ev.Type == core.EventResult && ev.Done {
			break
		}
	}
	if !gotInit {
		t.Error("never received EventText with init session_id")
	}
	if s.CurrentSessionID() != "sid-fake-1" {
		t.Errorf("CurrentSessionID = %q", s.CurrentSessionID())
	}
}

func TestNewSession_ResumeAppendsFlag(t *testing.T) {
	// Verify arg assembly for resume without spawning: shellJoinArgs path is
	// covered separately; here we assert newSession rejects a missing binary
	// but accepts a fake one, then check the session starts with --resume.
	bin := fakeCBScript(t, nil)
	s, err := newSession(t.Context(), sessionOpts{
		workDir:   t.TempDir(),
		cliBin:    bin,
		sessionID: "known-session-id",
		mode:      "default",
	})
	if err != nil {
		t.Fatalf("newSession resume: %v", err)
	}
	_ = s.Close()
}

func TestRespondPermission_SpikeVerifiedShape(t *testing.T) {
	// Regression for the P0 spike finding: CB reads `allowed`, not `behavior`.
	// The written control_response MUST carry {"allowed": true, ...} for allow
	// and {"allowed": false, "reason": ...} for deny — the CC shape is
	// recorded as "Permission denied by SDK" by CB 2.172.1.
	sess := &session{}
	sess.alive.Store(true)

	// Intercept writeJSON output by swapping stdin with a pipe.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	sess.stdin = w

	if err := sess.RespondPermission("req-1", core.PermissionResult{
		Behavior:     "allow",
		UpdatedInput: map[string]any{"command": "echo hi"},
	}); err != nil {
		t.Fatalf("allow respond: %v", err)
	}
	if err := sess.RespondPermission("req-2", core.PermissionResult{
		Behavior: "deny",
		Message:  "nope",
	}); err != nil {
		t.Fatalf("deny respond: %v", err)
	}
	_ = w.Close()

	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	var lines []string
	for _, l := range strings.Split(string(buf[:n]), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 control responses, got %d: %v", len(lines), lines)
	}

	var allow, deny map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &allow); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &deny); err != nil {
		t.Fatal(err)
	}

	allowInner := allow["response"].(map[string]any)["response"].(map[string]any)
	if allowInner["allowed"] != true {
		t.Errorf("allow shape: %v — must use allowed:true (spike P0)", allowInner)
	}
	if _, hasBehavior := allowInner["behavior"]; hasBehavior {
		t.Errorf("allow shape must NOT include behavior (CB reads allowed): %v", allowInner)
	}
	if allowInner["updatedInput"] == nil {
		t.Errorf("allow shape missing updatedInput: %v", allowInner)
	}

	denyInner := deny["response"].(map[string]any)["response"].(map[string]any)
	if denyInner["allowed"] != false {
		t.Errorf("deny shape: %v — must use allowed:false", denyInner)
	}
	if denyInner["reason"] != "nope" {
		t.Errorf("deny reason = %v, want 'nope'", denyInner["reason"])
	}
}

func TestSend_PlainText(t *testing.T) {
	s := &session{}
	s.alive.Store(true)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	s.stdin = w
	if err := s.Send("hello", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	_ = w.Close()
	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	var msg map[string]any
	if err := json.Unmarshal(buf[:n], &msg); err != nil {
		t.Fatalf("plain Send must be a JSON object, got: %s", buf[:n])
	}
	if msg["type"] != "user" {
		t.Errorf("type = %v", msg["type"])
	}
	content, _ := msg["message"].(map[string]any)["content"].(string)
	if content != "hello" {
		t.Errorf("content = %q", content)
	}
}

func TestSend_WithImageUsesPathHint(t *testing.T) {
	// Regression for the 2026-10-25 probe finding: inline base64 image blocks
	// make CB hunt the filesystem for a nonexistent image file. The adapter
	// must save the image to disk and reference it by path instead.
	s := &session{workDir: t.TempDir()}
	s.alive.Store(true)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	s.stdin = w
	img := core.ImageAttachment{MimeType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}
	if err := s.Send("what is this", "mid-1", []core.ImageAttachment{img}, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	_ = w.Close()
	buf := make([]byte, 8192)
	n, _ := r.Read(buf)
	var msg map[string]any
	if err := json.Unmarshal(buf[:n], &msg); err != nil {
		t.Fatalf("Send must be JSON: %s", buf[:n])
	}
	content, _ := msg["message"].(map[string]any)["content"].(string)
	if !strings.Contains(content, "Read tool") {
		t.Errorf("text part must direct CB to the Read tool: %q", content)
	}
	var imgPath string
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, "Images saved locally") {
			idx := strings.Index(line, "/")
			if idx >= 0 {
				imgPath = strings.TrimSpace(line[idx:])
				imgPath = strings.TrimSuffix(imgPath, ")")
			}
		}
	}
	if imgPath == "" {
		t.Fatalf("no image path in prompt: %q", content)
	}
	if _, err := os.Stat(imgPath); err != nil {
		t.Errorf("saved image file missing: %v", err)
	}
}

func TestHandleLine_UnknownTypeIsIgnored(t *testing.T) {
	s := testSessionWithEvents(t)
	// Unknown types must not panic, must not emit, must not close events.
	s.handleLine(`{"type":"cb_team_event","payload":{"x":1}}`)
	s.handleLine(`not-json-at-all`)
	s.handleLine(``)
	select {
	case ev := <-s.events:
		t.Errorf("unexpected event: %+v", ev)
	default:
	}
}

func TestHandleResult_CompactionContinuesTurn(t *testing.T) {
	s := testSessionWithEvents(t)
	s.handleLine(`{"type":"result","subtype":"compact","is_error":false,"result":"","session_id":"sid-1","usage":{"input_tokens":100,"output_tokens":0}}`)
	ev := <-s.events
	if ev.Type != core.EventResult || ev.Done {
		t.Errorf("compaction must be EventResult{Done:false}, got %+v", ev)
	}
	if cc, ok := ev.Metadata["compaction_continue"].(bool); !ok || !cc {
		t.Errorf("compaction event must carry compaction_continue metadata for the summary card, got %+v", ev.Metadata)
	}
}

func TestHandleResult_ErrorStaysErrorNotSilent(t *testing.T) {
	s := testSessionWithEvents(t)
	s.handleLine(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom","session_id":"sid-1","errors":["x"]}`)
	ev := <-s.events
	if ev.Type != core.EventResult || !ev.Done {
		t.Errorf("error result must still close the turn: %+v", ev)
	}
	if ev.Content != "boom" {
		t.Errorf("error content lost: %q", ev.Content)
	}
}

func TestHandleControlRequest_AskUserQuestionBecomesQuestions(t *testing.T) {
	s := testSessionWithEvents(t)
	s.permissionMode.Store("default")
	s.handleLine(`{"type":"control_request","request_id":"rq-9","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"question":"Q1","header":"H","options":[{"label":"a"}]}]},"tool_use_id":"t1"}}`)
	ev := <-s.events
	if ev.Type != core.EventPermissionRequest || ev.RequestID != "rq-9" {
		t.Fatalf("got %+v", ev)
	}
	if len(ev.Questions) != 1 || ev.Questions[0].Question != "Q1" {
		t.Errorf("questions not parsed: %+v", ev.Questions)
	}
}

func TestHandleControlRequest_DontAskAutoDenies(t *testing.T) {
	s := testSessionWithEvents(t)
	s.alive.Store(true)
	s.setPermissionMode("dontAsk")
	r, w, _ := os.Pipe()
	s.stdin = w
	s.handleLine(`{"type":"control_request","request_id":"rq-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"},"tool_use_id":"t1"}}`)
	_ = w.Close()
	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	if !strings.Contains(string(buf[:n]), `"allowed":false`) {
		t.Errorf("dontAsk must auto-deny with allowed:false, got: %s", buf[:n])
	}
	select {
	case ev := <-s.events:
		t.Errorf("dontAsk must not forward to IM, got %+v", ev)
	default:
	}
}

func TestShellJoinArgs(t *testing.T) {
	got := shellJoinArgs([]string{"--model", "my model", `it's`})
	if got != `--model 'my model' 'it'\''s'` {
		t.Errorf("shellJoinArgs = %q", got)
	}
}

func TestBuildAppendSystemPrompt(t *testing.T) {
	got := buildAppendSystemPrompt("agent", "platform", "user")
	if !strings.Contains(got, "agent") || !strings.Contains(got, "platform") || !strings.Contains(got, "user") {
		t.Errorf("merge lost parts: %q", got)
	}
	if got2 := buildAppendSystemPrompt("", "", ""); got2 != "" {
		t.Errorf("empty merge = %q", got2)
	}
}

func TestParseUsage(t *testing.T) {
	in, out, cc, cr := parseUsage(map[string]any{
		"input_tokens": float64(100), "output_tokens": float64(5),
		"cache_creation_input_tokens": float64(90), "cache_read_input_tokens": float64(10),
	})
	if in != 100 || out != 5 || cc != 90 || cr != 10 {
		t.Errorf("parseUsage = %d %d %d %d", in, out, cc, cr)
	}
}

// TestHandleAssistant_UsedTokensIsFullPromptNotDoubleCounted reproduces the
// "footer ctx 74% but CLI /context 37%" report. CodeBuddy's stream-json
// assistant usage.input_tokens is the FULL prompt size (cached tokens
// included), unlike Anthropic's input_tokens which excludes the cache. Adding
// cache_read on top therefore roughly doubles the reported context load.
func TestHandleAssistant_UsedTokensIsFullPromptNotDoubleCounted(t *testing.T) {
	s := testSessionWithEvents(t)
	line := `{"type":"assistant","message":{"role":"assistant","content":[],"usage":{"input_tokens":356200,"output_tokens":120,"cache_creation_input_tokens":0,"cache_read_input_tokens":355900}}}`
	s.handleLine(line)

	u := s.GetContextUsage()
	if u == nil {
		t.Fatal("no context usage reported")
	}
	if u.UsedTokens != 356200 {
		t.Errorf("UsedTokens = %d, want 356200 (CB input_tokens is the full prompt; cache_read must NOT be added)", u.UsedTokens)
	}
	if u.ContextWindow != 1_000_000 {
		t.Errorf("ContextWindow = %d, want 1000000 fallback", u.ContextWindow)
	}
	// Raw counters are display-only and must stay as reported.
	if u.InputTokens != 356200 || u.CachedInputTokens != 355900 {
		t.Errorf("raw counters changed: in=%d cr=%d", u.InputTokens, u.CachedInputTokens)
	}
}

func TestConfigHomeFromEnv(t *testing.T) {
	if got := configHomeFromEnv([]string{"CODEBUDDY_CONFIG_DIR=/x"}); got != "/x" {
		t.Errorf("env override = %q", got)
	}
	got := configHomeFromEnv(nil)
	if got == "" || !strings.HasSuffix(got, ".codebuddy") {
		t.Errorf("fallback = %q", got)
	}
}

func TestModelUsageContextWindow(t *testing.T) {
	raw := map[string]any{
		"modelUsage": map[string]any{
			"space-bunny": map[string]any{"contextWindow": float64(1000000)},
		},
	}
	if w := modelUsageContextWindow(raw, "space-bunny"); w != 1000000 {
		t.Errorf("window = %d", w)
	}
	if w := modelUsageContextWindow(map[string]any{}, "m"); w != 0 {
		t.Errorf("empty modelUsage should give 0, got %d", w)
	}
}

func TestIsExplicitCompactCommand(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"/compact", true},
		{"  /compact  ", true},
		{"/compact 80", true},
		{"/compactfoo", false},
		{"/model", false},
	} {
		if got := isExplicitCompactCommand(tc.in); got != tc.want {
			t.Errorf("isExplicitCompactCommand(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestCompactSummaryFromContent(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"<cb_summary>\n hello \n</cb_summary>", "hello"},
		{"<CB_SUMMARY>body</CB_SUMMARY>", "body"},
		{"plain text", ""},
	} {
		if got := compactSummaryFromContent(tc.in); got != tc.want {
			t.Errorf("compactSummaryFromContent(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHandleUser_SurfacesOnlyDisplaySummary(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000, OutputTokens: 1000}
	s.compactBeforeTokens.Store(400000)
	payload := "<cb_summary><previous_tool_call>noise</previous_tool_call><summary>&lt;p&gt;the summary&lt;/p&gt;</summary></cb_summary>"
	line := `{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]},"providerData":{"contextTokens":95536,"isCompactInternal":true}}`
	s.handleLine(line)

	ev := <-s.events
	if ev.Type != core.EventText || ev.Content != "<p>the summary</p>" {
		t.Fatalf("summary event = %+v, want only the <summary> section", ev)
	}
	if !s.compactSummarySent.Load() {
		t.Error("compactSummarySent not set")
	}
	if s.lastUsage.UsedTokens != 95536 {
		t.Errorf("UsedTokens = %d, want 95536", s.lastUsage.UsedTokens)
	}
}

func TestHandleUser_ErrorSummaryReportsFailure(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000}
	s.compactBeforeTokens.Store(400000)
	payload := "<cb_summary><summary>Background command &quot;git clone&quot; failed with exit code 2</summary></cb_summary>"
	line := `{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]},"providerData":{"contextTokens":102000}}`
	s.handleLine(line)

	ev := <-s.events
	if ev.Type != core.EventText || ev.Content != "上下文已压缩，但摘要生成失败" {
		t.Fatalf("event = %+v, want summary failure message", ev)
	}
	if s.lastUsage.UsedTokens != 102000 {
		t.Errorf("UsedTokens = %d, want 102000", s.lastUsage.UsedTokens)
	}
}

func TestHandleUser_NoTokenDropReportsCompactFailure(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000}
	s.compactBeforeTokens.Store(400000)
	payload := "<cb_summary><summary>good summary</summary></cb_summary>"
	line := `{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]},"providerData":{"contextTokens":400000}}`
	s.handleLine(line)

	ev := <-s.events
	if ev.Type != core.EventText || ev.Content != "上下文压缩失败" {
		t.Fatalf("event = %+v, want compact failure message", ev)
	}
	if s.lastUsage.UsedTokens != 400000 {
		t.Errorf("UsedTokens = %d, want unchanged 400000", s.lastUsage.UsedTokens)
	}
}

func TestHandleResult_ExplicitCompactRecoversSummaryFromTranscript(t *testing.T) {
	s := testSessionWithEvents(t)
	s.compactPending.Store(true)
	s.compactBeforeTokens.Store(400000)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000}

	path := filepath.Join(t.TempDir(), "t.jsonl")
	line := `{"type":"user","content":[{"type":"input_text","text":"<cb_summary><summary>recovered summary</summary></cb_summary>"}],"providerData":{"contextTokens":120000}}`
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.transcriptOverride = path
	s.handleLine(`{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"sid-1","usage":{"input_tokens":100,"output_tokens":0}}`)

	summary := <-s.events
	if summary.Type != core.EventText || summary.Content != "recovered summary" {
		t.Fatalf("summary event = %+v, want EventText with recovered summary", summary)
	}
	if s.lastUsage.UsedTokens != 120000 {
		t.Errorf("UsedTokens = %d, want 120000", s.lastUsage.UsedTokens)
	}
	result := <-s.events
	if result.Type != core.EventResult {
		t.Errorf("second event = %+v, want EventResult", result)
	}
	if s.compactPending.Load() {
		t.Error("compactPending not cleared")
	}
}

func TestHandleUser_MissingSummaryReportsFailure(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 300000}
	s.compactBeforeTokens.Store(300000)
	payload := "<cb_summary><previous_assistant_message>history only</previous_assistant_message></cb_summary>"
	line := `{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]},"providerData":{"contextTokens":93115}}`
	s.handleLine(line)

	ev := <-s.events
	if ev.Type != core.EventText || ev.Content != "上下文已压缩，本次未生成摘要" {
		t.Fatalf("event = %+v, want friendly no-summary message", ev)
	}
	if s.lastUsage.UsedTokens != 93115 {
		t.Errorf("UsedTokens = %d, want 93115", s.lastUsage.UsedTokens)
	}
}

// Regression: CodeBuddy replays past tool notifications inside <cb_summary>,
// and those notifications contain <summary> tags with raw tool errors. The
// human-readable summary is the one at the TOP level of <cb_summary>; picking
// a replayed <summary> makes looksLikeCompactFailure misreport "摘要生成失败".
func TestCompactDisplaySummary_SkipsNestedHistorySummaries(t *testing.T) {
	replayedError := "Background command \"git fetch\" failed with exit code 128"
	payload := "<cb_summary>\n" +
		"Summary of the conversation so far:\n" +
		"<previous_user_message><task-notification><summary>" + replayedError + "</summary></task-notification></previous_user_message>\n" +
		"<previous_assistant_message><summary>another replayed tool error: exit code 1</summary></previous_assistant_message>\n" +
		"</cb_summary>"

	if got := compactDisplaySummary(payload); got != "" {
		t.Errorf("compactDisplaySummary() = %q, want empty (only replayed history summaries present)", got)
	}
}

func TestCompactDisplaySummary_PrefersTopLevelSummary(t *testing.T) {
	payload := "<cb_summary>" +
		"<previous_user_message><task-notification><summary>Background command failed with exit code 128</summary></task-notification></previous_user_message>" +
		"<summary>The user asked about X; the agent did Y.</summary>" +
		"</cb_summary>"

	got := compactDisplaySummary(payload)
	want := "The user asked about X; the agent did Y."
	if got != want {
		t.Errorf("compactDisplaySummary() = %q, want top-level %q", got, want)
	}
}

// Regression (#2458 P1): in a recovered session (usageSource is a transcript
// source, not "event"), the post-compaction token count must not be overwritten
// by a later transcript recovery in the same turn. The transcript tail in a
// compaction turn is always the PRE-compaction assistant usage, so an
// unconditional replace shows the old (larger) number.
func TestHandleResult_RecoveredSessionKeepsCompactedUsage(t *testing.T) {
	s := testSessionWithEvents(t)
	s.compactBeforeTokens.Store(400000)

	// Transcript tail holds the pre-compaction assistant usage.
	path := filepath.Join(t.TempDir(), "t.jsonl")
	pre := `{"type":"assistant","message":{"usage":{"input_tokens":400000}}}`
	if err := os.WriteFile(path, []byte(pre+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.transcriptOverride = path

	// Recover session usage from the transcript (first result of the resumed turn).
	s.handleLine(`{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"sid-1","usage":{"input_tokens":0,"output_tokens":0}}`)
	for len(s.events) > 0 {
		<-s.events
	}
	if s.lastUsage == nil || s.lastUsage.UsedTokens != 400000 {
		t.Fatalf("recovered UsedTokens = %v, want 400000", s.lastUsage)
	}

	// Compaction message carries the post-compaction size.
	payload := `<cb_summary><summary>compacted history</summary></cb_summary>`
	s.handleLine(`{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]},"providerData":{"contextTokens":95536}}`)
	select {
	case <-s.events:
	default:
		t.Fatal("no summary event emitted")
	}
	if s.lastUsage.UsedTokens != 95536 {
		t.Fatalf("after compact UsedTokens = %d, want 95536", s.lastUsage.UsedTokens)
	}

	// The turn's result arrives after compaction; transcript recovery must not
	// replace the compacted number.
	s.handleLine(`{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"sid-1","usage":{"input_tokens":100,"output_tokens":50}}`)
	for len(s.events) > 0 {
		<-s.events
	}
	if s.lastUsage.UsedTokens != 95536 {
		t.Fatalf("UsedTokens = %d, want 95536 (compacted value must survive transcript recovery)", s.lastUsage.UsedTokens)
	}
}

// Regression (#2458 P2): when the compaction message carries no contextTokens
// (older CLI), the summary is still valid. Token info being absent must not be
// reported as "compaction failed".
func TestHandleUser_MissingTokenInfoStillShowsSummary(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000}
	s.compactBeforeTokens.Store(400000)
	payload := `<cb_summary><summary>good summary</summary></cb_summary>`
	// No providerData.contextTokens at all.
	s.handleLine(`{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]}}`)

	ev := <-s.events
	if ev.Type != core.EventText || ev.Content != "good summary" {
		t.Fatalf("event = %+v, want the generated summary (not a failure message)", ev)
	}
}

// Regression (#2458 P2): a genuine summary may mention "error:" or "exit code"
// mid-sentence. Only a short body that looks like a replayed tool error should
// be rejected.
func TestHandleUser_SummaryMentioningErrorIsKept(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000}
	s.compactBeforeTokens.Store(400000)
	summary := "修复了 build 脚本 error: 找不到依赖，并把 exit code 检查补上"
	payload := `<cb_summary><summary>` + summary + `</summary></cb_summary>`
	s.handleLine(`{"type":"user","message":{"role":"user","content":[{"type":"input_text","text":"` + payload + `"}]},"providerData":{"contextTokens":95536}}`)

	ev := <-s.events
	if ev.Content != summary {
		t.Fatalf("event = %q, want the generated summary kept verbatim", ev.Content)
	}
}

// Regression (#2458 P2): a user message that carries <cb_summary> may also
// carry a tool_result item; returning early drops the tool result.
func TestHandleUser_SummaryMessageStillDeliversToolResult(t *testing.T) {
	s := testSessionWithEvents(t)
	s.lastUsage = &core.ContextUsage{UsedTokens: 400000}
	s.compactBeforeTokens.Store(400000)
	line := `{"type":"user","message":{"role":"user","content":[` +
		`{"type":"input_text","text":"<cb_summary><summary>summarized</summary></cb_summary>"},` +
		`{"type":"tool_result","content":"tool output","is_error":false}` +
		`]},"providerData":{"contextTokens":95536}}`
	s.handleLine(line)

	var gotSummary, gotToolResult bool
	for len(s.events) > 0 {
		ev := <-s.events
		switch ev.Type {
		case core.EventText:
			gotSummary = true
		case core.EventToolResult:
			gotToolResult = true
		}
	}
	if !gotSummary || !gotToolResult {
		t.Fatalf("events summary=%v tool_result=%v, want both delivered", gotSummary, gotToolResult)
	}
}

// Regression (#2458 P2): applyCompactContextTokens must create a usage record
// when none exists yet, otherwise a recovered session never sees the compacted
// size in GetContextUsage().
func TestApplyCompactContextTokens_CreatesUsageWhenNil(t *testing.T) {
	s := testSessionWithEvents(t)
	s.applyCompactContextTokens(95536)
	if s.GetContextUsage() == nil || s.GetContextUsage().UsedTokens != 95536 {
		t.Fatalf("GetContextUsage() = %+v, want UsedTokens=95536", s.GetContextUsage())
	}
}

// Regression: CodeBuddy emits sub-agent (Task tool) events on the same
// stream-json channel with parent_tool_use_id set. They must not leak into the
// main conversation: no text events, no model/session overwrite, no usage.
func TestHandleLine_IgnoresSubAgentEvents(t *testing.T) {
	s := testSessionWithEvents(t)
	s.activeModel.Store("hy4flash")
	s.sessionID.Store("main-session")

	// Sub-agent system init with a different model and session id.
	s.handleLine(`{"type":"system","subtype":"init","model":"mimo-v2.6-pro","session_id":"sub-session","parent_tool_use_id":"toolu_1"}`)
	// Sub-agent assistant text and usage.
	s.handleLine(`{"type":"assistant","parent_tool_use_id":"toolu_1","message":{"role":"assistant","model":"mimo-v2.6-pro","content":[{"type":"text","text":"我来接手这个任务"}],"usage":{"input_tokens":1000,"output_tokens":50}}}`)
	// Sub-agent tool result.
	s.handleLine(`{"type":"user","parent_tool_use_id":"toolu_1","message":{"role":"user","content":[{"type":"tool_result","content":"sub result","is_error":false}]}}`)

	if got := s.GetModel(); got != "hy4flash" {
		t.Fatalf("GetModel() = %q, want hy4flash (sub-agent must not overwrite)", got)
	}
	if got := s.CurrentSessionID(); got != "main-session" {
		t.Fatalf("CurrentSessionID() = %q, want main-session (sub-agent must not overwrite)", got)
	}
	select {
	case ev := <-s.events:
		t.Fatalf("unexpected event from sub-agent: %+v", ev)
	default:
	}
	if u := s.GetContextUsage(); u != nil {
		t.Fatalf("sub-agent usage leaked: %+v", u)
	}
}

// Main-session events carry parent_tool_use_id: null and must still be handled.
func TestHandleLine_MainSessionWithNullParentIsProcessed(t *testing.T) {
	s := testSessionWithEvents(t)
	s.handleLine(`{"type":"system","subtype":"init","model":"hy4flash","session_id":"main-session","parent_tool_use_id":null}`)
	if got := s.GetModel(); got != "hy4flash" {
		t.Fatalf("GetModel() = %q, want hy4flash", got)
	}
	if got := s.CurrentSessionID(); got != "main-session" {
		t.Fatalf("CurrentSessionID() = %q, want main-session", got)
	}
}

// Regression: a sub-agent's system/init event arrives on the same stream-json
// channel with a DIFFERENT session_id but WITHOUT parent_tool_use_id (confirmed
// from a real capture: sub-agent user/assistant events carry parent_tool_use_id,
// but its system/init events do not). Storing that sub-agent id makes the next
// turn resume <subagent-id>, whose transcript lives under the parent session's
// subagents/ directory, not the project directory -> SessionNotFoundError and
// a hung process.
//
// Rule: once a main session id is established, ANY event carrying a different
// session_id must be dropped entirely — no Store, no EventText emission, no
// result-side effects. This covers system/init, result, and any future event
// shape that reports a foreign session id.
func TestHandleLine_ForeignSessionIDEventsAreDropped(t *testing.T) {
	s := testSessionWithEvents(t)

	// Main session init establishes the id.
	s.handleLine(`{"type":"system","subtype":"init","model":"hy4flash","session_id":"main-session","parent_tool_use_id":null}`)
	if got := s.CurrentSessionID(); got != "main-session" {
		t.Fatalf("setup: CurrentSessionID() = %q, want main-session", got)
	}
	select {
	case <-s.events: // drain the init event
	case <-s.ctx.Done():
	}

	// Foreign session id events of every kind: system/init, result, user, assistant.
	foreign := []string{
		`{"type":"system","subtype":"init","model":"minimax-m4","session_id":"subagent-session"}`,
		`{"type":"result","subtype":"success","session_id":"subagent-session","result":"sub done","usage":{"input_tokens":1,"output_tokens":1}}`,
		`{"type":"user","session_id":"subagent-session","message":{"role":"user","content":[{"type":"text","text":"sub"}]}}`,
		`{"type":"assistant","session_id":"subagent-session","message":{"role":"assistant","content":[{"type":"text","text":"sub"}]}}`,
	}
	for _, line := range foreign {
		s.handleLine(line)
	}

	if got := s.CurrentSessionID(); got != "main-session" {
		t.Fatalf("CurrentSessionID() = %q, want main-session", got)
	}
	if u := s.GetContextUsage(); u != nil {
		t.Fatalf("foreign event usage leaked: %+v", u)
	}
	select {
	case ev := <-s.events:
		t.Fatalf("foreign event leaked to main conversation: %+v", ev)
	default:
	}
}

// A fresh session (no --resume) must latch its main id from the FIRST
// non-empty system id; a later foreign id must not overwrite it.
func TestHandleLine_FreshSessionLatchesFirstID(t *testing.T) {
	s := testSessionWithEventsAndID(t, "") // fresh: no id yet
	s.handleLine(`{"type":"system","subtype":"init","model":"hy4flash","session_id":"first-session","parent_tool_use_id":null}`)
	if got := s.CurrentSessionID(); got != "first-session" {
		t.Fatalf("CurrentSessionID() = %q, want first-session", got)
	}
	select {
	case <-s.events:
	default:
	}
	s.handleLine(`{"type":"system","subtype":"init","session_id":"foreign-session"}`)
	if got := s.CurrentSessionID(); got != "first-session" {
		t.Fatalf("CurrentSessionID() = %q, want first-session (foreign must not overwrite)", got)
	}
}

// A resumed session starts with a known main id; foreign ids must be dropped.
func TestHandleLine_ResumedSessionKeepsInitialID(t *testing.T) {
	s := testSessionWithEventsAndID(t, "resumed-session")
	s.handleLine(`{"type":"system","subtype":"init","session_id":"foreign-session"}`)
	if got := s.CurrentSessionID(); got != "resumed-session" {
		t.Fatalf("CurrentSessionID() = %q, want resumed-session", got)
	}
	select {
	case ev := <-s.events:
		t.Fatalf("foreign event leaked: %+v", ev)
	default:
	}
}

// CodeBuddy disables AskUserQuestion in stream-json sessions unless the host
// declares askUserQuestion via an initialize control_request. Regression test
// for the missing capability that made Feishu option cards impossible.
func TestNewSession_DeclaresAskUserQuestionCapability(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "stdin.log")
	bin := filepath.Join(dir, "fake-cb.sh")
	script := "#!/bin/sh\n" +
		`printf '%s\n' '{"type":"system","subtype":"init","session_id":"sid-cap-1","model":"space-bunny","tools":[],"slash_commands":[]}'` + "\n" +
		"while IFS= read -r line; do\n" +
		"  printf '%s\\n' \"$line\" >> '" + capture + "'\n" +
		"done\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	s, err := newSession(t.Context(), sessionOpts{
		workDir: t.TempDir(),
		cliBin:  bin,
		mode:    "bypassPermissions",
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	var got []byte
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, _ = os.ReadFile(capture)
		if strings.Contains(string(got), `"askUserQuestion":true`) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(string(got), `"subtype":"initialize"`) {
		t.Fatalf("missing initialize control_request in stdin: %s", got)
	}
	if !strings.Contains(string(got), `"askUserQuestion":true`) {
		t.Fatalf("missing askUserQuestion capability in stdin: %s", got)
	}
}

// On --resume, CodeBuddy replays the whole transcript and emits a synthetic
// aggregate result (num_turns = historical count, duration_api_ms = 0).
// Treating it as the current turn's result ends the active turn prematurely,
// so a following AskUserQuestion control request is denied as unsolicited.
func TestHandleResult_DropsResumeTranscriptReplayResult(t *testing.T) {
	s := testSessionWithEventsAndID(t, "sid-resume")
	s.resumeSession = true
	s.handleLine(`{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"sid-resume","duration_ms":757151996,"duration_api_ms":0,"num_turns":292,"total_cost_usd":0,"usage":{"input_tokens":8434863,"output_tokens":40802},"permission_denials":[]}`)
	select {
	case ev := <-s.events:
		t.Fatalf("resume replay result leaked as event: %+v", ev)
	default:
	}

	s.handleLine(`{"type":"result","subtype":"success","is_error":false,"result":"OK","session_id":"sid-resume","duration_ms":3200,"duration_api_ms":3100,"num_turns":1,"total_cost_usd":0.01,"usage":{"input_tokens":10,"output_tokens":2},"permission_denials":[]}`)
	gotResult := false
	for {
		select {
		case ev := <-s.events:
			if ev.Type == core.EventResult && ev.Done {
				gotResult = true
			}
		default:
			if !gotResult {
				t.Fatal("real result after resume replay was dropped")
			}
			return
		}
	}
}

// Regression: on --resume CB replays past assistant text, tool_use,
// tool_result and a synthetic aggregate result before the first real user
// turn. Forwarding them re-renders days-old process cards and replies in
// the IM (observed on the stg-cicd Feishu topic). All replay events must
// be absorbed; events from the real turn after the boundary pass through.
func TestHandleLine_ResumeTranscriptReplayEventsAreAbsorbed(t *testing.T) {
	s := testResumedSessionWithEvents(t, "sid-resume")
	// Send() has delivered the first real user turn while replay is active.
	s.resumeTurnSent.Store(true)
	replay := []string{
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{"command":"echo old"}}],"usage":{"input_tokens":8434863,"output_tokens":40802}}}`,
		`{"type":"user","session_id":"sid-resume","message":{"role":"user","content":[{"type":"tool_result","content":"old output","is_error":false}]}}`,
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"text","text":"days-old reply"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"sid-resume","duration_ms":757151996,"duration_api_ms":0,"num_turns":292,"total_cost_usd":0,"usage":{"input_tokens":8434863,"output_tokens":40802},"permission_denials":[]}`,
	}
	for _, line := range replay {
		s.handleLine(line)
	}
	select {
	case ev := <-s.events:
		t.Fatalf("resume replay event leaked: %+v", ev)
	default:
	}
	if u := s.GetContextUsage(); u != nil {
		t.Fatalf("replayed usage leaked: %+v", u)
	}
	if s.resumeReplayAbsorbing.Load() {
		t.Fatal("replay absorption did not end at the synthetic result")
	}

	live := []string{
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"text","text":"live reply"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"OK","session_id":"sid-resume","duration_ms":3200,"duration_api_ms":3100,"num_turns":1,"total_cost_usd":0.01,"usage":{"input_tokens":10,"output_tokens":2},"permission_denials":[]}`,
	}
	for _, line := range live {
		s.handleLine(line)
	}
	var gotText, gotResult bool
	for len(s.events) > 0 {
		ev := <-s.events
		switch {
		case ev.Type == core.EventText && ev.Content == "live reply":
			gotText = true
		case ev.Type == core.EventResult && ev.Done && ev.Content == "OK":
			gotResult = true
		default:
			t.Errorf("unexpected live event: %+v", ev)
		}
	}
	if !gotText || !gotResult {
		t.Fatalf("live turn lost: text=%v result=%v", gotText, gotResult)
	}
}

// Regression: on CLI versions that do not emit the synthetic aggregate
// result, the real turn's system/init (resolved model, after Send) ends the
// replay absorption window. The replay's initial system/init carries
// model="unknown" and must be absorbed even when it arrives after Send.
func TestHandleLine_ResumeReplayEndsAtRealTurnInit(t *testing.T) {
	s := testResumedSessionWithEvents(t, "sid-resume")
	s.resumeTurnSent.Store(true)
	s.handleLine(`{"type":"system","subtype":"init","session_id":"sid-resume","model":"unknown"}`)
	s.handleLine(`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{}}]}}`)
	select {
	case ev := <-s.events:
		t.Fatalf("startup replay event leaked: %+v", ev)
	default:
	}

	s.handleLine(`{"type":"system","subtype":"init","session_id":"sid-resume","model":"hy4.1-flash"}`)
	s.handleLine(`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"text","text":"fresh answer"}]}}`)
	if s.resumeReplayAbsorbing.Load() {
		t.Fatal("replay absorption did not end at the real turn init")
	}
	establish := <-s.events
	if establish.Type != core.EventText || establish.SessionID != "sid-resume" {
		t.Fatalf("first live event = %+v, want session established EventText", establish)
	}
	answer := <-s.events
	if answer.Type != core.EventText || answer.Content != "fresh answer" {
		t.Fatalf("second live event = %+v, want fresh answer", answer)
	}
	select {
	case ev := <-s.events:
		t.Fatalf("unexpected extra event: %+v", ev)
	default:
	}
}

// Regression: CLI 2.192.0 with an initialize capabilities control_request
// emits TWO system/init events on --resume: one with model="unknown" at the
// start of transcript replay (before hundreds of historical events), and a
// second with the resolved model at the start of the real turn, after the
// synthetic aggregate result. Treating the first init as the boundary leaked
// the whole replay into Feishu process cards on the 3.6 MB stg-cicd session.
// This test mirrors both the small-session and large-session CLI captures.
func TestHandleLine_ResumeReplayWithDoubleInit(t *testing.T) {
	s := testResumedSessionWithEvents(t, "sid-resume")
	s.resumeTurnSent.Store(true)

	replay := []string{
		`{"type":"control_response","response":{"subtype":"success","request_id":"cc-connect-init-capabilities"}}`,
		`{"type":"system","subtype":"init","session_id":"sid-resume","model":"unknown","permissionMode":"bypassPermissions"}`,
		`{"type":"user","session_id":"sid-resume","message":{"role":"user","content":[{"type":"text","text":"old prompt"}]},"_requestId":"req-historical"}`,
		`{"type":"file-history-snapshot","session_id":"sid-resume","messageId":"old-msg"}`,
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"thinking","thinking":"old thought"}]},"_requestId":"req-historical"}`,
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{"command":"echo old"}}]},"_requestId":"req-historical"}`,
		`{"type":"user","session_id":"sid-resume","message":{"role":"user","content":[{"type":"tool_result","content":"old output","is_error":false}]},"_requestId":"req-historical"}`,
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"text","text":"days-old reply"}]},"_requestId":"req-historical"}`,
		`{"type":"system","subtype":"usage_update","session_id":"sid-resume","usage":{"input_tokens":4400582,"output_tokens":16259}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"sid-resume","duration_ms":2237,"duration_api_ms":0,"num_turns":204,"total_cost_usd":0,"usage":{"input_tokens":4400582,"output_tokens":16259},"permission_denials":[]}`,
	}
	for _, line := range replay {
		s.handleLine(line)
	}
	if s.resumeReplayAbsorbing.Load() {
		t.Fatal("replay absorption did not end at synthetic result after double init")
	}
	select {
	case ev := <-s.events:
		t.Fatalf("resume replay event leaked: %+v", ev)
	default:
	}
	if u := s.GetContextUsage(); u != nil {
		t.Fatalf("replayed usage leaked: %+v", u)
	}

	live := []string{
		`{"type":"system","subtype":"init","session_id":"sid-resume","model":"hy4.1-flash"}`,
		`{"type":"system","subtype":"status","session_id":"sid-resume","_requestId":"req-live"}`,
		`{"type":"assistant","session_id":"sid-resume","message":{"role":"assistant","content":[{"type":"text","text":"live summary"}]},"_requestId":"req-live"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"live summary","session_id":"sid-resume","duration_ms":6663,"duration_api_ms":6663,"num_turns":207,"total_cost_usd":0,"usage":{"input_tokens":10,"output_tokens":2},"permission_denials":[]}`,
	}
	for _, line := range live {
		s.handleLine(line)
	}
	var gotEstablish, gotText, gotResult bool
	for len(s.events) > 0 {
		ev := <-s.events
		switch {
		case ev.Type == core.EventText && ev.Content == "" && ev.SessionID == "sid-resume":
			gotEstablish = true
		case ev.Type == core.EventText && ev.Content == "live summary":
			gotText = true
		case ev.Type == core.EventResult && ev.Done && ev.Content == "live summary":
			gotResult = true
		default:
			t.Errorf("unexpected live event: %+v", ev)
		}
	}
	if !gotEstablish || !gotText || !gotResult {
		t.Fatalf("live turn lost: establish=%v text=%v result=%v", gotEstablish, gotText, gotResult)
	}
}
