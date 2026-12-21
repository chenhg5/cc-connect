package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// TestOpencodeSessionEntry_Unmarshal verifies that OpenCode's
// `session list --format json` output can be correctly parsed.
//
// OpenCode returns `updated` and `created` as Unix timestamps in
// milliseconds (int64), not strings. This test prevents regression
// of the unmarshal error:
//
//	json: cannot unmarshal number into Go struct field opencodeSessionEntry.updated of type string
func TestOpencodeSessionEntry_Unmarshal(t *testing.T) {
	jsonData := `[
  {
    "id": "ses_2eb11bb11ffeYwQZOj25mlmGMc",
    "title": "Test Session",
    "updated": 1774174646445,
    "created": 1774172652782,
    "projectId": "b80385ead03e8b450bdb2016d434aad318f93c16",
    "directory": "/path/to/project"
  }
]`

	var entries []opencodeSessionEntry
	if err := json.Unmarshal([]byte(jsonData), &entries); err != nil {
		t.Fatalf("Failed to unmarshal OpenCode session list: %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("Expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	if e.ID != "ses_2eb11bb11ffeYwQZOj25mlmGMc" {
		t.Errorf("ID = %q, want %q", e.ID, "ses_2eb11bb11ffeYwQZOj25mlmGMc")
	}
	if e.Title != "Test Session" {
		t.Errorf("Title = %q, want %q", e.Title, "Test Session")
	}
	if e.Updated != 1774174646445 {
		t.Errorf("Updated = %d, want %d", e.Updated, 1774174646445)
	}
	if e.Created != 1774172652782 {
		t.Errorf("Created = %d, want %d", e.Created, 1774172652782)
	}
	if e.Directory != "/path/to/project" {
		t.Errorf("Directory = %q, want /path/to/project", e.Directory)
	}
}

func TestOpencodeSessionMatchesWorkDir(t *testing.T) {
	workDir := t.TempDir()
	otherDir := t.TempDir()

	if !opencodeSessionMatchesWorkDir(workDir, workDir) {
		t.Fatal("matching workdir should be included")
	}
	if opencodeSessionMatchesWorkDir(otherDir, workDir) {
		t.Fatal("different workdir should be excluded")
	}
	if !opencodeSessionMatchesWorkDir("", workDir) {
		t.Fatal("missing directory should preserve legacy inclusion")
	}
}

// TestNewOpencodeSession_ContinueSessionTreatedAsFresh verifies that
// the ContinueSession sentinel (__continue__) is not passed as a literal
// session ID to the CLI. This was fixed in PR #249.
func TestNewOpencodeSession_ContinueSessionTreatedAsFresh(t *testing.T) {
	s, err := newOpencodeSession(context.Background(), "echo", nil, "/tmp", "", "default", "", core.ContinueSession, nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer s.Close()

	if got := s.CurrentSessionID(); got != "" {
		t.Errorf("ContinueSession should be treated as fresh: chatID = %q, want empty", got)
	}
}

func TestOpencodeSessionStageImages(t *testing.T) {
	dir := t.TempDir()
	s := &opencodeSession{workDir: dir}

	prompt, imagePaths, err := s.stageImages("", []core.ImageAttachment{
		{MimeType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff}},
		{MimeType: "image/webp", Data: []byte("webp")},
	})
	if err != nil {
		t.Fatalf("stageImages: %v", err)
	}
	if prompt != "Please analyze the attached image(s)." {
		t.Fatalf("prompt = %q", prompt)
	}
	if len(imagePaths) != 2 {
		t.Fatalf("imagePaths len = %d, want 2", len(imagePaths))
	}
	if filepath.Ext(imagePaths[0]) != ".jpg" {
		t.Fatalf("first ext = %q, want .jpg", filepath.Ext(imagePaths[0]))
	}
	if filepath.Ext(imagePaths[1]) != ".webp" {
		t.Fatalf("second ext = %q, want .webp", filepath.Ext(imagePaths[1]))
	}
	for _, path := range imagePaths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected staged image %s: %v", path, err)
		}
	}
}

func TestOpencodeSessionBuildRunArgsIncludesImagesAsFiles(t *testing.T) {
	s := &opencodeSession{workDir: "/repo", model: "provider/model"}

	got := s.buildRunArgs("describe these images", []string{"/tmp/a.png", "/tmp/b.jpg"}, "ses_123")
	want := []string{
		"run", "--format", "json",
		"--session", "ses_123",
		"--model", "provider/model",
		"--thinking",
		"--file", "/tmp/a.png",
		"--file", "/tmp/b.jpg",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args = %#v, want %#v", got, want)
	}
}

func TestOpencodeSessionBuildRunArgsIncludesVariant(t *testing.T) {
	s := &opencodeSession{model: "openai/gpt-5", variant: "high"}

	got := s.buildRunArgs("hi", nil, "")
	want := []string{"run", "--format", "json", "--model", "openai/gpt-5", "--variant", "high", "--thinking"}
	if !reflect.DeepEqual(got[:len(want)], want) {
		t.Fatalf("args = %#v, want prefix %#v", got, want)
	}
}

// opencode v2's `run` rejects --dir, so the work dir must only reach opencode
// as the process cwd (#2076).
func TestOpencodeSessionBuildRunArgsOmitsDirFlag(t *testing.T) {
	s := &opencodeSession{workDir: "/repo"}

	for _, arg := range s.buildRunArgs("hi", nil, "") {
		if arg == "--dir" || strings.HasPrefix(arg, "--dir=") {
			t.Fatalf("buildRunArgs passed %q to opencode run", arg)
		}
	}
}

// TestOpencodeSessionSendRunsInWorkDir verifies that the opencode process is
// actually started in the configured work_dir now that `--dir` is no longer
// passed on the command line (#2076). Without this check, dropping the flag
// could silently drop the work dir as well. opencode resolves its project
// directory from $PWD, so the child's PWD must be the work dir too, even when
// cc-connect itself runs elsewhere.
//
// The test binary doubles as a fake opencode: when GO_WANT_OPENCODE_HELPER=1
// is set it records its working directory and $PWD, then exits.
func TestOpencodeSessionSendRunsInWorkDir(t *testing.T) {
	if os.Getenv("GO_WANT_OPENCODE_HELPER") == "1" {
		cwdFile := os.Getenv("CC_OPENCODE_CWD_FILE")
		if cwdFile == "" {
			os.Exit(2)
		}
		wd, err := os.Getwd()
		if err != nil {
			os.Exit(2)
		}
		record := wd + "\n" + os.Getenv("PWD")
		if err := os.WriteFile(cwdFile, []byte(record), 0o600); err != nil {
			os.Exit(2)
		}
		_, _ = os.Stdout.WriteString(`{"type":"text","part":{"text":"cwd recorded"}}` + "\n")
		_, _ = os.Stdout.WriteString(`{"type":"step_finish","part":{"reason":"stop"}}` + "\n")
		os.Exit(0)
	}

	cwdFile := filepath.Join(t.TempDir(), "cwd.txt")
	workDir := t.TempDir()
	// cc-connect's own $PWD points elsewhere, as when it serves several
	// work dirs; the child must not inherit it.
	t.Setenv("PWD", t.TempDir())

	s, err := newOpencodeSession(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=TestOpencodeSessionSendRunsInWorkDir", "--"},
		workDir,
		"",
		"default",
		"",
		"",
		[]string{
			"GO_WANT_OPENCODE_HELPER=1",
			"CC_OPENCODE_CWD_FILE=" + cwdFile,
		},
	)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Send("hello", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	timeout := time.After(30 * time.Second)
wait:
	for {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				break wait
			}
		case <-timeout:
			t.Fatal("timeout waiting for the fake opencode process to finish")
		}
	}

	raw, err := os.ReadFile(cwdFile)
	if err != nil {
		t.Fatalf("read recorded cwd: %v", err)
	}
	gotCwd, gotPWD, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	want, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatalf("resolve work dir: %v", err)
	}
	for name, recorded := range map[string]string{"cwd": gotCwd, "$PWD": gotPWD} {
		got, err := filepath.EvalSymlinks(recorded)
		if err != nil {
			t.Fatalf("resolve recorded %s %q: %v", name, recorded, err)
		}
		if got != want {
			t.Fatalf("opencode process %s = %q, want work_dir %q", name, got, want)
		}
	}
}

