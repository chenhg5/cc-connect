package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type v2RecordedCall struct {
	method string
	path   string
	query  string
	body   map[string]any
}

type fakeV2Server struct {
	t  *testing.T
	ts *httptest.Server

	mu         sync.Mutex
	calls      []v2RecordedCall
	createID   string
	messages   []map[string]any
	pages      map[string][]map[string]any
	pageNext   map[string]string
	waitBlock  chan struct{}
	waitStatus int
	formStatus int

	subscribersMu sync.Mutex
	subscribers   []chan string
	shutdownOnce  sync.Once
}

func newFakeV2Server(t *testing.T) *fakeV2Server {
	t.Helper()
	f := &fakeV2Server{
		t:          t,
		createID:   "ses_v2",
		waitBlock:  make(chan struct{}, 8),
		formStatus: http.StatusOK,
		pages:      map[string][]map[string]any{},
		pageNext:   map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", f.handleSessions)
	mux.HandleFunc("/api/session/", f.handleSession)
	mux.HandleFunc("/api/experimental/session/", f.handleExperimental)
	mux.HandleFunc("/api/event", f.handleEvents)
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.shutdown)
	return f
}

func (f *fakeV2Server) srv() *opencodeServer {
	return &opencodeServer{baseURL: f.ts.URL, password: "test-password"}
}

func (f *fakeV2Server) record(r *http.Request, body map[string]any) {
	f.mu.Lock()
	f.calls = append(f.calls, v2RecordedCall{
		method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: body,
	})
	f.mu.Unlock()
}

func decodeBody(r *http.Request) map[string]any {
	if r.Body == nil {
		return nil
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	return body
}

func (f *fakeV2Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		f.record(r, nil)
		writeJSONResponse(w, map[string]any{"data": []map[string]any{}})
		return
	}
	body := decodeBody(r)
	f.record(r, body)
	writeJSONResponse(w, map[string]any{"data": map[string]any{"id": f.createID}})
}

func (f *fakeV2Server) handleSession(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/session/")
	parts := strings.Split(rest, "/")
	sid := parts[0]
	body := decodeBody(r)
	f.record(r, body)

	if len(parts) == 1 {
		writeJSONResponse(w, map[string]any{"data": map[string]any{"id": sid}})
		return
	}
	switch parts[1] {
	case "message":
		cursor := r.URL.Query().Get("cursor")
		f.mu.Lock()
		msgs := append([]map[string]any(nil), f.messages...)
		if page, ok := f.pages[cursor]; ok {
			msgs = append([]map[string]any(nil), page...)
		}
		next := f.pageNext[cursor]
		f.mu.Unlock()
		if msgs == nil {
			msgs = []map[string]any{}
		}
		var nextValue any
		if next != "" {
			nextValue = next
		}
		writeJSONResponse(w, map[string]any{"data": msgs, "cursor": map[string]any{"next": nextValue}})
	case "prompt", "agent", "model":
		writeJSONResponse(w, map[string]any{"data": map[string]any{}})
	case "compact", "interrupt":
		writeJSONResponse(w, map[string]any{"data": map[string]any{}})
	case "permission":
		writeJSONResponse(w, map[string]any{"data": map[string]any{}})
	case "form":
		status := f.formStatus
		f.mu.Lock()
		status = f.formStatus
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		writeJSONResponse(w, map[string]any{"data": map[string]any{}})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeV2Server) handleExperimental(w http.ResponseWriter, r *http.Request) {
	f.record(r, nil)
	f.mu.Lock()
	status := f.waitStatus
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		writeJSONResponse(w, map[string]any{"error": "wait failed"})
		return
	}
	select {
	case <-f.waitBlock:
	case <-r.Context().Done():
		return
	}
	writeJSONResponse(w, map[string]any{"data": map[string]any{}})
}

func (f *fakeV2Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan string, 64)
	f.subscribersMu.Lock()
	f.subscribers = append(f.subscribers, ch)
	f.subscribersMu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for {
		select {
		case payload, ok := <-ch:
			if !ok {
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
			flusher.Flush()
		case <-r.Context().Done():
			f.subscribersMu.Lock()
			for i, sub := range f.subscribers {
				if sub == ch {
					f.subscribers = append(f.subscribers[:i], f.subscribers[i+1:]...)
					break
				}
			}
			f.subscribersMu.Unlock()
			return
		}
	}
}

func (f *fakeV2Server) emit(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("marshal v2 event: %v", err)
	}
	f.subscribersMu.Lock()
	subs := append([]chan string(nil), f.subscribers...)
	f.subscribersMu.Unlock()
	for _, sub := range subs {
		select {
		case sub <- string(raw):
		default:
		}
	}
}

