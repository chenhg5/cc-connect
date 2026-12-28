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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type apiModelRecordingLaunch struct {
	resumeID       string
	model          string
	rawModel       string
	effort         string
	activeProvider string
	providerModel  string
	session        *controllableAgentSession
}

type apiModelTestAgent struct {
	mu             sync.Mutex
	model          string
	effort         string
	effortsFn      func(model string) []string
	launches       []apiModelRecordingLaunch
	providers      []ProviderConfig
	activeProvider string
	stepDelay      time.Duration
	autoReply      bool
}

func (a *apiModelTestAgent) Name() string { return "api-model-test" }

func (a *apiModelTestAgent) StartSession(_ context.Context, sessionID string) (AgentSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := sessionID
	if id == "" {
		id = fmt.Sprintf("sess-%d", len(a.launches)+1)
	}
	model := GetProviderModel(a.providers, a.activeProviderIdxLocked(), a.model)
	var provModel string
	if idx := a.activeProviderIdxLocked(); idx >= 0 {
		provModel = a.providers[idx].Model
	}
	sess := newControllableSession(id)
	sess.model = model
	sess.reasoningEffort = a.effort
	if a.autoReply {
		sess.events <- Event{Type: EventResult, Content: "ok", Done: true}
	}
	a.launches = append(a.launches, apiModelRecordingLaunch{
		resumeID:       sessionID,
		model:          model,
		rawModel:       a.model,
		effort:         a.effort,
		activeProvider: a.activeProvider,
		providerModel:  provModel,
		session:        sess,
	})
	return sess, nil
}

func (a *apiModelTestAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}

func (a *apiModelTestAgent) Stop() error { return nil }

func (a *apiModelTestAgent) SetModel(model string) {
	a.mu.Lock()
	a.model = model
	if model == "model-no-effort" {
		a.effort = ""
	}
	delay := a.stepDelay
	a.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
}

func (a *apiModelTestAgent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return GetProviderModel(a.providers, a.activeProviderIdxLocked(), a.model)
}

func (a *apiModelTestAgent) AvailableModels(_ context.Context) []ModelOption {
	return []ModelOption{
		{Name: "model-a"},
		{Name: "model-b"},
		{Name: "model-alpha"},
		{Name: "model-beta"},
		{Name: "model-no-effort"},
	}
}

func (a *apiModelTestAgent) SetReasoningEffort(effort string) {
	a.mu.Lock()
	a.effort = effort
	delay := a.stepDelay
	a.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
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

func (a *apiModelTestAgent) SetProviders(providers []ProviderConfig) {
	a.mu.Lock()
	a.providers = append([]ProviderConfig(nil), providers...)
	a.mu.Unlock()
}

func (a *apiModelTestAgent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	if name == "" {
		a.activeProvider = ""
		delay := a.stepDelay
		a.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		return true
	}
	found := false
	for i := range a.providers {
		if a.providers[i].Name == name {
			a.activeProvider = name
			found = true
			break
		}
	}
	delay := a.stepDelay
	a.mu.Unlock()
	if found && delay > 0 {
		time.Sleep(delay)
	}
	return found
}

func (a *apiModelTestAgent) GetActiveProvider() *ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	idx := a.activeProviderIdxLocked()
	if idx < 0 {
		return nil
	}
	cp := a.providers[idx]
	return &cp
}

func (a *apiModelTestAgent) ListProviders() []ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]ProviderConfig, len(a.providers))
	copy(out, a.providers)
	return out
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