func TestOpencodeRunEnvSetsPWDToWorkDir(t *testing.T) {
	t.Setenv("PWD", "/cc-connect/cwd")

	env := opencodeRunEnv("/repo", []string{"FOO=bar", "PWD=/from/extra"})
	if got := envValues(env, "PWD"); !reflect.DeepEqual(got, []string{"/repo"}) {
		t.Fatalf("PWD = %q, want [\"/repo\"]", got)
	}
	if got := envValues(env, "FOO"); !reflect.DeepEqual(got, []string{"bar"}) {
		t.Fatalf("FOO = %q, want [\"bar\"]", got)
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	env = opencodeRunEnv("rel", nil)
	if got, want := envValues(env, "PWD"), []string{filepath.Join(wd, "rel")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("relative work dir: PWD = %q, want %q", got, want)
	}

	env = opencodeRunEnv("", nil)
	if got := envValues(env, "PWD"); !reflect.DeepEqual(got, []string{"/cc-connect/cwd"}) {
		t.Fatalf("empty work dir: PWD = %q, want inherited", got)
	}
}

func envValues(env []string, key string) []string {
	var values []string
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == key {
			values = append(values, v)
		}
	}
	return values
}

// TestHandleStepStart_SessionIDFromTopLevel verifies that handleStepStart
// prefers the sessionID from the top-level JSON field when both top-level
// and part-level sessionID are present. This matches OpenCode's stdout format.
func TestHandleStepStart_SessionIDFromTopLevel(t *testing.T) {
	jsonData := `{"type":"step_start","sessionID":"ses_top_level","part":{"sessionID":"ses_part_level"}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	s := &opencodeSession{}
	s.handleStepStart(raw)

	if got := s.CurrentSessionID(); got != "ses_top_level" {
		t.Errorf("sessionID = %q, want %q (should prefer top-level)", got, "ses_top_level")
	}
}

// TestHandleStepStart_SessionIDFromPart verifies that handleStepStart
// falls back to the sessionID inside part when top-level sessionID is absent.
func TestHandleStepStart_SessionIDFromPart(t *testing.T) {
	jsonData := `{"type":"step_start","part":{"sessionID":"ses_part_level"}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	s := &opencodeSession{}
	s.handleStepStart(raw)

	if got := s.CurrentSessionID(); got != "ses_part_level" {
		t.Errorf("sessionID = %q, want %q (should fallback to part)", got, "ses_part_level")
	}
}

// TestHandleStepToolCallsNoEventResult verifies that handleStepFinish does NOT
// send EventResult when reason="tool-calls", allowing the agent to continue
// with subsequent tool execution steps.
func TestHandleStepToolCallsNoEventResult(t *testing.T) {
	jsonData := `{"type":"step_finish","part":{"reason":"tool-calls"}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 1), ctx: ctx}
	s.handleStepFinish(raw)

	select {
	case evt := <-s.events:
		t.Errorf("unexpected event sent when reason=tool-calls: %v", evt)
	default:
	}
}

// TestHandleStepFinishLengthSendsError verifies that a truncated turn (finish
// reason "length") is reported as an error when the turn produced no answer.
func TestHandleStepFinishLengthSendsError(t *testing.T) {
	jsonData := `{"type":"step_finish","part":{"reason":"length"}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 1), ctx: ctx}
	s.handleStepFinish(raw)

	select {
	case evt := <-s.events:
		if evt.Type != core.EventError || evt.Error == nil {
			t.Fatalf("event = %+v, want EventError", evt)
		}
		if !strings.Contains(evt.Error.Error(), "finish reason: length") {
			t.Errorf("error = %q, want finish reason", evt.Error)
		}
	default:
		t.Error("expected EventError for a truncated turn")
	}
}

// TestHandleStepFinishLengthAfterTextNotReported verifies that a trailing step
// with an unusual reason does not turn an already delivered answer into a
// truncation error.
func TestHandleStepFinishLengthAfterTextNotReported(t *testing.T) {
	jsonData := `{"type":"step_finish","part":{"reason":"length"}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 4), ctx: ctx}
	s.textSent.Store(true)
	s.handleStepFinish(raw)

	for len(s.events) > 0 {
		if evt := <-s.events; evt.Type == core.EventError {
			t.Fatalf("unexpected truncation error after text was sent: %v", evt.Error)
		}
	}
}

// TestHandleToolUsePermissionDeniedEmitsEventText verifies that when opencode
// rejects a tool call (status="error"), the error message is emitted as an
// EventText so the engine has something meaningful to deliver instead of
// the generic "(空响应)" / "(empty response)" placeholder.
// Reproduces the scenario in issue #178 where running bash commands in
// default mode silently produced an empty response.
func TestHandleToolUsePermissionDeniedEmitsEventText(t *testing.T) {
	jsonData := `{"type":"tool_use","part":{"tool":"bash","state":{"status":"error","error":"The user rejected permission to use this specific tool call.","input":{"command":"ls","description":"List files in current directory"}}}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 4), ctx: ctx}
	s.handleToolUse(raw)

	var events []core.Event
	for len(s.events) > 0 {
		events = append(events, <-s.events)
	}

	if len(events) < 2 {
		t.Fatalf("expected at least 2 events (EventToolUse + EventText), got %d: %v", len(events), events)
	}
	if events[0].Type != core.EventToolUse {
		t.Errorf("events[0].Type = %v, want EventToolUse", events[0].Type)
	}
	if events[1].Type != core.EventText {
		t.Errorf("events[1].Type = %v, want EventText (error text so engine has content)", events[1].Type)
	}
	if !strings.Contains(events[1].Content, "rejected permission") {
		t.Errorf("EventText.Content = %q, want it to contain the rejection reason", events[1].Content)
	}
}

