package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// fakeOpencodeServer is a stub of the `opencode serve` HTTP API: it records the
// requests a session makes and lets the test push SSE events.
type fakeOpencodeServer struct {
	t  *testing.T
	ts *httptest.Server

	mu           sync.Mutex
	createdBody  map[string]any
	createdDir   string
	createCalls  int
	messageBodys []map[string]any
	abortCalls   int
	// onAbort, when set, runs inside POST /session/{id}/abort: it lets a test
	// observe the transport state at the moment the server is asked to stop, and
	// emit the session.idle the real server reports back for that abort.
	onAbort func()
	// holdMessages makes POST /session/{id}/message block until releaseTurn, so a
	// test can drive a second Send while a turn is still in flight. Tests that do
	// not opt in get an immediate response — otherwise a failed assertion would
	// leave the handler parked and hang the httptest shutdown instead of failing.
	holdMessages   atomic.Bool
	releaseMessage chan struct{}
	shutdownOnce   sync.Once

	subscribersMu sync.Mutex
	subscribers   []chan string

	// missingSessionOnce makes the next message request fail the way OpenCode
	// does when the stored session id no longer exists.
	missingSessionOnce atomic.Bool

	// patchedSessions/patchedBodys record PATCH /session/{id} calls (permission
	// ruleset updates); permissionReplies records POST /permission/{id}/reply.
	patchedSessions   []string
	patchedBodys      []map[string]any
	permissionReplies []fakePermissionReply
	// resyncMessages is what GET /session/{id}/message returns; the transport
	// asks for it to rebuild its role map on every stream (re)connect.
	resyncMessages []map[string]any
	// resyncLimits records the `limit` of every such request, so a test can tell a
	// tail fetch from one that asks for the whole conversation.
	resyncLimits []string
	// rejectResyncLimit makes the message-list request fail when it carries a
	// limit, the way a server that predates the parameter answers it.
	rejectResyncLimit atomic.Bool
	// summarizeBodys records POST /session/{id}/summarize (compaction) calls;
	// failSummarize makes the next one fail.
	summarizeBodys []map[string]any
	failSummarize  atomic.Bool
}

// fakePermissionReply is one recorded answer to a permission request.
type fakePermissionReply struct {
	requestID string
	reply     string
}

func TestServerDispatchPart_TruncatedStepEmitsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &serverSession{
		inner:     &opencodeSession{events: make(chan core.Event, 1), ctx: ctx},
		seenParts: make(map[string]struct{}),
		partText:  make(map[string]int),
	}

	s.dispatchPart(map[string]any{"type": "step-finish", "reason": "length"})

	event := <-s.inner.events
	if event.Type != core.EventError || event.Error == nil {
		t.Fatalf("event = %+v, want EventError", event)
	}
	if !strings.Contains(event.Error.Error(), "finish reason: length") {
		t.Errorf("error = %q, want finish reason", event.Error)
	}
}

func newFakeOpencodeServer(t *testing.T) *fakeOpencodeServer {
	f := &fakeOpencodeServer{t: t, releaseMessage: make(chan struct{}, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("/session", f.handleCreate)
	mux.HandleFunc("/session/", f.handleSession)
	mux.HandleFunc("/permission/", f.handlePermissionReply)
	mux.HandleFunc("/event", f.handleEvents)
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.shutdown)
	return f
}

func (f *fakeOpencodeServer) srv() *opencodeServer {
	return &opencodeServer{baseURL: f.ts.URL, password: "test-password"}
}

func (f *fakeOpencodeServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.createCalls++
	f.createdBody = body
	f.createdDir = r.URL.Query().Get("directory")
	f.mu.Unlock()
	writeJSONResponse(w, map[string]any{"id": "ses_stub"})
}

func (f *fakeOpencodeServer) handleSession(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/session/")
	if r.Method == http.MethodGet && strings.HasSuffix(path, "/message") {
		limit := r.URL.Query().Get("limit")
		f.mu.Lock()
		f.resyncLimits = append(f.resyncLimits, limit)
		msgs := append([]map[string]any(nil), f.resyncMessages...)
		f.mu.Unlock()
		if f.rejectResyncLimit.Load() && limit != "" {
			http.Error(w, `{"name":"BadRequest","data":{"message":"invalid query"}}`, http.StatusBadRequest)
			return
		}
		// OpenCode answers with the newest `limit` messages, in order.
		if n, err := strconv.Atoi(limit); err == nil && n > 0 && n < len(msgs) {
			msgs = msgs[len(msgs)-n:]
		}
		if msgs == nil {
			msgs = []map[string]any{}
		}
		writeJSONResponse(w, msgs)
		return
	}
	if r.Method == http.MethodPatch {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.patchedSessions = append(f.patchedSessions, path)
		f.patchedBodys = append(f.patchedBodys, body)
		f.mu.Unlock()
		writeJSONResponse(w, map[string]any{"id": path})
		return
	}
	switch {
	case strings.HasSuffix(path, "/summarize"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.summarizeBodys = append(f.summarizeBodys, body)
		f.mu.Unlock()
		if f.failSummarize.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"name":"UnknownError","data":{"message":"compaction failed"}}`))
			return
		}
		writeJSONResponse(w, true)
	case strings.HasSuffix(path, "/abort"):
		f.mu.Lock()
		f.abortCalls++
		onAbort := f.onAbort
		f.mu.Unlock()
		writeJSONResponse(w, map[string]any{})
		if onAbort != nil {
			onAbort()
		}
	case strings.HasSuffix(path, "/message"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.missingSessionOnce.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"name":"NotFoundError","data":{"message":"Session not found: ses_gone"}}`))
			return
		}
		f.mu.Lock()
		f.messageBodys = append(f.messageBodys, body)
		f.mu.Unlock()
		// Hold the response until the test releases it, mimicking a turn that is
		// still running.
		if f.holdMessages.Load() {
			<-f.releaseMessage
		}
		writeJSONResponse(w, map[string]any{"info": map[string]any{"role": "assistant"}})
	default:
		http.NotFound(w, r)
	}
}

// handlePermissionReply records answers to pending permission requests.
func (f *fakeOpencodeServer) handlePermissionReply(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/reply") {
		http.NotFound(w, r)
		return
	}
	requestID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/permission/"), "/reply")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	reply, _ := body["reply"].(string)
	f.mu.Lock()
	f.permissionReplies = append(f.permissionReplies, fakePermissionReply{requestID: requestID, reply: reply})
	f.mu.Unlock()
	writeJSONResponse(w, true)
}

func (f *fakeOpencodeServer) replies() []fakePermissionReply {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePermissionReply(nil), f.permissionReplies...)
}

func (f *fakeOpencodeServer) patches() ([]string, []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.patchedSessions...), append([]map[string]any(nil), f.patchedBodys...)
}

func (f *fakeOpencodeServer) handleEvents(w http.ResponseWriter, r *http.Request) {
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

// dropStreams closes every open SSE stream but keeps serving new ones, which is
// how a server restart looks to the session.
func (f *fakeOpencodeServer) dropStreams() {
	f.subscribersMu.Lock()
	for _, sub := range f.subscribers {
		close(sub)
	}
	f.subscribers = nil
	f.subscribersMu.Unlock()
}

// subscriberCount reports how many live SSE streams exist.
func (f *fakeOpencodeServer) subscriberCount() int {
	f.subscribersMu.Lock()
	defer f.subscribersMu.Unlock()
	return len(f.subscribers)
}

// shutdown releases every blocked handler and stops the stub server, so test
// cleanups can never park on an in-flight request.
func (f *fakeOpencodeServer) shutdown() {
	f.shutdownOnce.Do(func() {
		f.releaseMessage <- struct{}{}
		f.releaseMessage <- struct{}{}
		f.subscribersMu.Lock()
		for _, sub := range f.subscribers {
			close(sub)
		}
		f.subscribers = nil
		f.subscribersMu.Unlock()
		f.ts.Close()
	})
}

// emit pushes one SSE event to every subscriber and waits until the session has
// consumed it (via waitForEvent) — the test owns that sequencing.
func (f *fakeOpencodeServer) emit(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("marshal event: %v", err)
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

func (f *fakeOpencodeServer) summarizeCalls() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.summarizeBodys...)
}

func (f *fakeOpencodeServer) releaseTurn() {
	f.releaseMessage <- struct{}{}
}

func (f *fakeOpencodeServer) counts() (create, abort int, messages int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createCalls, f.abortCalls, len(f.messageBodys)
}

func (f *fakeOpencodeServer) lastMessage() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.messageBodys) == 0 {
		return nil
	}
	return f.messageBodys[len(f.messageBodys)-1]
}

// resyncLimitRequests reports the `limit` of every message-list request, in order.
func (f *fakeOpencodeServer) resyncLimitRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resyncLimits...)
}

func writeJSONResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func partUpdated(sessionID string, part map[string]any) map[string]any {
	return map[string]any{
		"type":       "message.part.updated",
		"properties": map[string]any{"sessionID": sessionID, "part": part},
	}
}

// msgCreatedNow is the creation time OpenCode reports for a message it creates
// while the test runs. The transport compares it against the running turn's start
// to tell the turn's own messages from the conversation's history, so every
// fixture that models a live message has to carry it.
func msgCreatedNow() map[string]any {
	return map[string]any{"created": time.Now().UnixMilli()}
}

func messageUpdatedWithRole(sessionID, messageID, role string) map[string]any {
	return map[string]any{
		"type": "message.updated",
		"properties": map[string]any{
			"sessionID": sessionID,
			"info":      map[string]any{"id": messageID, "role": role, "sessionID": sessionID, "time": msgCreatedNow()},
		},
	}
}

func assistantMessageUpdated(sessionID, messageID string) map[string]any {
	return map[string]any{
		"type": "message.updated",
		"properties": map[string]any{
			"sessionID": sessionID,
			"info":      map[string]any{"id": messageID, "role": "assistant", "sessionID": sessionID, "time": msgCreatedNow()},
		},
	}
}

// collectEvents drains up to n events, failing the test on timeout.
func collectEvents(t *testing.T, ch <-chan core.Event, n int, timeout time.Duration) []core.Event {
	t.Helper()
	var got []core.Event
	deadline := time.After(timeout)
	for len(got) < n {
		select {
		case evt, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed after %d events, want %d", len(got), n)
			}
			got = append(got, evt)
		case <-deadline:
			t.Fatalf("timed out waiting for %d events, got %d (%+v)", n, len(got), got)
		}
	}
	return got
}

// assertNoEvents fails if the engine receives anything within the window. The
// engine cannot tell a replayed part from a live one, so a leak here is
// user-visible: reply text, progress noise and inflated token totals.
func assertNoEvents(t *testing.T, ch <-chan core.Event, window time.Duration) {
	t.Helper()
	select {
	case evt, ok := <-ch:
		if !ok {
			return
		}
		t.Fatalf("unexpected event %+v: the conversation's history must not be replayed", evt)
	case <-time.After(window):
	}
}

