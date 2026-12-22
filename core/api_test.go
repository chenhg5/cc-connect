package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHandleSend_AllowsAttachmentOnly(t *testing.T) {
	engine := NewEngine("test", &stubAgent{}, []Platform{&stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}, "", LangEnglish)
	engine.interactiveStates["session-1"] = &interactiveState{
		platform: &stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
		replyCtx: "reply-ctx",
	}

	api := &APIServer{engines: map[string]*Engine{"test": engine}}
	reqBody := SendRequest{
		Project:    "test",
		SessionKey: "session-1",
		Images: []ImageAttachment{{
			MimeType: "image/png",
			Data:     []byte("img"),
			FileName: "chart.png",
		}},
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleSend_AllowsTTSTextOnly(t *testing.T) {
	tts := &recordingTTS{}
	platform := &audioStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	engine := NewEngine("test", &stubAgent{}, []Platform{platform}, "", LangEnglish)
	engine.SetTTSConfig(&TTSCfg{
		Enabled:  true,
		Provider: "minimax",
		Voice:    "voice-x",
		Speed:    0.98,
		TTS:      tts,
	})
	engine.interactiveStates["session-1"] = &interactiveState{
		platform: platform,
		replyCtx: "reply-ctx",
	}

	api := &APIServer{engines: map[string]*Engine{"test": engine}}
	body, err := json.Marshal(SendRequest{
		Project:    "test",
		SessionKey: "session-1",
		TTSText:    "hello voice",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	text, opts, calls := tts.snapshot()
	if calls != 1 {
		t.Fatalf("tts calls = %d, want 1", calls)
	}
	if text != "hello voice" {
		t.Fatalf("tts text = %q", text)
	}
	if opts.Voice != "voice-x" || opts.Speed != 0.98 {
		t.Fatalf("tts opts = %#v", opts)
	}
	if _, format, audioCalls := platform.audioSnapshot(); audioCalls != 1 || format != "mp3" {
		t.Fatalf("audio calls/format = %d/%q", audioCalls, format)
	}
}

func TestHandleRelaySendAsync_AcceptsAndQueues(t *testing.T) {
	api := &APIServer{relay: NewRelayManager("")}
	body, err := json.Marshal(RelayRequest{
		From:       "source",
		To:         "target",
		SessionKey: "feishu:chat:user",
		Message:    "please work in the background",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/relay/send-async", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleRelaySendAsync(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got["status"] != "queued" {
		t.Fatalf("status payload = %q, want queued", got["status"])
	}
	if !strings.HasPrefix(got["job"], "relay-") {
		t.Fatalf("job = %q, want relay-*", got["job"])
	}
}

// TestHandleRelaySendAsync_JobIDsAreConcurrentlyUnique pins the fix for the
// collision the time-based generator hit: 512 concurrent 202s must yield 512
// distinct job IDs. The old time.Now().UnixNano() scheme produced duplicates
// on darwin/arm64 under this exact load.
func TestHandleRelaySendAsync_JobIDsAreConcurrentlyUnique(t *testing.T) {
	api := &APIServer{relay: NewRelayManager("")}
	body, err := json.Marshal(RelayRequest{
		From:       "source",
		To:         "target",
		SessionKey: "feishu:chat:user",
		Message:    "please work in the background",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	const n = 512
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/relay/send-async", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			api.handleRelaySendAsync(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Errorf("status = %d, body=%s", rec.Code, rec.Body.String())
				return
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Errorf("decode response: %v", err)
				return
			}
			ids <- got["job"]
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]struct{}, n)
	for id := range ids {
		if id == "" {
			t.Fatal("empty job id")
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate async relay job id %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != n {
		t.Fatalf("got %d unique job ids, want %d", len(seen), n)
	}
}

func TestHandleRelaySendAsync_ValidatesRequest(t *testing.T) {
	api := &APIServer{relay: NewRelayManager("")}
	body, err := json.Marshal(RelayRequest{
		To:         "target",
		SessionKey: "feishu:chat:user",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/relay/send-async", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleRelaySendAsync(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "to, session_key, and message are required") {
		t.Fatalf("body = %q, want validation error", rec.Body.String())
	}
}

// blockingVisibilityPlatform blocks inside Send until its context is canceled
// (or release closes), and signals entry/exit so tests can observe that an
// async relay job is in flight and that Stop actually unwound it.
type blockingVisibilityPlatform struct {
	relayVisibilityPlatform
	entered     chan struct{}
	released    chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func (p *blockingVisibilityPlatform) Send(ctx context.Context, _ any, _ string) error {
	p.enteredOnce.Do(func() { close(p.entered) })
	<-ctx.Done()
	p.releaseOnce.Do(func() { close(p.released) })
	return ctx.Err()
}

// TestAPIServerStopCancelsAndWaitsForAsyncRelayJobs pins the lifecycle fix:
// Stop must cancel in-flight async relay work and wait for it to finish so it
// cannot overlap engine shutdown. With the timeout disabled the only thing
// that can unwind the blocking visibility send is Stop's cancellation.
func TestAPIServerStopCancelsAndWaitsForAsyncRelayJobs(t *testing.T) {
	src := &blockingVisibilityPlatform{
		relayVisibilityPlatform: relayVisibilityPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}},
		entered:                 make(chan struct{}),
		released:                make(chan struct{}),
	}
	sourceEngine := NewEngine("source", &stubAgent{}, []Platform{src}, "", LangEnglish)
	targetSession := newControllableSession("target-session")
	targetEngine := NewEngine("target", &controllableAgent{nextSession: targetSession},
		[]Platform{&stubPlatformEngine{n: "feishu"}}, "", LangEnglish)

	rm := NewRelayManager("")
	rm.SetTimeout(0) // disabled: only Stop's cancel should unwind the job
	rm.Bind("feishu", "chat-1", map[string]string{"source": "s", "target": "t"})
	rm.RegisterEngine("source", sourceEngine)
	rm.RegisterEngine("target", targetEngine)

	ctx, cancel := context.WithCancel(context.Background())
	api := &APIServer{relay: rm, relayJobCtx: ctx, relayJobCancel: cancel}

	body, err := json.Marshal(RelayRequest{
		From:       "source",
		To:         "target",
		SessionKey: "feishu:chat-1:user",
		Message:    "go",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/relay/send-async", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleRelaySendAsync(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	select {
	case <-src.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("async relay job never reached the visibility send")
	}

	stopped := make(chan struct{})
	go func() {
		api.Stop()
		close(stopped)
	}()

	// Once Stop cancels the job context the blocking echo returns, but
	// HandleRelay only notices cancellation after an event arrives.
	time.Sleep(50 * time.Millisecond)
	targetSession.events <- Event{Type: EventThinking, Content: "cancel"}

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not wait for the async relay job to finish")
	}
	select {
	case <-src.released:
	default:
		t.Fatal("async relay job was not canceled by Stop")
	}
}

// stalledVisibilityPlatform blocks until released while ignoring context, to
// simulate an agent that has stopped producing events so cancellation is never
// observed.
type stalledVisibilityPlatform struct {
	relayVisibilityPlatform
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
}

func (p *stalledVisibilityPlatform) Send(_ context.Context, _ any, _ string) error {
	p.enteredOnce.Do(func() { close(p.entered) })
	<-p.release
	return nil
}

// TestAPIServerStopBoundedOnStalledRelayJob pins the bounded-shutdown fix: when
// an in-flight async relay job ignores cancellation (stalled agent), Stop must
// still return after the grace period instead of hanging the daemon forever.
func TestAPIServerStopBoundedOnStalledRelayJob(t *testing.T) {
	old := relayJobShutdownGrace
	relayJobShutdownGrace = 100 * time.Millisecond
	defer func() { relayJobShutdownGrace = old }()

	src := &stalledVisibilityPlatform{
		relayVisibilityPlatform: relayVisibilityPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}},
		entered:                 make(chan struct{}),
		release:                 make(chan struct{}),
	}
	sourceEngine := NewEngine("source", &stubAgent{}, []Platform{src}, "", LangEnglish)
	targetSession := newControllableSession("target-session")
	targetEngine := NewEngine("target", &controllableAgent{nextSession: targetSession},
		[]Platform{&stubPlatformEngine{n: "feishu"}}, "", LangEnglish)

	rm := NewRelayManager("")
	rm.SetTimeout(0) // disabled: the job can only unwind if released
	rm.Bind("feishu", "chat-1", map[string]string{"source": "s", "target": "t"})
	rm.RegisterEngine("source", sourceEngine)
	rm.RegisterEngine("target", targetEngine)

	ctx, cancel := context.WithCancel(context.Background())
	api := &APIServer{relay: rm, relayJobCtx: ctx, relayJobCancel: cancel}

	body, err := json.Marshal(RelayRequest{
		From:       "source",
		To:         "target",
		SessionKey: "feishu:chat-1:user",
		Message:    "go",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/relay/send-async", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleRelaySendAsync(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	select {
	case <-src.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("async relay job never reached the visibility send")
	}

	start := time.Now()
	stopped := make(chan struct{})
	go func() {
		api.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop hung on a stalled async relay job")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Stop took %v, want it bounded by the %v grace period", elapsed, relayJobShutdownGrace)
	}

	close(src.release) // let the stalled goroutine unwind
}

// TestHandleSend_UnknownProjectReturns404 ensures the API does NOT silently
// fall back to the only registered engine when the caller named a different
// project. Previously a typo'd project name routed messages to whatever
// single engine happened to be loaded.
func TestHandleSend_UnknownProjectReturns404(t *testing.T) {
	engine := NewEngine("projectA", &stubAgent{}, []Platform{&stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}, "", LangEnglish)
	engine.interactiveStates["session-1"] = &interactiveState{
		platform: &stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
		replyCtx: "reply-ctx",
	}

	api := &APIServer{engines: map[string]*Engine{"projectA": engine}}
	body, err := json.Marshal(SendRequest{
		Project:    "projectB", // typo; does NOT match the loaded engine
		SessionKey: "session-1",
		Message:    "hi",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"projectB"`) {
		t.Errorf("body should mention the unknown project name, got: %s", rec.Body.String())
	}
}

// TestHandleSend_EmptyProjectFallsBackToSingleEngine documents the intended
// convenience behavior: when the caller omits project entirely AND only one
// engine is loaded, the API picks it automatically.
func TestHandleSend_EmptyProjectFallsBackToSingleEngine(t *testing.T) {
	engine := NewEngine("solo", &stubAgent{}, []Platform{&stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}, "", LangEnglish)
	engine.interactiveStates["session-1"] = &interactiveState{
		platform: &stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
		replyCtx: "reply-ctx",
	}

	api := &APIServer{engines: map[string]*Engine{"solo": engine}}
	body, err := json.Marshal(SendRequest{
		// Project deliberately omitted.
		SessionKey: "session-1",
		Message:    "hi",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleBindAgentSession_AttachesExistingNativeSession(t *testing.T) {
	engine := NewEngine("projectA", &stubAgent{}, nil, "", LangEnglish)
	api := &APIServer{engines: map[string]*Engine{"projectA": engine}}
	body, err := json.Marshal(BindAgentSessionRequest{
		Project:     "projectA",
		SessionKey:  "test:channel:user",
		SessionID:   "native-session-id",
		SessionName: "local session",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleBindAgentSession(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	session := engine.sessions.GetOrCreateActive("test:channel:user")
	if got := session.GetAgentSessionID(); got != "native-session-id" {
		t.Fatalf("agent session id = %q, want native-session-id", got)
	}
	if got := session.GetName(); got != "local session" {
		t.Fatalf("session name = %q, want local session", got)
	}

	secondReq := httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body))
	secondRec := httptest.NewRecorder()
	api.handleBindAgentSession(secondRec, secondReq)
	if secondRec.Code != http.StatusOK {
		t.Fatalf("repeated attach status = %d, want 200; body=%s", secondRec.Code, secondRec.Body.String())
	}
	if got := engine.sessions.ListSessions("test:channel:user"); len(got) != 1 {
		t.Fatalf("repeated attach created %d sessions, want 1", len(got))
	}
}

func TestHandleBindAgentSession_RejectsInvalidNativeSession(t *testing.T) {
	agent := &validatingAgent{
		controllableAgent: controllableAgent{},
		validateFunc: func(_ context.Context, _, cwd string) bool {
			if cwd != "" {
				t.Fatalf("unexpected cwd for default agent: %q", cwd)
			}
			return false
		},
	}
	engine := NewEngine("projectA", agent, nil, "", LangEnglish)
	api := &APIServer{engines: map[string]*Engine{"projectA": engine}}
	body, err := json.Marshal(BindAgentSessionRequest{
		Project: "projectA", SessionKey: "test:channel:user", SessionID: "foreign-session",
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleBindAgentSession(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	if got := engine.sessions.ListSessions("test:channel:user"); len(got) != 0 {
		t.Fatalf("rejected attach mutated sessions: %#v", got)
	}
}

func TestHandleBindAgentSession_BindsMultiWorkspace(t *testing.T) {
	baseDir := t.TempDir()
	workDir := filepath.Join(baseDir, "repo")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	engine := newTestEngineWithMultiWorkspaceAgent(t, baseDir)
	engine.sessions = NewSessionManager(filepath.Join(t.TempDir(), "sessions.json"))
	resolved := normalizeWorkspacePath(workDir)
	ws := engine.workspacePool.GetOrCreate(resolved)
	ws.sessions = NewSessionManager(filepath.Join(t.TempDir(), "workspace.json"))
	validated := false
	ws.agent = &validatingAgent{validateFunc: func(_ context.Context, id, cwd string) bool {
		validated = true
		return id == "native-session-id" && cwd == resolved
	}}
	api := &APIServer{engines: map[string]*Engine{"test": engine}}
	body, err := json.Marshal(BindAgentSessionRequest{
		Project:     "test",
		SessionKey:  "test:channel:user",
		SessionID:   "native-session-id",
		SessionName: "local session",
		WorkDir:     workDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleBindAgentSession(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !validated {
		t.Fatal("workspace agent did not validate the session")
	}
	binding := engine.workspaceBindings.Lookup("project:test", "test:channel")
	if binding == nil || binding.Workspace != normalizeWorkspacePath(workDir) {
		t.Fatalf("workspace binding = %#v, want %q", binding, normalizeWorkspacePath(workDir))
	}
	_, sessions, err := engine.getOrCreateWorkspaceAgent(normalizeWorkspacePath(workDir))
	if err != nil {
		t.Fatal(err)
	}
	if got := sessions.GetOrCreateActive("test:channel:user").GetAgentSessionID(); got != "native-session-id" {
		t.Fatalf("workspace agent session id = %q, want native-session-id", got)
	}
}

func TestHandleBindAgentSession_ResolvesPlatformScopedWorkspace(t *testing.T) {
	engine, _, platform, shared := newScopedEngine(t)
	other := filepath.Join(filepath.Dir(shared), "repo-other")
	requests := []BindAgentSessionRequest{
		{Project: "test", SessionKey: topicKeyA, SessionID: "native-a", WorkDir: shared},
		{Project: "test", SessionKey: topicKeyB, SessionID: "native-b", WorkDir: other},
	}
	api := &APIServer{engines: map[string]*Engine{"test": engine}}
	for _, request := range requests {
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		// Replay the same attach to exercise idempotence at topic scope.
		for range 2 {
			rec := httptest.NewRecorder()
			api.handleBindAgentSession(rec, httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("attach %q status = %d; body=%s", request.SessionKey, rec.Code, rec.Body.String())
			}
		}
	}

	assertResolved := func(t *testing.T, engine *Engine) {
		t.Helper()
		if binding := engine.workspaceBindings.Lookup("project:test", "feishu:oc_chat"); binding != nil {
			t.Fatalf("topic attach created a chat-level binding: %#v", binding)
		}
		for _, request := range requests {
			binding := engine.workspaceBindings.Lookup("project:test", engine.extractWorkspaceChannelKey(request.SessionKey))
			wantDir, err := filepath.EvalSymlinks(request.WorkDir)
			if err != nil {
				t.Fatal(err)
			}
			if binding == nil || binding.Workspace != wantDir {
				t.Fatalf("%q binding = %#v, want workspace %q", request.SessionKey, binding, wantDir)
			}
			agent, sessions := engine.sessionContextForKey(request.SessionKey)
			workDirAgent, ok := agent.(interface{ GetWorkDir() string })
			if !ok || workDirAgent.GetWorkDir() != wantDir {
				t.Fatalf("%q resolved agent = %#v, want work dir %q", request.SessionKey, agent, wantDir)
			}
			if got := sessions.ListSessions(request.SessionKey); len(got) != 1 {
				t.Fatalf("%q has %d sessions after replay, want 1", request.SessionKey, len(got))
			}
			if got := sessions.GetOrCreateActive(request.SessionKey).GetAgentSessionID(); got != request.SessionID {
				t.Fatalf("%q native session = %q, want %q", request.SessionKey, got, request.SessionID)
			}
		}
		if agent, _ := engine.sessionContextForKey("feishu:oc_chat:other-user"); agent != engine.agent {
			t.Fatal("topic attach changed the shared-chat agent")
		}
	}
	t.Run("after attach and replay", func(t *testing.T) { assertResolved(t, engine) })

	// A fresh engine must resolve from persisted bindings and workspace sessions.
	restarted := NewEngine(engine.name, engine.agent, []Platform{platform}, engine.sessions.StorePath(), LangEnglish)
	restarted.SetMultiWorkspace(engine.baseDir, engine.workspaceBindings.storePath)
	t.Run("after restart", func(t *testing.T) { assertResolved(t, restarted) })
}

func TestHandleBindAgentSession_WorkspaceKeyFallback(t *testing.T) {
	for _, sessionKey := range []string{"feishu:oc_chat:other-user", "test:channel:user"} {
		t.Run(sessionKey, func(t *testing.T) {
			engine, _, _, workDir := newScopedEngine(t)
			api := &APIServer{engines: map[string]*Engine{"test": engine}}
			body, err := json.Marshal(BindAgentSessionRequest{
				Project: "test", SessionKey: sessionKey, SessionID: "native-session", WorkDir: workDir,
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			api.handleBindAgentSession(rec, httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
			}
			if binding := engine.workspaceBindings.Lookup("project:test", extractWorkspaceChannelKey(sessionKey)); binding == nil {
				t.Fatal("missing fallback channel binding")
			}
			agent, sessions := engine.sessionContextForKey(sessionKey)
			if agent == engine.agent {
				t.Fatal("fallback key resolved to global agent")
			}
			if got := sessions.GetOrCreateActive(sessionKey).GetAgentSessionID(); got != "native-session" {
				t.Fatalf("native session = %q, want native-session", got)
			}
		})
	}
}

func TestHandleBindAgentSession_RejectsWorkspaceOutsideBaseDir(t *testing.T) {
	baseDir := t.TempDir()
	outsideDir := t.TempDir()
	engine := newTestEngineWithMultiWorkspaceAgent(t, baseDir)
	api := &APIServer{engines: map[string]*Engine{"test": engine}}
	body, err := json.Marshal(BindAgentSessionRequest{
		Project: "test", SessionKey: "test:channel:user",
		SessionID: "native-session-id", WorkDir: outsideDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleBindAgentSession(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	if binding := engine.workspaceBindings.Lookup("project:test", "test:channel"); binding != nil {
		t.Fatalf("rejected attach created workspace binding: %#v", binding)
	}
}

func TestHandleBindAgentSession_WorkDirRequiresMultiWorkspace(t *testing.T) {
	engine := NewEngine("projectA", &stubAgent{}, nil, "", LangEnglish)
	api := &APIServer{engines: map[string]*Engine{"projectA": engine}}
	body, err := json.Marshal(BindAgentSessionRequest{
		Project: "projectA", SessionKey: "test:channel:user",
		SessionID: "native-session-id", WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sessions/bind-agent", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleBindAgentSession(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleSend_EmptyProjectMultipleEnginesRequiresName ensures the API
// refuses to guess when more than one engine is loaded and the caller did
// not specify which one to send to.
func TestHandleSend_EmptyProjectMultipleEnginesRequiresName(t *testing.T) {
	engineA := NewEngine("a", &stubAgent{}, []Platform{&stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}, "", LangEnglish)
	engineB := NewEngine("b", &stubAgent{}, []Platform{&stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}, "", LangEnglish)
	api := &APIServer{engines: map[string]*Engine{"a": engineA, "b": engineB}}

	body, err := json.Marshal(SendRequest{
		SessionKey: "session-1",
		Message:    "hi",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

type sendWorkDirAgent struct {
	name    string
	workDir string
	session AgentSession
}

func (a *sendWorkDirAgent) Name() string { return a.name }
func (a *sendWorkDirAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	return a.session, nil
}
func (a *sendWorkDirAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *sendWorkDirAgent) Stop() error { return nil }
func (a *sendWorkDirAgent) GetWorkDir() string {
	return a.workDir
}

func TestHandleSend_WorkDirStartsSideSession(t *testing.T) {
	agentName := "test-send-workdir-agent"
	baseDir := t.TempDir()
	targetDir := t.TempDir()
	sessionKey := "test:user1"
	var workspaceSession *resultAgentSession

	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		workDir, _ := opts["work_dir"].(string)
		workspaceSession = newResultAgentSession("agent result from " + workDir)
		return &sendWorkDirAgent{
			name:    agentName,
			workDir: workDir,
			session: workspaceSession,
		}, nil
	})

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
	}
	engine := NewEngine(
		"test",
		&sendWorkDirAgent{
			name:    agentName,
			workDir: baseDir,
			session: newResultAgentSession("base result"),
		},
		[]Platform{platform},
		filepath.Join(t.TempDir(), "sessions.json"),
		LangEnglish,
	)
	api := &APIServer{engines: map[string]*Engine{"test": engine}}

	body, err := json.Marshal(map[string]any{
		"project":     "test",
		"session_key": sessionKey,
		"message":     "please ask this person",
		"work_dir":    targetDir,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	sent := platform.getSent()
	if len(sent) != 1 || sent[0] != "please ask this person" {
		t.Fatalf("platform sent = %#v, want direct send of request content", sent)
	}

	_, sessions, err := engine.getOrCreateWorkspaceAgent(targetDir)
	if err != nil {
		t.Fatalf("get workspace agent: %v", err)
	}
	list := sessions.ListSessions(sessionKey)
	if len(list) != 1 {
		t.Fatalf("workspace sessions len = %d, want 1", len(list))
	}
	if got := list[0].GetName(); got != "send" {
		t.Fatalf("side session name = %q, want send", got)
	}

	platform.clearSent()
	engine.handleMessage(platform, &Message{
		SessionKey: sessionKey,
		Platform:   "test",
		UserID:     "user1",
		UserName:   "Target",
		Content:    "human answer",
		ReplyCtx:   "reply-ctx",
	})
	sent = waitForPlatformSend(&platform.stubPlatformEngine, 1, 3*time.Second)
	if len(sent) == 0 || !strings.Contains(strings.Join(sent, "\n"), "agent result from "+targetDir) {
		t.Fatalf("platform sent after reply = %#v, want agent result from target work dir", sent)
	}
	if workspaceSession == nil || len(workspaceSession.sentPrompts) != 1 || !strings.Contains(workspaceSession.sentPrompts[0], "human answer") {
		t.Fatalf("workspace session prompts = %#v, want human reply prompt", workspaceSession)
	}
}

func TestHandleSend_WorkDirFollowsDirectParticipantOnInboundSession(t *testing.T) {
	agentName := "test-send-workdir-direct-agent"
	baseDir := t.TempDir()
	targetDir := t.TempDir()
	syntheticKey := "test:d:proactive:user1"
	realInboundKey := "test:d:real-conversation:user1"
	var workspaceSession *resultAgentSession

	RegisterAgent(agentName, func(opts map[string]any) (Agent, error) {
		workDir, _ := opts["work_dir"].(string)
		workspaceSession = newResultAgentSession("agent result from " + workDir)
		return &sendWorkDirAgent{
			name:    agentName,
			workDir: workDir,
			session: workspaceSession,
		}, nil
	})

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
	}
	engine := NewEngine(
		"test",
		&sendWorkDirAgent{
			name:    agentName,
			workDir: baseDir,
			session: newResultAgentSession("base result"),
		},
		[]Platform{platform},
		filepath.Join(t.TempDir(), "sessions.json"),
		LangEnglish,
	)
	api := &APIServer{engines: map[string]*Engine{"test": engine}}

	body, err := json.Marshal(map[string]any{
		"project":     "test",
		"session_key": syntheticKey,
		"message":     "please ask this person",
		"work_dir":    targetDir,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleSend(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	platform.clearSent()
	engine.handleMessage(platform, &Message{
		SessionKey: realInboundKey,
		Platform:   "test",
		UserID:     "user1",
		UserName:   "Target",
		Content:    "human answer",
		ReplyCtx:   "reply-ctx",
	})
	sent := waitForPlatformSend(&platform.stubPlatformEngine, 1, 3*time.Second)
	if len(sent) == 0 || !strings.Contains(strings.Join(sent, "\n"), "agent result from "+targetDir) {
		t.Fatalf("platform sent after reply = %#v, want agent result from target work dir", sent)
	}
	if workspaceSession == nil || len(workspaceSession.sentPrompts) != 1 || !strings.Contains(workspaceSession.sentPrompts[0], "human answer") {
		t.Fatalf("workspace session prompts = %#v, want human reply prompt", workspaceSession)
	}
}

func TestHandleCronExec_TriggersJob(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("triggered from local api")
	engine := NewEngine("test", &resultAgent{session: agentSession}, []Platform{platform}, "", LangEnglish)
	defer engine.cancel()
	engine.cronScheduler = scheduler
	scheduler.RegisterEngine("test", engine)

	job := &CronJob{
		ID:          "job-run-api",
		Project:     "test",
		SessionKey:  "discord:channel-1:user-1",
		CronExpr:    "0 6 * * *",
		Prompt:      "run now",
		Description: "Run from API",
		Enabled:     false,
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	api := &APIServer{engines: map[string]*Engine{"test": engine}, cron: scheduler}
	body, err := json.Marshal(map[string]any{"id": job.ID})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/cron/exec", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleCronExec(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(platform.getSent()) >= 2 {
			// The trigger runs on a background goroutine that persists the run
			// via store.MarkRun (which holds the store lock across the save).
			// Wait for it to finish, otherwise t.TempDir()'s RemoveAll cleanup
			// races the crons/jobs.json write and fails with "directory not
			// empty".
			found, lastRunSet, _ := cronJobRunStatus(store, job.ID)
			if !found {
				t.Fatal("expected stored job")
			}
			if !lastRunSet {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for local api trigger, sent=%v", platform.getSent())
}

func TestHandleCronExec_RunAliasRouteTriggersJob(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	platform := &stubCronReplyTargetPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "discord"},
	}
	agentSession := newResultAgentSession("triggered from local api alias")
	engine := NewEngine("test", &resultAgent{session: agentSession}, []Platform{platform}, "", LangEnglish)
	defer engine.cancel()
	engine.cronScheduler = scheduler
	scheduler.RegisterEngine("test", engine)

	job := &CronJob{
		ID:          "job-run-api-alias",
		Project:     "test",
		SessionKey:  "discord:channel-1:user-1",
		CronExpr:    "0 6 * * *",
		Prompt:      "run alias now",
		Description: "Run from API alias",
		Enabled:     false,
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	api := &APIServer{engines: map[string]*Engine{"test": engine}, cron: scheduler, mux: http.NewServeMux()}
	api.mux.HandleFunc("/cron/exec", api.handleCronExec)
	api.mux.HandleFunc("/cron/run", api.handleCronExec)
	body, err := json.Marshal(map[string]any{"id": job.ID})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/cron/run", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(platform.getSent()) >= 2 {
			// See TestHandleCronExec_TriggersJob: wait for the background
			// run's MarkRun persistence before t.TempDir() cleanup races it.
			found, lastRunSet, _ := cronJobRunStatus(store, job.ID)
			if !found {
				t.Fatal("expected stored job")
			}
			if !lastRunSet {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for local api alias trigger, sent=%v", platform.getSent())
}

func TestHandleCronExec_ProjectMissingIsBadRequest(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronScheduler(store)

	job := &CronJob{
		ID:         "job-run-missing-project",
		Project:    "ghost",
		SessionKey: "discord:channel-1:user-1",
		CronExpr:   "0 6 * * *",
		Prompt:     "run now",
		Enabled:    true,
	}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}

	api := &APIServer{cron: scheduler}
	body, err := json.Marshal(map[string]any{"id": job.ID})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/cron/exec", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.handleCronExec(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestSendBodyLimit_DefaultAndOverride(t *testing.T) {
	// Zero-value APIServer (no SetMaxAttachmentSize call) falls back to the
	// default and sizes the body for one base64-expanded attachment + envelope.
	got := (&APIServer{}).sendBodyLimit()
	want := DefaultMaxAttachmentSize*4/3 + sendBodyEnvelope
	if got != want {
		t.Fatalf("default sendBodyLimit = %d, want %d", got, want)
	}

	// A configured limit scales the body limit proportionally.
	api := &APIServer{}
	api.SetMaxAttachmentSize(100 << 20) // 100 MiB
	got = api.sendBodyLimit()
	want = (100<<20)*4/3 + sendBodyEnvelope
	if got != want {
		t.Fatalf("overridden sendBodyLimit = %d, want %d", got, want)
	}

	// Non-positive values are a no-op: the previously configured limit is kept
	// (callers always pass a positive, resolved value; this just guards typos).
	api.SetMaxAttachmentSize(0)
	if got, want := api.sendBodyLimit(), (100<<20)*4/3+sendBodyEnvelope; got != want {
		t.Fatalf("sendBodyLimit after zero override = %d, want %d (100 MiB retained)", got, want)
	}
}

// TestSetMaxAttachmentSize_ConcurrentSafe exercises the reload-vs-request race
// window: SetMaxAttachmentSize (config reload goroutine) mutates the limit
// while handleSend's sendBodyLimit reads it. Run with -race to catch the
// unsynchronised access this guards against.
func TestSetMaxAttachmentSize_ConcurrentSafe(t *testing.T) {
	api := &APIServer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			api.SetMaxAttachmentSize(int64(50+i%10) << 20)
		}
	}()
	for i := 0; i < 300; i++ {
		_ = api.sendBodyLimit()
	}
	<-done
}