// TestHandleToolUsePermissionDeniedBoundsRuleset is a regression test for the
// chat flood: opencode embeds its entire permission ruleset (tens of KB) in a
// rejected tool's error message, and forwarding that verbatim produced a 94 KB
// reply split into a wall of messages and polluted the model's context. The
// surfaced text must keep the leading explanation but drop the ruleset.
func TestHandleToolUsePermissionDeniedBoundsRuleset(t *testing.T) {
	ruleset := strings.Repeat(`{"permission":"external_directory","pattern":"/Users/ids/.claude/skills/x/*","action":"allow"},`, 400)
	errMsg := "The user has specified a rule which prevents you from using this specific tool call. Here are some of the relevant rules [" + ruleset + "]"
	payload := map[string]any{
		"type": "tool_use",
		"part": map[string]any{
			"tool": "glob",
			"state": map[string]any{
				"status": "error",
				"error":  errMsg,
				"input":  map[string]any{"pattern": "**/*"},
			},
		},
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(rawJSON, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 4), ctx: ctx}
	s.handleToolUse(raw)

	var events []core.Event
	for len(s.events) > 0 {
		events = append(events, <-s.events)
	}
	if len(events) < 2 || events[1].Type != core.EventText {
		t.Fatalf("expected an EventText rejection notice, got %v", events)
	}
	content := events[1].Content
	if len(content) > 400 {
		t.Fatalf("surfaced rejection is %d bytes, want a bounded notice", len(content))
	}
	if strings.Contains(content, "external_directory") {
		t.Fatalf("surfaced rejection must not embed the permission ruleset: %q", content)
	}
	if !strings.Contains(content, "prevents you from using") {
		t.Fatalf("surfaced rejection lost the reason: %q", content)
	}
}

func TestExtractToolInput_PreservesStructuredParameters(t *testing.T) {
	input := extractToolInput(map[string]any{
		"title": "include",
		"input": map[string]any{
			"pattern": "foo",
			"include": "*.go",
			"path":    "platform/feishu",
		},
	})
	var got map[string]any
	if err := json.Unmarshal([]byte(input), &got); err != nil {
		t.Fatalf("extractToolInput returned invalid JSON: %q: %v", input, err)
	}
	for key, want := range map[string]string{
		"pattern": "foo",
		"include": "*.go",
		"path":    "platform/feishu",
	} {
		if got[key] != want {
			t.Errorf("parameter %s = %v, want %q", key, got[key], want)
		}
	}
}

func TestOpencodeSessionHandleTextPreservesPhaseAndDeduplicatesPart(t *testing.T) {
	s, err := newOpencodeSession(context.Background(), "echo", nil, "/tmp", "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	raw := map[string]any{
		"part": map[string]any{
			"id":   "prt_commentary",
			"text": "first bubble",
			"metadata": map[string]any{
				"openai": map[string]any{
					"itemId": "item_1",
					"phase":  "commentary",
				},
			},
		},
	}
	s.handleText(raw)
	s.handleText(raw)

	select {
	case event := <-s.events:
		if event.Type != core.EventText || event.Content != "first bubble" {
			t.Fatalf("event = %+v, want commentary text", event)
		}
		if event.PartID != "prt_commentary" || event.TextPhase != core.TextPhaseCommentary {
			t.Fatalf("part identity = (%q, %q), want commentary part", event.PartID, event.TextPhase)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for text event")
	}

	select {
	case event := <-s.events:
		t.Fatalf("duplicate part emitted event: %+v", event)
	default:
	}
}

func TestOpenCodeTextPhaseSupportsAzureAndUnknownMetadata(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{
			name: "azure final",
			metadata: map[string]any{
				"azure": map[string]any{"phase": "final_answer"},
			},
			want: core.TextPhaseFinalAnswer,
		},
		{
			name:     "unknown phase",
			metadata: map[string]any{"openai": map[string]any{"phase": "analysis"}},
		},
		{name: "missing metadata"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := opencodeTextPhase(tt.metadata); got != tt.want {
				t.Fatalf("opencodeTextPhase() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestHandleToolUseCompletedDoesNotEmitExtraText verifies that a successfully
// completed tool call does NOT emit an EventText (regression guard).
func TestHandleToolUseCompletedDoesNotEmitExtraText(t *testing.T) {
	jsonData := `{"type":"tool_use","part":{"tool":"bash","state":{"status":"completed","output":"file1.txt file2.txt","input":{"command":"ls"}}}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 4), ctx: ctx}
	s.handleToolUse(raw)

	var events []core.Event
	for len(s.events) > 0 {
		events = append(events, <-s.events)
	}

	for _, evt := range events {
		if evt.Type == core.EventText {
			t.Errorf("unexpected EventText for completed tool: %q", evt.Content)
		}
	}
	if len(events) < 2 {
		t.Errorf("expected EventToolUse + EventToolResult for completed tool, got %d events", len(events))
	}
}

// TestHandleToolUseErrorNoMessageNoText verifies that a tool error with empty
// error message does NOT emit a spurious empty EventText.
func TestHandleToolUseErrorNoMessageNoText(t *testing.T) {
	jsonData := `{"type":"tool_use","part":{"tool":"bash","state":{"status":"error"}}}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(jsonData), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &opencodeSession{events: make(chan core.Event, 4), ctx: ctx}
	s.handleToolUse(raw)

	for len(s.events) > 0 {
		evt := <-s.events
		if evt.Type == core.EventText {
			t.Errorf("unexpected EventText for error with no message: %q", evt.Content)
		}
	}
}

// verify Agent implements core.Agent
var _ core.Agent = (*Agent)(nil)

func decodeSessionPermissionEnv(t *testing.T, session core.AgentSession) map[string]any {
	t.Helper()
	oc, ok := session.(*opencodeSession)
	if !ok {
		t.Fatalf("session type = %T, want *opencodeSession", session)
	}
	var permissions map[string]any
	if err := json.Unmarshal([]byte(envValue(oc.extraEnv, "OPENCODE_PERMISSION")), &permissions); err != nil {
		t.Fatalf("OPENCODE_PERMISSION is invalid JSON: %v", err)
	}
	return permissions
}

func TestAgentStartSessionDeniesHeadlessQuestionTool(t *testing.T) {
	t.Setenv("OPENCODE_PERMISSION", `{"bash":"ask","question":"allow"}`)
	a := &Agent{
		workDir:   t.TempDir(),
		model:     "openai/test",
		mode:      "default",
		cmd:       "true",
		activeIdx: -1,
	}
	session, err := a.StartSession(context.Background(), "ses_test")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = session.Close() }()

	permissions := decodeSessionPermissionEnv(t, session)
	if got := permissions["question"]; got != "deny" {
		t.Fatalf("question permission = %#v, want deny", got)
	}
	if got := permissions["bash"]; got != "ask" {
		t.Fatalf("bash permission = %#v, want preserved ask", got)
	}
}

func TestAgentStartSessionMergesSessionPermissionOverride(t *testing.T) {
	t.Setenv("OPENCODE_PERMISSION", `{"bash":"allow"}`)
	a := &Agent{
		workDir:   t.TempDir(),
		model:     "openai/test",
		mode:      "default",
		cmd:       "true",
		activeIdx: -1,
		sessionEnv: []string{
			`OPENCODE_PERMISSION={"edit":"ask","question":"allow"}`,
		},
	}
	session, err := a.StartSession(context.Background(), "ses_test")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = session.Close() }()

	permissions := decodeSessionPermissionEnv(t, session)
	if got := permissions["question"]; got != "deny" {
		t.Fatalf("question permission = %#v, want deny", got)
	}
	if got := permissions["edit"]; got != "ask" {
		t.Fatalf("edit permission = %#v, want session override preserved", got)
	}
	if _, ok := permissions["bash"]; ok {
		t.Fatalf("process permission should be replaced by session override: %#v", permissions)
	}
}

func TestAgentStartSessionHandlesUnusablePermissionEnv(t *testing.T) {
	for _, raw := range []string{"null", "not json", `["question"]`} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("OPENCODE_PERMISSION", raw)
			a := &Agent{workDir: t.TempDir(), model: "openai/test", cmd: "true", activeIdx: -1}
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatalf("StartSession: %v", err)
			}
			defer func() { _ = session.Close() }()
			oc := session.(*opencodeSession)
			if got := envValue(oc.extraEnv, "OPENCODE_PERMISSION"); got != `{"question":"deny"}` {
				t.Fatalf("OPENCODE_PERMISSION = %q, want question deny", got)
			}
		})
	}
}