func (f *fakeV2Server) subscriberCount() int {
	f.subscribersMu.Lock()
	defer f.subscribersMu.Unlock()
	return len(f.subscribers)
}

func (f *fakeV2Server) releaseWait() { f.waitBlock <- struct{}{} }

func (f *fakeV2Server) recorded() []v2RecordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]v2RecordedCall(nil), f.calls...)
}

func (f *fakeV2Server) shutdown() {
	f.shutdownOnce.Do(func() {
		for i := 0; i < 8; i++ {
			select {
			case f.waitBlock <- struct{}{}:
			default:
			}
		}
		f.subscribersMu.Lock()
		for _, sub := range f.subscribers {
			close(sub)
		}
		f.subscribers = nil
		f.subscribersMu.Unlock()
		f.ts.Close()
	})
}

func waitForV2Subscriber(t *testing.T, f *fakeV2Server) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for f.subscriberCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("v2 session never opened the event stream")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newTestV2Session(t *testing.T, f *fakeV2Server, mode, resumeID string) (*serverSession, *opencodeServer) {
	t.Helper()
	srv := f.srv()
	cfg := opencodeServeConfig{cmd: "opencode", workDir: "/tmp/ws"}
	s, err := newServerSessionOn(context.Background(), srv, cfg, "openai/gpt-5.6-sol#high", "high", mode, "", resumeID)
	if err != nil {
		t.Fatalf("newServerSessionOn: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, srv
}

func waitForV2WaitCall(t *testing.T, f *fakeV2Server) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, call := range f.recorded() {
			if call.method == http.MethodPost && strings.HasSuffix(call.path, "/wait") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("wait endpoint was never called; calls=%+v", f.recorded())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func v2Event(typ string, data map[string]any) map[string]any {
	return map[string]any{
		"id":      "evt_" + typ,
		"created": float64(time.Now().UnixMilli()),
		"type":    typ,
		"data":    data,
	}
}

func TestServerV2_BootstrapAndRequestShapes(t *testing.T) {
	f := newFakeV2Server(t)
	s, srv := newTestV2Session(t, f, "yolo", "")
	waitForV2Subscriber(t, f)

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)

	var paths []string
	for _, call := range f.recorded() {
		paths = append(paths, call.method+" "+call.path+"?"+call.query)
	}
	wantPrefix := []string{
		"GET /api/session?limit=1",
		"POST /api/session?",
		"POST /api/session/ses_v2/model?",
		"POST /api/session/ses_v2/prompt?",
		"POST /api/experimental/session/ses_v2/wait?",
	}
	if len(paths) < len(wantPrefix) {
		t.Fatalf("calls = %v, want prefix %v", paths, wantPrefix)
	}
	for i, want := range wantPrefix {
		if paths[i] != want {
			t.Fatalf("call %d = %q, want %q (all=%v)", i, paths[i], want, paths)
		}
	}

	create := f.recorded()[1].body
	loc, _ := create["location"].(map[string]any)
	if loc["directory"] != "/tmp/ws" {
		t.Errorf("create location = %v, want /tmp/ws", create["location"])
	}
	rules, _ := create["permissions"].([]any)
	if len(rules) == 0 {
		t.Fatalf("yolo create has no permissions: %v", create)
	}
	foundDeny := false
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		if rule["action"] == "question" && rule["effect"] == "deny" {
			foundDeny = true
		}
	}
	if !foundDeny {
		t.Errorf("yolo permissions missing question deny: %v", rules)
	}

	modelBody := f.recorded()[2].body
	model, _ := modelBody["model"].(map[string]any)
	if model["providerID"] != "openai" || model["id"] != "gpt-5.6-sol" || model["variant"] != "high" {
		t.Errorf("model body = %v", modelBody)
	}
	promptBody := f.recorded()[3].body
	if promptBody["text"] != "hello" {
		t.Errorf("prompt body = %v", promptBody)
	}

	before := 0
	for _, call := range f.recorded() {
		if call.method == http.MethodGet && call.path == "/api/session" {
			before++
		}
	}
	if before != 1 {
		t.Fatalf("probe count before cached call = %d, want 1", before)
	}
	if got, err := srv.protocol(context.Background()); err != nil || got != opencodeProtoV2 {
		t.Fatalf("protocol = %d, err = %v, want v2", got, err)
	}
	after := 0
	for _, call := range f.recorded() {
		if call.method == http.MethodGet && call.path == "/api/session" {
			after++
		}
	}
	if after != 1 {
		t.Fatalf("protocol probe was not cached: %d probes", after)
	}
}

func TestServerV2_ResumePatchesPermissionsAndEventsTranslate(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)

	patchFound := false
	for _, call := range f.recorded() {
		if call.method == http.MethodPatch && call.path == "/api/session/ses_v2" {
			patchFound = true
			if _, ok := call.body["permissions"]; !ok {
				t.Errorf("resume PATCH body = %v, want plural permissions", call.body)
			}
			if _, ok := call.body["permission"]; ok {
				t.Errorf("resume PATCH sent v1 singular permission: %v", call.body)
			}
		}
		if call.method == http.MethodPost && call.path == "/api/session" {
			t.Errorf("resume should not create a new session: %+v", call)
		}
	}
	if !patchFound {
		t.Fatalf("resume did not patch yolo permissions: %+v", f.recorded())
	}

	// Let the turn finish cleanly and keep the SSE stream alive while events flow.
	f.emit(v2Event("session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "agent": "build",
		"model": map[string]any{"providerID": "openai", "id": "gpt-5.6-sol"},
	}))
	f.emit(v2Event("session.reasoning.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "ordinal": 1, "text": "thinking",
	}))
	f.emit(v2Event("session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "ordinal": 0, "text": "hello back",
	}))
	f.emit(v2Event("session.tool.input.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "id": "call_1", "name": "bash",
	}))
	f.emit(v2Event("session.tool.input.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "id": "call_1", "text": `{"command":"pwd"}`,
	}))
	f.emit(v2Event("session.tool.called", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "id": "call_1",
		"input": map[string]any{"command": "pwd"}, "executed": true,
	}))
	f.emit(v2Event("session.tool.success", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "id": "call_1",
		"content": []any{map[string]any{"type": "text", "text": "/tmp/ws"}}, "executed": true,
	}))
	f.emit(v2Event("session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "finish": "stop",
		"tokens": map[string]any{"input": 10, "output": 5, "reasoning": 2, "cache": map[string]any{"read": 3, "write": 1}},
	}))
	f.emit(v2Event("session.execution.succeeded", map[string]any{"sessionID": "ses_v2"}))
	f.releaseWait()

	evts := collectEvents(t, s.Events(), 4, 5*time.Second)
	var thinking, text string
	toolUse, toolResult := false, ""
	for _, evt := range evts {
		switch evt.Type {
		case core.EventThinking:
			thinking += evt.Content
		case core.EventText:
			text += evt.Content
		case core.EventResult:
			text += evt.Content
			if evt.InputTokens != 10 || evt.OutputTokens != 5 || evt.CacheCreationInputTokens != 1 || evt.CacheReadInputTokens != 3 {
				t.Errorf("token usage = in:%d out:%d cacheWrite:%d cacheRead:%d", evt.InputTokens, evt.OutputTokens, evt.CacheCreationInputTokens, evt.CacheReadInputTokens)
			}
		case core.EventToolUse:
			toolUse = toolUse || evt.ToolName == "bash" && strings.Contains(evt.ToolInput, "pwd")
		case core.EventToolResult:
			toolResult = evt.Content
		}
	}
	if thinking != "thinking" {
		t.Errorf("thinking = %q, want %q", thinking, "thinking")
	}
	if text != "hello back" {
		t.Errorf("text = %q, want %q", text, "hello back")
	}
	if !toolUse {
		t.Errorf("missing bash tool use: %+v", evts)
	}
	if toolResult != "/tmp/ws" {
		t.Errorf("tool result = %q, want /tmp/ws", toolResult)
	}
}