func TestHandleModel_ConcurrentModelEffortAndSpawnConsistency(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{
		model:     "model-alpha",
		effort:    "alpha-low",
		stepDelay: 100 * time.Microsecond,
		autoReply: true,
		effortsFn: func(model string) []string {
			switch model {
			case "model-alpha":
				return []string{"alpha-low", "alpha-high"}
			case "model-beta":
				return []string{"beta-low", "beta-high"}
			case "model-no-effort":
				return nil
			default:
				return nil
			}
		},
	}
	isValidPair := func(model, effort string) bool {
		switch model {
		case "model-alpha":
			return effort == "alpha-low" || effort == "alpha-high"
		case "model-beta":
			return effort == "beta-low" || effort == "beta-high"
		case "model-no-effort":
			return effort == ""
		default:
			return false
		}
	}

	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	var saveMu sync.Mutex
	var savedModels []string
	e.SetModelSaveFunc(func(m string) error {
		saveMu.Lock()
		savedModels = append(savedModels, m)
		saveMu.Unlock()
		return nil
	})

	const iterations = 40
	var wg sync.WaitGroup

	// 1. Concurrent valid POST /model updates.
	wg.Add(1)
	go func() {
		defer wg.Done()
		updates := []struct{ m, e string }{
			{"model-alpha", "alpha-high"},
			{"model-beta", "beta-low"},
			{"model-beta", "beta-high"},
			{"model-alpha", "alpha-low"},
			{"model-no-effort", ""},
		}
		for i := 0; i < iterations; i++ {
			u := updates[i%len(updates)]
			m, ef := u.m, u.e
			gotM, gotE, err := e.SetRuntimeModelAndEffort(&m, &ef)
			if err != nil {
				t.Errorf("valid SetRuntimeModelAndEffort(%q, %q) error: %v", m, ef, err)
				return
			}
			if !isValidPair(gotM, gotE) {
				t.Errorf("SetRuntimeModelAndEffort returned mismatched pair (%q, %q)", gotM, gotE)
				return
			}
		}
	}()

	// 2. Concurrent invalid-effort POST /model calls triggering rollbacks.
	wg.Add(1)
	go func() {
		defer wg.Done()
		bad := []struct{ m, e string }{
			{"model-beta", "alpha-high"},
			{"model-alpha", "beta-low"},
			{"model-no-effort", "alpha-low"},
		}
		for i := 0; i < iterations; i++ {
			u := bad[i%len(bad)]
			m, ef := u.m, u.e
			if _, _, err := e.SetRuntimeModelAndEffort(&m, &ef); err == nil {
				t.Errorf("expected invalid pair (%q, %q) to fail", m, ef)
				return
			}
		}
	}()

	// 3. Concurrent ordinary /model and /reasoning switches (slash commands + card actions).
	wg.Add(1)
	go func() {
		defer wg.Done()
		efforts := []string{"alpha-low", "alpha-high", "beta-low", "beta-high"}
		for i := 0; i < iterations; i++ {
			if i%4 == 0 {
				e.cmdModel(p, &Message{SessionKey: "feishu:cmd_model", ReplyCtx: "ctx"}, []string{"switch", "model-no-effort"})
			} else if i%2 == 0 {
				e.cmdReasoning(p, &Message{SessionKey: "feishu:cmd_reasoning", ReplyCtx: "ctx"}, []string{efforts[i%len(efforts)]})
			} else {
				e.executeCardAction("/reasoning", efforts[i%len(efforts)], "feishu:card_reasoning")
			}
		}
	}()

	// 4. Concurrent session spawns & warm idle session reuses/recycles.
	for worker := 0; worker < 2; worker++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("feishu:spawn_%d", id)
			sess := e.sessions.GetOrCreateActive(key)
			for i := 0; i < iterations; i++ {
				lockGen, ok := sess.TryLock()
				if !ok {
					t.Errorf("worker %d iter %d: TryLock failed", id, i)
					return
				}
				st := e.getOrCreateInteractiveStateWith(key, p, "ctx", sess, e.sessions, nil, "", key)
				if st == nil {
					sess.Unlock(lockGen)
					t.Errorf("worker %d iter %d: nil state", id, i)
					return
				}
				if st.hasRuntimeConfig && !isValidPair(st.spawnedModel, st.spawnedEffort) {
					sess.Unlock(lockGen)
					t.Errorf("worker %d iter %d: state recorded mismatched pair (%q, %q)", id, i, st.spawnedModel, st.spawnedEffort)
					return
				}
				sess.Unlock(lockGen)
			}
		}(worker)
	}

	// 5. Concurrent HandleRelay session spawns on e.agent.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations/2; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := e.HandleRelay(ctx, "other", "feishu:relay_src", "ping")
			cancel()
			if err != nil {
				t.Errorf("HandleRelay iter %d error: %v", i, err)
				return
			}
		}
	}()

	wg.Wait()

	launches := ag.recordedLaunches()
	if len(launches) < 10 {
		t.Fatalf("expected substantial concurrent StartSession launches, got %d", len(launches))
	}
	for i, l := range launches {
		if !isValidPair(l.model, l.effort) {
			t.Fatalf("launch[%d] observed mismatched (model, effort) = (%q, %q)", i, l.model, l.effort)
		}
	}
	finalM, finalE, _ := e.runtimeConfigSnapshot(ag)
	if !isValidPair(finalM, finalE) {
		t.Fatalf("final agent state has mismatched (model, effort) = (%q, %q)", finalM, finalE)
	}
	saveMu.Lock()
	defer saveMu.Unlock()
	if len(savedModels) == 0 {
		t.Fatal("expected modelSaveFunc to be invoked")
	}
}