func stubOpenCodeServer(t *testing.T, start func(extraArgs []string) (string, error)) {
	t.Helper()
	original := startOpenCodeServer
	startOpenCodeServer = func(_ context.Context, _ string, extraArgs []string, _ string, _ []string) (string, func(), error) {
		baseURL, err := start(extraArgs)
		if err != nil {
			return "", nil, err
		}
		return baseURL, func() {}, nil
	}
	t.Cleanup(func() { startOpenCodeServer = original })
}

func TestOpencodeSessionDeniesQuestionOnResumedSession(t *testing.T) {
	workDir := t.TempDir()
	type permissionRule struct {
		Permission string `json:"permission"`
		Pattern    string `json:"pattern"`
		Action     string `json:"action"`
	}
	updated := make(chan []permissionRule, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/session/ses_test" {
			t.Errorf("path = %q, want session path", r.URL.Path)
		}
		if got := r.URL.Query().Get("directory"); got != workDir {
			t.Errorf("directory = %q, want %q", got, workDir)
		}
		username, password, ok := r.BasicAuth()
		if !ok || username != "tester" || password != "secret" {
			t.Errorf("basic auth = (%q, %q, %v), want tester credentials", username, password, ok)
		}
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"permission":[{"permission":"bash","pattern":"*","action":"allow"},{"permission":"question","pattern":"*","action":"allow"},{"permission":"question","pattern":"custom","action":"ask"}]}`))
		case http.MethodPatch:
			var body struct {
				Permission []permissionRule `json:"permission"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode update: %v", err)
			}
			updated <- body.Permission
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ses_test"}`))
		default:
			t.Errorf("method = %s, want GET or PATCH", r.Method)
		}
	}))
	defer server.Close()

	var gotExtraArgs []string
	stubOpenCodeServer(t, func(extraArgs []string) (string, error) {
		gotExtraArgs = extraArgs
		return server.URL, nil
	})

	wrapperArgs := []string{"--wrapper-flag"}
	s, err := newOpencodeSession(context.Background(), "opencode", wrapperArgs, workDir, "openai/test", "default", "", "ses_test", []string{
		"OPENCODE_SERVER_USERNAME=tester",
		"OPENCODE_SERVER_PASSWORD=secret",
	})
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.denyHeadlessSessionQuestion("ses_test"); err != nil {
		t.Fatalf("denyHeadlessSessionQuestion: %v", err)
	}
	if !reflect.DeepEqual(gotExtraArgs, wrapperArgs) {
		t.Fatalf("server extraArgs = %v, want %v", gotExtraArgs, wrapperArgs)
	}

	select {
	case permissions := <-updated:
		if len(permissions) != 1 {
			t.Fatalf("permissions = %+v, want one appended question deny", permissions)
		}
		if permissions[0] != (permissionRule{Permission: "question", Pattern: "*", Action: "deny"}) {
			t.Fatalf("question permission = %+v, want wildcard deny", permissions[0])
		}
	case <-time.After(time.Second):
		t.Fatal("session permission update not received")
	}
}