func TestServerV2_PermissionAndFormHandling(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	f.emit(v2Event("permission.asked", map[string]any{
		"sessionID": "ses_v2", "id": "per_1", "action": "bash", "resources": []any{"rm -rf /"},
	}))
	deadline := time.Now().Add(3 * time.Second)
	foundReply := false
	for !foundReply {
		for _, call := range f.recorded() {
			if call.method == http.MethodPost && call.path == "/api/session/ses_v2/permission/per_1/reply" {
				foundReply = true
				if call.body["decision"] != "always" {
					t.Errorf("permission reply body = %v, want decision always", call.body)
				}
			}
		}
		if !foundReply && time.Now().After(deadline) {
			t.Fatalf("yolo permission was not answered: %+v", f.recorded())
		}
		time.Sleep(10 * time.Millisecond)
	}

	s.handleV2FormCreated(v2EventEnvelope{Type: "form.created", Data: map[string]any{
		"form": map[string]any{
			"id": "frm_q", "sessionID": "ses_v2", "title": "Pick", "fields": []any{},
			"metadata": map[string]any{"kind": "question"},
		},
	}})
	foundDelete := false
	for _, call := range f.recorded() {
		if call.method == http.MethodDelete && call.path == "/api/session/ses_v2/form/frm_q" {
			foundDelete = true
			if !strings.Contains(call.query, "message=") || !strings.Contains(call.query, "question+was+cancelled") {
				t.Errorf("question form query = %q, want feedback message", call.query)
			}
		}
	}
	if !foundDelete {
		t.Fatalf("question form was not cancelled: %+v", f.recorded())
	}
	assertNoEvents(t, s.Events(), 100*time.Millisecond)

	s.handleV2FormCreated(v2EventEnvelope{Type: "form.created", Data: map[string]any{
		"form": map[string]any{
			"id": "frm_g", "sessionID": "ses_v2", "title": "Custom", "fields": []any{},
		},
	}})
	evt := collectEvents(t, s.Events(), 1, 3*time.Second)[0]
	if evt.Type != core.EventError || evt.Error == nil || !strings.Contains(evt.Error.Error(), "Custom") {
		t.Fatalf("non-question form event = %+v, want EventError mentioning title", evt)
	}
}