// waitForResyncMessage waits until a reconnect has resynced the session and
// returns the turn generation the message was bound to (0 means history).
func waitForResyncMessage(t *testing.T, s *serverSession, id string) int64 {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.msgMu.Lock()
		turn, known := s.msgTurn[id]
		s.msgMu.Unlock()
		if known {
			return turn
		}
		if time.Now().After(deadline) {
			t.Fatalf("session was never resynced with %s after the reconnect", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newTestServerSession(t *testing.T, f *fakeOpencodeServer, resumeID string) *serverSession {
	return newTestServerSessionWithMode(t, f, resumeID, "yolo")
}

func newTestServerSessionWithMode(t *testing.T, f *fakeOpencodeServer, resumeID, mode string) *serverSession {
	t.Helper()
	cfg := opencodeServeConfig{cmd: "opencode", workDir: "/tmp/ws"}
	s, err := newServerSessionOn(context.Background(), f.srv(), cfg, "openai/gpt-5.6-sol", mode, "", resumeID)
	if err != nil {
		t.Fatalf("newServerSessionOn: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// The engine must not see the user's own prompt echoed back as reply text, and a
// mid-turn Send must not create a second session or abort the running turn.
func TestServerSession_MidTurnSendAppendsToRunningTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "")

	if err := s.Send("first prompt", "m1", nil, nil); err != nil {
		t.Fatalf("first Send: %v", err)
	}
	// Wait until the first prompt reached the server, then inject mid-turn.
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, _, msgs := f.counts()
		if msgs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first prompt never reached the server")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := s.Send("/ps supplement text", "m2", nil, nil); err != nil {
		t.Fatalf("mid-turn Send: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		_, _, msgs := f.counts()
		if msgs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mid-turn supplement never reached the server")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if create, abort, _ := f.counts(); create != 1 || abort != 0 {
		t.Fatalf("create=%d abort=%d, want create=1 abort=0 (a supplement must not restart or abort the turn)", create, abort)
	}

	parts, _ := f.lastMessage()["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("supplement parts = %v, want one text part", f.lastMessage()["parts"])
	}
	if text, _ := parts[0].(map[string]any)["text"].(string); text != "/ps supplement text" {
		t.Fatalf("supplement text = %q", text)
	}

	// Absence checks need both turns released (the POST returns once the turn is
	// over) and the session closed.
	f.releaseTurn()
	f.releaseTurn()
	deadline = time.Now().Add(3 * time.Second)
	for s.turnInFlight.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("turn still marked in flight after both prompts completed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = s.Close()
	if _, abort, _ := f.counts(); abort != 0 {
		t.Fatalf("abort called %d times after a non-interrupting supplement", abort)
	}
}

func TestServerSession_SendCreatesSessionWithWorkspaceAndPermissions(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSession(t, f, "")

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		created := f.createCalls
		dir := f.createdDir
		body := f.createdBody
		f.mu.Unlock()
		if created == 1 {
			if dir != "/tmp/ws" {
				t.Fatalf("session created with directory=%q, want /tmp/ws", dir)
			}
			perms, _ := body["permission"].([]any)
			if len(perms) == 0 {
				t.Fatalf("session created without a permission ruleset (yolo parity): %v", body)
			}
			// POST /session rejects the message-shaped model ({providerID, modelID})
			// with a bare 400, so the model must travel with each message instead.
			if _, ok := body["model"]; ok {
				t.Fatalf("session create body must not carry a model: %v", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session was never created")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.releaseTurn()
}

func TestServerSession_MapsAssistantPartsAndSuppressesUserEcho(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true) // keep the turn open so events are not raced by the turn-end fallback
	s := newTestServerSession(t, f, "ses_stub")

	if err := s.Send("run a tool", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	// Wait for the SSE subscriber to attach.
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.subscribersMu.Lock()
		n := len(f.subscribers)
		f.subscribersMu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session never subscribed to the event stream")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The user's own prompt arrives as a text part of a *user* message (announced
	// first, as OpenCode does): it must not be replayed as reply text.
	f.emit(messageUpdatedWithRole("ses_stub", "msg_user", "user"))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_user", "type": "text", "text": "run a tool",
		"messageID": "msg_user", "sessionID": "ses_stub",
	}))
	f.emit(assistantMessageUpdated("ses_stub", "msg_assistant"))
	// Tool parts arrive once per state change; only one use + one result belong
	// in the progress card.
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_tool", "type": "tool", "tool": "bash", "callID": "call_1",
		"messageID": "msg_assistant", "sessionID": "ses_stub",
		"state": map[string]any{"status": "pending", "input": map[string]any{"command": "echo hi"}},
	}))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_tool", "type": "tool", "tool": "bash", "callID": "call_1",
		"messageID": "msg_assistant", "sessionID": "ses_stub",
		"state": map[string]any{"status": "running", "input": map[string]any{"command": "echo hi"}},
	}))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_tool", "type": "tool", "tool": "bash", "callID": "call_1",
		"messageID": "msg_assistant", "sessionID": "ses_stub",
		"state": map[string]any{"status": "completed", "input": map[string]any{"command": "echo hi"}, "output": "hi"},
	}))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_text", "type": "text", "text": "done: hi",
		"messageID": "msg_assistant", "sessionID": "ses_stub",
	}))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_step", "type": "step-finish", "reason": "stop",
		"messageID": "msg_assistant", "sessionID": "ses_stub",
	}))

	// Read until the turn closes: text may arrive as its own event or inside the
	// closing EventResult, depending on whether the agent buffers step text.
	var got []core.Event
	eventsDeadline := time.After(5 * time.Second)
	for toolUses, toolResults := 0, 0; toolUses < 1 || toolResults < 1; {
		select {
		case evt, ok := <-s.Events():
			if !ok {
				t.Fatalf("event channel closed early: %+v", got)
			}
			got = append(got, evt)
			switch evt.Type {
			case core.EventToolUse:
				toolUses++
			case core.EventToolResult:
				toolResults++
			}
		case <-eventsDeadline:
			t.Fatalf("timed out waiting for the tool events, got %+v", got)
		}
	}
	var toolUses, toolResults, results int
	delivered := make([]string, 0, 2)
	for _, evt := range got {
		switch evt.Type {
		case core.EventText:
			delivered = append(delivered, evt.Content)
		case core.EventToolUse:
			toolUses++
		case core.EventToolResult:
			toolResults++
		case core.EventResult:
			results++
			delivered = append(delivered, evt.Content)
		}
	}
	if toolUses != 1 || toolResults != 1 {
		t.Fatalf("toolUses=%d toolResults=%d, want 1/1 (got %+v)", toolUses, toolResults, got)
	}
	_ = results // turn end is covered by the idle / fallback tests
	// The answer may travel as a text event or inside the closing EventResult,
	// depending on whether the agent buffers step text; either way the reply must
	// be the assistant's text, never an echo of the user's own prompt.
	joined := strings.Join(delivered, "\n")
	if strings.Contains(joined, "run a tool") {
		t.Fatalf("delivered reply %q echoes the user prompt", joined)
	}
	// Text is delivered as a text event on agents that forward step text, and only
	// through the closing EventResult on agents that buffer it — the reply text
	// itself is asserted by the mapping tests of each transport.
	for _, evt := range got {
		if evt.Type == core.EventText && !strings.Contains(evt.Content, "done: hi") {
			t.Fatalf("assistant text event = %q, want the assistant's own text", evt.Content)
		}
	}

	// Every forwarded event must carry the session id: the engine persists
	// agent_session_id from the first event that has one, which is what keeps a
	// mid-turn /stop from losing the conversation.
	for _, evt := range got {
		if evt.SessionID != "ses_stub" {
			t.Fatalf("event %+v carries SessionID=%q, want ses_stub", evt, evt.SessionID)
		}
	}

	f.releaseTurn()
}

func TestServerSession_CloseAbortsRunningTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_stub")

	if err := s.Send("long task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, _, msgs := f.counts()
		if msgs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prompt never reached the server")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, abort, _ := f.counts(); abort != 1 {
		t.Fatalf("abort calls = %d, want 1 (Close must stop the in-flight turn)", abort)
	}
	f.releaseTurn()
}

func TestServerSession_CloseTimeoutDoesNotCloseEvents(t *testing.T) {
	oldTimeout := opencodeServerStopTimeout
	opencodeServerStopTimeout = 5 * time.Millisecond
	t.Cleanup(func() { opencodeServerStopTimeout = oldTimeout })

	ctx, cancel := context.WithCancel(context.Background())
	inner := &opencodeSession{
		events: make(chan core.Event, 1),
		ctx:    ctx,
		cancel: cancel,
	}
	inner.alive.Store(true)
	s := &serverSession{
		inner:     inner,
		sseCancel: func() {},
	}

	// Simulate an SSE reader that ignores cancellation past the shutdown grace
	// period. The channel must remain open so a late producer cannot panic.
	s.wg.Add(1)
	if err := s.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case _, ok := <-inner.events:
		if !ok {
			t.Fatal("events channel was closed after stream shutdown timed out")
		}
	default:
	}
	s.wg.Done()
}

func TestParseProviderScopedModel(t *testing.T) {
	cases := []struct {
		in       string
		provider string
		model    string
		nilOut   bool
	}{
		{in: "openai/gpt-5.6-sol", provider: "openai", model: "gpt-5.6-sol"},
		{in: "aiapi/glm-5.3", provider: "aiapi", model: "glm-5.3"},
		// Provider-scoped model names may themselves contain a slash; only the
		// first one separates provider from model.
		{in: "chatgpt/openai/gpt-5.6-sol", provider: "chatgpt", model: "openai/gpt-5.6-sol"},
		{in: "bare-model", nilOut: true},
		{in: "", nilOut: true},
	}
	for _, tc := range cases {
		got := parseProviderScopedModel(tc.in)
		if tc.nilOut {
			if got != nil {
				t.Errorf("parseProviderScopedModel(%q) = %v, want nil", tc.in, got)
			}
			continue
		}
		if got == nil {
			t.Fatalf("parseProviderScopedModel(%q) = nil", tc.in)
		}
		if got["providerID"] != tc.provider || got["modelID"] != tc.model {
			t.Errorf("parseProviderScopedModel(%q) = %v, want %s/%s", tc.in, got, tc.provider, tc.model)
		}
	}
}

func TestServerSession_ImagesBecomeFileParts(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_stub")

	img := core.ImageAttachment{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}, FileName: "shot.png"}
	if err := s.Send("look at this", "m1", []core.ImageAttachment{img}, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, msgs := f.counts(); msgs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prompt never reached the server")
		}
		time.Sleep(10 * time.Millisecond)
	}

	parts, _ := f.lastMessage()["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("parts = %v, want text + file", f.lastMessage()["parts"])
	}
	filePart, _ := parts[1].(map[string]any)
	if filePart["type"] != "file" || filePart["mime"] != "image/png" {
		t.Fatalf("image part = %v", filePart)
	}
	if url, _ := filePart["url"].(string); !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("image part url = %q, want a data URL", url)
	}
	f.releaseTurn()
}

// An unreachable server while the session is idle is retried silently — there is
// no turn to report to, and a flapping server must not spam the chat. Mid-turn
// losses are reported (see TestServerSession_StreamLossReportedOnceMidTurn).
func TestServerSession_IdleStreamFailureIsSilent(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.ts.Close() // server gone before the session subscribes
	s := newTestServerSession(t, f, "ses_stub")

	select {
	case evt := <-s.Events():
		t.Fatalf("idle session emitted %+v, want silence", evt)
	case <-time.After(1500 * time.Millisecond):
	}
}

var _ io.Closer = (*fakeOpencodeServer)(nil)

// Close satisfies io.Closer so the stub can be used where a closer is expected.
func (f *fakeOpencodeServer) Close() error {
	f.ts.Close()
	return nil
}

