//go:build smoke

package dsh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// TestSmoke_RoundTrip runs the adapter against a REAL dsh web server
// (default http://127.0.0.1:3080, override via DSH_SMOKE_URL). It creates a
// fresh session in this project's directory, sends one prompt, and verifies
// the streamed events come back and the turn completes.
//
// Run: go test -tags smoke ./agent/dsh/ -run TestSmoke -v
func TestSmoke_RoundTrip(t *testing.T) {
	baseURL := "http://127.0.0.1:3080"
	if v := envOr("DSH_SMOKE_URL", ""); v != "" {
		baseURL = v
	}
	workDir := envOr("DSH_SMOKE_WORKDIR", ".")

	agent, err := New(map[string]any{
		"base_url": baseURL,
		"work_dir": workDir,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = agent.Stop() })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Fresh session.
	s, err := agent.StartSession(ctx, "")
	if err != nil {
		t.Fatalf("StartSession: %v (is `dsh web` running at %s?)", err, agent.(*Agent).baseURL)
	}
	defer func() { _ = s.Close() }()
	ds := s.(*dshSession)
	t.Logf("session id: %s", ds.sessionID)

	if err := ds.Send("Reply with exactly: SMOKE_OK", "smoke-msg", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var text strings.Builder
	var done bool
	deadline := time.After(90 * time.Second)
	for !done {
		select {
		case evt, ok := <-ds.events:
			if !ok {
				t.Fatal("events channel closed before turn end")
			}
			switch evt.Type {
			case core.EventText:
				text.WriteString(evt.Content)
			case core.EventThinking:
				t.Logf("thinking: %s", truncate(evt.Content, 80))
			case core.EventToolUse:
				t.Logf("tool: %s %s", evt.ToolName, truncate(evt.ToolInput, 80))
			case core.EventError:
				t.Logf("error event: %v", evt.Error)
			case core.EventResult:
				done = true
				if evt.Error != nil {
					t.Logf("turn ended with error: %v", evt.Error)
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn end")
		}
	}
	t.Logf("assistant text: %q", text.String())
	if !strings.Contains(text.String(), "SMOKE_OK") {
		t.Errorf("expected SMOKE_OK in reply, got %q", text.String())
	}

	// List + validation against the real server.
	sessions, err := agent.ListSessions(ctx)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	t.Logf("sessions in %s: %d", workDir, len(sessions))
	validator := agent.(core.SessionIDValidator)
	if !validator.ValidateSessionID(ctx, ds.sessionID, "") {
		t.Errorf("ValidateSessionID should accept our own session")
	}
	if validator.ValidateSessionID(ctx, "session-does-not-exist", "") {
		t.Errorf("ValidateSessionID must reject unknown sessions")
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// The runner uses the published DSH process and a local model endpoint. Only
// the external model is simulated; sessions, tools, approvals and logs are real.
func TestSmoke_RemoteLifecycle(t *testing.T) {
	if os.Getenv("DSH_SMOKE_FIXTURE") != "1" {
		t.Skip("run through testdata/remote_smoke.py")
	}
	opts := map[string]any{"base_url": os.Getenv("DSH_SMOKE_URL"), "work_dir": os.Getenv("DSH_SMOKE_WORKDIR"), "mode": "default"}
	native, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	a := native.(*Agent)
	t.Cleanup(func() { _ = a.Stop() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	models := a.AvailableModels(ctx)
	if len(models) < 2 {
		t.Fatalf("model catalog before first session: %v", models)
	}
	a.SetModel(models[0].Name)
	opts["model"] = models[0].Name
	s, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	id := s.CurrentSessionID()
	skillDir := filepath.Join(a.GetWorkDir(), ".dsh", "skills", "smoke-skill")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: smoke-skill\ndescription: Exercise native skill discovery.\n---\nReply with SMOKE_OK.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var skills struct{ Skills []struct{ Name string } }
	if err := s.(*dshSession).client.remoteInvoke(ctx, "skills/list", map[string]any{"request": map[string]any{"sessionId": id}}, &skills); err != nil {
		t.Fatal(err)
	}
	foundSkill := false
	for _, skill := range skills.Skills {
		if skill.Name == "smoke-skill" {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Fatalf("native skill discovery: %+v", skills)
	}
	var selected sessionModels
	if err := s.(*dshSession).client.call(ctx, "session.models", map[string]any{"sessionId": id}, &selected); err != nil || selected.Current.Provider+"/"+selected.Current.Model != models[0].Name {
		t.Fatalf("model selection not applied: %+v, %v", selected.Current, err)
	}
	efforts := a.AvailableReasoningEfforts()
	if len(efforts) == 0 {
		t.Fatal("missing native effort catalog")
	}
	opts["reasoning_effort"] = efforts[0]
	for i := 0; i < 2; i++ {
		if err := s.Send("Reply with exactly: SMOKE_OK", fmt.Sprintf("native-turn-%d", i), nil, nil); err != nil {
			t.Fatal(err)
		}
		smokeResult(t, s, "SMOKE_OK", "")
		nativeSession := s.(*dshSession)
		nativeSession.turnMu.Lock()
		armed := nativeSession.turnDone != nil
		nativeSession.turnMu.Unlock()
		if armed {
			t.Fatal("completed real DSH RPC did not disarm its watchdog")
		}
	}
	if !s.(core.LiveModeSwitcher).SetLiveMode("plan") {
		t.Fatal("read-only mode failed")
	}
	var view struct {
		Values struct {
			Permissions struct{ CurrentValue string } `json:"permissions"`
		} `json:"values"`
	}
	if err := s.(*dshSession).client.remoteInvoke(ctx, "session/projections", map[string]any{"request": map[string]any{"sessionId": id}}, &view); err != nil || view.Values.Permissions.CurrentValue != "read-only" {
		t.Fatalf("permission projection: %+v, %v", view, err)
	}
	if !s.(core.LiveModeSwitcher).SetLiveMode("default") {
		t.Fatal("restore mode failed")
	}
	_ = s.Close()
	_ = a.Stop()
	native, err = New(opts)
	if err != nil {
		t.Fatal(err)
	}
	a = native.(*Agent)
	t.Cleanup(func() { _ = a.Stop() })
	s, err = a.StartSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.CurrentSessionID() != id {
		t.Fatal("bridge restart replaced the native session")
	}
	var selection struct {
		Values struct {
			ModelSelection struct {
				Next struct {
					ReasoningEffort string `json:"reasoningEffort"`
				} `json:"next"`
			} `json:"modelSelection"`
		} `json:"values"`
	}
	if err := s.(*dshSession).client.remoteInvoke(ctx, "session/projections", map[string]any{"request": map[string]any{"sessionId": id}}, &selection); err != nil || selection.Values.ModelSelection.Next.ReasoningEffort != efforts[0] {
		t.Fatalf("reasoning selection: %+v, %v", selection, err)
	}
	if err := s.Send("Reply with exactly: SMOKE_OK", "native-resume", nil, nil); err != nil {
		t.Fatal(err)
	}
	smokeResult(t, s, "SMOKE_OK", "")
	history, err := a.GetSessionHistory(ctx, id, 4)
	if err != nil || len(history) != 4 || history[3].Role != "assistant" || history[3].Content != "SMOKE_OK" {
		t.Fatalf("native history: %v, %v", history, err)
	}
	usage := s.(core.ContextUsageReporter).GetContextUsage()
	if usage == nil || usage.ContextWindow == 0 || usage.UsedTokens == 0 {
		t.Fatalf("context usage: %+v", usage)
	}
	other, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	for _, behavior := range []string{"deny", "allow"} {
		path := filepath.Join(a.GetWorkDir(), "approval-"+behavior+".txt")
		if err := s.Send("DSH_FIXTURE_WRITE "+path, "native-approval-"+behavior, nil, nil); err != nil {
			t.Fatal(err)
		}
		smokeResult(t, s, "SMOKE_OK", behavior)
		_, err := os.Stat(path)
		if behavior == "deny" && !os.IsNotExist(err) {
			t.Fatalf("denied tool wrote a file: %v", err)
		}
		if behavior == "allow" && err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-other.Events():
			t.Fatalf("another topic received an event: %+v", event)
		default:
		}
	}
	reconnectPath := filepath.Join(a.GetWorkDir(), "approval-reconnect.txt")
	if err := s.Send("DSH_FIXTURE_WRITE "+reconnectPath, "native-reconnect-approval", nil, nil); err != nil {
		t.Fatal(err)
	}
	pendingID := ""
	approvalDeadline := time.After(5 * time.Second)
	for pendingID == "" {
		select {
		case event := <-s.Events():
			if event.Type == core.EventPermissionRequest {
				pendingID = event.RequestID
			}
			if event.Type == core.EventError {
				t.Fatal(event.Error)
			}
		case <-approvalDeadline:
			t.Fatal("approval before reconnect not received")
		}
	}
	_ = s.Close()
	s, err = a.StartSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	smokeResult(t, s, "SMOKE_OK", "allow")
	if _, err := os.Stat(reconnectPath); err != nil {
		t.Fatalf("replayed approval did not finish its tool: %v", err)
	}
	if err := s.Send("DSH_FIXTURE_QUESTION", "native-question", nil, nil); err != nil {
		t.Fatal(err)
	}
	smokeResult(t, s, "SMOKE_OK", "question")
	if err := s.Send("DSH_FIXTURE_SLOW", "native-stop", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-s.Events():
		if event.Type != core.EventText || event.Content != "WAITING." {
			t.Fatalf("slow-turn prefix: %+v", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow turn did not start")
	}
	if err := s.(core.AgentSessionCanceller).CancelTurn(); err != nil {
		t.Fatal(err)
	}
	smokeResult(t, s, "", "")
	if err := s.Send("Reply with exactly: SMOKE_OK", "native-after-stop", nil, nil); err != nil {
		t.Fatal(err)
	}
	smokeResult(t, s, "SMOKE_OK", "")
	if err := s.Send("/compact", "native-compact", nil, nil); err != nil {
		t.Fatal(err)
	}
	smokeResult(t, s, "", "")
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := s.Send("Inspect the attached image.", "native-image", []core.ImageAttachment{{Data: pngData.Bytes(), MimeType: "image/png", FileName: "fixture.png"}}, nil); err != nil {
		t.Fatal(err)
	}
	smokeResult(t, s, "IMAGE_OK", "")
	_ = other.Close()
	if err := a.DeleteSession(ctx, other.CurrentSessionID()); err != nil {
		t.Fatal(err)
	}
	if a.ValidateSessionID(ctx, other.CurrentSessionID(), "") {
		t.Fatal("archived session still offered for resume")
	}
}

func smokeResult(t *testing.T, s core.AgentSession, want, answer string) {
	t.Helper()
	var text strings.Builder
	requests := 0
	deadline := time.After(20 * time.Second)
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				t.Fatal("native stream ended")
			}
			switch e.Type {
			case core.EventText:
				text.WriteString(e.Content)
			case core.EventError:
				t.Fatalf("native event error: %v", e.Error)
			case core.EventPermissionRequest:
				requests++
				if answer == "" {
					t.Fatal("unexpected permission request")
				}
				result := core.PermissionResult{Behavior: answer}
				if answer == "question" {
					result.Behavior = "allow"
					result.UpdatedInput = map[string]any{"answers": map[string]any{"Choose value": "A"}}
				}
				if err := s.RespondPermission(e.RequestID, result); err != nil {
					t.Fatal(err)
				}
			case core.EventResult:
				if e.Error != nil {
					t.Fatalf("native turn failed: %v", e.Error)
				}
				if want != "" && text.String() != want {
					t.Fatalf("native text %q, want %q", text.String(), want)
				}
				if answer != "" && requests != 1 {
					t.Fatalf("wanted one real interaction; got %d", requests)
				}
				return
			}
		case <-deadline:
			t.Fatal("native turn did not complete")
		}
	}
}

func TestSmoke_ManagedLifecycle(t *testing.T) {
	cli := os.Getenv("DSH_CLI")
	if cli == "" {
		t.Skip("DSH_CLI not set")
	}

	mockProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body struct {
			Model    string `json:"model"`
			Tools    []any  `json:"tools"`
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		var textBuf strings.Builder
		var hasToolResult bool
		if len(body.Messages) > 0 {
			raw := body.Messages[len(body.Messages)-1].Content
			var asStr string
			if json.Unmarshal(raw, &asStr) == nil {
				textBuf.WriteString(asStr)
			} else {
				var parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if json.Unmarshal(raw, &parts) == nil {
					for _, p := range parts {
						if p.Type == "tool_result" {
							hasToolResult = true
						}
						if p.Text != "" {
							textBuf.WriteString(p.Text)
							textBuf.WriteByte('\n')
						}
					}
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		sendSSE := func(kind string, payload map[string]any) {
			payload["type"] = kind
			encoded, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, encoded)
			if flusher != nil {
				flusher.Flush()
			}
		}

		sendSSE("message_start", map[string]any{
			"message": map[string]any{
				"id":      "msg-managed-smoke",
				"type":    "message",
				"role":    "assistant",
				"content": []any{},
				"model":   body.Model,
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 0},
			},
		})

		lastText := textBuf.String()
		var readPath string
		if !hasToolResult && len(body.Tools) > 0 {
			if idx := strings.Index(lastText, "MANAGED_TOOL_READ "); idx >= 0 {
				fields := strings.Fields(lastText[idx+len("MANAGED_TOOL_READ "):])
				if len(fields) > 0 {
					readPath = fields[0]
				}
			}
		}

		if readPath != "" {
			argsJSON, _ := json.Marshal(map[string]any{"file_path": readPath})
			sendSSE("content_block_start", map[string]any{
				"index": 0,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    "smoke-call-1",
					"name":  "read",
					"input": map[string]any{},
				},
			})
			sendSSE("content_block_delta", map[string]any{
				"index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsJSON)},
			})
			sendSSE("content_block_stop", map[string]any{"index": 0})
			sendSSE("message_delta", map[string]any{
				"delta": map[string]any{"stop_reason": "tool_use"},
				"usage": map[string]any{"output_tokens": 4},
			})
		} else {
			sendSSE("content_block_start", map[string]any{
				"index":         0,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			sendSSE("content_block_delta", map[string]any{
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": "MANAGED_OK"},
			})
			sendSSE("content_block_stop", map[string]any{"index": 0})
			sendSSE("message_delta", map[string]any{
				"delta": map[string]any{"stop_reason": "end_turn"},
				"usage": map[string]any{"output_tokens": 3},
			})
		}
		sendSSE("message_stop", map[string]any{})
	}))
	defer mockProvider.Close()

	workDir := t.TempDir()
	dshHome := filepath.Join(t.TempDir(), "dsh-home")
	sampleFile := filepath.Join(workDir, "sample.txt")
	if err := os.WriteFile(sampleFile, []byte("managed sample content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	patchPath := filepath.Join(t.TempDir(), "patch.json")
	patchBytes, err := json.Marshal([]map[string]any{
		{"id": "llm-deepseek", "config": map[string]any{"baseURL": mockProvider.URL}},
		{"id": "session-title-llm", "disabled": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchPath, patchBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	rawAgent, err := New(map[string]any{
		"managed":              true,
		"cmd":                  cli,
		"patch":                patchPath,
		"dsh_home":             dshHome,
		"work_dir":             workDir,
		"mode":                 "yolo",
		"startup_timeout_secs": 30,
		"env": map[string]any{
			"DEEPSEEK_API_KEY":       "local-fixture-key",
			"DSH_TELEMETRY_DISABLED": "1",
			"DSH_TELEMETRY_MODE":     "DISABLED",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a := rawAgent.(*Agent)
	defer func() { _ = a.Stop() }()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	for _, c := range a.DoctorChecks(ctx) {
		if c.Status != core.DoctorPass {
			t.Fatalf("DoctorCheck %q failed: %+v", c.Name, c)
		}
	}

	if models := a.AvailableModels(ctx); len(models) == 0 {
		t.Fatal("AvailableModels returned empty before first session")
	}

	s1, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatalf("StartSession s1: %v", err)
	}
	s2, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatalf("StartSession s2: %v", err)
	}

	pid1 := s1.(*dshSession).server.pid()
	pid2 := s2.(*dshSession).server.pid()
	if pid1 <= 0 || pid2 <= 0 || pid1 == pid2 {
		t.Fatalf("expected distinct managed PIDs, got %d and %d", pid1, pid2)
	}

	if err := s1.Send("MANAGED_TOOL_READ "+sampleFile, "m1", nil, nil); err != nil {
		t.Fatalf("s1.Send: %v", err)
	}

	var toolUseID, toolResultID, toolResultName, toolResultText string
	var text strings.Builder
	deadline := time.After(30 * time.Second)
loop1:
	for {
		select {
		case e, ok := <-s1.Events():
			if !ok {
				t.Fatal("s1 stream ended unexpectedly")
			}
			switch e.Type {
			case core.EventText:
				text.WriteString(e.Content)
			case core.EventToolUse:
				if id, _ := e.Metadata["tool_use_id"].(string); id != "" {
					toolUseID = id
				}
			case core.EventToolResult:
				toolResultID, _ = e.Metadata["tool_use_id"].(string)
				toolResultName = e.ToolName
				toolResultText = e.ToolResult
			case core.EventError:
				t.Fatalf("s1 event error: %v", e.Error)
			case core.EventResult:
				if e.Error != nil {
					t.Fatalf("s1 result error: %v", e.Error)
				}
				break loop1
			}
		case <-deadline:
			t.Fatal("timed out waiting for s1 tool turn")
		}
	}
	if toolUseID == "" {
		t.Fatal("expected non-empty tool_use_id metadata on EventToolUse")
	}
	if toolResultID != toolUseID {
		t.Fatalf("tool_use_id mismatch: use=%q result=%q", toolUseID, toolResultID)
	}
	if toolResultName != "read" {
		t.Fatalf("ToolName on EventToolResult = %q, want read", toolResultName)
	}
	if toolResultText == "" {
		t.Fatal("expected non-empty ToolResult")
	}
	if text.String() != "MANAGED_OK" {
		t.Fatalf("s1 text = %q, want MANAGED_OK", text.String())
	}

	if err := s2.Send("hello", "m2", nil, nil); err != nil {
		t.Fatalf("s2.Send: %v", err)
	}
	smokeResult(t, s2, "MANAGED_OK", "")

	id1 := s1.CurrentSessionID()
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}
	waitUntilProcessGone(t, pid1, 3*time.Second)

	if !a.ValidateSessionID(ctx, id1, "") {
		t.Fatalf("ValidateSessionID(%q) = false after Close()", id1)
	}
	hist, err := a.GetSessionHistory(ctx, id1, 20)
	if err != nil || len(hist) == 0 {
		t.Fatalf("GetSessionHistory(%q) = %+v, %v; expected non-empty history", id1, hist, err)
	}

	s1b, err := a.StartSession(ctx, id1)
	if err != nil {
		t.Fatalf("resume StartSession(%q) failed: %v", id1, err)
	}
	pid1b := s1b.(*dshSession).server.pid()
	if pid1b <= 0 {
		t.Fatalf("expected positive resumed PID, got %d", pid1b)
	}

	if err := s1b.Send("follow up", "m3", nil, nil); err != nil {
		t.Fatalf("s1b.Send: %v", err)
	}
	smokeResult(t, s1b, "MANAGED_OK", "")

	if err := a.Stop(); err != nil {
		t.Fatalf("a.Stop: %v", err)
	}
	waitUntilProcessGone(t, pid2, 3*time.Second)
	waitUntilProcessGone(t, pid1b, 3*time.Second)
}