func TestServerV2_ListMessagesPaginationAndConversion(t *testing.T) {
	f := newFakeV2Server(t)
	assistant := map[string]any{
		"id": "msg_2", "type": "assistant", "finish": "stop",
		"time":  map[string]any{"created": float64(1700000001000)},
		"model": map[string]any{"providerID": "openai", "id": "gpt-5.6-sol"},
		"content": []any{
			map[string]any{"type": "reasoning", "text": "why"},
			map[string]any{"type": "text", "text": "answer"},
			map[string]any{"type": "tool", "id": "call_1", "name": "bash", "state": map[string]any{
				"status": "completed", "input": map[string]any{"command": "pwd"},
				"content": []any{map[string]any{"type": "text", "text": "/tmp/ws"}},
			}},
		},
		"tokens": map[string]any{"input": 1, "output": 2, "reasoning": 3, "cache": map[string]any{"read": 4, "write": 5}},
		"cost":   0.5,
	}
	user := map[string]any{
		"id": "msg_1", "type": "user", "text": "question", "time": map[string]any{"created": float64(1700000000000)},
	}
	f.mu.Lock()
	f.messages = []map[string]any{assistant, user}
	f.mu.Unlock()

	srv := f.srv()
	ctx := context.Background()
	// v2 returns the newest page first when order=desc; the adapter must flip it
	// back to chronological order before converting.
	msgs, err := srv.listMessagesV2(ctx, "ses_v2", 2)
	if err != nil {
		t.Fatalf("listMessagesV2: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("converted messages = %d, want 2", len(msgs))
	}
	if info, _ := msgs[0]["info"].(map[string]any); info["role"] != "user" {
		t.Errorf("first message = %v, want user", info)
	}
	info, _ := msgs[1]["info"].(map[string]any)
	if info["role"] != "assistant" || info["providerID"] != "openai" || info["modelID"] != "gpt-5.6-sol" {
		t.Errorf("converted info = %v", info)
	}
	parts, _ := msgs[1]["parts"].([]map[string]any)
	if len(parts) != 5 {
		t.Fatalf("parts = %v, want step-start,reasoning,text,tool,finish", parts)
	}
	if parts[0]["type"] != "step-start" || parts[1]["type"] != "reasoning" || parts[2]["type"] != "text" || parts[2]["text"] != "answer" {
		t.Errorf("text parts = %v", parts[:3])
	}
	if parts[3]["type"] != "tool" || parts[3]["tool"] != "bash" {
		t.Errorf("tool part = %v", parts[3])
	}
	state, _ := parts[3]["state"].(map[string]any)
	if state["status"] != "completed" || state["output"] != "/tmp/ws" {
		t.Errorf("tool state = %v", state)
	}
	if parts[4]["type"] != "step-finish" || parts[4]["reason"] != "stop" {
		t.Errorf("finish part = %v", parts[4])
	}
	tokens, _ := parts[4]["tokens"].(map[string]any)
	if tokens["total"] != float64(15) {
		t.Errorf("tokens = %v, want total 15", tokens)
	}
	queryFound := false
	for _, call := range f.recorded() {
		if call.method == http.MethodGet && call.path == "/api/session/ses_v2/message" {
			queryFound = true
			if call.query != "limit=2&order=desc" {
				t.Errorf("message query = %q, want limit=2&order=desc", call.query)
			}
		}
	}
	if !queryFound {
		t.Fatalf("message list endpoint was not called: %+v", f.recorded())
	}
}

func TestServerV2_StepEndedFinishFieldDrivesStepFinish(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)
	// Start a turn so dispatchPart gets a live context, then emit the step end.
	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)
	_ = s
	f.emit(v2Event("session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "agent": "build",
		"model": map[string]any{"providerID": "openai", "id": "gpt-5.6-sol"},
	}))
	f.emit(v2Event("session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a1", "finish": "length",
	}))
	f.releaseWait()
	evt := collectEventType(t, s.Events(), core.EventError, 3*time.Second)
	if evt.Error == nil || !strings.Contains(evt.Error.Error(), "finish reason: length") {
		t.Fatalf("error event = %+v, want finish reason length", evt)
	}
}

