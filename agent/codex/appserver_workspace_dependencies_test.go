package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAppServerSession_WorkspaceDependenciesRegistration(t *testing.T) {
	for _, tc := range []struct {
		name, resumeID, url string
		enabled, wantTool   bool
	}{
		{name: "enabled", url: " STDIO:// ", enabled: true, wantTool: true},
		{name: "resume omits tool definition", resumeID: "thread-1", enabled: true},
		{name: "disabled by default"},
		{name: "listener cannot register the tool", url: "ws://127.0.0.1:9000", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTransportTestSession(t)
			s.url = tc.url
			s.workspaceDependencies.Enabled = tc.enabled
			s.pending = make(map[int64]chan rpcResponseEnvelope)
			var gotMethod string
			var gotTools []map[string]any
			s.stdin = transportTestWriter(func(p []byte) (int, error) {
				var request struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
					Params struct {
						DynamicTools []map[string]any `json:"dynamicTools"`
					} `json:"params"`
				}
				if err := json.Unmarshal(p, &request); err != nil {
					return 0, err
				}
				gotMethod = request.Method
				gotTools = request.Params.DynamicTools
				s.handleResponse(rpcResponseEnvelope{ID: request.ID, Result: json.RawMessage(`{"thread":{"id":"thread-1"}}`)})
				return len(p), nil
			})
			if err := s.ensureThread(tc.resumeID); err != nil {
				t.Fatal(err)
			}
			wantMethod := "thread/start"
			if tc.resumeID != "" {
				wantMethod = "thread/resume"
			}
			if gotMethod != wantMethod {
				t.Fatalf("method = %q, want %q", gotMethod, wantMethod)
			}
			if tc.wantTool {
				if len(gotTools) != 1 || gotTools[0]["name"] != workspaceDependenciesToolName {
					t.Fatalf("unexpected tool definitions: %v", gotTools)
				}
			} else if gotTools != nil {
				t.Fatalf("unexpected tool definitions: %v", gotTools)
			}
		})
	}
}

func TestAppServerSession_WorkspaceDependenciesCall(t *testing.T) {
	fixture := writeTestWorkspaceDependenciesRuntime(t)
	for _, tc := range []struct {
		name, url string
		disable   bool
		overrides map[string]any
		want      bool
	}{
		{name: "valid", want: true},
		{name: "desktop namespace on resumed thread", overrides: map[string]any{"namespace": "codex_app"}, want: true},
		{name: "unknown namespace", overrides: map[string]any{"namespace": "other"}},
		{name: "whitespace namespace", overrides: map[string]any{"namespace": " "}},
		{name: "unknown tool", overrides: map[string]any{"tool": "another_tool"}},
		{name: "foreign thread", overrides: map[string]any{"threadId": "other-thread"}},
		{name: "foreign turn", overrides: map[string]any{"turnId": "other-turn"}},
		{name: "missing thread", overrides: map[string]any{"threadId": ""}},
		{name: "missing turn", overrides: map[string]any{"turnId": ""}},
		{name: "missing call ID", overrides: map[string]any{"callId": ""}},
		{name: "null arguments", overrides: map[string]any{"arguments": nil}},
		{name: "array arguments", overrides: map[string]any{"arguments": []any{}}},
		{name: "nonempty arguments", overrides: map[string]any{"arguments": map[string]any{"unexpected": true}}},
		{name: "listener", url: "ws://127.0.0.1:9000"},
		{name: "disabled", disable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, replies := newWorkspaceLookupTestSession(t)
			s.url = tc.url
			s.workspaceDependencies = workspaceDependenciesConfig{Enabled: !tc.disable, RuntimeRoot: fixture}
			params := map[string]any{
				"threadId": "thread-1", "turnId": "turn-1", "callId": "call-1",
				"tool": workspaceDependenciesToolName, "arguments": map[string]any{},
			}
			for key, value := range tc.overrides {
				params[key] = value
			}
			s.handleServerRequest(serverRequestProbe(t, `"request-1"`, "item/tool/call", params))
			reply := awaitWorkspaceLookupReply(t, replies)
			if reply.Result.Success != tc.want {
				t.Fatalf("success = %v, want %v (%+v)", reply.Result.Success, tc.want, reply)
			}
			if tc.want && !strings.Contains(reply.text(), "node_modules") {
				t.Fatalf("expected runtime paths in result: %v", reply)
			}
		})
	}
}