func TestOpencodeSessionKeepsExistingFinalQuestionDeny(t *testing.T) {
	var patches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"permission":[{"permission":"question","pattern":"*","action":"allow"},{"permission":"question","pattern":"*","action":"deny"}]}`))
	}))
	defer server.Close()

	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.denyHeadlessSessionQuestion("ses_test"); err != nil {
		t.Fatalf("denyHeadlessSessionQuestion: %v", err)
	}
	if got := patches.Load(); got != 0 {
		t.Fatalf("PATCH requests = %d, want 0 for an already denied question tool", got)
	}
}

// captureWarnLogs redirects the default slog logger into a buffer for the test.
func captureWarnLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newResumedTestSession returns a resumed session whose temporary server is
// replaced by start, plus a counter of how often that server was started.
func newResumedTestSession(t *testing.T, start func(call int) (string, error)) (*opencodeSession, *atomic.Int32) {
	t.Helper()
	var starts atomic.Int32
	stubOpenCodeServer(t, func([]string) (string, error) {
		return start(int(starts.Add(1)))
	})
	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, &starts
}

// A preparation failure must not fail the message, and the expensive
// preparation must not be repeated on every later message.
func TestOpencodeSessionSendSurvivesPreparationFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the fake opencode binary")
	}
	logs := captureWarnLogs(t)

	dir := t.TempDir()
	record := filepath.Join(dir, "runs.txt")
	script := filepath.Join(dir, "fake-opencode")
	// The fake answers each turn like a real run would; a run that prints
	// nothing is reported as an unexpected exit and closes the session.
	body := "#!/bin/sh\n{ printf '%s ' \"$@\"; cat; echo; } >> \"$FAKE_OPENCODE_RECORD\"\n" +
		"echo '{\"type\":\"text\",\"part\":{\"text\":\"ok\"}}'\n" +
		"echo '{\"type\":\"step_finish\",\"part\":{\"reason\":\"stop\"}}'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake opencode: %v", err)
	}

	var starts atomic.Int32
	stubOpenCodeServer(t, func([]string) (string, error) {
		starts.Add(1)
		return "", fmt.Errorf("serve is broken")
	})

	s, err := newOpencodeSession(context.Background(), script, nil, dir, "openai/test", "default", "", "ses_test",
		[]string{"FAKE_OPENCODE_RECORD=" + record})
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	prompts := []string{"first-message", "second-message", "third-message", "fourth-message"}
	for i, prompt := range prompts {
		if err := s.Send(prompt, "", nil, nil); err != nil {
			t.Fatalf("Send %d failed although preparation is best effort: %v", i+1, err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			data, _ := os.ReadFile(record)
			if strings.Contains(string(data), prompt+"\n") {
				if !strings.Contains(string(data), "--session ses_test") {
					t.Fatalf("turn did not resume the session: %q", data)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("prompt %q was never delivered to the opencode process; record: %q", prompt, data)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	if got := starts.Load(); got != maxHeadlessPrepareAttempts {
		t.Fatalf("server starts = %d over %d sends, want %d (one retry, then give up)", got, len(prompts), maxHeadlessPrepareAttempts)
	}
	out := logs.String()
	if !strings.Contains(out, "did not start") {
		t.Fatalf("log does not say the server did not start: %s", out)
	}
	if strings.Contains(out, "could not be applied") || strings.Contains(out, "does not support") {
		t.Fatalf("server start failure logged as a different failure: %s", out)
	}
}

// A later Send must not reset session-wide turn flags while the previous
// process is still finishing. Otherwise its readLoop can falsely conclude
// that OpenCode produced no result and permanently close the session.
func TestOpencodeSessionSerializesOverlappingSends(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the fake opencode binary")
	}
	dir := t.TempDir()
	firstStarted := filepath.Join(dir, "first-started")
	firstRelease := filepath.Join(dir, "first-release")
	secondStarted := filepath.Join(dir, "second-started")
	script := filepath.Join(dir, "fake-opencode")
	body := "#!/bin/sh\nprompt=$(cat)\n" +
		"case \"$prompt\" in\n" +
		"  first) touch \"$FIRST_STARTED\";;\n" +
		"  second) touch \"$SECOND_STARTED\";;\n" +
		"esac\n" +
		"echo '{\"type\":\"text\",\"part\":{\"text\":\"ok\"}}'\n" +
		"echo '{\"type\":\"step_finish\",\"part\":{\"reason\":\"stop\"}}'\n" +
		"if [ \"$prompt\" = first ]; then\n" +
		"  while [ ! -e \"$FIRST_RELEASE\" ]; do sleep 0.01; done\n" +
		"fi\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	stubOpenCodeServer(t, func([]string) (string, error) { return "", errors.New("serve is broken") })
	s, err := newOpencodeSession(context.Background(), script, nil, dir, "openai/test", "default", "", "ses_test",
		[]string{"FIRST_STARTED=" + firstStarted, "FIRST_RELEASE=" + firstRelease, "SECOND_STARTED=" + secondStarted})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(firstRelease, nil, 0o600); _ = s.Close() })
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(firstStarted); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first process did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	secondDone := make(chan error, 1)
	go func() { secondDone <- s.Send("second", "", nil, nil) }()
	select {
	case err := <-secondDone:
		t.Fatalf("second Send returned before the first process exited: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(firstRelease, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second Send failed after first turn: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Send did not start after first process exited")
	}
	for results := 0; results < 2; {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventError {
				t.Fatalf("overlapping Send closed session: %v", evt.Error)
			}
			if evt.Type == core.EventResult {
				results++
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("received %d of 2 turn results", results)
		}
	}
	if _, err := os.Stat(secondStarted); err != nil {
		t.Fatalf("second process did not start: %v", err)
	}
	if !s.Alive() {
		t.Fatal("session closed after two successful turns")
	}
}

func TestOpencodeSessionRetriesPermissionPreparationOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"permission":[{"permission":"question","pattern":"*","action":"deny"}]}`))
	}))
	defer server.Close()

	s, starts := newResumedTestSession(t, func(call int) (string, error) {
		if call == 1 {
			return "", fmt.Errorf("temporary start failure")
		}
		return server.URL, nil
	})

	s.prepareHeadlessSession("ses_test", true)
	if s.prepared {
		t.Fatal("session settled after one failed attempt; want one retry left")
	}
	s.prepareHeadlessSession("ses_test", true)
	if !s.prepared || starts.Load() != 2 {
		t.Fatalf("prepared = %v, server starts = %d; want true and 2", s.prepared, starts.Load())
	}
	s.prepareHeadlessSession("ses_test", true)
	if starts.Load() != 2 {
		t.Fatalf("server starts = %d after a successful preparation, want 2", starts.Load())
	}
}

func TestHeadlessPreparationDelayIsBounded(t *testing.T) {
	// One attempt runs in front of the user's message; keep its ceiling small
	// so a failed preparation cannot hold the message back for long.
	if maxHeadlessPrepareDelay > 15*time.Second {
		t.Fatalf("one headless preparation attempt can delay the turn by %s, want at most 15s", maxHeadlessPrepareDelay)
	}
}

func TestWaitForOpenCodeServerGivesUpAtTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	start := time.Now()
	err := waitForOpenCodeServer(context.Background(), server.URL, nil, 300*time.Millisecond)
	if err == nil {
		t.Fatal("waitForOpenCodeServer succeeded against a server that never became healthy")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waitForOpenCodeServer took %s with a 300ms budget", elapsed)
	}
}

