package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

type apiModelRecordingLaunch struct {
	resumeID string
	model    string
	effort   string
	session  *controllableAgentSession
}

type apiModelTestAgent struct {
	mu             sync.Mutex
	model          string
	effort         string
	effortsFn      func(model string) []string
	launches       []apiModelRecordingLaunch
	providers      []ProviderConfig
	activeProvider string
}

func (a *apiModelTestAgent) Name() string { return "api-model-test" }

func (a *apiModelTestAgent) StartSession(_ context.Context, sessionID string) (AgentSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := sessionID
	if id == "" {
		id = fmt.Sprintf("sess-%d", len(a.launches)+1)
	}
	sess := newControllableSession(id)
	sess.model = a.model
	sess.reasoningEffort = a.effort
	a.launches = append(a.launches, apiModelRecordingLaunch{
		resumeID: sessionID,
		model:    a.model,
		effort:   a.effort,
		session:  sess,
	})
	return sess, nil
}

func (a *apiModelTestAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}

func (a *apiModelTestAgent) Stop() error { return nil }

func (a *apiModelTestAgent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
	if model == "model-no-effort" {
		a.effort = ""
	}
}

func (a *apiModelTestAgent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return GetProviderModel(a.providers, a.activeProviderIdxLocked(), a.model)
}

func (a *apiModelTestAgent) AvailableModels(_ context.Context) []ModelOption {
	return []ModelOption{{Name: "model-a"}, {Name: "model-b"}, {Name: "model-no-effort"}}
}

func (a *apiModelTestAgent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.effort = effort
}

func (a *apiModelTestAgent) GetReasoningEffort() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.effort
}

func (a *apiModelTestAgent) AvailableReasoningEfforts() []string {
	a.mu.Lock()
	model := GetProviderModel(a.providers, a.activeProviderIdxLocked(), a.model)
	fn := a.effortsFn
	a.mu.Unlock()
	if fn != nil {
		return fn(model)
	}
	if model == "model-no-effort" {
		return nil
	}
	return []string{"low", "medium", "high", "xhigh"}
}

func (a *apiModelTestAgent) activeProviderIdxLocked() int {
	for i := range a.providers {
		if a.providers[i].Name == a.activeProvider {
			return i
		}
	}
	return -1
}

func (a *apiModelTestAgent) recordedLaunches() []apiModelRecordingLaunch {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]apiModelRecordingLaunch, len(a.launches))
	copy(out, a.launches)
	return out
}

type apiModelNoEffortAgent struct {
	mu       sync.Mutex
	model    string
	launches []apiModelRecordingLaunch
}

func (a *apiModelNoEffortAgent) Name() string { return "api-model-no-effort" }
func (a *apiModelNoEffortAgent) StartSession(_ context.Context, sessionID string) (AgentSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := sessionID
	if id == "" {
		id = fmt.Sprintf("sess-%d", len(a.launches)+1)
	}
	sess := newControllableSession(id)
	sess.model = a.model
	a.launches = append(a.launches, apiModelRecordingLaunch{
		resumeID: sessionID,
		model:    a.model,
		session:  sess,
	})
	return sess, nil
}
func (a *apiModelNoEffortAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *apiModelNoEffortAgent) Stop() error                                     { return nil }
func (a *apiModelNoEffortAgent) SetModel(model string)                           { a.mu.Lock(); a.model = model; a.mu.Unlock() }
func (a *apiModelNoEffortAgent) GetModel() string                                { a.mu.Lock(); defer a.mu.Unlock(); return a.model }
func (a *apiModelNoEffortAgent) AvailableModels(_ context.Context) []ModelOption { return nil }

