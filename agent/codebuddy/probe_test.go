package codebuddy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// testContext returns a context canceled at test cleanup (adapter sessions
// bind their lifecycle to a context).
func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

// Integration probes against the REAL CodeBuddy CLI. Skipped unless
// CB_NATIVE_INTEGRATION=1 and the codebuddy binary is on PATH:
//
//	CB_NATIVE_INTEGRATION=1 go test ./agent/codebuddy -run TestIntegration -v
//
// These probes are the version-regression gate for the wire contract:
// CB makes no protocol-version promises, so a minor CLI upgrade can silently
// change behavior. The probes fail loudly (never "surface success") when the
// contract drifts. The permission shape below is the P0 spike finding
// (2026-10-24, CB 2.172.1): the CC `behavior` shape is recorded as
// "Permission denied by SDK"; only `allowed` works.
//
// Each probe spawns its own CB process in a scratch dir under t.TempDir() and
// talks raw stream-json over stdin/stdout — deliberately NOT through the
// adapter's session type, so a bug in the adapter cannot mask a contract
// change (and vice versa).

func requireRealCLI(t *testing.T) string {
	t.Helper()
	if os.Getenv("CB_NATIVE_INTEGRATION") != "1" {
		t.Skip("set CB_NATIVE_INTEGRATION=1 to run against the real CodeBuddy CLI")
	}
	bin, err := exec.LookPath("codebuddy")
	if err != nil {
		t.Skip("codebuddy binary not found in PATH")
	}
	return bin
}

// cbEvent is one decoded stream-json line from the CLI.
type cbEvent map[string]any

func (e cbEvent) evType() string    { s, _ := e["type"].(string); return s }
func (e cbEvent) evSubtype() string { s, _ := e["subtype"].(string); return s }

// cbProbe drives one CB process: sends a user turn, auto-responds to
// permission requests using the given response-shape builder, collects
// events, and returns when a result event arrives (or timeout).
type cbProbe struct {
	t       *testing.T
	cmd     *exec.Cmd
	stdinW  io.WriteCloser
	events  chan cbEvent
	rawMu   sync.Mutex
	rawEvts []cbEvent
}

// startCBProbe spawns a CB process in a fresh scratch dir. extraArgs are
// appended after the fixed stream-json flags.
func startCBProbe(t *testing.T, bin string, extraArgs ...string) *cbProbe {
	t.Helper()
	return startCBProbeIn(t, bin, t.TempDir(), extraArgs...)
}

// startCBProbeIn spawns a CB process rooted at dir. Resume probes MUST reuse
// the same dir for both turns: CodeBuddy stores a session under the project
// directory derived from cwd, so resuming from a different cwd fails with
// "No conversation found with session ID" (verified 2026-10-26).
func startCBProbeIn(t *testing.T, bin, dir string, extraArgs ...string) *cbProbe {
	t.Helper()
	args := append([]string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	}, extraArgs...)
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start codebuddy: %v", err)
	}

	p := &cbProbe{
		t:      t,
		cmd:    cmd,
		stdinW: stdinPipe,
		events: make(chan cbEvent, 128),
	}
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var ev cbEvent
			if json.Unmarshal(sc.Bytes(), &ev) != nil {
				continue
			}
			p.events <- ev
		}
		close(p.events)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	// NOTE: do NOT wait for system/init here. In --print mode CB only emits
	// system/init AFTER the first user message arrives (verified 2026-10-26:
	// spawning CB and waiting for init without sending a message blocks
	// forever). Probes therefore write their first turn immediately and let
	// collectUntilResult drain the init event along with the rest.
	return p
}

// writeLine marshals v as JSON and writes it to the CLI's stdin.
func (p *cbProbe) writeLine(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		p.t.Fatalf("marshal: %v", err)
	}
	if _, err := p.stdinW.Write(append(data, '\n')); err != nil {
		p.t.Fatalf("write stdin: %v", err)
	}
}