func TestOpencodeSessionPermissionShapes(t *testing.T) {
	const denyRuleUpdate = `{"permission":[{"action":"deny","pattern":"*","permission":"question"}]}`
	tests := []struct {
		name      string
		session   string // GET response body
		wantPatch string // expected PATCH body; "" means no PATCH
	}{
		{"missing field", `{"id":"ses_test"}`, denyRuleUpdate},
		{"null field", `{"id":"ses_test","permission":null}`, denyRuleUpdate},
		{"empty array", `{"permission":[]}`, denyRuleUpdate},
		{"array allowing question", `{"permission":[{"permission":"question","pattern":"*","action":"allow"}]}`, denyRuleUpdate},
		{"array already denying", `{"permission":[{"permission":"bash","pattern":"*","action":"allow"},{"permission":"*","pattern":"*","action":"deny"}]}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnLogs(t)
			var patches []string
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPatch {
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					patches = append(patches, string(body))
					mu.Unlock()
					// Echo the stored rules back like the real server does.
					_, _ = w.Write(body)
					return
				}
				_, _ = w.Write([]byte(tt.session))
			}))
			defer server.Close()

			s, starts := newResumedTestSession(t, func(int) (string, error) { return server.URL, nil })
			if err := s.denyHeadlessSessionQuestion("ses_test"); err != nil {
				t.Fatalf("denyHeadlessSessionQuestion: %v", err)
			}
			s.prepareHeadlessSession("ses_test", true)
			if !s.prepared {
				t.Fatal("session not settled after a successful preparation")
			}
			if starts.Load() != 2 {
				t.Fatalf("server starts = %d, want 2", starts.Load())
			}

			mu.Lock()
			defer mu.Unlock()
			if tt.wantPatch == "" {
				if len(patches) != 0 {
					t.Fatalf("unexpected PATCH for an already denied question tool: %v", patches)
				}
			} else {
				if len(patches) != 2 || patches[0] != tt.wantPatch || patches[1] != tt.wantPatch {
					t.Fatalf("PATCH bodies = %v, want twice %s", patches, tt.wantPatch)
				}
			}
			if out := logs.String(); out != "" {
				t.Fatalf("unexpected warning: %s", out)
			}
		})
	}
}

// Answers that mean "this OpenCode build cannot do this" (400/404/405/422, a
// non-session body, an unknown permission shape such as a map) are given up
// at once; answers that may be transient get exactly one retry.
func TestOpencodeSessionPreparationDegradesGracefully(t *testing.T) {
	const rules = `{"permission":[{"permission":"question","pattern":"*","action":"allow"}]}`
	tests := []struct {
		name        string
		getStatus   int
		getBody     string
		patchStatus int
		unsupported bool
		wantStarts  int32
		wantLog     string
	}{
		{"GET 404", http.StatusNotFound, `not found`, 0, true, 1, "does not support"},
		{"GET 400", http.StatusBadRequest, ``, 0, true, 1, "does not support"},
		{"GET not JSON", http.StatusOK, `<!doctype html><html></html>`, 0, true, 1, "does not support"},
		{"GET unknown permission shape", http.StatusOK, `{"permission":"deny"}`, 0, true, 1, "does not support"},
		{"GET map-shaped permission", http.StatusOK, `{"permission":{"question":"allow"}}`, 0, true, 1, "does not support"},
		{"GET malformed rules", http.StatusOK, `{"permission":["question"]}`, 0, true, 1, "does not support"},
		{"PATCH 404", http.StatusOK, rules, http.StatusNotFound, true, 1, "does not support"},
		{"PATCH 400", http.StatusOK, rules, http.StatusBadRequest, true, 1, "does not support"},
		{"PATCH 405", http.StatusOK, rules, http.StatusMethodNotAllowed, true, 1, "does not support"},
		{"PATCH 422", http.StatusOK, rules, http.StatusUnprocessableEntity, true, 1, "does not support"},
		{"GET 401", http.StatusUnauthorized, ``, 0, false, 2, "could not be applied"},
		{"GET 429", http.StatusTooManyRequests, ``, 0, false, 2, "could not be applied"},
		{"PATCH 403", http.StatusOK, rules, http.StatusForbidden, false, 2, "could not be applied"},
		{"PATCH 408", http.StatusOK, rules, http.StatusRequestTimeout, false, 2, "could not be applied"},
		{"GET 500", http.StatusInternalServerError, `boom`, 0, false, 2, "could not be applied"},
		{"PATCH 500", http.StatusOK, rules, http.StatusInternalServerError, false, 2, "could not be applied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnLogs(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					w.WriteHeader(tt.patchStatus)
					return
				}
				w.WriteHeader(tt.getStatus)
				_, _ = w.Write([]byte(tt.getBody))
			}))
			defer server.Close()

			s, starts := newResumedTestSession(t, func(int) (string, error) { return server.URL, nil })
			for i := 0; i < 4; i++ {
				s.prepareHeadlessSession("ses_test", true)
			}
			if !s.prepared {
				t.Fatal("session not settled; every later message would repeat the preparation")
			}
			if got := starts.Load(); got != tt.wantStarts {
				t.Fatalf("server starts = %d, want %d", got, tt.wantStarts)
			}
			out := logs.String()
			if !strings.Contains(out, tt.wantLog) {
				t.Fatalf("log misses %q: %s", tt.wantLog, out)
			}
			if strings.Contains(out, "did not start") {
				t.Fatalf("API failure logged as a server start failure: %s", out)
			}

			err := s.denyHeadlessSessionQuestion("ses_test")
			if err == nil {
				t.Fatal("denyHeadlessSessionQuestion unexpectedly succeeded")
			}
			if got := errors.Is(err, errQuestionDenyUnsupported); got != tt.unsupported {
				t.Fatalf("errors.Is(err, errQuestionDenyUnsupported) = %v, want %v (err: %v)", got, tt.unsupported, err)
			}
			if errors.Is(err, errOpenCodeServerStart) {
				t.Fatalf("API failure reported as a server start failure: %v", err)
			}
		})
	}
}

func TestOpencodeSessionSkipsPermissionPreparationForNewSession(t *testing.T) {
	stubOpenCodeServer(t, func([]string) (string, error) {
		t.Error("opencode server started for a brand-new session")
		return "", fmt.Errorf("unexpected")
	})

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.prepareHeadlessSession("", false)
	if !s.prepared {
		t.Fatal("new session not marked prepared")
	}
}

// Each Send starts its own `opencode run`, so /ps must queue rather than
// start a second one on a busy conversation.
func TestOpencodeSessionSpawnsProcessPerTurn(t *testing.T) {
	var session core.AgentSession = &opencodeSession{}
	perTurn, ok := session.(core.PerTurnProcessSession)
	if !ok || !perTurn.SpawnsProcessPerTurn() {
		t.Fatal("opencode run session must report one process per turn")
	}
}

func TestOpencodeSessionRevertsLatestUserMessage(t *testing.T) {
	var mu sync.Mutex
	revertedID := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/session/ses_test/message":
			_, _ = w.Write([]byte(`[
				{"info":{"id":"msg_first","role":"user"},"parts":[{"type":"text","text":"first question"}]},
				{"info":{"id":"msg_answer","role":"assistant"},"parts":[{"type":"tool"}]},
				{"info":{"id":"msg_user","role":"user"},"parts":[{"type":"text","text":"second question"}]},
				{"info":{"id":"msg_error","role":"assistant"},"parts":[{"type":"step-finish"}]},
				{"info":{"id":"msg_synthetic","role":"user"},"parts":[{"type":"text","synthetic":true}]}
			]`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_test/revert":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode revert body: %v", err)
			}
			mu.Lock()
			revertedID = body["messageID"]
			mu.Unlock()
			_, _ = w.Write([]byte(`true`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage("second question"); err != nil {
		t.Fatalf("RevertLatestUserMessage: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if revertedID != "msg_user" {
		t.Fatalf("reverted message = %q, want msg_user", revertedID)
	}
}

// retryWindowServer serves a full retry window of assistant messages (no user
// message in reach) and fails the test if /revert is ever called.
func retryWindowServer(t *testing.T, partType string, gotLimit *string) *httptest.Server {
	t.Helper()
	return retryWindowServerN(t, retryMessageWindow, false, partType, gotLimit, nil)
}

// retryWindowServerN serves count messages; with leadingUser the first one is
// the user message "msg_user", the rest are assistant messages with one part
// of partType. reverted, when non-nil, receives the reverted message ID;
// otherwise a /revert request fails the test.
func retryWindowServerN(t *testing.T, count int, leadingUser bool, partType string, gotLimit, reverted *string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reverted != nil && r.Method == http.MethodPost && r.URL.Path == "/session/ses_test/revert" {
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode revert body: %v", err)
			}
			mu.Lock()
			*reverted = body["messageID"]
			mu.Unlock()
			_, _ = w.Write([]byte(`true`))
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/session/ses_test/message" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		*gotLimit = r.URL.Query().Get("limit")
		mu.Unlock()
		var b strings.Builder
		b.WriteString("[")
		for i := 0; i < count; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			if i == 0 && leadingUser {
				b.WriteString(`{"info":{"id":"msg_user","role":"user"},"parts":[{"type":"text","text":"question"}]}`)
				continue
			}
			fmt.Fprintf(&b, `{"info":{"id":"msg_%d","role":"assistant"},"parts":[{"type":%q}]}`, i, partType)
		}
		b.WriteString("]")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(b.String()))
	}))
}

func TestOpencodeSessionRetryWindowFullWithoutUserMessage(t *testing.T) {
	var gotLimit string
	server := retryWindowServer(t, "text", &gotLimit)
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage("question"); !errors.Is(err, core.ErrRetryTurnTooLong) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrRetryTurnTooLong", err)
	}
	if gotLimit != "100" {
		t.Fatalf("limit query = %q, want 100", gotLimit)
	}
}

func TestOpencodeSessionRetryWindowBoundaries(t *testing.T) {
	t.Run("one short of a full window", func(t *testing.T) {
		var gotLimit string
		server := retryWindowServerN(t, retryMessageWindow-1, false, "text", &gotLimit, nil)
		defer server.Close()
		stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })
		s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
		if err != nil {
			t.Fatalf("newOpencodeSession: %v", err)
		}
		defer func() { _ = s.Close() }()
		if err := s.RevertLatestUserMessage("question"); !errors.Is(err, core.ErrNoRetryableMessage) {
			t.Fatalf("RevertLatestUserMessage error = %v, want ErrNoRetryableMessage", err)
		}
	})
	t.Run("full window with the user message first", func(t *testing.T) {
		var gotLimit, reverted string
		server := retryWindowServerN(t, retryMessageWindow, true, "text", &gotLimit, &reverted)
		defer server.Close()
		stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })
		s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
		if err != nil {
			t.Fatalf("newOpencodeSession: %v", err)
		}
		defer func() { _ = s.Close() }()
		if err := s.RevertLatestUserMessage("question"); err != nil {
			t.Fatalf("RevertLatestUserMessage: %v", err)
		}
		if reverted != "msg_user" {
			t.Fatalf("reverted message = %q, want msg_user", reverted)
		}
	})
}

func TestOpencodeSessionRetryWindowFullWithToolsRefusesAsToolUse(t *testing.T) {
	var gotLimit string
	server := retryWindowServer(t, "tool", &gotLimit)
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage("question"); !errors.Is(err, core.ErrRetryTurnHasTools) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrRetryTurnHasTools", err)
	}
}

func TestOpencodeSessionRefusesRetryAfterToolUse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s after a tool turn", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"info":{"id":"msg_user","role":"user"},"parts":[{"type":"text"}]},
			{"info":{"id":"msg_assistant","role":"assistant"},"parts":[{"type":"tool"}]}
		]`))
	}))
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage(""); !errors.Is(err, core.ErrRetryTurnHasTools) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrRetryTurnHasTools", err)
	}
}