func marshalV2Event(t *testing.T, typ string, data map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(v2Event(typ, data))
	if err != nil {
		t.Fatalf("marshal v2 event: %v", err)
	}
	return raw
}

func TestServerV2_FailureReportsOncePerExecution(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	boom := map[string]any{"type": "api", "message": "boom"}
	// A step-level failure is not terminal in v2; execution.failed reports it.
	s.handleV2Event(marshalV2Event(t, "session.step.failed", map[string]any{
		"sessionID": "ses_v2", "error": boom,
	}))
	assertNoEvents(t, s.Events(), 150*time.Millisecond)

	// A compaction failure is reported, then the execution failure for the same
	// cause must not produce a second error event.
	s.handleV2Event(marshalV2Event(t, "session.execution.started", map[string]any{"sessionID": "ses_v2"}))
	s.handleV2Event(marshalV2Event(t, "session.compaction.failed", map[string]any{
		"sessionID": "ses_v2", "error": boom,
	}))
	s.handleV2Event(marshalV2Event(t, "session.execution.failed", map[string]any{
		"sessionID": "ses_v2", "error": boom,
	}))
	evt := collectEventType(t, s.Events(), core.EventError, 3*time.Second)
	if evt.Error == nil || !strings.Contains(evt.Error.Error(), "boom") {
		t.Fatalf("error event = %+v, want boom", evt)
	}
	assertNoEvents(t, s.Events(), 150*time.Millisecond)

	// The next execution gets its own error-reporting window.
	s.handleV2Event(marshalV2Event(t, "session.execution.started", map[string]any{"sessionID": "ses_v2"}))
	s.handleV2Event(marshalV2Event(t, "session.execution.failed", map[string]any{
		"sessionID": "ses_v2", "error": map[string]any{"type": "api", "message": "second"},
	}))
	evt = collectEventType(t, s.Events(), core.EventError, 3*time.Second)
	if evt.Error == nil || !strings.Contains(evt.Error.Error(), "second") {
		t.Fatalf("second error event = %+v, want second", evt)
	}
}

func TestServerV2_ListMessagesCursorPagination(t *testing.T) {
	f := newFakeV2Server(t)
	msg := func(id, typ, text string) map[string]any {
		if typ == "user" {
			return map[string]any{"id": id, "type": "user", "text": text}
		}
		return map[string]any{"id": id, "type": "assistant", "content": []any{
			map[string]any{"type": "text", "text": text},
		}}
	}
	f.mu.Lock()
	f.pages[""] = []map[string]any{msg("msg_1", "user", "first"), msg("msg_2", "user", "second")}
	f.pageNext[""] = "page_2"
	f.pages["page_2"] = []map[string]any{msg("msg_3", "assistant", "third")}
	f.mu.Unlock()

	msgs, err := f.srv().listMessagesV2(context.Background(), "ses_v2", 0)
	if err != nil {
		t.Fatalf("listMessagesV2: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3", len(msgs))
	}
	var ids []string
	for _, m := range msgs {
		info, _ := m["info"].(map[string]any)
		ids = append(ids, fmt.Sprint(info["id"]))
	}
	if strings.Join(ids, ",") != "msg_1,msg_2,msg_3" {
		t.Errorf("message order = %v, want chronological", ids)
	}
	var queries []string
	for _, call := range f.recorded() {
		if call.method == http.MethodGet && call.path == "/api/session/ses_v2/message" {
			queries = append(queries, call.query)
		}
	}
	if len(queries) != 2 || queries[0] != "" || queries[1] != "cursor=page_2" {
		t.Errorf("message queries = %v, want [<default> cursor=page_2]", queries)
	}
}

func TestServerV2_FormCancelFailureReportsAndAborts(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)
	f.mu.Lock()
	f.formStatus = http.StatusInternalServerError
	f.mu.Unlock()

	s.handleV2FormCreated(v2EventEnvelope{Type: "form.created", Data: map[string]any{
		"form": map[string]any{
			"id": "frm_q", "sessionID": "ses_v2", "title": "Pick", "fields": []any{},
			"metadata": map[string]any{"kind": "question"},
		},
	}})
	evt := collectEventType(t, s.Events(), core.EventError, 3*time.Second)
	if evt.Error == nil || !strings.Contains(evt.Error.Error(), "Failed to cancel") {
		t.Fatalf("error event = %+v, want form cancel failure", evt)
	}
	foundAbort := false
	for _, call := range f.recorded() {
		if call.method == http.MethodPost && call.path == "/api/session/ses_v2/interrupt" {
			foundAbort = true
		}
	}
	if !foundAbort {
		t.Fatalf("form cancel failure did not interrupt the session: %+v", f.recorded())
	}
}