// collectUntilResult reads events until a result event (or deadline),
// auto-responding to control_request events. When respond is nil, permission
// requests are auto-allowed — CB sporadically asks permission even for plain
// text turns (observed 2026-10-25 on 2.172.1), and an unanswered
// control_request blocks the CLI forever. Probes that need to assert deny
// behavior pass their own responder.
func (p *cbProbe) collectUntilResult(timeout time.Duration, respond func(ev cbEvent) bool) []cbEvent {
	if respond == nil {
		respond = autoRespondAllow(p)
	}
	deadline := time.After(timeout)
	var out []cbEvent
	for {
		select {
		case ev, ok := <-p.events:
			if !ok {
				return out
			}
			p.rawMu.Lock()
			p.rawEvts = append(p.rawEvts, ev)
			p.rawMu.Unlock()
			out = append(out, ev)
			if ev.evType() == "result" {
				return out
			}
			if ev.evType() == "control_request" {
				respond(ev)
			}
		case <-deadline:
			p.t.Fatalf("timed out after %v waiting for result; got %d events", timeout, len(out))
		}
	}
}

func (p *cbProbe) toolResults() []string {
	var out []string
	for _, ev := range p.snapshot() {
		if ev.evType() != "user" {
			continue
		}
		msg, _ := ev["message"].(map[string]any)
		arr, _ := msg["content"].([]any)
		for _, item := range arr {
			blk, _ := item.(map[string]any)
			if blk == nil || blk["type"] != "tool_result" {
				continue
			}
			switch c := blk["content"].(type) {
			case string:
				out = append(out, c)
			case []any:
				for _, el := range c {
					if m, ok := el.(map[string]any); ok {
						if s, ok := m["text"].(string); ok {
							out = append(out, s)
						}
					}
				}
			}
		}
	}
	return out
}

func (p *cbProbe) assistantTexts() []string {
	var out []string
	for _, ev := range p.snapshot() {
		if ev.evType() != "assistant" {
			continue
		}
		msg, _ := ev["message"].(map[string]any)
		arr, _ := msg["content"].([]any)
		for _, item := range arr {
			blk, _ := item.(map[string]any)
			if blk == nil || blk["type"] != "text" {
				continue
			}
			if s, ok := blk["text"].(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func (p *cbProbe) initSessionID() string {
	for _, ev := range p.snapshot() {
		if ev.evType() == "system" && ev.evSubtype() == "init" {
			s, _ := ev["session_id"].(string)
			return s
		}
	}
	return ""
}

func (p *cbProbe) resultEvent() cbEvent {
	for _, ev := range p.snapshot() {
		if ev.evType() == "result" {
			return ev
		}
	}
	return nil
}

func (p *cbProbe) snapshot() []cbEvent {
	p.rawMu.Lock()
	defer p.rawMu.Unlock()
	out := make([]cbEvent, len(p.rawEvts))
	copy(out, p.rawEvts)
	return out
}

// allowShapeB builds the spike-verified allow response.
func allowShapeB(requestID string, input map[string]any) map[string]any {
	return map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response": map[string]any{
				"allowed":      true,
				"updatedInput": input,
			},
		},
	}
}

// denyShapeBD builds the spike-verified deny response.
func denyShapeBD(requestID string, reason string) map[string]any {
	return map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response": map[string]any{
				"allowed": false,
				"reason":  reason,
			},
		},
	}
}

func autoRespondAllow(p *cbProbe) func(ev cbEvent) bool {
	return func(ev cbEvent) bool {
		req, _ := ev["request"].(map[string]any)
		if req == nil || req["subtype"] != "can_use_tool" {
			return false
		}
		requestID, _ := ev["request_id"].(string)
		input, _ := req["input"].(map[string]any)
		p.writeLine(allowShapeB(requestID, input))
		return true
	}
}