func TestHandleModel_ConcurrentProviderSwitchAndSpawnConsistency(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	initialProviders := []ProviderConfig{
		{Name: "prov-a", BaseURL: "https://a.example", Model: "model-a"},
		{Name: "prov-b", BaseURL: "https://b.example", Model: "model-b"},
	}
	ag := &apiModelTestAgent{
		model:          "model-a",
		effort:         "low",
		providers:      append([]ProviderConfig(nil), initialProviders...),
		activeProvider: "prov-a",
		stepDelay:      100 * time.Microsecond,
		autoReply:      true,
	}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetProviderSaveFunc(func(string) error { return nil })
	e.SetProviderModelSaveFunc(func(string, string) error { return nil })
	e.SetProviderAddSaveFunc(func(ProviderConfig) error { return nil })
	e.SetProviderRemoveSaveFunc(func(string) error { return nil })
	e.SetModelSaveFunc(func(string) error { return nil })

	const iterations = 35
	var wg sync.WaitGroup

	// 1. Concurrent ordinary /provider switch, card action, add/remove, and clear.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			switch i % 5 {
			case 0:
				e.cmdProvider(p, &Message{SessionKey: "feishu:prov_cmd", ReplyCtx: "ctx"}, []string{"switch", "prov-a"})
			case 1:
				e.cmdProvider(p, &Message{SessionKey: "feishu:prov_cmd", ReplyCtx: "ctx"}, []string{"switch", "prov-b"})
			case 2:
				e.executeCardAction("/provider", "prov-a", "feishu:prov_card")
			case 3:
				e.cmdProvider(p, &Message{SessionKey: "feishu:prov_cmd", ReplyCtx: "ctx"}, []string{"add", "prov-temp", "key", "https://t.example", "model-a"})
				e.cmdProvider(p, &Message{SessionKey: "feishu:prov_cmd", ReplyCtx: "ctx"}, []string{"remove", "prov-temp"})
			case 4:
				e.cmdProvider(p, &Message{SessionKey: "feishu:prov_cmd", ReplyCtx: "ctx"}, []string{"clear"})
			}
		}
	}()

	// 2. Concurrent POST /model updates & invalid rollbacks.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			m := "model-a"
			ef := "low"
			if i%2 == 1 {
				m = "model-b"
				ef = "high"
			}
			if _, _, err := e.SetRuntimeModelAndEffort(&m, &ef); err != nil {
				t.Errorf("SetRuntimeModelAndEffort(%q, %q) error: %v", m, ef, err)
				return
			}
			badEff := "unsupported-effort"
			if _, _, err := e.SetRuntimeModelAndEffort(&m, &badEff); err == nil {
				t.Errorf("expected invalid effort error")
				return
			}
		}
	}()

	// 3. Concurrent session spawns & warm idle reuses.
	wg.Add(1)
	go func() {
		defer wg.Done()
		key := "feishu:prov_spawn"
		sess := e.sessions.GetOrCreateActive(key)
		for i := 0; i < iterations; i++ {
			lockGen, ok := sess.TryLock()
			if !ok {
				t.Errorf("TryLock failed at iter %d", i)
				return
			}
			_ = e.getOrCreateInteractiveStateWith(key, p, "ctx", sess, e.sessions, nil, "", key)
			sess.Unlock(lockGen)
		}
	}()

	// 4. Concurrent HandleRelay spawns.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations/2; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := e.HandleRelay(ctx, "other", "feishu:prov_relay", "ping")
			cancel()
			if err != nil {
				t.Errorf("HandleRelay iter %d error: %v", i, err)
				return
			}
		}
	}()

	wg.Wait()

	launches := ag.recordedLaunches()
	if len(launches) < 10 {
		t.Fatalf("expected substantial launches, got %d", len(launches))
	}
	for i, l := range launches {
		if l.activeProvider != "" && l.providerModel != "" && l.rawModel != l.providerModel {
			t.Fatalf("launch[%d] caught provider/model mismatch: activeProvider=%q providerModel=%q rawModel=%q",
				i, l.activeProvider, l.providerModel, l.rawModel)
		}
	}
}