// existingCmd returns a command that exists on any machine, so tests about
// option parsing do not depend on the opencode CLI being installed (CI does not
// have it) — New only uses it for an exec.LookPath check.
func existingCmd(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{"sh", "true", "env"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	t.Skip("no shell available to stand in for the opencode CLI")
	return ""
}

// The transport is opt-in: default stays "run" so existing deployments are
// unaffected, and an unknown value fails loudly instead of silently falling back.
func TestNew_TransportOption(t *testing.T) {
	base := map[string]any{"work_dir": t.TempDir(), "cmd": existingCmd(t)}

	agent, err := New(base)
	if err != nil {
		t.Fatalf("New(default): %v", err)
	}
	if got := agent.(*Agent).transport; got != opencodeTransportRun {
		t.Fatalf("default transport = %q, want %q", got, opencodeTransportRun)
	}

	withServer := map[string]any{"work_dir": t.TempDir(), "cmd": existingCmd(t), "opencode_transport": "server"}
	agent, err = New(withServer)
	if err != nil {
		t.Fatalf("New(server): %v", err)
	}
	if got := agent.(*Agent).transport; got != opencodeTransportServer {
		t.Fatalf("transport = %q, want %q", got, opencodeTransportServer)
	}

	if _, err := New(map[string]any{"work_dir": t.TempDir(), "cmd": existingCmd(t), "opencode_transport": "nonsense"}); err == nil {
		t.Fatal("New(bad transport) = nil error, want rejection")
	}
}

// Multi-workspace projects construct a per-workspace agent from
// WorkspaceAgentOptions, so the transport has to travel with them; otherwise a
// project configured for the server transport silently reverts to `opencode run`
// in every workspace.
func TestWorkspaceAgentOptions_CarriesTransport(t *testing.T) {
	agent, err := New(map[string]any{
		"work_dir":           t.TempDir(),
		"cmd":                existingCmd(t),
		"opencode_transport": opencodeTransportServer,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	opts := agent.(*Agent).WorkspaceAgentOptions()
	if got := opts["opencode_transport"]; got != opencodeTransportServer {
		t.Fatalf("WorkspaceAgentOptions()[opencode_transport] = %v, want %q", got, opencodeTransportServer)
	}
}

// The per-project server tuning and the CLI path have to survive the workspace
// rebuild too: without them a workspace agent silently reverts to the defaults,
// most visibly turning `opencode_stall_timeout = "off"` back into the 5m
// watchdog the project switched off.
func TestWorkspaceAgentOptions_CarriesServerTuning(t *testing.T) {
	agent, err := New(map[string]any{
		"work_dir":                 t.TempDir(),
		"cmd":                      existingCmd(t) + " --flag",
		"opencode_transport":       opencodeTransportServer,
		"opencode_stall_timeout":   "off",
		"opencode_server_idle_ttl": "30m",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	base := agent.(*Agent)
	opts := base.WorkspaceAgentOptions()

	if got := opts["opencode_stall_timeout"]; got != "off" {
		t.Fatalf("WorkspaceAgentOptions()[opencode_stall_timeout] = %v, want \"off\"", got)
	}
	if got := opts["opencode_server_idle_ttl"]; got != "30m0s" {
		t.Fatalf("WorkspaceAgentOptions()[opencode_server_idle_ttl] = %v, want \"30m0s\"", got)
	}
	cmdArr, ok := opts["cmd"].([]string)
	if !ok || len(cmdArr) != 2 || cmdArr[0] != base.cmd || cmdArr[1] != "--flag" {
		t.Fatalf("WorkspaceAgentOptions()[cmd] = %#v, want [%q --flag]", opts["cmd"], base.cmd)
	}

	rebuilt, err := New(opts)
	if err != nil {
		t.Fatalf("New(rebuilt): %v", err)
	}
	got := rebuilt.(*Agent)
	if got.stallTimeout != serverStallTimeoutDisabled {
		t.Fatalf("rebuilt stall timeout = %v, want the disabled marker", got.stallTimeout)
	}
	if got.serverIdleTTL != 30*time.Minute {
		t.Fatalf("rebuilt idle TTL = %v, want 30m", got.serverIdleTTL)
	}
	if got.cmd != base.cmd || len(got.cliExtraArgs) != 1 || got.cliExtraArgs[0] != "--flag" {
		t.Fatalf("rebuilt cmd = %q %v, want %q [--flag]", got.cmd, got.cliExtraArgs, base.cmd)
	}
}

// A project that configured nothing must not have defaults injected into its
// workspace options: "not set" is what keeps the server transport's default
// stall watchdog in force.
func TestWorkspaceAgentOptions_OmitsUnsetServerTuning(t *testing.T) {
	agent := &Agent{transport: opencodeTransportRun, cmd: defaultOpencodeBin}
	opts := agent.WorkspaceAgentOptions()
	for _, key := range []string{"opencode_stall_timeout", "opencode_server_idle_ttl", "cmd"} {
		if _, present := opts[key]; present {
			t.Fatalf("WorkspaceAgentOptions() unexpectedly carries %q = %v", key, opts[key])
		}
	}
}

// The engine persists agent_session_id from text events only, so a turn aborted
// before any text arrives (/stop during a tool call) must still learn the id up
// front — otherwise the next message starts a fresh conversation.
func TestServerSession_AnnouncesNewSessionID(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSession(t, f, "")

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	evt := collectEvents(t, s.Events(), 1, 5*time.Second)[0]
	if evt.Type != core.EventText || evt.SessionID != "ses_stub" || evt.Content != "" {
		t.Fatalf("first event = %+v, want an empty text event carrying ses_stub", evt)
	}

	f.releaseTurn()
}

// Project modes other than yolo must keep OpenCode's own permission behaviour,
// exactly as the run transport does by omitting --dangerously-skip-permissions.
func TestServerSession_NonYoloKeepsOpenCodePermissions(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "", "default")

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		created, body := f.createCalls, f.createdBody
		f.mu.Unlock()
		if created == 1 {
			if _, ok := body["permission"]; ok {
				t.Fatalf("non-yolo session must not force an allow-all ruleset: %v", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session was never created")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.releaseTurn()
}

// A server restart must not end the session: the event stream reconnects and the
// conversation continues.
func TestServerSession_ReconnectsEventStream(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSession(t, f, "ses_stub")
	waitForSubscriber(t, f)

	f.dropStreams()
	deadline := time.Now().Add(5 * time.Second)
	for f.subscriberCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("session never reconnected to the event stream")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Events after the reconnect still reach the engine. A tool part is used here
	// because text may be buffered for the final result depending on the agent.
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_after", "type": "tool", "tool": "bash", "callID": "call_after",
		"messageID": "msg_after", "sessionID": "ses_stub",
		"state": map[string]any{"status": "running", "input": map[string]any{"command": "echo after"}},
	}))
	got := collectEvents(t, s.Events(), 1, 5*time.Second)
	if got[0].Type != core.EventToolUse || got[0].ToolName != "bash" || got[0].SessionID != "ses_stub" {
		t.Fatalf("event after reconnect = %+v, want the tool_use event", got[0])
	}
}

// Losing the stream mid-turn is a hiccup, not a failed turn: the reader
// reconnects and the session is resynced, so the engine must not be told the turn
// failed (an EventError would finalize the card and end it for good).
func TestServerSession_StreamLossMidTurnStaysTransparent(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_stub")
	waitForSubscriber(t, f)

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	f.dropStreams()
	// No error event while the reader is away, and none after it re-attaches.
	assertNoEventType(t, s.Events(), core.EventError, 1500*time.Millisecond)
	waitForSubscriber(t, f)
	assertNoEventType(t, s.Events(), core.EventError, 500*time.Millisecond)

	// The turn is still alive and its events still reach the engine.
	f.emit(assistantMessageUpdated("ses_stub", "msg_a"))
	f.emit(partUpdated("ses_stub", textPartWithID("prt_a", "msg_a", "still here")))
	if got := collectText(t, s.Events(), 2*time.Second); got != "still here" {
		t.Fatalf("text after reconnect = %q, want the turn to continue", got)
	}
	f.releaseTurn()
}

// A stream gap in the middle of a turn must not lose the answer. Parts announced
// while nothing was listening are replayed from the session itself once the stream
// is back: the protocol-level reconnect is only transparent because of it.
func TestServerSession_ReconnectReplaysMissedParts(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_replay")
	waitForSubscriber(t, f)

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForMessageCount(t, f, 1)

	// The answer appeared while the stream was down, so the session is the only
	// place it exists.
	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithParts("msg_a", "assistant",
			textPartWithID("prt_a", "msg_a", "the full answer"),
			finalStepPartWithID("prt_fin", "msg_a")),
	}
	f.mu.Unlock()

	f.dropStreams()
	waitForSubscriber(t, f)

	if got := collectText(t, s.Events(), 5*time.Second); got != "the full answer" {
		t.Fatalf("replayed text = %q, want the answer produced during the gap", got)
	}

	// The result must carry that answer rather than mark an empty turn over.
	f.emit(sessionIdle("ses_replay"))
	if evt := collectEventType(t, s.Events(), core.EventResult, 3*time.Second); evt.Type != core.EventResult {
		t.Fatalf("event = %+v, want the turn result", evt)
	}
	f.releaseTurn()
}

// Replaying must not duplicate what the engine already has: a text part whose text
// grew across the gap contributes only the tail that was missed.
func TestServerSession_ReconnectReplaysOnlyTheMissingTail(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_tail")
	waitForSubscriber(t, f)

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForMessageCount(t, f, 1)

	f.emit(assistantMessageUpdated("ses_tail", "msg_a"))
	f.emit(partUpdated("ses_tail", textPartWithID("prt_a", "msg_a", "hello ")))
	if got := collectText(t, s.Events(), 2*time.Second); got != "hello " {
		t.Fatalf("live text = %q, want the first chunk", got)
	}

	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithParts("msg_a", "assistant", textPartWithID("prt_a", "msg_a", "hello world")),
	}
	f.mu.Unlock()

	f.dropStreams()
	waitForSubscriber(t, f)

	if got := collectText(t, s.Events(), 5*time.Second); got != "world" {
		t.Fatalf("replayed text = %q, want only the tail the gap swallowed", got)
	}
	f.releaseTurn()
}

// A resumed conversation hands the transport its entire history, and the first
// resync of a freshly started server can land after the turn has already begun
// (Send stops waiting for the stream after streamReadyTimeout and posts the prompt
// anyway). Every message in that history is "first seen" there, so only the ones
// the running turn created may be replayed: replaying the rest pours a whole day
// of answers, tool output and compaction summaries into one turn — observed live
// as a 49-second turn that reported 1239 tool calls and 1.7M input tokens, with
// text from earlier turns in the reply.
func TestServerSession_ResyncDoesNotReplayHistoryIntoARunningTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_history")
	waitForSubscriber(t, f)

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForMessageCount(t, f, 1)

	// What the resumed conversation already contains, all created long before this
	// turn began.
	old := time.Now().Add(-90 * time.Minute).UnixMilli()
	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithRole("msg_old_user", "user"),
		messageWithPartsAt("msg_old_text", "assistant", old,
			textPartWithID("prt_old_text", "msg_old_text", "an answer from an earlier turn")),
		messageWithPartsAt("msg_old_tool", "assistant", old,
			completedToolPart("prt_old_tool", "msg_old_tool", "call_old")),
	}
	f.mu.Unlock()

	// The stream drops mid-turn and reconnects: that reconnect resyncs the session,
	// which is where the history used to come back as this turn's own work.
	f.dropStreams()
	waitForSubscriber(t, f)

	assertNoEvents(t, s.Events(), 2*time.Second)
	if turn := waitForResyncMessage(t, s, "msg_old_text"); turn != 0 {
		t.Fatalf("resynced history message bound to turn %d, want history (0)", turn)
	}
	f.releaseTurn()
}