func TestAppServerSession_WorkspaceDependenciesLocalOnlyConfig(t *testing.T) {
	for _, opts := range []map[string]any{
		{"backend": "exec", "workspace_dependencies": true},
		{"backend": "app_server", "app_server_url": "ws://127.0.0.1:9000", "workspace_dependencies": true},
	} {
		if _, err := New(opts); err == nil || !strings.Contains(err.Error(), "local stdio") {
			t.Fatalf("New(%v) error = %v, want local stdio requirement", opts, err)
		}
	}
}

func TestAppServerSession_WorkspaceDependenciesSlowLookup(t *testing.T) {
	s, replies := newWorkspaceLookupTestSession(t)
	params := appServerDynamicToolCallParams{ThreadID: "thread-1", TurnID: "turn-1"}
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	load := func(string) (string, error) {
		close(started)
		<-release
		return "test result", nil
	}
	s.startWorkspaceLookup(json.RawMessage(`"first"`), params, load, 50*time.Millisecond)
	awaitTransportTest(t, started)

	reply := awaitWorkspaceLookupReply(t, replies)
	if reply.ID != "first" || reply.Result.Success || !strings.Contains(reply.text(), "timed out") {
		t.Fatalf("unexpected timeout result: %+v", reply)
	}
	// Timeouts must not free the I/O worker slot while the call is still blocked.
	s.startWorkspaceLookup(json.RawMessage(`"second"`), params, load, time.Second)
	reply = awaitWorkspaceLookupReply(t, replies)
	if reply.ID != "second" || reply.Result.Success || !strings.Contains(reply.text(), "already in progress") {
		t.Fatalf("unexpected concurrent result: %+v", reply)
	}
}

func TestAppServerSession_WorkspaceDependenciesRejectsResultAfterTurnEnds(t *testing.T) {
	s, replies := newWorkspaceLookupTestSession(t)
	params := appServerDynamicToolCallParams{ThreadID: "thread-1", TurnID: "turn-1"}
	s.startWorkspaceLookup(json.RawMessage(`"first"`), params, func(string) (string, error) {
		s.completeTurn()
		return "result for completed turn", nil
	}, time.Second)
	reply := awaitWorkspaceLookupReply(t, replies)
	if reply.Result.Success || !strings.Contains(reply.text(), "inactive turn") {
		t.Fatalf("unexpected inactive-turn result: %+v", reply)
	}
}