func TestOpencodeSessionRetryRefusesMismatchedTurn(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s for a mismatched turn", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"info":{"id":"msg_ok","role":"user"},"parts":[{"type":"text","text":"earlier question"}]},
			{"info":{"id":"msg_answer","role":"assistant"},"parts":[{"type":"text","text":"good answer"}]}
		]`))
	}))
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	// The local history's latest message never reached OpenCode, so the
	// earlier, successful turn must not be reverted.
	if err := s.RevertLatestUserMessage("message that failed to send"); !errors.Is(err, core.ErrRetryTurnMismatch) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrRetryTurnMismatch", err)
	}
}

func TestOpencodeSessionRetryWithoutUserMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage(""); !errors.Is(err, core.ErrNoRetryableMessage) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrNoRetryableMessage", err)
	}

	fresh, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = fresh.Close() }()
	if err := fresh.RevertLatestUserMessage(""); !errors.Is(err, core.ErrNoRetryableMessage) {
		t.Fatalf("RevertLatestUserMessage without session = %v, want ErrNoRetryableMessage", err)
	}
}

// retryRefusalServer serves one user/assistant turn and fails the test on any
// request other than the message list, so a refused retry never reverts.
func retryRefusalServer(t *testing.T, userParts string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s for a refused retry", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"info":{"id":"msg_user","role":"user"},"parts":` + userParts + `},
			{"info":{"id":"msg_answer","role":"assistant"},"parts":[{"type":"text","text":"answer"}]}
		]`))
	}))
}

func TestOpencodeSessionRetryRequiresExactMatch(t *testing.T) {
	// The expected prompt is only a substring of the agent's latest user
	// message (e.g. a later turn quoted it), so it is not the same turn.
	server := retryRefusalServer(t, `[{"type":"text","text":"please redo: fix the bug"}]`)
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage("fix the bug"); !errors.Is(err, core.ErrRetryTurnMismatch) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrRetryTurnMismatch", err)
	}
}

func TestOpencodeSessionRetryRefusesAttachments(t *testing.T) {
	server := retryRefusalServer(t, `[{"type":"text","text":"what is in this picture"},{"type":"file","mime":"image/png","url":"file:///tmp/a.png"}]`)
	defer server.Close()
	stubOpenCodeServer(t, func([]string) (string, error) { return server.URL, nil })

	s, err := newOpencodeSession(context.Background(), "opencode", nil, t.TempDir(), "openai/test", "default", "", "ses_test", nil)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RevertLatestUserMessage("what is in this picture"); !errors.Is(err, core.ErrRetryTurnHasAttachments) {
		t.Fatalf("RevertLatestUserMessage error = %v, want ErrRetryTurnHasAttachments", err)
	}
}

func TestAgentReasoningEffortSetsSessionVariant(t *testing.T) {
	a := &Agent{workDir: t.TempDir(), model: "openai/gpt-5", mode: "default", cmd: "opencode", activeIdx: -1}
	var _ core.ReasoningEffortSwitcher = a

	if got := a.GetReasoningEffort(); got != "" {
		t.Fatalf("default effort = %q, want empty", got)
	}
	a.SetReasoningEffort("X-High")
	if got := a.GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("effort = %q, want xhigh", got)
	}

	session, err := a.StartSession(context.Background(), "ses_test")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = session.Close() }()
	args := session.(*opencodeSession).buildRunArgs("hi", nil, "ses_test")
	if !strings.Contains(strings.Join(args, " "), "--variant xhigh") {
		t.Fatalf("run args = %#v, want --variant xhigh", args)
	}

	a.SetReasoningEffort("")
	session2, err := a.StartSession(context.Background(), "ses_test")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = session2.Close() }()
	for _, arg := range session2.(*opencodeSession).buildRunArgs("hi", nil, "ses_test") {
		if arg == "--variant" {
			t.Fatal("empty effort should omit --variant")
		}
	}
}

func TestNewReadsVariantOption(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ag, err := New(map[string]any{"cmd": bin, "work_dir": dir, "variant": " Maximum "})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := ag.(*Agent).GetReasoningEffort(); got != "max" {
		t.Fatalf("variant = %q, want max", got)
	}
}

func TestAgentStartSessionWithReasoningEffortOverridesVariant(t *testing.T) {
	a := &Agent{workDir: t.TempDir(), model: "openai/gpt-5", mode: "default", cmd: "opencode", activeIdx: -1}
	var _ core.SessionReasoningEffortStarter = a
	a.SetReasoningEffort("low")

	session, err := a.StartSessionWithReasoningEffort(context.Background(), "ses_test", "", "X-High")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	defer func() { _ = session.Close() }()
	args := strings.Join(session.(*opencodeSession).buildRunArgs("hi", nil, "ses_test"), " ")
	if !strings.Contains(args, "--variant xhigh") || !strings.Contains(args, "--model openai/gpt-5") {
		t.Fatalf("run args = %q, want --model openai/gpt-5 --variant xhigh", args)
	}
	if got := a.GetReasoningEffort(); got != "low" {
		t.Fatalf("agent default effort = %q, want unchanged low", got)
	}
	if got := session.(interface{ GetReasoningEffort() string }).GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("session effort = %q, want xhigh for the reply footer", got)
	}

	session2, err := a.StartSessionWithReasoningEffort(context.Background(), "ses_test", "openai/gpt-5-mini", "")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	defer func() { _ = session2.Close() }()
	args = strings.Join(session2.(*opencodeSession).buildRunArgs("hi", nil, "ses_test"), " ")
	if !strings.Contains(args, "--variant low") || !strings.Contains(args, "--model openai/gpt-5-mini") {
		t.Fatalf("run args = %q, want the default variant with the session model", args)
	}
}
func TestOpencodeSessionBuildRunArgsYoloUsesSupportedPermissionFlag(t *testing.T) {
	for _, tc := range []struct {
		fixture, want, unwanted string
	}{
		{"current-help", "--auto", "--dangerously-skip-permissions"},
		{"legacy-help", "--dangerously-skip-permissions", "--auto"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			s := newExecutableFixtureSession(t, t.TempDir(), tc.fixture)
			s.mode = "yolo"
			args := s.buildRunArgs("run automatically", nil, "")
			if !containsString(args, tc.want) || containsString(args, tc.unwanted) {
				t.Fatalf("args = %#v, want %s and no %s", args, tc.want, tc.unwanted)
			}
		})
	}
}