func v2EventBytes(t *testing.T, typ string, data map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(v2Event(typ, data))
	if err != nil {
		t.Fatalf("marshal v2 event: %v", err)
	}
	return raw
}

func TestServerV2_PartIDsUseStableTypePrefixes(t *testing.T) {
	cases := []struct {
		name    string
		content []any
	}{
		{
			name: "reasoning first",
			content: []any{
				map[string]any{"type": "reasoning", "text": "why"},
				map[string]any{"type": "text", "text": "one"},
				map[string]any{"type": "text", "text": "two"},
			},
		},
		{
			name: "text first",
			content: []any{
				map[string]any{"type": "text", "text": "one"},
				map[string]any{"type": "reasoning", "text": "why"},
				map[string]any{"type": "text", "text": "two"},
			},
		},
	}
	for _, tc := range cases {
		msg := map[string]any{"id": "msg_a", "type": "assistant", "finish": "stop", "content": tc.content}
		converted := convertV2Message(msg, "ses_v2")
		parts, _ := converted["parts"].([]map[string]any)
		if len(parts) != 5 {
			t.Fatalf("%s: parts = %v, want step-start, 2 texts, reasoning, finish", tc.name, parts)
		}
		var textIDs []string
		for _, part := range parts {
			switch part["type"] {
			case "text":
				textIDs = append(textIDs, fmt.Sprint(part["id"]))
			case "reasoning":
				if part["id"] != "msg_a:reasoning:0" {
					t.Errorf("%s: reasoning part = %v, want id msg_a:reasoning:0", tc.name, part)
				}
			}
		}
		if got := strings.Join(textIDs, ","); got != "msg_a:text:0,msg_a:text:1" {
			t.Errorf("%s: text ids = %v, want stable type-prefixed ids", tc.name, got)
		}
	}
}

func TestServerV2_ReplayDoesNotResendOrDoubleCountParts(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
		"model": map[string]any{"providerID": "openai", "id": "gpt-5.6-sol"},
	}))
	s.handleV2Event(v2EventBytes(t, "session.reasoning.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "why",
	}))
	s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "hello",
	}))
	s.handleV2Event(v2EventBytes(t, "session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "finish": "stop",
		"tokens": map[string]any{"input": 10, "output": 5},
	}))
	if evt := collectEventType(t, s.Events(), core.EventThinking, 2*time.Second); evt.Content != "why" {
		t.Fatalf("thinking = %q, want why", evt.Content)
	}
	if evt := collectEventType(t, s.Events(), core.EventText, 2*time.Second); evt.Content != "hello" {
		t.Fatalf("text = %q, want hello", evt.Content)
	}

	converted := convertV2Message(map[string]any{
		"id": "msg_a", "type": "assistant", "finish": "stop",
		"time": map[string]any{"created": float64(time.Now().UnixMilli())},
		"content": []any{
			map[string]any{"type": "reasoning", "text": "why"},
			map[string]any{"type": "text", "text": "hello"},
		},
		"tokens": map[string]any{"input": 10, "output": 5},
	}, "ses_v2")
	parts, _ := converted["parts"].([]map[string]any)
	for _, part := range parts {
		s.replayPart(part)
	}
	assertNoEvents(t, s.Events(), 150*time.Millisecond)

	s.dispatchV1Event("session.idle", map[string]any{"sessionID": "ses_v2"})
	result := collectEventType(t, s.Events(), core.EventResult, 2*time.Second)
	if !result.Done {
		t.Errorf("result not done: %+v", result)
	}
	usage := s.GetContextUsage()
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 5 {
		t.Errorf("usage = %+v, want in:10 out:5 (not double counted)", usage)
	}
}

func TestServerV2_WaitFailureLeavesTurnToIdle(t *testing.T) {
	f := newFakeV2Server(t)
	f.waitStatus = http.StatusServiceUnavailable
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)
	if !s.turnInFlight.Load() {
		t.Fatalf("turn should still be in flight after wait failed")
	}

	s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
	}))
	s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "answer",
	}))
	s.handleV2Event(v2EventBytes(t, "session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "finish": "stop",
		"tokens": map[string]any{"input": 4, "output": 2},
	}))
	if evt := collectEventType(t, s.Events(), core.EventText, 2*time.Second); evt.Content != "answer" {
		t.Fatalf("text = %q, want answer", evt.Content)
	}
	assertNoEvents(t, s.Events(), 1700*time.Millisecond)

	s.dispatchV1Event("session.idle", map[string]any{"sessionID": "ses_v2"})
	result := collectEventType(t, s.Events(), core.EventResult, 2*time.Second)
	if !result.Done {
		t.Fatalf("result = %+v, want done result from idle", result)
	}
}