// The server also re-announces older messages while a turn is running (token
// totals, completion time). Such an announcement must not bind them to the running
// turn: a later resync would then replay that earlier message's remaining parts as
// this turn's own work.
func TestServerSession_UpdatedOldMessageStaysHistory(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_old_update")
	waitForSubscriber(t, f)

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForMessageCount(t, f, 1)

	// An earlier answer, announced again mid-turn with its original creation time.
	old := time.Now().Add(-30 * time.Minute)
	f.emit(map[string]any{
		"type": "message.updated",
		"properties": map[string]any{
			"sessionID": "ses_old_update",
			"info": map[string]any{
				"id": "msg_old", "role": "assistant", "sessionID": "ses_old_update",
				"time": map[string]any{"created": old.UnixMilli()},
			},
		},
	})
	f.emit(partUpdated("ses_old_update", textPartWithID("prt_old", "msg_old", "an earlier answer")))
	f.emit(partUpdated("ses_old_update", stepFinishToolCallsPart()))

	// The announcement itself is a live part, so it does reach the engine.
	if got := collectText(t, s.Events(), 2*time.Second); !strings.Contains(got, "an earlier answer") {
		t.Fatalf("live text = %q, want the announced text", got)
	}

	// The same message comes back in the resync with the rest of its parts, next to
	// the message the running turn produced. Only the turn's own message may be
	// replayed; the earlier one's remaining parts must stay out.
	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithPartsAt("msg_old", "assistant", old.UnixMilli(),
			textPartWithID("prt_old", "msg_old", "an earlier answer"),
			completedToolPart("prt_old_tool", "msg_old", "call_old")),
		messageWithPartsAt("msg_now", "assistant", time.Now().UnixMilli(),
			textPartWithID("prt_now", "msg_now", "the running turn's answer")),
	}
	f.mu.Unlock()

	f.dropStreams()
	waitForSubscriber(t, f)

	// Waiting for the resync also proves it ran with the running turn's message in
	// the list it read. Closing the step afterwards is what delivers the replayed
	// text on a transport that buffers text per step, and a no-op on one that
	// delivers it straight away.
	if turn := waitForResyncMessage(t, s, "msg_now"); turn == 0 {
		t.Fatalf("the running turn's own message was bound to history")
	}
	f.emit(partUpdated("ses_old_update", stepFinishToolCallsPart()))

	// The running turn's own message arrives; the earlier message's tool part would
	// have come before it.
	evt := collectEvents(t, s.Events(), 1, 3*time.Second)[0]
	if evt.Type != core.EventText || !strings.Contains(evt.Content, "the running turn's answer") {
		t.Fatalf("first replayed event = %+v, want only the running turn's text", evt)
	}
	if turn := waitForResyncMessage(t, s, "msg_old"); turn != 0 {
		t.Fatalf("re-announced old message bound to turn %d, want history (0)", turn)
	}
	assertNoEvents(t, s.Events(), 2*time.Second)
	f.releaseTurn()
}

// A mid-turn supplement joins the running turn instead of starting a new one, so it
// must not move the boundary that decides which messages belong to that turn. If it
// did, a resync after a gap would treat the answer the turn already produced as
// history and drop it — the reconnect would end the turn with an empty reply, which
// is the failure this transport exists to prevent.
func TestServerSession_MidTurnSupplementKeepsTheTurnsMessageBoundary(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_ps_boundary")
	waitForSubscriber(t, f)

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForMessageCount(t, f, 1)

	// The answer this turn has already produced, dated before the supplement
	// arrives (and after the turn began).
	produced := time.Now().UnixMilli()
	time.Sleep(5 * time.Millisecond)

	if err := s.Send("/ps supplement", "m2", nil, nil); err != nil {
		t.Fatalf("mid-turn Send: %v", err)
	}
	waitForMessageCount(t, f, 2)

	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithPartsAt("msg_turn", "assistant", produced,
			textPartWithID("prt_turn", "msg_turn", "the answer produced before the supplement")),
	}
	f.mu.Unlock()

	f.dropStreams()
	waitForSubscriber(t, f)

	if turn := waitForResyncMessage(t, s, "msg_turn"); turn == 0 {
		t.Fatalf("the running turn's own message was bound to history")
	}
	// Closing the step delivers the replayed text on a transport that buffers text
	// per step; a transport that delivers it straight away has it already.
	f.emit(partUpdated("ses_ps_boundary", stepFinishToolCallsPart()))

	if got := collectText(t, s.Events(), 3*time.Second); got != "the answer produced before the supplement" {
		t.Fatalf("replayed text = %q, want the running turn's own message", got)
	}
	f.releaseTurn()
}

// The turn boundary is compared in the millisecond unit OpenCode reports, so a
// message created in the same millisecond the turn began still belongs to it —
// dropping it would lose the answer of a turn whose message arrived fast.
func TestServerSession_MessageBelongsToRunningTurn(t *testing.T) {
	s := &serverSession{}
	created := map[string]any{"time": map[string]any{"created": time.Now().UnixMilli()}}
	if s.messageBelongsToRunningTurn(created) {
		t.Fatalf("no turn has begun, so no message can belong to one")
	}

	start := time.Now().UnixMilli()
	s.turnMessageFloor.Store(start)

	cases := []struct {
		name string
		info map[string]any
		want bool
	}{
		{name: "same millisecond as the turn", info: map[string]any{"time": map[string]any{"created": start}}, want: true},
		{name: "after the turn began", info: map[string]any{"time": map[string]any{"created": start + 1}}, want: true},
		{name: "decoded from JSON as float64", info: map[string]any{"time": map[string]any{"created": float64(start + 5)}}, want: true},
		{name: "one millisecond before the turn", info: map[string]any{"time": map[string]any{"created": start - 1}}, want: false},
		{name: "an earlier answer", info: map[string]any{"time": map[string]any{"created": start - 3_600_000}}, want: false},
		{name: "no creation time", info: map[string]any{}, want: false},
		{name: "creation time of another shape", info: map[string]any{"time": map[string]any{"created": "yesterday"}}, want: false},
	}
	for _, tc := range cases {
		if got := s.messageBelongsToRunningTurn(tc.info); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A mid-turn /ps puts two message requests in flight for one turn. Whichever
// returns first must not end the turn: only the last one may, otherwise the engine
// sees a finished answer while the turn is still producing it.
func TestServerSession_ConcurrentRequestsDoNotEndTurnEarly(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "")
	waitForSubscriber(t, f)

	if err := s.Send("first", "m1", nil, nil); err != nil {
		t.Fatalf("first Send: %v", err)
	}
	waitForMessageCount(t, f, 1)
	if err := s.Send("/ps supplement", "m2", nil, nil); err != nil {
		t.Fatalf("mid-turn Send: %v", err)
	}
	waitForMessageCount(t, f, 2)

	// Release exactly one request. The turn still has one running, so it must not
	// be ended from under it (the old code did, after the safety-net wait).
	f.releaseTurn()
	assertNoEventType(t, s.Events(), core.EventResult, 1800*time.Millisecond)
	if !s.turnInFlight.Load() {
		t.Fatalf("turn marked over while a request was still in flight")
	}

	// The last request returning does end it.
	f.releaseTurn()
	if evt := collectEventType(t, s.Events(), core.EventResult, 5*time.Second); evt.Type != core.EventResult {
		t.Fatalf("event = %+v, want the turn result once every request returned", evt)
	}
}

func waitForMessageCount(t *testing.T, f *fakeOpencodeServer, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, msgs := f.counts(); msgs == n {
			return
		}
		if time.Now().After(deadline) {
			_, _, msgs := f.counts()
			t.Fatalf("message requests = %d, want %d", msgs, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// collectText waits for the next non-empty text event, skipping the others (the
// stream-loss error is emitted before the replay).
func collectText(t *testing.T, ch <-chan core.Event, timeout time.Duration) string {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed while waiting for text")
			}
			if evt.Type == core.EventText && evt.Content != "" {
				return evt.Content
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a text event")
		}
	}
}

func collectEventType(t *testing.T, ch <-chan core.Event, want core.EventType, timeout time.Duration) core.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed while waiting for %v", want)
			}
			if evt.Type == want {
				return evt
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %v", want)
		}
	}
}

func assertNoEventType(t *testing.T, ch <-chan core.Event, unwanted core.EventType, d time.Duration) {
	t.Helper()
	timer := time.After(d)
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return
			}
			if evt.Type == unwanted {
				t.Fatalf("event %+v arrived within %s, want none", evt, d)
			}
		case <-timer:
			return
		}
	}
}

func sessionIdle(sessionID string) map[string]any {
	return map[string]any{"type": "session.idle", "properties": map[string]any{"sessionID": sessionID}}
}