func TestOpencodeSessionBuildRunArgsNonYoloOmitsAuto(t *testing.T) {
	for _, mode := range []string{"", "default"} {
		s := &opencodeSession{workDir: "/repo", mode: mode}
		args := s.buildRunArgs("run normally", nil, "")
		if containsString(args, "--auto") {
			t.Fatalf("mode %q args = %#v, must not contain --auto", mode, args)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
func TestOpencodeSessionUsesCommandWorkingDirectory(t *testing.T) {
	workDir := t.TempDir()
	staleDir := t.TempDir()
	t.Setenv("PWD", staleDir)
	s := newExecutableFixtureSession(t, workDir, "cwd")
	if err := s.Send("check cwd", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	events := collectFixtureEvents(t, s)
	var got struct{ CWD, PWD string }
	for _, event := range events {
		if event.Type == core.EventError {
			t.Fatalf("cwd fixture error: %v", event.Error)
		}
		if event.Type == core.EventText {
			if err := json.Unmarshal([]byte(event.Content), &got); err != nil {
				t.Fatalf("decode cwd: %v", err)
			}
		}
	}
	assertTerminalEvents(t, events, core.EventResult)
	want := resolvedPath(t, workDir)
	if resolvedPath(t, got.CWD) != want {
		t.Errorf("actual cwd = %q, want %q", got.CWD, workDir)
	}
	if runtime.GOOS != "windows" && resolvedPath(t, got.PWD) != want {
		t.Errorf("PWD = %q, want %q (parent PWD was %q)", got.PWD, workDir, staleDir)
	}
}

func TestOpencodeSessionNonzeroExitWithoutStderrEmitsOneError(t *testing.T) {
	s := newExecutableFixtureSession(t, t.TempDir(), "exit7")
	if err := s.Send("fail", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	assertTerminalEvents(t, collectFixtureEvents(t, s), core.EventError)
}

func TestOpencodeSessionJSONErrorEmitsOneTerminalEvent(t *testing.T) {
	s := newExecutableFixtureSession(t, t.TempDir(), "json-error")
	if err := s.Send("fail", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	assertTerminalEvents(t, collectFixtureEvents(t, s), core.EventError)
}

func TestOpencodeSessionSuccessfulTurnEmitsOneResult(t *testing.T) {
	s := newExecutableFixtureSession(t, t.TempDir(), "success")
	if err := s.Send("succeed", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	assertTerminalEvents(t, collectFixtureEvents(t, s), core.EventResult)
}

// A descendant keeps only stderr open after the CLI exits. WaitDelay must
// bound the drain without turning a successful exit into an error.
func TestOpencodeSessionWaitDelayPreservesTerminalEvent(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want core.EventType
	}{
		{"stderr-descendant", core.EventResult},
		{"stderr-descendant-exit7", core.EventError},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			s := newExecutableFixtureSession(t, t.TempDir(), tc.mode)
			if err := s.Send("finish", "", nil, nil); err != nil {
				t.Fatalf("Send: %v", err)
			}
			events := collectFixtureEvents(t, s)
			assertTerminalEvents(t, events, tc.want)
			if tc.want == core.EventError {
				for _, event := range events {
					if event.Type == core.EventError {
						var exitErr *exec.ExitError
						if !errors.As(event.Error, &exitErr) || exitErr.ExitCode() != 7 {
							t.Errorf("error = %v, want exit status 7", event.Error)
						}
					}
				}
			}
		})
	}
}

// TestOpenCodeExecutableFixture is run as a child executable by Send.
func TestOpenCodeExecutableFixture(t *testing.T) {
	mode := os.Getenv("CC_OPENCODE_TEST_FIXTURE")
	if mode == "" {
		return
	}
	switch mode {
	case "current-help":
		fmt.Println("  --auto  Auto-approve permissions")
	case "legacy-help":
		fmt.Println("  --dangerously-skip-permissions  Skip permission checks")
	case "cwd":
		cwd, err := os.Getwd()
		if err != nil {
			os.Exit(2)
		}
		content, _ := json.Marshal(struct{ CWD, PWD string }{cwd, os.Getenv("PWD")})
		line, _ := json.Marshal(map[string]any{"type": "text", "part": map[string]string{"text": string(content)}})
		fmt.Println(string(line))
	case "hold-stderr":
		time.Sleep(10 * time.Second)
	case "stderr-descendant", "stderr-descendant-exit7":
		child := exec.Command(os.Args[0], "-test.run=^TestOpenCodeExecutableFixture$")
		child.Env = append(os.Environ(), "CC_OPENCODE_TEST_FIXTURE=hold-stderr")
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		if err := child.Process.Release(); err != nil {
			os.Exit(2)
		}
		// No step_finish: the result must come from readLoop after cmd.Wait.
		fmt.Println(`{"type":"text","part":{"text":"done"}}`)
		if mode == "stderr-descendant-exit7" {
			os.Exit(7)
		}
	case "exit7":
		os.Exit(7)
	case "json-error":
		fmt.Println(`{"type":"error","error":"fixture failure"}`)
		os.Exit(1)
	case "success":
		fmt.Println(`{"type":"text","part":{"text":"done"}}`)
		fmt.Println(`{"type":"step_finish","part":{"reason":"stop"}}`)
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func newExecutableFixtureSession(t *testing.T, workDir, mode string) *opencodeSession {
	t.Helper()
	cliPath, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	s, err := newOpencodeSession(context.Background(), cliPath, []string{"-test.run=^TestOpenCodeExecutableFixture$"}, workDir, "", "default", "", "", []string{"CC_OPENCODE_TEST_FIXTURE=" + mode})
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

func collectFixtureEvents(t *testing.T, s *opencodeSession) []core.Event {
	t.Helper()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fixture process")
	}
	var events []core.Event
	for len(s.events) > 0 {
		events = append(events, <-s.events)
	}
	return events
}

func assertTerminalEvents(t *testing.T, events []core.Event, want core.EventType) {
	t.Helper()
	var terminal []core.Event
	for _, event := range events {
		if event.Type == core.EventError || event.Type == core.EventResult {
			terminal = append(terminal, event)
		}
	}
	if len(terminal) != 1 || terminal[0].Type != want {
		t.Errorf("terminal events = %v, want exactly one %s (all events: %v)", terminal, want, events)
	}
}

func resolvedPath(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("absolute path %q: %v", path, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("resolve path %q: %v", path, err)
	}
	return resolved
}