func TestHandleModel_WarmAndBusySessionsTrackOrdinarySwitchAndReload(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{
		model:  "model-a",
		effort: "low",
		providers: []ProviderConfig{
			{Name: "prov-a", BaseURL: "https://a.example", Model: "model-a"},
			{Name: "prov-b", BaseURL: "https://b.example", Model: "model-b"},
		},
		activeProvider: "prov-a",
	}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	// Start a warm idle session on chat1.
	key1 := "feishu:chat1"
	sess1 := e.sessions.GetOrCreateActive(key1)
	gen1, ok := sess1.TryLock()
	if !ok {
		t.Fatal("TryLock failed")
	}
	_ = e.getOrCreateInteractiveStateWith(key1, p, "ctx1", sess1, e.sessions, nil, "", key1)
	sess1.Unlock(gen1)
	firstSess1 := ag.recordedLaunches()[0].session

	// An ordinary /reasoning switch from another chat must still bump runtimeConfigGen
	// so chat1's warm idle session recycles on its next turn.
	e.cmdReasoning(p, &Message{SessionKey: "feishu:other", ReplyCtx: "ctx"}, []string{"high"})

	gen2, ok := sess1.TryLock()
	if !ok {
		t.Fatal("TryLock 2 failed")
	}
	state1 := e.getOrCreateInteractiveStateWith(key1, p, "ctx1", sess1, e.sessions, nil, "", key1)
	if !isClosed(firstSess1.closed) {
		t.Fatal("warm session on chat1 was not recycled after ordinary /reasoning switch")
	}
	secondSess1 := ag.recordedLaunches()[1].session

	// Keep chat1 busy while ReloadProviders runs; the in-flight turn must not be
	// interrupted, and drainPendingMessages must defer-restart afterwards.
	n := e.ReloadProviders([]ProviderConfig{
		{Name: "prov-a", BaseURL: "https://a2.example", Model: "model-a"},
		{Name: "prov-b", BaseURL: "https://b.example", Model: "model-b"},
	}, "prov-b")
	if n != 2 {
		t.Fatalf("ReloadProviders count = %d, want 2", n)
	}
	if isClosed(secondSess1.closed) {
		t.Fatal("ReloadProviders interrupted an in-flight busy session")
	}

	secondSess1.events <- Event{Type: EventResult, Content: "done", Done: true}
	e.processInteractiveEvents(state1, sess1, e.sessions, key1, "m1", time.Now(), nil, nil, "ctx1", gen2)
	if !e.drainPendingMessages(state1, sess1, e.sessions, key1, gen2) {
		t.Fatal("drainPendingMessages did not unlock")
	}
	if !isClosed(secondSess1.closed) {
		t.Fatal("busy session did not defer-restart after ReloadProviders")
	}
}

func TestHandleModel_StaleCmdReasoningRejectedAfterConcurrentModelSwitch(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &apiModelTestAgent{
		model:     "model-alpha",
		effort:    "alpha-low",
		stepDelay: 500 * time.Microsecond,
		effortsFn: func(model string) []string {
			switch model {
			case "model-alpha":
				return []string{"alpha-low", "alpha-high"}
			case "model-beta":
				return []string{"beta-low", "beta-high"}
			default:
				return nil
			}
		},
	}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)

	var started atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		started.Store(true)
		m := "model-beta"
		ef := "beta-high"
		if _, _, err := e.SetRuntimeModelAndEffort(&m, &ef); err != nil {
			t.Errorf("SetRuntimeModelAndEffort failed: %v", err)
		}
	}()
	for !started.Load() {
		time.Sleep(10 * time.Microsecond)
	}
	e.cmdReasoning(p, &Message{SessionKey: "feishu:chat1", ReplyCtx: "ctx"}, []string{"alpha-high"})
	<-done

	m, ef, _ := e.runtimeConfigSnapshot(ag)
	if (m == "model-beta" && ef != "beta-high") || (m == "model-alpha" && ef != "alpha-high") {
		t.Fatalf("unexpected mismatched state after concurrent switch: (%q, %q)", m, ef)
	}
}

type sessionModelTestAgent struct {
	*apiModelTestAgent
}

func (a *sessionModelTestAgent) StartSessionWithModel(ctx context.Context, sessionID, model string) (AgentSession, error) {
	return a.StartSessionWithReasoningEffort(ctx, sessionID, model, "")
}