func TestServerV2_ProtocolOnlyCachesDefinitiveV1Fallback(t *testing.T) {
	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSONResponse(w, map[string]any{"error": "unauthorized"})
			return
		}
		writeJSONResponse(w, map[string]any{"data": []map[string]any{}})
	}))
	defer ts.Close()
	srv := &opencodeServer{baseURL: ts.URL, password: "x"}

	if got, err := srv.protocol(context.Background()); err == nil || got != opencodeProtoUnknown {
		t.Fatalf("first protocol = %d, %v; want unknown error", got, err)
	}
	if got, err := srv.protocol(context.Background()); err != nil || got != opencodeProtoV2 {
		t.Fatalf("second protocol = %d, %v; want v2", got, err)
	}
	if got, err := srv.protocol(context.Background()); err != nil || got != opencodeProtoV2 {
		t.Fatalf("cached protocol = %d, %v; want v2", got, err)
	}
	if calls != 2 {
		t.Fatalf("probe calls = %d, want 2 (401 must not be cached)", calls)
	}
}

func TestServerV2_InterruptedErrorOnlyForExternalInterrupt(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)
	s.dispatchV1Event("session.started", map[string]any{"sessionID": "ses_v2"})
	s.turnInFlight.Store(true)
	s.handleV2Event(v2EventBytes(t, "session.execution.interrupted", map[string]any{"sessionID": "ses_v2"}))
	evt := collectEventType(t, s.Events(), core.EventError, 2*time.Second)
	if evt.Error == nil || !strings.Contains(evt.Error.Error(), "interrupted") {
		t.Fatalf("error event = %+v, want interrupted", evt)
	}

	f2 := newFakeV2Server(t)
	s2, _ := newTestV2Session(t, f2, "yolo", "ses_v2")
	waitForV2Subscriber(t, f2)
	s2.dispatchV1Event("session.started", map[string]any{"sessionID": "ses_v2"})
	s2.turnInFlight.Store(true)
	s2.abortedTurn.Store(true)
	s2.handleV2Event(v2EventBytes(t, "session.execution.interrupted", map[string]any{"sessionID": "ses_v2"}))
	assertNoEvents(t, s2.Events(), 150*time.Millisecond)
}

func TestServerV2_NewTurnResetsUsage(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	turn := func(input, output int) {
		t.Helper()
		if err := s.Send("hello", "m", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		waitForV2WaitCall(t, f)
		s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
			"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
		}))
		s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
			"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "answer",
		}))
		s.handleV2Event(v2EventBytes(t, "session.step.ended", map[string]any{
			"sessionID": "ses_v2", "assistantMessageID": "msg_a", "finish": "stop",
			"tokens": map[string]any{"input": input, "output": output},
		}))
		s.dispatchV1Event("session.idle", map[string]any{"sessionID": "ses_v2"})
		collectEventType(t, s.Events(), core.EventText, 2*time.Second)
		collectEventType(t, s.Events(), core.EventResult, 2*time.Second)
		usage := s.GetContextUsage()
		if usage == nil || usage.InputTokens != input || usage.OutputTokens != output {
			t.Fatalf("usage = %+v, want input:%d output:%d", usage, input, output)
		}
		f.releaseWait()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.turnMu.Lock()
			remaining := s.turnRequests
			s.turnMu.Unlock()
			if remaining == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("turn request did not finish")
	}
	turn(10, 5)
	turn(3, 2)
}

func TestServerV2_CompactWaitFailureLeavesTurnToIdle(t *testing.T) {
	f := newFakeV2Server(t)
	f.waitStatus = http.StatusServiceUnavailable
	s, srv := newTestV2Session(t, f, "yolo", "ses_v2")
	srv.idleTTL = 40 * time.Millisecond
	waitForV2Subscriber(t, f)

	if err := s.Send("/compact", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)
	if !s.turnInFlight.Load() {
		t.Fatalf("turn should still be in flight after compact wait failed")
	}
	assertNoEvents(t, s.Events(), 1800*time.Millisecond)
	if srv.isExited() {
		t.Fatalf("server was reaped while compact was still running")
	}

	s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
	}))
	s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "compacted",
	}))
	s.handleV2Event(v2EventBytes(t, "session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "finish": "stop",
	}))
	s.dispatchV1Event("session.idle", map[string]any{"sessionID": "ses_v2"})
	if evt := collectEventType(t, s.Events(), core.EventText, 2*time.Second); evt.Content != "compacted" {
		t.Fatalf("text = %q, want compacted", evt.Content)
	}
	collectEventType(t, s.Events(), core.EventResult, 2*time.Second)
}