func postAPIModel(t *testing.T, api *APIServer, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	switch v := payload.(type) {
	case string:
		body = []byte(v)
	default:
		var err error
		body, err = json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/model", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleModel(rec, req)
	return rec
}

func TestHandleModel_UpdatesModelEffortAndPersists(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{model: "model-a", effort: "low"}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	var savedModels []string
	e.SetModelSaveFunc(func(m string) error {
		savedModels = append(savedModels, m)
		return nil
	})

	api := &APIServer{engines: map[string]*Engine{"proj": e}}
	rec := postAPIModel(t, api, map[string]any{
		"model":  "model-b",
		"effort": "high",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Model  string `json:"model"`
		Effort string `json:"effort"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Model != "model-b" || got.Effort != "high" {
		t.Fatalf("got %+v, want model-b/high", got)
	}
	if !slices.Equal(savedModels, []string{"model-b"}) {
		t.Fatalf("savedModels = %v, want [model-b]", savedModels)
	}
	if ag.GetReasoningEffort() != "high" {
		t.Fatalf("effort = %q, want high", ag.GetReasoningEffort())
	}
}

func TestHandleModel_RecyclesWarmIdleSessionOnNextTurnWithResume(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{model: "model-a", effort: "low"}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	key := "feishu:oc_1:root:om_1"
	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("failed to lock session")
	}

	// First turn starts with model-a / low and stays warm/idle after completion.
	state1 := e.getOrCreateInteractiveStateWith(key, p, "ctx-1", session, e.sessions, nil, "", key)
	if state1 == nil {
		t.Fatal("state1 nil")
	}
	session.Unlock(lockGen)

	launches := ag.recordedLaunches()
	if len(launches) != 1 || launches[0].model != "model-a" || launches[0].effort != "low" {
		t.Fatalf("initial launches = %+v", launches)
	}
	firstSess := launches[0].session

	// Hot-switch model & effort while session is warm and idle.
	api := &APIServer{engines: map[string]*Engine{"proj": e}}
	rec := postAPIModel(t, api, map[string]any{
		"model":  "model-b",
		"effort": "xhigh",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Next turn recycles the warm session and resumes the same session ID on model-b/xhigh.
	lockGen2, ok := session.TryLock()
	if !ok {
		t.Fatal("failed to lock session for turn 2")
	}
	defer session.Unlock(lockGen2)

	state2 := e.getOrCreateInteractiveStateWith(key, p, "ctx-2", session, e.sessions, nil, "", key)
	if state2 == nil {
		t.Fatal("state2 nil")
	}
	if !isClosed(firstSess.closed) {
		t.Fatal("warm idle session was not closed during recycle")
	}
	launches = ag.recordedLaunches()
	if len(launches) != 2 {
		t.Fatalf("launches count = %d, want 2", len(launches))
	}
	if launches[1].resumeID != "sess-1" || launches[1].model != "model-b" || launches[1].effort != "xhigh" {
		t.Fatalf("second launch = %+v, want resumeID=sess-1 model=model-b effort=xhigh", launches[1])
	}
}

func TestHandleModel_DoesNotInterruptBusyTurnAndDefersSessionRestart(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{model: "model-a", effort: "low"}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	key := "feishu:oc_1:root:om_busy"
	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("failed to lock session")
	}
	state := e.getOrCreateInteractiveStateWith(key, p, "ctx-1", session, e.sessions, nil, "", key)
	if state == nil {
		t.Fatal("state nil")
	}
	firstSess := ag.recordedLaunches()[0].session

	api := &APIServer{engines: map[string]*Engine{"proj": e}}
	rec := postAPIModel(t, api, map[string]any{
		"model":  "model-b",
		"effort": "high",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if isClosed(firstSess.closed) {
		t.Fatal("POST /model interrupted in-flight busy session")
	}

	// Complete the in-flight turn: reply is delivered, then drain closes old session.
	firstSess.events <- Event{Type: EventResult, Content: "finished on model-a", Done: true}
	e.processInteractiveEvents(state, session, e.sessions, key, "m1", time.Now(), nil, nil, "ctx-1", lockGen)
	if !slices.Contains(p.getSent(), "finished on model-a") {
		t.Fatalf("sent = %v, want in-flight turn output delivered", p.getSent())
	}
	if isClosed(firstSess.closed) {
		t.Fatal("session closed prematurely before drain")
	}
	if !e.drainPendingMessages(state, session, e.sessions, key, lockGen) {
		t.Fatal("drainPendingMessages did not unlock")
	}
	if !isClosed(firstSess.closed) {
		t.Fatal("deferred restart did not close stale session after turn completion")
	}

	// Subsequent turn spawns on model-b/high with resumed session ID.
	lockGen2, ok := session.TryLock()
	if !ok {
		t.Fatal("failed to lock session for next turn")
	}
	defer session.Unlock(lockGen2)
	_ = e.getOrCreateInteractiveStateWith(key, p, "ctx-2", session, e.sessions, nil, "", key)
	launches := ag.recordedLaunches()
	if len(launches) != 2 || launches[1].resumeID != "sess-1" || launches[1].model != "model-b" || launches[1].effort != "high" {
		t.Fatalf("launches = %+v", launches)
	}
}

func TestHandleModel_ClearsEffortAndHandlesModelDependentValidation(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{model: "model-a", effort: "high"}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	var savedModels []string
	e.SetModelSaveFunc(func(m string) error { savedModels = append(savedModels, m); return nil })

	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	// Invalid effort when switching to model-no-effort must return 400 and roll back model-a and high.
	rec := postAPIModel(t, api, map[string]any{
		"model":  "model-no-effort",
		"effort": "high",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported effort on model-no-effort, got %d (%s)", rec.Code, rec.Body.String())
	}
	if ag.GetModel() != "model-a" || ag.GetReasoningEffort() != "high" {
		t.Fatalf("model/effort not rolled back: %q/%q", ag.GetModel(), ag.GetReasoningEffort())
	}

	// Clearing effort when switching to model-no-effort succeeds.
	rec = postAPIModel(t, api, map[string]any{
		"model":  "model-no-effort",
		"effort": "",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 clearing effort on model-no-effort, got %d (%s)", rec.Code, rec.Body.String())
	}
	if ag.GetModel() != "model-no-effort" || ag.GetReasoningEffort() != "" {
		t.Fatalf("after clear: %q/%q", ag.GetModel(), ag.GetReasoningEffort())
	}
	if savedModels[len(savedModels)-1] != "model-no-effort" {
		t.Fatalf("savedModels=%v", savedModels)
	}
}

func TestHandleModel_AgentWithoutEffortSwitcher(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelNoEffortAgent{model: "m1"}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	// Warm session on m1.
	key := "feishu:oc_1:root:om_no_eff"
	session := e.sessions.GetOrCreateActive(key)
	lockGen, _ := session.TryLock()
	_ = e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	session.Unlock(lockGen)
	firstSess := ag.launches[0].session

	// Non-empty effort on an agent without ReasoningEffortSwitcher is rejected.
	rec := postAPIModel(t, api, map[string]any{"model": "m1", "effort": "high"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Empty effort succeeds and bumps config gen.
	rec = postAPIModel(t, api, map[string]any{"model": "m1", "effort": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	lockGen2, _ := session.TryLock()
	defer session.Unlock(lockGen2)
	_ = e.getOrCreateInteractiveStateWith(key, p, "ctx2", session, e.sessions, nil, "", key)
	if !isClosed(firstSess.closed) {
		t.Fatal("warm session not recycled after runtimeConfigGen bump")
	}
}

func TestHandleModel_RequestValidationAndUnixSocket(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{model: "model-a"}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	dir, err := os.MkdirTemp("/tmp", "ccmodel")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	srv, err := NewAPIServer(dir)
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	srv.RegisterEngine("proj", e)
	srv.Start()
	t.Cleanup(srv.Stop)

	sendUnix := func(method, rawBody string) (int, string) {
		conn, err := net.DialTimeout("unix", srv.SocketPath(), time.Second)
		if err != nil {
			t.Fatalf("dial unix: %v", err)
		}
		defer func() { _ = conn.Close() }()
		reqStr := fmt.Sprintf("%s /model HTTP/1.1\r\nHost: cc-connect\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			method, len(rawBody), rawBody)
		if _, err := conn.Write([]byte(reqStr)); err != nil {
			t.Fatalf("write: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	if code, _ := sendUnix(http.MethodGet, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /model status = %d, want 405", code)
	}
	if code, _ := sendUnix(http.MethodPost, `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty payload status = %d, want 400", code)
	}
	if code, _ := sendUnix(http.MethodPost, `{"model":"   "}`); code != http.StatusBadRequest {
		t.Fatalf("empty model status = %d, want 400", code)
	}
	if code, _ := sendUnix(http.MethodPost, `{"unknown":1,"model":"model-b"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", code)
	}
	if code, _ := sendUnix(http.MethodPost, `{"project":"missing","model":"model-b"}`); code != http.StatusNotFound {
		t.Fatalf("unknown project status = %d, want 404", code)
	}
	if code, body := sendUnix(http.MethodPost, `{"model":"model-b","effort":"medium"}`); code != http.StatusOK {
		t.Fatalf("valid POST /model status = %d, body = %s", code, body)
	}
}