func (a *sessionModelTestAgent) StartSessionWithReasoningEffort(_ context.Context, sessionID, model, effort string) (AgentSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := sessionID
	if id == "" {
		id = fmt.Sprintf("sess-%d", len(a.launches)+1)
	}
	effModel := model
	if effModel == "" {
		effModel = GetProviderModel(a.providers, a.activeProviderIdxLocked(), a.model)
	}
	effEffort := effort
	if effEffort == "" {
		effEffort = a.effort
	}
	sess := newControllableSession(id)
	sess.model = effModel
	sess.reasoningEffort = effEffort
	if a.autoReply {
		sess.events <- Event{Type: EventResult, Content: "ok", Done: true}
	}
	a.launches = append(a.launches, apiModelRecordingLaunch{
		resumeID:       sessionID,
		model:          effModel,
		rawModel:       a.model,
		effort:         effEffort,
		activeProvider: a.activeProvider,
		session:        sess,
	})
	return sess, nil
}

func (a *sessionModelTestAgent) AvailableReasoningEffortsForModel(model string) []string {
	a.mu.Lock()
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

func TestHandleModel_SessionKeyPinsOnlyTargetSession(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	keyA := "feishu:oc_a"
	keyB := "feishu:oc_b"
	sessA := e.sessions.GetOrCreateActive(keyA)
	genA, ok := sessA.TryLock()
	if !ok {
		t.Fatal("TryLock A failed")
	}
	_ = e.getOrCreateInteractiveStateWith(keyA, p, "ctxA", sessA, e.sessions, nil, "", keyA)
	sessA.Unlock(genA)
	firstA := ag.recordedLaunches()[0].session

	rec := postAPIModel(t, api, map[string]any{
		"session_key": keyB,
		"model":       "model-b",
		"effort":      "high",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Model    string `json:"model"`
		Effort   string `json:"effort"`
		Deferred bool   `json:"deferred"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Model != "model-b" || got.Effort != "high" || got.Deferred {
		t.Fatalf("got %+v, want model-b/high deferred=false", got)
	}
	if ag.GetModel() != "model-a" || ag.GetReasoningEffort() != "low" {
		t.Fatalf("default mutated: %s/%s", ag.GetModel(), ag.GetReasoningEffort())
	}
	if isClosed(firstA.closed) {
		t.Fatal("session A was unexpectedly recycled by session B switch")
	}

	sessB := e.sessions.GetOrCreateActive(keyB)
	genB, ok := sessB.TryLock()
	if !ok {
		t.Fatal("TryLock B failed")
	}
	_ = e.getOrCreateInteractiveStateWith(keyB, p, "ctxB", sessB, e.sessions, nil, "", keyB)
	sessB.Unlock(genB)
	launches := ag.recordedLaunches()
	if len(launches) != 2 || launches[1].model != "model-b" || launches[1].effort != "high" {
		t.Fatalf("unexpected launches: %+v", launches)
	}

	genA2, ok := sessA.TryLock()
	if !ok {
		t.Fatal("TryLock A2 failed")
	}
	_ = e.getOrCreateInteractiveStateWith(keyA, p, "ctxA", sessA, e.sessions, nil, "", keyA)
	sessA.Unlock(genA2)
	if isClosed(firstA.closed) {
		t.Fatal("session A did not reuse its original live session")
	}
}

func TestHandleModel_SessionKeyDeferredWhileBusy(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	key := "feishu:oc_busy"
	sess := e.sessions.GetOrCreateActive(key)
	gen, ok := sess.TryLock()
	if !ok {
		t.Fatal("TryLock failed")
	}
	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", sess, e.sessions, nil, "", key)
	first := ag.recordedLaunches()[0].session

	rec := postAPIModel(t, api, map[string]any{
		"session_key": key,
		"model":       "model-b",
		"effort":      "high",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Deferred bool `json:"deferred"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.Deferred {
		t.Fatal("expected deferred=true while turn is busy")
	}
	if isClosed(first.closed) {
		t.Fatal("in-flight session was closed prematurely")
	}

	first.events <- Event{Type: EventResult, Content: "done", Done: true}
	e.processInteractiveEvents(state, sess, e.sessions, key, "m1", time.Now(), nil, nil, "ctx", gen)
	if !e.drainPendingMessages(state, sess, e.sessions, key, gen) {
		t.Fatal("drainPendingMessages did not unlock")
	}
	if !isClosed(first.closed) {
		t.Fatal("busy session was not recycled after turn completed")
	}

	gen2, ok := sess.TryLock()
	if !ok {
		t.Fatal("TryLock 2 failed")
	}
	_ = e.getOrCreateInteractiveStateWith(key, p, "ctx", sess, e.sessions, nil, "", key)
	sess.Unlock(gen2)
	launches := ag.recordedLaunches()
	if len(launches) != 2 || launches[1].model != "model-b" || launches[1].effort != "high" {
		t.Fatalf("next turn did not start on model-b/high: %+v", launches)
	}
}

func TestHandleModel_SessionScopeDefaultPreservesExistingSessions(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	e.SetAutoCompressConfig(true, 100_000, time.Minute)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	keyA := "feishu:oc_existing"
	sessA := e.sessions.GetOrCreateActive(keyA)
	genA, ok := sessA.TryLock()
	if !ok {
		t.Fatal("TryLock A failed")
	}
	_ = e.getOrCreateInteractiveStateWith(keyA, p, "ctxA", sessA, e.sessions, nil, "", keyA)
	sessA.Unlock(genA)
	firstA := ag.recordedLaunches()[0].session

	rec := postAPIModel(t, api, map[string]any{
		"model":          "model-b",
		"effort":         "high",
		"context_window": 200_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if isClosed(firstA.closed) {
		t.Fatal("default switch recycled existing session A under model_scope=session")
	}
	if sessA.GetModel() != "model-a" || sessA.GetReasoningEffort() != "low" {
		t.Fatalf("session A was not snapshotted: %s/%s", sessA.GetModel(), sessA.GetReasoningEffort())
	}

	genA2, ok := sessA.TryLock()
	if !ok {
		t.Fatal("TryLock A2 failed")
	}
	_ = e.getOrCreateInteractiveStateWith(keyA, p, "ctxA", sessA, e.sessions, nil, "", keyA)
	sessA.Unlock(genA2)
	if isClosed(firstA.closed) {
		t.Fatal("existing session A recycled on subsequent turn after default switch")
	}

	keyC := "feishu:oc_new"
	sessC := e.sessions.GetOrCreateActive(keyC)
	genC, ok := sessC.TryLock()
	if !ok {
		t.Fatal("TryLock C failed")
	}
	_ = e.getOrCreateInteractiveStateWith(keyC, p, "ctxC", sessC, e.sessions, nil, "", keyC)
	sessC.Unlock(genC)
	launches := ag.recordedLaunches()
	if len(launches) != 2 || launches[1].model != "model-b" || launches[1].effort != "high" {
		t.Fatalf("new session C did not inherit new default: %+v", launches)
	}
}

func TestHandleModel_ContextWindowValidationAndDynamicAutoCompress(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	e.SetAutoCompressConfig(true, 100_000, time.Minute)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	bad := postAPIModel(t, api, map[string]any{"context_window": -1})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("negative context_window status = %d, want 400, body = %s", bad.Code, bad.Body.String())
	}

	okRec := postAPIModel(t, api, map[string]any{"context_window": 250_000})
	if okRec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", okRec.Code, okRec.Body.String())
	}
	if got := e.effectiveAutoCompressMaxTokens(nil); got != 200_000 {
		t.Fatalf("effective default auto-compress = %d, want 200000", got)
	}

	key := "feishu:oc_cw"
	sessRec := postAPIModel(t, api, map[string]any{
		"session_key":    key,
		"context_window": 500_000,
	})
	if sessRec.Code != http.StatusOK {
		t.Fatalf("session context_window status = %d, body = %s", sessRec.Code, sessRec.Body.String())
	}
	sess := e.sessions.GetOrCreateActive(key)
	if got := e.effectiveAutoCompressMaxTokens(sess); got != 400_000 {
		t.Fatalf("effective session auto-compress = %d, want 400000", got)
	}
	if got := e.effectiveAutoCompressMaxTokens(nil); got != 200_000 {
		t.Fatalf("default auto-compress changed by session update: %d", got)
	}
}

func TestHandleModel_StartupPlaceholderAndClosePreserveQueue(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	key := "feishu:oc_placeholder"
	sess := e.sessions.GetOrCreateActive(key)
	gen, ok := sess.TryLock()
	if !ok {
		t.Fatal("TryLock failed")
	}
	placeholder := &interactiveState{
		platform:        p,
		replyCtx:        "ctx-start",
		busySession:     sess,
		pendingMessages: []queuedMessage{{content: "queued-during-start", platform: p, replyCtx: "ctx-q"}},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = placeholder
	e.interactiveMu.Unlock()

	rec := postAPIModel(t, api, map[string]any{
		"session_key": key,
		"model":       "model-b",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Deferred bool `json:"deferred"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.Deferred {
		t.Fatal("expected deferred=true for busy startup placeholder with agentSession=nil")
	}
	e.interactiveMu.Lock()
	cur := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if cur != placeholder {
		t.Fatal("startup placeholder was evicted instead of preserved")
	}
	placeholder.mu.Lock()
	if !placeholder.restartAfterTurn || len(placeholder.pendingMessages) != 1 {
		placeholder.mu.Unlock()
		t.Fatalf("placeholder state lost restartAfterTurn or pendingMessages: restart=%v q=%d", placeholder.restartAfterTurn, len(placeholder.pendingMessages))
	}
	placeholder.mu.Unlock()
	if len(p.getSent()) != 0 {
		t.Fatalf("queued message was unexpectedly dropped: %v", p.getSent())
	}
	sess.Unlock(gen)

	// Idle teardown with queued message during close preserves the queue.
	idleKey := "feishu:oc_idle_q"
	idleSess := e.sessions.GetOrCreateActive(idleKey)
	as := newControllableSession("idle-q")
	idleState := &interactiveState{
		agentSession:    as,
		busySession:     idleSess,
		platform:        p,
		replyCtx:        "ctx-idle",
		pendingMessages: []queuedMessage{{content: "queued-on-idle", platform: p, replyCtx: "ctx-idle-q"}},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[idleKey] = idleState
	e.interactiveMu.Unlock()

	rec2 := postAPIModel(t, api, map[string]any{
		"session_key": idleKey,
		"model":       "model-b",
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("idle queued status = %d, body = %s", rec2.Code, rec2.Body.String())
	}
	var got2 struct {
		Deferred bool `json:"deferred"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("decode idle queued: %v", err)
	}
	if !got2.Deferred {
		t.Fatal("expected deferred=true when queued messages are pending on idle state")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idleState.mu.Lock()
		n := len(idleState.pendingMessages)
		idleState.mu.Unlock()
		if n == 0 && len(ag.recordedLaunches()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	launches := ag.recordedLaunches()
	if len(launches) == 0 || launches[0].model != "model-b" {
		t.Fatalf("expected queued message drained on model-b, launches=%+v", launches)
	}
	for _, sent := range p.getSent() {
		if strings.Contains(sent, "session reset") {
			t.Fatalf("queued message dropped with session reset: %q", sent)
		}
	}
}

func TestHandleModel_StaleModelVersionIgnored(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	key := "feishu:oc_ver"
	bad := postAPIModel(t, api, map[string]any{
		"session_key":   key,
		"model":         "model-b",
		"model_version": -1,
	})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("negative model_version status = %d, want 400", bad.Code)
	}

	r1 := postAPIModel(t, api, map[string]any{
		"session_key":   key,
		"model":         "model-b",
		"model_version": 5,
	})
	if r1.Code != http.StatusOK {
		t.Fatalf("v5 status = %d, body = %s", r1.Code, r1.Body.String())
	}
	r2 := postAPIModel(t, api, map[string]any{
		"session_key":   key,
		"model":         "model-a",
		"model_version": 4,
	})
	if r2.Code != http.StatusOK {
		t.Fatalf("v4 status = %d, body = %s", r2.Code, r2.Body.String())
	}
	sess := e.sessions.GetOrCreateActive(key)
	if got := sess.GetModel(); got != "model-b" {
		t.Fatalf("stale v4 overwrote v5 model: got %q, want model-b", got)
	}
	if got := sess.GetModelVersion(); got != 5 {
		t.Fatalf("model_version = %d, want 5", got)
	}
	r3 := postAPIModel(t, api, map[string]any{
		"session_key":   key,
		"model":         "model-c",
		"model_version": 6,
	})
	if r3.Code != http.StatusOK {
		t.Fatalf("v6 status = %d, body = %s", r3.Code, r3.Body.String())
	}
	if got := sess.GetModel(); got != "model-c" {
		t.Fatalf("v6 did not apply: got %q, want model-c", got)
	}
	if got := sess.GetModelVersion(); got != 6 {
		t.Fatalf("model_version = %d, want 6", got)
	}
}

func TestHandleModel_PreservesStartupAutoCompressThresholdOnFirstSwitch(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	e.SetAutoCompressConfigWithSource(true, 160_000, time.Minute, false)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	key := "feishu:oc_ac_existing"
	sess := e.sessions.GetOrCreateActive(key)
	sess.SetAgentSessionID("existing-sid", "test")
	sess.AddHistory("user", "hi")

	rec := postAPIModel(t, api, map[string]any{
		"model":          "model-b",
		"context_window": 1_000_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("default switch status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := e.effectiveAutoCompressMaxTokens(sess); got != 160_000 {
		t.Fatalf("existing session auto-compress = %d, want preserved startup 160000", got)
	}
	if got := e.effectiveAutoCompressMaxTokens(nil); got != 800_000 {
		t.Fatalf("default auto-compress = %d, want 800000", got)
	}

	// Explicit session context_window supersedes the snapshotted threshold.
	rec2 := postAPIModel(t, api, map[string]any{
		"session_key":    key,
		"context_window": 500_000,
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("session context_window status = %d, body = %s", rec2.Code, rec2.Body.String())
	}
	if got := e.effectiveAutoCompressMaxTokens(sess); got != 400_000 {
		t.Fatalf("session auto-compress after explicit window = %d, want 400000", got)
	}
}

func TestHandleModel_VersionAndAutoCompressSurviveRestart(t *testing.T) {
	sessionsPath := filepath.Join(t.TempDir(), "sessions.json")
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, sessionsPath, LangEnglish)
	e.SetModelScope(ModelScopeSession)
	e.SetAutoCompressConfigWithSource(true, 160_000, time.Minute, false)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	key := "feishu:oc_restart_persist"
	sess := e.sessions.GetOrCreateActive(key)
	sess.SetAgentSessionID("existing-sid", "test")
	sess.AddHistory("user", "hi")

	if rec := postAPIModel(t, api, map[string]any{"model": "model-b", "context_window": 1_000_000}); rec.Code != http.StatusOK {
		t.Fatalf("default switch status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec := postAPIModel(t, api, map[string]any{"session_key": key, "model": "model-a", "model_version": 5}); rec.Code != http.StatusOK {
		t.Fatalf("v5 switch status = %d, body = %s", rec.Code, rec.Body.String())
	}

	reloaded := NewEngine("proj", &sessionModelTestAgent{&apiModelTestAgent{model: "model-b", effort: "low"}}, []Platform{p}, sessionsPath, LangEnglish)
	reloaded.SetModelScope(ModelScopeSession)
	reloaded.SetAutoCompressConfigWithSource(true, 800_000, time.Minute, false)
	rs := reloaded.sessions.GetOrCreateActive(key)
	if got := rs.GetAutoCompressMaxTokens(); got != 160_000 {
		t.Fatalf("reloaded AutoCompressMaxTokens = %d, want 160000", got)
	}
	if got := reloaded.effectiveAutoCompressMaxTokens(rs); got != 160_000 {
		t.Fatalf("reloaded effectiveAutoCompressMaxTokens = %d, want 160000", got)
	}
	if got := rs.GetModelVersion(); got != 5 {
		t.Fatalf("reloaded ModelVersion = %d, want 5", got)
	}
}

func TestHandleModel_ClearingContextWindowResetsDynamicAutoCompress(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	ag := &sessionModelTestAgent{&apiModelTestAgent{model: "model-a", effort: "low"}}
	e := NewEngine("proj", ag, []Platform{p}, "", LangEnglish)
	e.SetModelScope(ModelScopeSession)
	e.SetAutoCompressConfig(true, 100_000, time.Minute)
	api := &APIServer{engines: map[string]*Engine{"proj": e}}

	setRec := postAPIModel(t, api, map[string]any{"context_window": 250_000})
	if setRec.Code != http.StatusOK {
		t.Fatalf("set context_window status = %d, body = %s", setRec.Code, setRec.Body.String())
	}
	if got := e.effectiveAutoCompressMaxTokens(nil); got != 200_000 {
		t.Fatalf("effective auto-compress after set = %d, want 200000", got)
	}

	clearRec := postAPIModel(t, api, map[string]any{"context_window": 0})
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear context_window status = %d, body = %s", clearRec.Code, clearRec.Body.String())
	}
	if got := e.defaultContextWindow.Load(); got != 0 {
		t.Fatalf("defaultContextWindow after clear = %d, want 0", got)
	}
	if got := e.autoCompressMaxTokensDyn.Load(); got != 0 {
		t.Fatalf("autoCompressMaxTokensDyn after clear = %d, want 0", got)
	}
	if got := e.effectiveAutoCompressMaxTokens(nil); got != 100_000 {
		t.Fatalf("effective auto-compress after clear = %d, want static 100000", got)
	}
}