func TestServerV2_WaitFailureKeepsServerLeaseUntilIdle(t *testing.T) {
	f := newFakeV2Server(t)
	f.waitStatus = http.StatusServiceUnavailable
	s, srv := newTestV2Session(t, f, "yolo", "ses_v2")
	srv.idleTTL = 40 * time.Millisecond
	waitForV2Subscriber(t, f)

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)
	time.Sleep(200 * time.Millisecond)
	if srv.isExited() {
		t.Fatalf("server was reaped while the turn was still running")
	}
	srv.mu.Lock()
	refs := srv.refs
	srv.mu.Unlock()
	if refs == 0 {
		t.Fatalf("server refs = 0 while turn still running")
	}

	s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
	}))
	s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "answer",
	}))
	s.handleV2Event(v2EventBytes(t, "session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "finish": "stop",
	}))
	s.dispatchV1Event("session.idle", map[string]any{"sessionID": "ses_v2"})
	if evt := collectEventType(t, s.Events(), core.EventText, 2*time.Second); evt.Content != "answer" {
		t.Fatalf("text = %q, want answer", evt.Content)
	}
	collectEventType(t, s.Events(), core.EventResult, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for !srv.isExited() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !srv.isExited() {
		t.Fatalf("server was not released after the turn ended")
	}
}

func TestServerV2_EmptyPartsKeepOrdinalOnReplay(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)
	s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
	}))
	s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 1, "text": "hello",
	}))
	s.handleV2Event(v2EventBytes(t, "session.reasoning.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 1, "text": "why",
	}))
	_ = collectEventType(t, s.Events(), core.EventThinking, 2*time.Second)
	converted := convertV2Message(map[string]any{
		"id": "msg_a", "type": "assistant", "finish": "stop",
		"time": map[string]any{"created": float64(time.Now().UnixMilli())},
		"content": []any{
			map[string]any{"type": "text", "text": ""},
			map[string]any{"type": "reasoning", "text": ""},
			map[string]any{"type": "text", "text": "hello"},
			map[string]any{"type": "reasoning", "text": "why"},
		},
	}, "ses_v2")
	parts, _ := converted["parts"].([]map[string]any)
	var textID, reasoningID string
	for _, part := range parts {
		switch part["type"] {
		case "text":
			textID = fmt.Sprint(part["id"])
		case "reasoning":
			reasoningID = fmt.Sprint(part["id"])
		}
	}
	if textID != "msg_a:text:1" || reasoningID != "msg_a:reasoning:1" {
		t.Fatalf("part ids = text:%q reasoning:%q, want ordinal 1 after empty parts", textID, reasoningID)
	}
	for _, part := range parts {
		s.replayPart(part)
	}
	assertNoEvents(t, s.Events(), 150*time.Millisecond)
}

func TestServerV2_NewTurnClearsSeenPartsAndPartText(t *testing.T) {
	f := newFakeV2Server(t)
	s, _ := newTestV2Session(t, f, "yolo", "ses_v2")
	waitForV2Subscriber(t, f)

	if err := s.Send("first", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForV2WaitCall(t, f)
	s.handleV2Event(v2EventBytes(t, "session.step.started", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "agent": "build",
	}))
	s.handleV2Event(v2EventBytes(t, "session.text.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "ordinal": 0, "text": "one",
	}))
	s.handleV2Event(v2EventBytes(t, "session.step.ended", map[string]any{
		"sessionID": "ses_v2", "assistantMessageID": "msg_a", "finish": "stop",
	}))
	s.dispatchV1Event("session.idle", map[string]any{"sessionID": "ses_v2"})
	_ = collectEventType(t, s.Events(), core.EventResult, 2*time.Second)

	s.msgMu.Lock()
	seen, partText := len(s.seenParts), len(s.partText)
	s.msgMu.Unlock()
	if seen == 0 || partText == 0 {
		t.Fatalf("first turn did not populate part state: seen=%d partText=%d", seen, partText)
	}

	if err := s.Send("second", "m2", nil, nil); err != nil {
		t.Fatalf("Send second: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	s.msgMu.Lock()
	seen, partText = len(s.seenParts), len(s.partText)
	s.msgMu.Unlock()
	if seen != 0 || partText != 0 {
		t.Fatalf("new turn kept previous part state: seen=%d partText=%d", seen, partText)
	}
}