// ---------------------------------------------------------------------------
// Probe 1 · plain text round trip.
// ---------------------------------------------------------------------------

func TestIntegrationPlainTextRoundTrip(t *testing.T) {
	bin := requireRealCLI(t)
	p := startCBProbe(t, bin)
	p.writeLine(userMessage("Reply with exactly: PROBE-OK"))
	events := p.collectUntilResult(90*time.Second, nil)

	if p.initSessionID() == "" {
		t.Error("system/init did not carry a session_id")
	}
	joined := strings.Join(p.assistantTexts(), "\n")
	if !strings.Contains(joined, "PROBE-OK") {
		t.Errorf("assistant reply missing token; got %q (events=%d)", joined, len(events))
	}
	if res := p.resultEvent(); res != nil {
		if isErr, _ := res["is_error"].(bool); isErr {
			t.Errorf("result is_error=true: %v", res["result"])
		}
	}
}

// ---------------------------------------------------------------------------
// Probe 2 · resume preserves memory, session_id stable (spike #2).
// ---------------------------------------------------------------------------

func TestIntegrationResumeKeepsMemoryAndSessionID(t *testing.T) {
	bin := requireRealCLI(t)
	const token = "AXOLOTLPINEAPPLE-7391"

	// Both turns MUST run in the same cwd: CodeBuddy stores a session under
	// the project directory derived from cwd, so a resume from a different
	// cwd fails with "No conversation found with session ID" (verified
	// 2026-10-26). Reusing one scratch dir mirrors the adapter, which always
	// resumes with the same work_dir.
	dir := t.TempDir()

	// Phrase carefully, twice over:
	//  - "remember for later" makes CB write its persistent MEMORY.md (extra
	//    Write permission requests + file-history snapshots, observed
	//    2026-10-25).
	//  - "access code" / "credential" wording makes the model REFUSE to
	//    echo the value back (credential-handling policy, verified
	//    2026-10-26). Use neutral facts so the assertion measures transport,
	//    not the model's discretion.
	p1 := startCBProbeIn(t, bin, dir)
	p1.writeLine(userMessage(fmt.Sprintf("For this conversation only, my favorite number is 7391 and my dog is named %s. Reply only: stored.", token)))
	p1.collectUntilResult(150*time.Second, nil)
	sid1 := p1.initSessionID()
	if sid1 == "" {
		t.Fatal("turn 1 produced no init session_id")
	}

	p2 := startCBProbeIn(t, bin, dir, "--resume", sid1)
	p2.writeLine(userMessage("What is my favorite number and what is my dog named? Reply with both values."))
	p2.collectUntilResult(150*time.Second, nil)
	sid2 := p2.initSessionID()

	joined := strings.Join(p2.assistantTexts(), "\n")
	if !strings.Contains(joined, token) {
		t.Errorf("memory lost across resume: %q", joined)
	}
	if sid2 != sid1 {
		t.Errorf("session_id changed across resume: %s → %s (adapter relies on stdout, but update this finding)", sid1, sid2)
	}
}

// ---------------------------------------------------------------------------
// Probe 3 · permission allow REALLY executes the tool (P0 spike #1).
// ---------------------------------------------------------------------------

func TestIntegrationPermissionAllowExecutesTool(t *testing.T) {
	bin := requireRealCLI(t)
	p := startCBProbe(t, bin, "--permission-mode", "default")
	p.writeLine(userMessage("Use the Bash tool to run exactly: echo cb-native-permission-ok  (required, no alternatives)"))
	p.collectUntilResult(120*time.Second, autoRespondAllow(p))

	outputs := p.toolResults()
	if !anyContains(outputs, "cb-native-permission-ok") {
		t.Fatalf("allow shape B did not execute the tool; tool_results=%v", outputs)
	}
	if res := p.resultEvent(); res != nil {
		denials, _ := res["permission_denials"].([]any)
		if len(denials) != 0 {
			t.Errorf("permission_denials not empty: %v", denials)
		}
	}
}