func waitForSubscriber(t *testing.T, f *fakeOpencodeServer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.subscriberCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("session never subscribed to the event stream")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The listen address is scraped from the child's stdout, so it must be checked
// before any request (and the basic-auth password) is sent to it.
func TestEnsureLoopbackURL(t *testing.T) {
	cases := []struct {
		raw   string
		want  string
		valid bool
	}{
		{raw: "http://127.0.0.1:4096", want: "http://127.0.0.1:4096", valid: true},
		{raw: "http://localhost:4096", want: "http://localhost:4096", valid: true},
		{raw: "http://[::1]:4096", want: "http://[::1]:4096", valid: true},
		{raw: "http://127.0.0.5:8080", want: "http://127.0.0.5:8080", valid: true},
		{raw: "http://10.0.0.7:4096"},
		{raw: "http://evil.example.com:4096"},
		{raw: "http://169.254.169.254/latest/meta-data"},
		{raw: "file:///etc/passwd"},
		{raw: "://nonsense"},
	}
	for _, tc := range cases {
		got, err := ensureLoopbackURL(tc.raw)
		if tc.valid {
			if err != nil {
				t.Errorf("ensureLoopbackURL(%q) = error %v, want %q", tc.raw, err, tc.want)
				continue
			}
			if got != tc.want {
				t.Errorf("ensureLoopbackURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			continue
		}
		if err == nil {
			t.Errorf("ensureLoopbackURL(%q) = %q, want a refusal", tc.raw, got)
		}
	}
}

// Every request carries the server password, so a redirect must not be followed:
// whatever host the server points at would receive the credentials.
func TestServerRequestsAreNotRedirected(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/leak", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	srv := &opencodeServer{baseURL: redirector.URL, password: "test-password"}
	var out map[string]any
	err := srv.do(context.Background(), http.MethodPost, "/session", map[string]any{}, &out)
	if err == nil {
		t.Fatalf("request through a redirect succeeded, want the 302 to be refused")
	}
	if n := leaked.Load(); n != 0 {
		t.Fatalf("redirect target received %d request(s); the password must not leave the loopback server", n)
	}
}

// The child's output can echo its environment, and that string is embedded in
// logs and in the error shown to the user, so the password must be scrubbed.
func TestServerDiagnosticsRedactThePassword(t *testing.T) {
	tail := newTailBuffer(256)
	tail.WriteString("opencode boot: OPENCODE_SERVER_PASSWORD=s3cret-value\nboom\n")
	srv := &opencodeServer{password: "s3cret-value", logTail: tail}

	got := srv.diagnostics()
	if strings.Contains(got, "s3cret-value") {
		t.Fatalf("diagnostics leaked the password: %q", got)
	}
	if !strings.Contains(got, "boom") {
		t.Fatalf("diagnostics = %q, want the useful lines kept", got)
	}
}

// The startup-failure paths embed captured child output, and that buffer can
// hold the generated password (echoed environment) as well as a listen URL with
// userinfo. Neither may reach the caller-visible error.
func TestWaitForServerURLRedactsSecretsOnStartupFailure(t *testing.T) {
	const password = "s3cret-value"
	tail := newTailBuffer(512)
	tail.WriteString("opencode boot: OPENCODE_SERVER_PASSWORD=" + password + "\n")
	tail.WriteString("listening on http://user:" + password + "@127.0.0.1:4096\n")

	_, err := waitForServerURL(context.Background(), strings.NewReader(""), tail, nil, password)
	if err == nil {
		t.Fatal("expected a startup failure")
	}
	got := err.Error()
	if strings.Contains(got, password) {
		t.Fatalf("startup error leaked the password: %q", got)
	}
	if strings.Contains(got, "user:") {
		t.Fatalf("startup error leaked URL userinfo: %q", got)
	}
	if !strings.Contains(got, "process exited before announcing its address") {
		t.Fatalf("startup error lost the underlying cause: %q", got)
	}
}

// Startup is serialized per workspace so two sessions cannot each spawn a server
// for the same directory; unrelated workspaces keep independent locks.
func TestStartLockIsPerWorkspace(t *testing.T) {
	a1 := startLock("opencode\x00\x00/tmp/ws-a")
	a2 := startLock("opencode\x00\x00/tmp/ws-a")
	b := startLock("opencode\x00\x00/tmp/ws-b")

	if a1 != a2 {
		t.Fatal("same workspace returned different startup locks")
	}
	if a1 == b {
		t.Fatal("different workspaces shared a startup lock")
	}
}

// OpenCode also emits a reason="stop" step-finish when it compacts a
// conversation, so ending the turn on that part would cut a running turn short
// (partial or empty reply). Only session.idle may end the turn.
func TestServerSession_CompactionStepFinishDoesNotEndTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSession(t, f, "ses_stub")
	waitForSubscriber(t, f)

	f.emit(assistantMessageUpdated("ses_stub", "msg_a"))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_step", "type": "step-finish", "reason": "stop",
		"messageID": "msg_a", "sessionID": "ses_stub",
		"tokens": map[string]any{"total": 9436},
	}))
	select {
	case evt := <-s.Events():
		if evt.Type == core.EventResult {
			t.Fatalf("compaction step-finish ended the turn early: %+v", evt)
		}
	case <-time.After(1200 * time.Millisecond):
	}

	// The real end of turn: session.idle.
	f.emit(map[string]any{"type": "session.idle", "properties": map[string]any{"sessionID": "ses_stub"}})
	got := collectEvents(t, s.Events(), 1, 5*time.Second)
	if got[0].Type != core.EventResult {
		t.Fatalf("session.idle produced %+v, want EventResult", got[0])
	}
}

// If the stream never delivers session.idle, the turn must still be closed once
// the message request returns — otherwise the engine waits forever.
func TestServerSession_TurnResultFallbackWhenIdleMissed(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSession(t, f, "ses_stub")

	if err := s.Send("task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	// No session.idle is emitted: release the POST and expect a result anyway.
	// (The session is pre-bound, so no announce event precedes it.)
	f.releaseTurn()
	got := collectEvents(t, s.Events(), 1, 8*time.Second)
	if got[0].Type != core.EventResult || !got[0].Done {
		t.Fatalf("event = %+v, want the turn-closing EventResult", got[0])
	}
}

// A stored agent session can disappear underneath cc-connect (e.g. someone runs
// `opencode session delete`). The run transport recovers by clearing the id; the
// server transport must do the same, otherwise every later message in that
// conversation fails with 404.
func TestServerSession_RecoversFromMissingStoredSession(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSession(t, f, "ses_gone")
	f.missingSessionOnce.Store(true)

	if err := s.Send("hello", "m1", nil, nil); err != nil {
		t.Fatalf("Send after a deleted session = %v, want a transparent recovery", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		create, _, msgs := f.counts()
		// The session was pre-bound, so the single create is the one the recovery
		// performed after the 404; the single message is the successful retry.
		if create >= 1 && msgs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("create=%d messages=%d, want a fresh session and a retried message", create, msgs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.releaseTurn()
}

// The agent buffers per-step text and only hands it over when a step finishes,
// so the transport must flush it at the real turn end — otherwise the engine
// receives an empty reply ((空响应)) even though the agent answered.
func TestServerSession_FlushesBufferedAnswerAtTurnEnd(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSession(t, f, "ses_stub")
	waitForSubscriber(t, f)

	f.emit(assistantMessageUpdated("ses_stub", "msg_a"))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_text", "type": "text", "text": "the answer",
		"messageID": "msg_a", "sessionID": "ses_stub",
	}))
	f.emit(partUpdated("ses_stub", map[string]any{
		"id": "prt_step", "type": "step-finish", "reason": "stop",
		"messageID": "msg_a", "sessionID": "ses_stub",
	}))
	// No turn end yet: a reason="stop" step also appears for compaction, so the
	// turn must stay open until the session reports idle.
	select {
	case evt := <-s.Events():
		if evt.Type == core.EventResult {
			t.Fatalf("step-finish ended the turn: %+v", evt)
		}
	case <-time.After(700 * time.Millisecond):
	}

	f.emit(map[string]any{"type": "session.idle", "properties": map[string]any{"sessionID": "ses_stub"}})
	var result *core.Event
	deadline := time.After(5 * time.Second)
	for result == nil {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				e := evt
				result = &e
			}
		case <-deadline:
			t.Fatalf("no EventResult after session.idle")
		}
	}
	// Agents that buffer step text deliver the answer inside the result; agents
	// that forward each step deliver it as a text event. Either way the result
	// must arrive, and when it carries content it must be the agent's answer.
	if result.Content != "" && !strings.Contains(result.Content, "the answer") {
		t.Fatalf("result content = %q, want the buffered answer", result.Content)
	}
	f.releaseTurn()
}

// permissionAsked builds a permission.asked SSE event, the shape OpenCode uses
// when a tool call needs approval.
func permissionAsked(sessionID, requestID, permission string, patterns ...string) map[string]any {
	raw := make([]any, 0, len(patterns))
	for _, p := range patterns {
		raw = append(raw, p)
	}
	return map[string]any{
		"type": "permission.asked",
		"properties": map[string]any{
			"id":         requestID,
			"sessionID":  sessionID,
			"permission": permission,
			"patterns":   raw,
		},
	}
}

// hasRule reports whether a ruleset body carries the given rule.
func hasRule(body map[string]any, permission, pattern, action string) bool {
	rules, ok := body["permission"].([]any)
	if !ok {
		return false
	}
	for _, raw := range rules {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if rule["permission"] == permission && rule["pattern"] == pattern && rule["action"] == action {
			return true
		}
	}
	return false
}