// The real CLI talks to a local Responses fixture that requests the dynamic tool once.
func TestAppServerSession_RealCodexWorkspaceDependencies(t *testing.T) {
	bin, root := os.Getenv("CC_CODEX_INTEGRATION_BIN"), os.Getenv("CC_CONNECT_CODEX_RUNTIME_SMOKE")
	if bin == "" || root == "" {
		t.Skip("set CC_CODEX_INTEGRATION_BIN and CC_CONNECT_CODEX_RUNTIME_SMOKE to verify real CLI and runtime")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
			Input []struct {
				Type   string          `json:"type"`
				CallID string          `json:"call_id"`
				Output json.RawMessage `json:"output"`
			} `json:"input"`
			Tools []struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"tools"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "expected a Responses request", http.StatusBadRequest)
			return
		}
		for _, item := range request.Input {
			if item.Type == "function_call_output" && item.CallID == "call_workspace" {
				result <- string(item.Output)
				// The result has been observed. The test does not need another model response.
				http.Error(w, "finished workspace runtime test", http.StatusBadRequest)
				return
			}
		}

		var names []string
		for _, tool := range request.Tools {
			names = append(names, tool.Type+":"+tool.Name)
			if tool.Name == workspaceDependenciesToolName {
				writeWorkspaceLookupSmokeResponse(w, request.Model, "")
				return
			}
			for _, nested := range tool.Tools {
				names = append(names, tool.Name+"."+nested.Name)
				if nested.Name == workspaceDependenciesToolName {
					writeWorkspaceLookupSmokeResponse(w, request.Model, tool.Name)
					return
				}
			}
		}
		result <- fmt.Sprintf("workspace dependency tool is missing from the model request; model %s, %d input items, %d tools: %v", request.Model, len(request.Input), len(request.Tools), names)
		http.Error(w, "workspace tool missing", http.StatusBadRequest)
	}))
	defer server.Close()

	dir := t.TempDir()
	cmd := []string{bin, "-c", `model_provider="workspace_test"`, "-c", `model_providers.workspace_test.name="Local workspace test"`,
		"-c", fmt.Sprintf("model_providers.workspace_test.base_url=%q", server.URL+"/v1"),
		"-c", `model_providers.workspace_test.wire_api="responses"`, "-c", "model_providers.workspace_test.requires_openai_auth=false",
		"-c", "model_providers.workspace_test.request_max_retries=0", "-c", "model_providers.workspace_test.stream_max_retries=0"}
	a, err := New(map[string]any{
		"backend": "app_server", "cmd": cmd, "work_dir": dir, "model": "gpt-5.4",
		"codex_home": t.TempDir(), "workspace_dependencies": true, "workspace_dependencies_runtime": root,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := a.StartSession(ctx, "")
	if err != nil {
		t.Fatalf("start a real CLI thread with the workspace tool: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Send("Find the bundled runtime", "probe", nil, nil); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case output := <-result:
			if !strings.Contains(output, "Runtime validation: manifest and required paths verified") || !strings.Contains(output, "node_modules") {
				t.Fatalf("unexpected real CLI tool output: %s", output)
			}
			return
		case event := <-s.Events():
			if event.Type == core.EventError && len(result) == 0 {
				t.Fatalf("Codex failed before returning the tool output: %+v", event)
			}
		case <-ctx.Done():
			t.Fatal("real CLI did not return the tool output to the local model")
		}
	}
}

func writeWorkspaceLookupSmokeResponse(w http.ResponseWriter, model, namespace string) {
	w.Header().Set("Content-Type", "text/event-stream")
	item := map[string]any{
		"type": "function_call", "id": "fc_workspace", "call_id": "call_workspace",
		"name": workspaceDependenciesToolName, "arguments": "{}", "status": "completed",
	}
	if namespace != "" {
		item["namespace"] = namespace
	}
	response := func(status string, output []map[string]any) map[string]any {
		return map[string]any{"id": "resp_workspace", "object": "response", "model": model, "status": status, "output": output}
	}
	events := []map[string]any{
		{"type": "response.created", "response": response("in_progress", []map[string]any{})},
		{"type": "response.output_item.added", "output_index": 0, "item": item},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": response("completed", []map[string]any{item})},
	}
	for _, event := range events {
		payload, err := json.Marshal(event)
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
			return
		}
	}
}

type workspaceLookupTestReply struct {
	ID     string `json:"id"`
	Result struct {
		Success      bool `json:"success"`
		ContentItems []struct {
			Text string `json:"text"`
		} `json:"contentItems"`
	} `json:"result"`
}

func (r workspaceLookupTestReply) text() string {
	if len(r.Result.ContentItems) == 0 {
		return ""
	}
	return r.Result.ContentItems[0].Text
}

func newWorkspaceLookupTestSession(t *testing.T) (*appServerSession, <-chan workspaceLookupTestReply) {
	t.Helper()
	s := newTransportTestSession(t)
	replies := make(chan workspaceLookupTestReply, 2)
	s.stdin = transportTestWriter(func(p []byte) (int, error) {
		var reply workspaceLookupTestReply
		if err := json.Unmarshal(p, &reply); err != nil {
			return 0, err
		}
		replies <- reply
		return len(p), nil
	})
	return s, replies
}

func awaitWorkspaceLookupReply(t *testing.T, replies <-chan workspaceLookupTestReply) workspaceLookupTestReply {
	t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-time.After(5 * time.Second):
		t.Fatal("app-server did not respond")
		return workspaceLookupTestReply{}
	}
}