// ---------------------------------------------------------------------------
// Probe 4 · permission deny feeds the reason back to the agent.
// ---------------------------------------------------------------------------

func TestIntegrationPermissionDenyFeedsReason(t *testing.T) {
	bin := requireRealCLI(t)
	p := startCBProbe(t, bin, "--permission-mode", "default")
	const reason = "probe deny test"
	respond := func(ev cbEvent) bool {
		req, _ := ev["request"].(map[string]any)
		if req == nil || req["subtype"] != "can_use_tool" {
			return false
		}
		requestID, _ := ev["request_id"].(string)
		p.writeLine(denyShapeBD(requestID, reason))
		return true
	}
	p.writeLine(userMessage("Use the Bash tool to run exactly: echo should-not-run"))
	p.collectUntilResult(120*time.Second, respond)

	if anyContains(p.toolResults(), "should-not-run") {
		t.Fatal("deny did not prevent tool execution")
	}
	outputs := p.toolResults()
	if !anyContains(outputs, reason) {
		t.Errorf("deny reason not fed back to agent; tool_results=%v", outputs)
	}
	if res := p.resultEvent(); res != nil {
		denials, _ := res["permission_denials"].([]any)
		if len(denials) == 0 {
			t.Error("expected non-empty permission_denials after deny")
		}
	}
}

// ---------------------------------------------------------------------------
// Probe 5 · image on disk is read via the Read tool path hint.
//
// 2026-10-25 revision: the earlier inline-base64 variant of this probe
// exposed a CB defect — with an inline base64 image block the model hunts
// the filesystem for a nonexistent image file (ls/find/python loops) and the
// turn times out. A real PNG on disk referenced by path is read cleanly via
// the Read tool. The adapter therefore uses the path-hint route; this probe
// locks that contract.
// ---------------------------------------------------------------------------

func TestIntegrationImagePathHintReadable(t *testing.T) {
	bin := requireRealCLI(t)
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "probe.png")
	png, err := base64.StdEncoding.DecodeString(strings.TrimSpace(testRedPNG))
	if err != nil {
		t.Fatalf("test fixture not valid base64: %v", err)
	}
	if err := os.WriteFile(imgPath, png, 0o644); err != nil {
		t.Fatal(err)
	}

	p := startCBProbe(t, bin)
	p.writeLine(userMessage("Use the Read tool on the file " + imgPath +
		" and tell me the dominant color of the image. One word only."))
	p.collectUntilResult(120*time.Second, nil)

	joined := strings.ToLower(strings.Join(p.assistantTexts(), " "))
	if !strings.Contains(joined, "red") && !strings.Contains(joined, "pink") {
		t.Errorf("image not perceived via path hint; answer=%q", joined)
	}
	if res := p.resultEvent(); res != nil {
		if isErr, _ := res["is_error"].(bool); isErr {
			t.Errorf("image turn errored: %v", res["result"])
		}
	}
}

// testRedPNG is a 64x64 solid red PNG (8x8 fixtures are rejected by CB's
// image reader as degenerate).
const testRedPNG = `iVBORw0KGgoAAAANSUhEUgAAAEAAAABACAIAAAAlC+aJAAAAb0lEQVR4nO3PAQkAAAyEwO9feoshgnABdLep8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3IPanc8OLDQitxAAAAAElFTkSuQmCC`

// ---------------------------------------------------------------------------
// Probe 6 · file on disk is read via the Read tool path hint.
// ---------------------------------------------------------------------------