// A resumed conversation never received the create-time ruleset, so yolo mode
// must push it onto the existing session — otherwise any tool call outside the
// workspace parks the turn on an approval no bridge user can answer (the
// session stays busy and every later message queues behind it).
func TestServerSession_ResumedSessionGetsYoloPermissionRuleset(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "ses_existing", "yolo")
	defer func() { _ = s.Close() }()

	f.holdMessages.Store(true) // keep the turn in flight while the transport attaches
	if err := s.Send("hello", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		sessions, bodys := f.patches()
		if len(sessions) > 0 {
			if sessions[0] != "ses_existing" {
				t.Fatalf("patched session = %q, want the resumed one", sessions[0])
			}
			if !hasRule(bodys[0], "external_directory", "*", "allow") {
				t.Fatalf("ruleset does not allow external_directory: %v", bodys[0])
			}
			if !hasRule(bodys[0], "bash", "*", "allow") {
				t.Fatalf("ruleset does not allow bash: %v", bodys[0])
			}
			// The interactive tools stay denied: nobody can answer them here.
			if !hasRule(bodys[0], "question", "*", "deny") {
				t.Fatalf("ruleset does not deny the question tool: %v", bodys[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no permission ruleset was applied to the resumed session")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A second turn must not repeat the request.
	f.releaseTurn()
	if err := s.Send("again", "", nil, nil); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	f.releaseTurn()
	if sessions, _ := f.patches(); len(sessions) != 1 {
		t.Fatalf("permission ruleset applied %d times, want once", len(sessions))
	}
}

// A brand-new session gets the ruleset from POST /session, so no PATCH is
// needed and, in default mode, no ruleset is sent at all.
func TestServerSession_FreshSessionRulesetOnlyInYoloMode(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "", "yolo")
	defer func() { _ = s.Close() }()
	f.holdMessages.Store(true) // keep the turn in flight while the transport attaches
	if err := s.Send("hello", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if create, _, _ := f.counts(); create != 1 {
		t.Fatalf("create calls = %d, want 1", create)
	}
	f.mu.Lock()
	body := f.createdBody
	f.mu.Unlock()
	if !hasRule(body, "external_directory", "*", "allow") {
		t.Fatalf("create body lacks the yolo ruleset: %v", body)
	}
	if sessions, _ := f.patches(); len(sessions) != 0 {
		t.Fatalf("fresh session was patched %d times, want 0", len(sessions))
	}

	f2 := newFakeOpencodeServer(t)
	s2 := newTestServerSessionWithMode(t, f2, "ses_default", "default")
	defer func() { _ = s2.Close() }()
	f2.holdMessages.Store(true)
	if err := s2.Send("hello", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if sessions, _ := f2.patches(); len(sessions) != 0 {
		t.Fatalf("default mode must not push a ruleset (got %d patches)", len(sessions))
	}
}

// In yolo mode an approval request is answered immediately, exactly as the run
// transport's --dangerously-skip-permissions does; leaving it unanswered is what
// hung the session.
func TestServerSession_PermissionAskedAutoApprovedInYoloMode(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "ses_perm", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	f.emit(permissionAsked("ses_perm", "per_abc", "external_directory", "/usr/local/data/docs/*"))

	deadline := time.Now().Add(2 * time.Second)
	for {
		replies := f.replies()
		if len(replies) > 0 {
			if replies[0].requestID != "per_abc" {
				t.Fatalf("replied to %q, want per_abc", replies[0].requestID)
			}
			if replies[0].reply != "always" {
				t.Fatalf("reply = %q, want always", replies[0].reply)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("permission request was never answered")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Outside yolo mode the request goes to the engine (Allow/Deny prompt) and the
// user's answer is forwarded to OpenCode.
func TestServerSession_PermissionAskedSurfacedInDefaultMode(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "ses_perm", "default")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	f.emit(permissionAsked("ses_perm", "per_xyz", "external_directory", "/srv/data/*"))

	evt := collectEvents(t, s.Events(), 1, 2*time.Second)[0]
	if evt.Type != core.EventPermissionRequest {
		t.Fatalf("event type = %v, want a permission request", evt.Type)
	}
	if evt.RequestID != "per_xyz" || evt.ToolName != "external_directory" {
		t.Fatalf("permission event = %+v, want per_xyz/external_directory", evt)
	}
	if !strings.Contains(evt.ToolInput, "/srv/data/*") {
		t.Fatalf("permission event input = %q, want the requested pattern", evt.ToolInput)
	}

	if err := s.RespondPermission(evt.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatalf("RespondPermission(allow): %v", err)
	}
	if err := s.RespondPermission("per_other", core.PermissionResult{Behavior: "deny"}); err != nil {
		t.Fatalf("RespondPermission(deny): %v", err)
	}

	replies := f.replies()
	if len(replies) != 2 {
		t.Fatalf("replies = %+v, want two", replies)
	}
	if replies[0].reply != "once" {
		t.Fatalf("allow reply = %q, want once", replies[0].reply)
	}
	if replies[1].reply != "reject" {
		t.Fatalf("deny reply = %q, want reject", replies[1].reply)
	}
}

// messageWithRole builds one entry of the GET /session/{id}/message response.
func messageWithRole(id, role string) map[string]any {
	return map[string]any{"info": map[string]any{"id": id, "role": role}}
}

// messageWithParts builds a resync entry whose message already carries its parts.
// The message is dated now, i.e. it is one the running turn created.
func messageWithParts(id, role string, parts ...map[string]any) map[string]any {
	return messageWithPartsAt(id, role, time.Now().UnixMilli(), parts...)
}

// messageWithPartsAt is messageWithParts with an explicit creation time (in
// milliseconds), which is how the transport tells the running turn's messages from
// the conversation's history.
func messageWithPartsAt(id, role string, createdMs int64, parts ...map[string]any) map[string]any {
	anyParts := make([]any, 0, len(parts))
	for _, p := range parts {
		anyParts = append(anyParts, p)
	}
	return map[string]any{
		"info":  map[string]any{"id": id, "role": role, "time": map[string]any{"created": createdMs}},
		"parts": anyParts,
	}
}

// completedToolPart is a finished tool call, the shape a resync replays.
func completedToolPart(id, messageID, callID string) map[string]any {
	return map[string]any{
		"id": id, "type": "tool", "tool": "bash", "callID": callID,
		"messageID": messageID,
		"state": map[string]any{
			"status": "completed",
			"input":  map[string]any{"command": "echo old"},
			"output": "old output",
		},
	}
}

// textPartWithID is a text part with an id, as the real server always sends.
func textPartWithID(id, messageID, text string) map[string]any {
	return map[string]any{"id": id, "type": "text", "messageID": messageID, "text": text}
}

// finalStepPartWithID is the reason="stop" step-finish that closes the answer.
func finalStepPartWithID(id, messageID string) map[string]any {
	return map[string]any{"id": id, "type": "step-finish", "reason": "stop", "messageID": messageID}
}

// sessionCreated announces a session on the stream. Subagent (task) sessions
// carry the parent's id, which is how the transport attributes them to the turn.
func sessionCreated(id, parentID string) map[string]any {
	return map[string]any{
		"type": "session.created",
		"properties": map[string]any{
			"info": map[string]any{"id": id, "parentID": parentID},
		},
	}
}

func textPartOf(messageID, text string) map[string]any {
	return map[string]any{"type": "text", "messageID": messageID, "text": text}
}

// stepFinishToolCallsPart closes a step so the buffered step text is delivered; reason
// "tool-calls" marks it as an intermediate step (the answer path uses "stop").
func stepFinishToolCallsPart() map[string]any {
	return map[string]any{"type": "step-finish", "reason": "tool-calls"}
}

// A stream that opens mid-turn (or reconnects) never announces the messages
// that started earlier, so their parts arrive with an unknown message id. They
// must still reach the engine: dropping them loses the answer, while the run
// transport never filtered by role at all.
func TestServerSession_KeepsPartsFromUnannouncedMessage(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "ses_gap", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	f.emit(partUpdated("ses_gap", textPartOf("msg_never_announced", "the answer")))
	f.emit(partUpdated("ses_gap", stepFinishToolCallsPart()))

	evt := collectEvents(t, s.Events(), 1, 2*time.Second)[0]
	if evt.Type != core.EventText || !strings.Contains(evt.Content, "the answer") {
		t.Fatalf("event = %+v, want the text of the unannounced message", evt)
	}
}

// The resync only needs the tail of the conversation: the role map for the
// messages whose parts can still arrive, and the parts of the running turn. Asking
// for the whole conversation is what made attaching to a long one slow (a session
// of 8000 parts answers with ~28MB), and that delay is what let a turn start before
// its event stream was ready.
func TestServerSession_ResyncAsksOnlyForTheTailOfALongConversation(t *testing.T) {
	f := newFakeOpencodeServer(t)
	// Enough messages that one page cannot hold them all, whatever the page size is.
	messages := resyncMessageTail + 20
	f.mu.Lock()
	for i := 0; i < messages; i++ {
		f.resyncMessages = append(f.resyncMessages, messageWithRole(fmt.Sprintf("msg_old_%03d", i), "assistant"))
	}
	f.mu.Unlock()

	s := newTestServerSession(t, f, "ses_tail_only")
	waitForSubscriber(t, f)

	newest := fmt.Sprintf("msg_old_%03d", messages-1)
	if turn := waitForResyncMessage(t, s, newest); turn != 0 {
		t.Fatalf("newest message bound to turn %d, want history (0) while no turn is running", turn)
	}
	limits := f.resyncLimitRequests()
	if len(limits) != 1 || limits[0] != strconv.Itoa(resyncMessageTail) {
		t.Fatalf("message-list limits = %q, want one request limited to %d", limits, resyncMessageTail)
	}
	s.msgMu.Lock()
	_, knowsOldest := s.assistantMsgs["msg_old_000"]
	s.msgMu.Unlock()
	if knowsOldest {
		t.Fatalf("the whole conversation was fetched: the oldest message reached the role map")
	}

	// A part of a message outside the page is still accepted: an unknown message is
	// never mistaken for the echo of the user's own prompt.
	f.emit(partUpdated("ses_tail_only", textPartOf("msg_old_000", "text of an unfetched message")))
	f.emit(partUpdated("ses_tail_only", stepFinishToolCallsPart()))
	if got := collectText(t, s.Events(), 2*time.Second); !strings.Contains(got, "text of an unfetched message") {
		t.Fatalf("text = %q, want the part of an unfetched message to reach the engine", got)
	}
}

// OpenCode ignores query parameters it does not know, so this covers the defensive
// path for a server or proxy that rejects the page size instead: losing the role map
// costs the answer after a stream gap, so the resync retries unpaged.
func TestServerSession_ResyncFallsBackWhenTheServerRejectsTheLimit(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.rejectResyncLimit.Store(true)
	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithRole("msg_user_old", "user"),
		messageWithRole("msg_assistant_old", "assistant"),
	}
	f.mu.Unlock()

	s := newTestServerSession(t, f, "ses_no_limit")
	waitForSubscriber(t, f)

	if turn := waitForResyncMessage(t, s, "msg_assistant_old"); turn != 0 {
		t.Fatalf("message bound to turn %d, want history (0) while no turn is running", turn)
	}
	limits := f.resyncLimitRequests()
	if len(limits) != 2 || limits[0] != strconv.Itoa(resyncMessageTail) || limits[1] != "" {
		t.Fatalf("message-list limits = %q, want a limited request followed by an unpaged one", limits)
	}

	// The role map is rebuilt by the fallback, so the user's own prompt is still
	// dropped and the assistant text still reaches the engine.
	f.emit(partUpdated("ses_no_limit", textPartOf("msg_user_old", "my own prompt")))
	f.emit(partUpdated("ses_no_limit", textPartOf("msg_assistant_old", "the answer")))
	f.emit(partUpdated("ses_no_limit", stepFinishToolCallsPart()))
	evt := collectEvents(t, s.Events(), 1, 2*time.Second)[0]
	if evt.Type != core.EventText || !strings.Contains(evt.Content, "the answer") {
		t.Fatalf("event = %+v, want the assistant text", evt)
	}
	if strings.Contains(evt.Content, "my own prompt") {
		t.Fatalf("the user echo leaked into the reply: %+v", evt)
	}
}

// The role map is rebuilt from the session's messages when the stream opens, so
// the echo of the user's own prompt is still suppressed even though this
// connection never saw its message.updated event.
func TestServerSession_ResyncsRolesOnAttach(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.mu.Lock()
	f.resyncMessages = []map[string]any{
		messageWithRole("msg_user_old", "user"),
		messageWithRole("msg_assistant_old", "assistant"),
	}
	f.mu.Unlock()

	s := newTestServerSessionWithMode(t, f, "ses_resync", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	// The resync is asynchronous; wait until the role map knows the assistant
	// message (its parts are then accepted without any message.updated).
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.msgMu.Lock()
		_, known := s.assistantMsgs["msg_assistant_old"]
		s.msgMu.Unlock()
		if known {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("role map was never resynced from the session")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// User echo: suppressed. Assistant text: delivered.
	f.emit(partUpdated("ses_resync", textPartOf("msg_user_old", "my own prompt")))
	f.emit(partUpdated("ses_resync", textPartOf("msg_assistant_old", "the answer")))
	f.emit(partUpdated("ses_resync", stepFinishToolCallsPart()))

	evt := collectEvents(t, s.Events(), 1, 2*time.Second)[0]
	if evt.Type != core.EventText || !strings.Contains(evt.Content, "the answer") {
		t.Fatalf("first event = %+v, want the assistant text (the user echo must be dropped)", evt)
	}
	if strings.Contains(evt.Content, "my own prompt") {
		t.Fatalf("user echo leaked into the reply: %+v", evt)
	}
}

// The engine asks the running session for real token usage (reply footer and
// auto-compress decisions). The server transport must report it too — the
// inner session accumulates it from OpenCode's step-finish parts.
func TestServerSession_ReportsContextUsage(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "ses_usage", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)
	if _, ok := any(s.inner).(core.ContextUsageReporter); !ok {
		t.Skip("this base's run session does not report context usage")
	}

	if usage := s.GetContextUsage(); usage != nil {
		t.Fatalf("usage before any step = %+v, want nil", usage)
	}

	f.emit(partUpdated("ses_usage", map[string]any{
		"type":   "step-finish",
		"reason": "tool-calls",
		"tokens": map[string]any{
			"input": 1234, "output": 56, "reasoning": 7, "cache": map[string]any{"read": 89, "write": 10},
		},
	}))

	deadline := time.Now().Add(2 * time.Second)
	for {
		if usage := s.GetContextUsage(); usage != nil {
			if usage.InputTokens != 1234 || usage.OutputTokens != 56 {
				t.Fatalf("usage = %+v, want input 1234 / output 56", usage)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no context usage was reported after a step-finish with tokens")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A server instance is shared by every conversation in a workspace, so a
// session that does not know its own id yet must not swallow other sessions'
// events into this session's reply.
func TestServerSession_IgnoresForeignEventsBeforeOwnID(t *testing.T) {
	f := newFakeOpencodeServer(t)
	s := newTestServerSessionWithMode(t, f, "", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	f.emit(partUpdated("ses_somebody_else", textPartOf("msg_other", "another user's answer")))
	f.emit(partUpdated("ses_somebody_else", stepFinishToolCallsPart()))

	select {
	case evt := <-s.Events():
		t.Fatalf("event from another session leaked into this one: %+v", evt)
	case <-time.After(300 * time.Millisecond):
	}
}

// A turn whose stream goes quiet must be aborted with a visible notice instead
// of hanging until the engine's idle timeout (two hours by default) — the
// session would stay busy the whole time and queue every later message behind
// it. The run transport kills a silent process after the same delay.
func TestServerSession_AbortsStalledTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true) // the turn never finishes on its own
	s := newTestServerSessionWithMode(t, f, "ses_stall", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("slow task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	// One event, then silence.
	f.emit(partUpdated("ses_stall", textPartOf("msg_a", "partial answer")))
	f.emit(partUpdated("ses_stall", stepFinishToolCallsPart()))

	s.stallTimeout = 80 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.stallWatchdog(ctx, 10*time.Millisecond)

	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-s.Events():
			if evt.Type != core.EventResult {
				continue
			}
			if !strings.Contains(evt.Content, "已自动终止") {
				t.Fatalf("stall result = %q, want the timeout notice", evt.Content)
			}
			// The notice now claims the turn before the abort is issued, so the
			// abort may still be in flight when the result is observed.
			abortDeadline := time.After(2 * time.Second)
			for {
				if _, aborts, _ := f.counts(); aborts > 0 {
					return
				}
				select {
				case <-abortDeadline:
					t.Fatalf("stalled turn was ended without aborting the session")
				case <-time.After(10 * time.Millisecond):
				}
			}
		case <-deadline:
			t.Fatalf("stalled turn was never ended")
		}
	}
}

// A task subagent runs for as long as the job takes while the parent session
// emits nothing: its result is the only thing the parent is waiting for. The
// watchdog must read the subagent's own events as progress for the turn, or a
// perfectly healthy long task is aborted at stallTimeout (observed live: a
// 30-minute abort while two explore subagents were still streaming).
func TestServerSession_StallWatchdogCountsSubagentActivity(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSessionWithMode(t, f, "ses_parent", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("explore the backend", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	s.stallTimeout = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.stallWatchdog(ctx, 10*time.Millisecond)

	f.emit(sessionCreated("ses_child", "ses_parent"))
	time.Sleep(30 * time.Millisecond)
	if !s.isChildSession("ses_child") {
		t.Fatalf("subagent session was not attributed to this turn")
	}
	if got := s.lastSessionEvent.Load(); got != 0 {
		t.Fatalf("session.created alone refreshed the watchdog (last=%d)", got)
	}

	// One subagent part must refresh the watchdog even though it is never
	// dispatched to the engine: subagent output is not part of this reply.
	f.emit(partUpdated("ses_child", textPartOf("msg_child", "subagent work")))
	time.Sleep(30 * time.Millisecond)
	if s.lastSessionEvent.Load() == 0 {
		t.Fatalf("subagent event did not refresh the watchdog")
	}
	select {
	case evt := <-s.Events():
		t.Fatalf("subagent event leaked into the reply: %+v", evt)
	default:
	}

	// Keep the subagent busy well past stallTimeout without a single parent
	// event.
	for i := 0; i < 10; i++ {
		time.Sleep(40 * time.Millisecond)
		f.emit(partUpdated("ses_child", textPartOf("msg_child", "subagent work")))
	}
	select {
	case evt := <-s.Events():
		t.Fatalf("subagent activity was not counted, turn ended: %+v", evt)
	default:
	}

	// Silence from both sessions now: the watchdog must fire as before.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-s.Events():
			if evt.Type != core.EventResult {
				continue
			}
			if !strings.Contains(evt.Content, "已自动终止") {
				t.Fatalf("stall result = %q, want the timeout notice", evt.Content)
			}
			return
		case <-deadline:
			t.Fatalf("stalled turn was never ended after the subagent went quiet")
		}
	}
}

// Aborting a stalled turn makes OpenCode emit session.idle right away. The
// notice must already own the turn's single result by then, otherwise the idle
// flush wins the race and the user gets a bare "(空响应)" instead of the reason.
func TestServerSession_StallAbortNoticeWinsOverIdleEcho(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSessionWithMode(t, f, "ses_stall", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("slow task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.emit(partUpdated("ses_stall", textPartOf("msg_a", "partial answer")))

	var claimedAtAbort atomic.Bool
	f.mu.Lock()
	f.onAbort = func() {
		claimedAtAbort.Store(s.inner.resultSent.Load())
		f.emit(map[string]any{
			"type":       "session.idle",
			"properties": map[string]any{"sessionID": "ses_stall"},
		})
	}
	f.mu.Unlock()

	s.abortStalledTurn(time.Minute)

	if !claimedAtAbort.Load() {
		t.Fatalf("abort ran before the timeout notice claimed the turn")
	}

	var results []core.Event
	first := time.After(2 * time.Second)
	for len(results) == 0 {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				results = append(results, evt)
			}
		case <-first:
			t.Fatalf("no result after the stalled turn was aborted")
		}
	}
	// Any duplicate the idle flush still tries to emit must be suppressed by the
	// same claim, so give it a chance to arrive before asserting the count.
	quiet := time.After(150 * time.Millisecond)
drain:
	for {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				results = append(results, evt)
			}
		case <-quiet:
			break drain
		}
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want exactly one", len(results))
	}
	if !strings.Contains(results[0].Content, "已自动终止") {
		t.Fatalf("result = %q, want the timeout notice", results[0].Content)
	}
	if results[0].Content == "" {
		t.Fatalf("result content is empty; the user would see the empty-response placeholder")
	}
}

// opencode_stall_timeout = "off" must actually disable the watchdog. An unset
// timeout also parses to 0, so the off state only works if it is distinct from
// the default — otherwise a project that opted out silently gets the 5m abort.
func TestServerSession_StallWatchdogDisabledNeverAborts(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSessionWithMode(t, f, "ses_off", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("slow task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.emit(partUpdated("ses_off", textPartOf("msg_a", "partial answer")))

	s.stallTimeout = serverStallTimeoutDisabled
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.stallWatchdog(ctx, 10*time.Millisecond)

	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				t.Fatalf("a disabled watchdog ended the turn: %+v", evt)
			}
		case <-deadline:
			if _, aborts, _ := f.counts(); aborts != 0 {
				t.Fatalf("a disabled watchdog aborted the session %d times, want 0", aborts)
			}
			return
		}
	}
}

// Events keep a turn alive: the watchdog must only fire after real silence.
func TestServerSession_StallWatchdogKeepsLiveTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSessionWithMode(t, f, "ses_alive", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("busy task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	s.stallTimeout = 400 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.stallWatchdog(ctx, 20*time.Millisecond)

	for i := 0; i < 12; i++ {
		f.emit(partUpdated("ses_alive", textPartOf("msg_a", "working")))
		time.Sleep(50 * time.Millisecond)
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				t.Fatalf("a live turn was ended by the stall watchdog: %+v", evt)
			}
		default:
		}
	}
	if _, aborts, _ := f.counts(); aborts != 0 {
		t.Fatalf("live turn was aborted %d times, want 0", aborts)
	}
}

// One OpenCode server per workspace is not enough: the provider credentials
// reach it through the process environment (the config's {env:...} placeholder
// is resolved when the process starts), so two chats in one workspace on
// different providers would share whichever key was injected first — observed
// live as "APIError: Invalid token" for a chat on aiapi whose workspace server
// had been started for deepseek. The provider scope is part of the server key.
func TestServerKey_ScopedByProviderCredentials(t *testing.T) {
	base := opencodeServeConfig{cmd: "opencode", workDir: "/tmp/ws"}

	deepseek := base
	deepseek.providerScope = "deepseek\x00sk-deepseek\x00https://api.deepseek.com/v1"
	aiapi := base
	aiapi.providerScope = "aiapi\x00sk-aiapi\x00https://aiapi.uu.cc/v1"

	if serverKey(deepseek) == serverKey(aiapi) {
		t.Fatal("servers on different providers must not share a key")
	}
	// Same provider, same workspace: still shared.
	key := serverKey(deepseek)
	if key != serverKey(deepseek) {
		t.Fatal("the same provider scope must keep one shared server")
	}
	// A rotated key for the same provider must not reuse the old server.
	rotated := base
	rotated.providerScope = "deepseek\x00sk-rotated\x00https://api.deepseek.com/v1"
	if serverKey(rotated) == serverKey(deepseek) {
		t.Fatal("a rotated credential must start a fresh server")
	}
	// Work directories stay isolated as before.
	other := deepseek
	other.workDir = "/tmp/other"
	if serverKey(other) == serverKey(deepseek) {
		t.Fatal("different workspaces must not share a server")
	}
}

// The provider scope alone is not enough: `opencode serve` freezes its whole
// environment at start, so a server shared beyond that environment leaks it.
// Observed live: the dr-kefu project shares a workspace with my-project, so its
// agent inherited the other project's CC_SESSION_KEY and `cc-connect send` (via
// lark-cli in that turn) posted a file into an unrelated chat; the same session
// also lost its own OPENCODE_CONFIG/OPENCODE_PERMISSION and fell back to
// OpenCode's defaults, prompting the user for an external_directory approval the
// project had already allowed. The injected environment is part of the key.
func TestServerKey_ScopedByInjectedEnvironment(t *testing.T) {
	base := opencodeServeConfig{
		cmd:           "opencode",
		workDir:       "/tmp/ws",
		providerScope: "deepseek\x00sk-deepseek\x00https://api.deepseek.com/v1",
	}

	chatA := base
	chatA.extraEnv = []string{
		"CC_PROJECT=dr-kefu",
		"CC_SESSION_KEY=feishu:oc_89b9:ou_72bd",
		"OPENCODE_CONFIG=/usr/local/data/system/dr-kefu/opencode.json",
	}
	chatB := base
	chatB.extraEnv = []string{
		"CC_PROJECT=dr-kefu",
		"CC_SESSION_KEY=feishu:oc_ab47:ou_72bd",
		"OPENCODE_CONFIG=/usr/local/data/system/dr-kefu/opencode.json",
	}
	if serverKey(chatA) == serverKey(chatB) {
		t.Fatal("chats with different session env must not share a server")
	}

	// Same session key, another project's config: a shared server would hand the
	// second project the first one's OPENCODE_CONFIG/OPENCODE_PERMISSION.
	otherProject := base
	otherProject.extraEnv = []string{
		"CC_PROJECT=my-project",
		"CC_SESSION_KEY=feishu:oc_89b9:ou_72bd",
		"OPENCODE_CONFIG=/usr/local/data/system/my-project/opencode.json",
	}
	if serverKey(otherProject) == serverKey(chatA) {
		t.Fatal("projects with different config env must not share a server")
	}

	// The same environment in another order is still the same server, so a chat
	// keeps reusing its own server across turns.
	reordered := base
	reordered.extraEnv = []string{
		"OPENCODE_CONFIG=/usr/local/data/system/dr-kefu/opencode.json",
		"CC_SESSION_KEY=feishu:oc_89b9:ou_72bd",
		"CC_PROJECT=dr-kefu",
	}
	if serverKey(reordered) != serverKey(chatA) {
		t.Fatal("env order must not change the server key")
	}

	// Same workspace, same provider, same env: still shared (that is the point of
	// the server transport).
	same := chatA
	same.extraEnv = append([]string(nil), chatA.extraEnv...)
	if serverKey(same) != serverKey(chatA) {
		t.Fatal("an identical environment must keep one shared server")
	}
}

// When we stop a stalled turn ourselves, OpenCode reports the abort back on the
// stream (and the POST fails with MessageAbortedError). That echo must not reach
// the chat: the user already got the notice explaining the stop. Observed live
// as a raw "❌ MessageAbortedError: Aborted" right after the timeout notice.
func TestServerSession_AbortEchoIsNotRelayed(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	s := newTestServerSessionWithMode(t, f, "ses_echo", "yolo")
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("long task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	s.stallTimeout = 40 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.stallWatchdog(ctx, 10*time.Millisecond)

	var got []core.Event
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-s.Events():
			got = append(got, evt)
			if evt.Type == core.EventResult {
				goto done
			}
			if evt.Type == core.EventError {
				t.Fatalf("abort echo reached the engine: %+v", evt)
			}
		case <-deadline:
			t.Fatalf("stalled turn was never ended; got %+v", got)
		}
	}
done:
	// The stream reports the abort afterwards; it must stay silent.
	f.emit(map[string]any{
		"type":       "session.error",
		"properties": map[string]any{"sessionID": "ses_echo", "error": map[string]any{"name": "MessageAbortedError", "data": map[string]any{"message": "Aborted"}}},
	})
	// So does the interrupted tool, which reports the abort as its error, and the
	// step that the abort closed with a non-normal reason.
	f.emit(partUpdated("ses_echo", map[string]any{
		"type":   "tool",
		"tool":   "task",
		"callID": "call_abort",
		"state": map[string]any{
			"status": "error",
			"error":  "Tool execution aborted",
		},
	}))
	f.emit(partUpdated("ses_echo", map[string]any{
		"type": "step-finish", "reason": "aborted",
	}))
	select {
	case evt := <-s.Events():
		t.Fatalf("abort echo relayed after the turn: %+v", evt)
	case <-time.After(300 * time.Millisecond):
	}
}

// serverRefs reports how many references a server currently has.
func serverRefs(srv *opencodeServer) int {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.refs
}

// liveServerCount reports how many servers this process is tracking.
func liveServerCount() int {
	opencodeServersMu.Lock()
	defer opencodeServersMu.Unlock()
	return len(opencodeServers)
}

func waitForRefs(t *testing.T, srv *opencodeServer, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for serverRefs(srv) != want {
		if time.Now().After(deadline) {
			t.Fatalf("server references = %d, want %d", serverRefs(srv), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A turn holds a reference on its server and drops it when the turn is over, so
// an idle conversation releases the process after the usual grace period
// instead of pinning it for the lifetime of the chat. The next turn takes the
// same server again — a fresh process only costs a restart, never the
// conversation.
func TestServerSession_TurnLeaseIsScopedToTheTurn(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	cfg := opencodeServeConfig{cmd: "opencode", workDir: "/tmp/ws"}
	stub := f.srv()
	s, err := newServerSessionOn(context.Background(), stub, cfg, "openai/gpt-5.6-sol", "yolo", "", "ses_stub")
	if err != nil {
		t.Fatalf("newServerSessionOn: %v", err)
	}
	defer func() { _ = s.Close() }()
	waitForSubscriber(t, f)

	if err := s.Send("first", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := serverRefs(stub); got != 1 {
		t.Fatalf("references while the turn runs = %d, want 1", got)
	}

	f.releaseTurn()
	collectEvents(t, s.Events(), 1, 5*time.Second) // the result event ends the turn
	waitForRefs(t, stub, 0)

	if err := s.Send("second", "m2", nil, nil); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if got := serverRefs(stub); got != 1 {
		t.Fatalf("references during the second turn = %d, want 1", got)
	}

	f.releaseTurn()
	collectEvents(t, s.Events(), 1, 5*time.Second)
	waitForRefs(t, stub, 0)

	if create, _, _ := f.counts(); create != 0 {
		t.Fatalf("resumed conversation created %d sessions, want 0", create)
	}
}

// A turn that is closed while it runs (the engine's /stop, the idle reaper)
// gives its reference back rather than leaking it.
func TestServerSession_CloseDropsTheTurnLease(t *testing.T) {
	f := newFakeOpencodeServer(t)
	f.holdMessages.Store(true)
	cfg := opencodeServeConfig{cmd: "opencode", workDir: "/tmp/ws"}
	stub := f.srv()
	s, err := newServerSessionOn(context.Background(), stub, cfg, "openai/gpt-5.6-sol", "yolo", "", "ses_stub")
	if err != nil {
		t.Fatalf("newServerSessionOn: %v", err)
	}
	waitForSubscriber(t, f)

	if err := s.Send("long task", "m1", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitForRefs(t, stub, 0)
}

// An idle conversation must not start a server on its own: the event-stream
// reader waits for a turn to attach one instead of resurrecting a reaped process
// (and, on a machine without the CLI, instead of trying to exec it).
func TestServerSession_EventStreamDoesNotStartAServer(t *testing.T) {
	f := newFakeOpencodeServer(t)
	cfg := opencodeServeConfig{cmd: "opencode", workDir: "/tmp/ws"}
	s, err := newServerSessionOn(context.Background(), nil, cfg, "openai/gpt-5.6-sol", "yolo", "", "ses_stub")
	if err != nil {
		t.Fatalf("newServerSessionOn: %v", err)
	}
	defer func() { _ = s.Close() }()

	time.Sleep(200 * time.Millisecond)
	if n := liveServerCount(); n != 0 {
		t.Fatalf("idle conversation started %d servers, want 0", n)
	}
	if _, err := s.streamEvents(context.Background()); !errors.Is(err, errNoLiveServer) {
		t.Fatalf("streamEvents on an idle conversation = %v, want errNoLiveServer", err)
	}
	select {
	case evt := <-s.Events():
		t.Fatalf("idle conversation emitted %+v, want silence", evt)
	case <-time.After(500 * time.Millisecond):
	}

	// A turn attaching a server wakes the reader, which then waits for the stream
	// before the prompt goes out.
	s.srvMu.Lock()
	s.srv = f.srv()
	s.srvMu.Unlock()
	s.signalTurn()
	s.waitStreamReady(context.Background(), 2*time.Second)
	waitForSubscriber(t, f)
}

// A server whose idle reap already fired must not be handed to a turn: the reap
// owns the process and is stopping it. That state is only observable through the
// timer, because a fired callback that has not run yet leaves stopped/exited
// unset — the retained turn would then talk to a process on its way out.
func TestRetainServerRefusesAReapThatAlreadyFired(t *testing.T) {
	srv := &opencodeServer{key: "fired-reap"}
	opencodeServersMu.Lock()
	opencodeServers["fired-reap"] = srv
	opencodeServersMu.Unlock()

	fired := make(chan struct{})
	srv.mu.Lock()
	srv.idleTimer = time.AfterFunc(time.Nanosecond, func() { close(fired) })
	srv.mu.Unlock()
	<-fired

	if got, err := retainServer("fired-reap", srv); !errors.Is(err, errServerGone) {
		t.Fatalf("retainServer on a fired reap = (%v, %v), want errServerGone", got, err)
	}
	if n := serverRefs(srv); n != 0 {
		t.Fatalf("references after the refused retain = %d, want 0", n)
	}
	opencodeServersMu.Lock()
	_, present := opencodeServers["fired-reap"]
	opencodeServersMu.Unlock()
	if present {
		t.Fatal("a server whose reap fired must be dropped from the map")
	}
}

// The idle TTL is configurable per project too: it trades memory (a warm
// process per recently used workspace) for restart latency.
func TestParseServerIdleTTL(t *testing.T) {
	cases := []struct {
		raw  any
		want time.Duration
		bad  bool
	}{
		{raw: "", want: 0},
		{raw: "10m", want: 10 * time.Minute},
		{raw: "90s", want: 90 * time.Second},
		{raw: "OFF", want: opencodeServerIdleTTLDisabled},
		{raw: "0", want: opencodeServerIdleTTLDisabled},
		{raw: "nonsense", bad: true},
		{raw: "-5m", bad: true},
	}
	for _, c := range cases {
		got, err := parseServerIdleTTL(c.raw)
		if c.bad {
			if err == nil {
				t.Errorf("parseServerIdleTTL(%v) = %v, want an error", c.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseServerIdleTTL(%v): %v", c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseServerIdleTTL(%v) = %v, want %v", c.raw, got, c.want)
		}
	}

	if serverIdleTTLOrDefault(0) != opencodeServerDefaultIdleTTL {
		t.Error("an unset TTL must fall back to the default")
	}
	if serverIdleTTLOrDefault(3*time.Minute) != 3*time.Minute {
		t.Error("a configured TTL must be used")
	}
	if serverIdleTTLOrDefault(opencodeServerIdleTTLDisabled) != opencodeServerIdleTTLDisabled {
		t.Error("turning recycling off must survive the default")
	}
}

// Releasing a server arms a reap for the project's TTL; a project that turned
// recycling off keeps the process instead of arming one.
func TestReleaseOpencodeServerHonoursTheConfiguredTTL(t *testing.T) {
	off := &opencodeServer{key: "no-reap", refs: 1, idleTTL: opencodeServerIdleTTLDisabled}
	releaseOpencodeServer(off)
	off.mu.Lock()
	timer := off.idleTimer
	off.mu.Unlock()
	if timer != nil {
		t.Fatal("recycling off must not arm an idle reap")
	}

	short := &opencodeServer{key: "short-reap", refs: 1, idleTTL: 30 * time.Millisecond}
	releaseOpencodeServer(short)
	deadline := time.Now().Add(2 * time.Second)
	for {
		short.mu.Lock()
		stopped := short.stopped
		short.mu.Unlock()
		if stopped {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the configured TTL did not reap the released server")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The watchdog threshold is configurable per project: long silent tool calls are
// normal for some workloads.
func TestParseStallTimeout(t *testing.T) {
	cases := []struct {
		raw  any
		want time.Duration
		bad  bool
	}{
		{raw: "", want: 0},
		{raw: "10m", want: 10 * time.Minute},
		{raw: "90s", want: 90 * time.Second},
		{raw: "OFF", want: serverStallTimeoutDisabled},
		{raw: "0", want: serverStallTimeoutDisabled},
		{raw: "nonsense", bad: true},
		{raw: "-5m", bad: true},
	}
	for _, c := range cases {
		got, err := parseStallTimeout(c.raw)
		if c.bad {
			if err == nil {
				t.Errorf("parseStallTimeout(%v) = %v, want an error", c.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseStallTimeout(%v): %v", c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseStallTimeout(%v) = %v, want %v", c.raw, got, c.want)
		}
	}
	if stallTimeoutOrDefault(0) != serverStallTimeout {
		t.Error("an unset timeout must fall back to the default")
	}
	if stallTimeoutOrDefault(7*time.Minute) != 7*time.Minute {
		t.Error("a configured timeout must be used")
	}
	if stallTimeoutOrDefault(serverStallTimeoutDisabled) != serverStallTimeoutDisabled {
		t.Error("turning the watchdog off must survive the default")
	}
}