func TestIntegrationFilePathHintReadable(t *testing.T) {
	bin := requireRealCLI(t)
	p := startCBProbe(t, bin)
	token := fmt.Sprintf("CCB-FILE-TOKEN-%d", time.Now().UnixNano())
	dir := p.cmd.Dir
	fpath := filepath.Join(dir, "probe-file.txt")
	if err := os.WriteFile(fpath, []byte("The secret token is "+token+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.writeLine(userMessage(fmt.Sprintf("Read the file %s and tell me the secret token inside it. Reply with the token only.", fpath)))
	p.collectUntilResult(120*time.Second, autoRespondAllow(p))

	if !anyContains(p.assistantTexts(), token) {
		t.Errorf("agent did not report the file token; texts=%v", p.assistantTexts())
	}
}

// ---------------------------------------------------------------------------
// Probe 7 · adapter-level integration: newSession against the real CLI.
// Exercises the adapter's own spawn/read/write paths end to end.
// ---------------------------------------------------------------------------

func TestIntegrationAdapterSessionEndToEnd(t *testing.T) {
	bin := requireRealCLI(t)
	s, err := newSession(testContext(t), sessionOpts{
		workDir:   t.TempDir(),
		cliBin:    bin,
		sessionID: "",
		mode:      "default",
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	// NOTE: in --print mode CB emits system/init only after the first user
	// message arrives — so Send FIRST, then read events. The init event
	// still carries and stores the real session_id.
	if err := s.Send("Reply with exactly: ADAPTER-OK", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.After(90 * time.Second)
	var gotText string
	var gotResult bool
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("events closed before result")
			}
			switch ev.Type {
			case core.EventText:
				if strings.Contains(ev.Content, "ADAPTER-OK") {
					gotText = ev.Content
				}
			case core.EventResult:
				if ev.Done {
					gotResult = true
				}
			}
			if gotText != "" && gotResult {
				if s.CurrentSessionID() == "" {
					t.Fatal("turn completed but CurrentSessionID never populated")
				}
				return
			}
		case <-deadline:
			t.Fatalf("turn did not complete; text=%q result=%v", gotText, gotResult)
		}
	}
}

// Probe 5 · AskUserQuestion must arrive as a structured permission request so
// messaging platforms can render option cards. Requires the initialize
// capability: stream-json + --print disables interactive tools by default.
func TestIntegrationAskUserQuestionCapability(t *testing.T) {
	bin := requireRealCLI(t)
	s, err := newSession(testContext(t), sessionOpts{
		cliBin:  bin,
		workDir: t.TempDir(),
		mode:    "bypassPermissions",
		model:   "hy4.1-flash",
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Send("Call the AskUserQuestion tool right now with one question: pick A or B (header Test).", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	answered := false
	deadline := time.After(90 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("events channel closed before question")
			}
			if ev.Type == core.EventPermissionRequest && ev.ToolName == "AskUserQuestion" {
				qs, _ := ev.ToolInputRaw["questions"].([]any)
				if len(qs) == 0 {
					t.Fatalf("AskUserQuestion permission request missing questions: %v", ev.ToolInputRaw)
				}
				q0, _ := qs[0].(map[string]any)
				question, _ := q0["question"].(string)
				opts, _ := q0["options"].([]any)
				if len(opts) == 0 {
					t.Fatalf("question has no options: %v", q0)
				}
				opt0, _ := opts[0].(map[string]any)
				label, _ := opt0["label"].(string)
				updated := make(map[string]any, len(ev.ToolInputRaw))
				for k, v := range ev.ToolInputRaw {
					updated[k] = v
				}
				updated["answers"] = map[string]any{question: label}
				if err := s.RespondPermission(ev.RequestID, core.PermissionResult{
					Behavior:     "allow",
					UpdatedInput: updated,
				}); err != nil {
					t.Fatalf("RespondPermission: %v", err)
				}
				answered = true
			}
			if answered && ev.Type == core.EventResult && ev.Done {
				return
			}
		case <-deadline:
			t.Fatalf("AskUserQuestion did not complete (answered=%v)", answered)
		}
	}
}

func userMessage(text string) map[string]any {
	return map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": text},
	}
}

func anyContains(list []string, needle string) bool {
	for _, s := range list {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
