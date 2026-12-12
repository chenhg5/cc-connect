package core

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

type stubPerSessionOptionsAgent struct {
	workDir          string
	model            string
	reasoningEffort  string
	models           []ModelOption
	reasoningEfforts []string
	startOpts        []SessionStartOptions
}

func (a *stubPerSessionOptionsAgent) Name() string { return "acp" }
func (a *stubPerSessionOptionsAgent) StartSession(_ context.Context, sid string) (AgentSession, error) {
	return a.StartSessionWithOptions(context.Background(), sid, SessionStartOptions{})
}
func (a *stubPerSessionOptionsAgent) StartSessionWithOptions(_ context.Context, sid string, opts SessionStartOptions) (AgentSession, error) {
	a.startOpts = append(a.startOpts, opts)
	return &stubLiveSessionOptions{
		sessionID: sid,
		model:     opts.Model,
		thought:   opts.ReasoningEffort,
		workDir:   opts.WorkDir,
		liveOK:    true,
	}, nil
}
func (a *stubPerSessionOptionsAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *stubPerSessionOptionsAgent) Stop() error           { return nil }
func (a *stubPerSessionOptionsAgent) GetWorkDir() string    { return a.workDir }
func (a *stubPerSessionOptionsAgent) SetWorkDir(dir string) { a.workDir = dir }
func (a *stubPerSessionOptionsAgent) GetModel() string      { return a.model }
func (a *stubPerSessionOptionsAgent) SetModel(m string)     { a.model = m }
func (a *stubPerSessionOptionsAgent) AvailableModels(_ context.Context) []ModelOption {
	return a.models
}
func (a *stubPerSessionOptionsAgent) GetReasoningEffort() string          { return a.reasoningEffort }
func (a *stubPerSessionOptionsAgent) SetReasoningEffort(e string)         { a.reasoningEffort = e }
func (a *stubPerSessionOptionsAgent) AvailableReasoningEfforts() []string { return a.reasoningEfforts }

type stubLiveSessionOptions struct {
	stubAgentSession
	sessionID       string
	model           string
	thought         string
	workDir         string
	liveOK          bool
	liveModelHits   int
	liveThoughtHits int
	closed          bool
}

func (s *stubLiveSessionOptions) CurrentSessionID() string {
	if s.sessionID != "" {
		return s.sessionID
	}
	return "stub-session"
}
func (s *stubLiveSessionOptions) Alive() bool                { return !s.closed }
func (s *stubLiveSessionOptions) Close() error               { s.closed = true; return nil }
func (s *stubLiveSessionOptions) GetModel() string           { return s.model }
func (s *stubLiveSessionOptions) GetReasoningEffort() string { return s.thought }
func (s *stubLiveSessionOptions) GetWorkDir() string         { return s.workDir }
func (s *stubLiveSessionOptions) SetLiveModel(m string) bool {
	s.liveModelHits++
	if !s.liveOK {
		return false
	}
	s.model = m
	return true
}
func (s *stubLiveSessionOptions) SetLiveThoughtLevel(l string) bool {
	s.liveThoughtHits++
	if !s.liveOK {
		return false
	}
	s.thought = l
	return true
}

func TestSession_PerSessionOptionsPersistence(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	sm1 := NewSessionManager(storePath)
	s := sm1.GetOrCreateActive("slack:C1:t:1700000001.0")
	s.SetModel("model-fast")
	s.SetReasoningEffort("low")
	s.SetWorkDir("/workspace/repo-a")
	sm1.Save()

	sm2 := NewSessionManager(storePath)
	loaded := sm2.GetOrCreateActive("slack:C1:t:1700000001.0")
	if loaded.GetModel() != "model-fast" || loaded.GetReasoningEffort() != "low" || loaded.GetWorkDir() != "/workspace/repo-a" {
		t.Fatalf("persisted options = (%q, %q, %q), want (model-fast, low, /workspace/repo-a)",
			loaded.GetModel(), loaded.GetReasoningEffort(), loaded.GetWorkDir())
	}
}

func TestPerSessionModelAndReasoningIsolation(t *testing.T) {
	p := &stubPlatformEngine{n: "slack"}
	agent := &stubPerSessionOptionsAgent{
		workDir:         t.TempDir(),
		model:           "model-primary",
		reasoningEffort: "xhigh",
		models: []ModelOption{
			{Name: "model-primary"},
			{Name: "model-fast"},
		},
		reasoningEfforts: []string{"low", "medium", "high", "xhigh"},
	}
	e := NewEngine("test-acp", agent, []Platform{p}, "", LangEnglish)

	keyA := "slack:C1:t:1700000001.0"
	keyB := "slack:C1:t:1700000002.0"
	sA := e.sessions.GetOrCreateActive(keyA)
	sA.SetAgentSessionID("sid-A", "acp")
	sA.AddHistory("user", "keep my history")
	sB := e.sessions.GetOrCreateActive(keyB)
	sB.SetAgentSessionID("sid-B", "acp")

	liveA := &stubLiveSessionOptions{sessionID: "sid-A", model: "model-primary", thought: "xhigh", liveOK: true}
	liveB := &stubLiveSessionOptions{sessionID: "sid-B", model: "model-primary", thought: "xhigh", liveOK: true}
	e.interactiveStates[keyA] = &interactiveState{agentSession: liveA, busySession: sA}
	e.interactiveStates[keyB] = &interactiveState{agentSession: liveB, busySession: sB}

	// Switch model and reasoning on Thread A.
	e.cmdModel(p, &Message{SessionKey: keyA, ReplyCtx: "r"}, []string{"model-fast"})
	e.cmdReasoning(p, &Message{SessionKey: keyA, ReplyCtx: "r"}, []string{"low"})

	if sA.GetModel() != "model-fast" || sA.GetReasoningEffort() != "low" {
		t.Fatalf("Thread A session opts = (%q, %q), want (model-fast, low)", sA.GetModel(), sA.GetReasoningEffort())
	}
	if liveA.model != "model-fast" || liveA.liveModelHits != 1 {
		t.Fatalf("liveA model = %q (hits %d), want model-fast (1)", liveA.model, liveA.liveModelHits)
	}
	if liveA.thought != "low" || liveA.liveThoughtHits != 1 {
		t.Fatalf("liveA thought = %q (hits %d), want low (1)", liveA.thought, liveA.liveThoughtHits)
	}
	// Context must remain intact on /reasoning switch.
	if sA.GetAgentSessionID() != "sid-A" || sA.HistoryLen() != 1 {
		t.Fatalf("Thread A context wiped: sid=%q hist=%d", sA.GetAgentSessionID(), sA.HistoryLen())
	}

	// Shared agent defaults and Thread B must remain untouched.
	if agent.GetModel() != "model-primary" || agent.GetReasoningEffort() != "xhigh" {
		t.Fatalf("global agent mutated: (%q, %q)", agent.GetModel(), agent.GetReasoningEffort())
	}
	if sB.GetModel() != "" || sB.GetReasoningEffort() != "" || liveB.liveModelHits != 0 || liveB.liveThoughtHits != 0 {
		t.Fatalf("Thread B mutated: sB=(%q,%q) liveB hits=(%d,%d)", sB.GetModel(), sB.GetReasoningEffort(), liveB.liveModelHits, liveB.liveThoughtHits)
	}

	// Read-only /model and /reasoning queries report each thread's own setting.
	p.sent = nil
	e.cmdModel(p, &Message{SessionKey: keyA, ReplyCtx: "r"}, nil)
	if len(p.sent) != 1 || !strings.Contains(p.sent[0], "model-fast") {
		t.Fatalf("Thread A /model reply = %v", p.sent)
	}
	p.sent = nil
	e.cmdModel(p, &Message{SessionKey: keyB, ReplyCtx: "r"}, nil)
	if len(p.sent) != 1 || !strings.Contains(p.sent[0], "model-primary") {
		t.Fatalf("Thread B /model reply = %v", p.sent)
	}

	// Busy turn defers restart instead of calling live setter mid-turn.
	tok, ok := sB.TryLock()
	if !ok {
		t.Fatal("failed to lock sB")
	}
	p.sent = nil
	e.cmdReasoning(p, &Message{SessionKey: keyB, ReplyCtx: "r"}, []string{"medium"})
	sB.Unlock(tok)
	if liveB.liveThoughtHits != 0 || !e.interactiveStates[keyB].restartAfterTurn {
		t.Fatalf("busy switch expected deferred restart, got hits=%d restart=%v", liveB.liveThoughtHits, e.interactiveStates[keyB].restartAfterTurn)
	}
	if len(p.sent) != 1 || !strings.Contains(p.sent[0], "still in progress") {
		t.Fatalf("busy switch reply = %v", p.sent)
	}

	// Live RPC failure falls back to cleaning up only that thread's interactive state.
	liveA.liveOK = false
	e.cmdModel(p, &Message{SessionKey: keyA, ReplyCtx: "r"}, []string{"model-primary"})
	if _, exists := e.interactiveStates[keyA]; exists {
		t.Fatal("failed live model switch should clean up Thread A interactive state")
	}
	if _, exists := e.interactiveStates[keyB]; !exists {
		t.Fatal("Thread A cleanup must not touch Thread B")
	}
}

func TestPerSessionWorkDirPinning(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	p := &stubPlatformEngine{n: "slack"}
	agent := &stubPerSessionOptionsAgent{workDir: dirA}
	e := NewEngine("test-acp", agent, []Platform{p}, "", LangEnglish)

	keyA := "slack:C1:t:1700000001.0"
	sA := e.sessions.GetOrCreateActive(keyA)
	e.getOrCreateInteractiveStateWith(keyA, p, "r", sA, e.sessions, nil, "", keyA)

	if sA.GetWorkDir() != dirA {
		t.Fatalf("Thread A pinned workDir = %q, want %q", sA.GetWorkDir(), dirA)
	}
	if len(agent.startOpts) != 1 || agent.startOpts[0].WorkDir != dirA {
		t.Fatalf("StartSessionWithOptions WorkDir = %+v, want %q", agent.startOpts, dirA)
	}

	// Changing /dir on another key updates default for future threads without drifting Thread A.
	e.cmdDir(p, &Message{SessionKey: "slack:C1:t:1700000099.0", ReplyCtx: "r"}, []string{dirB})
	if got := e.commandWorkDir(agent, &Message{SessionKey: keyA}); got != normalizeWorkspacePath(dirA) {
		t.Fatalf("Thread A commandWorkDir drifted to %q, want %q", got, dirA)
	}

	// A new thread picks up dirB.
	keyB := "slack:C1:t:1700000100.0"
	sB := e.sessions.GetOrCreateActive(keyB)
	e.getOrCreateInteractiveStateWith(keyB, p, "r", sB, e.sessions, nil, "", keyB)
	if sB.GetWorkDir() != dirB {
		t.Fatalf("Thread B workDir = %q, want %q", sB.GetWorkDir(), dirB)
	}
}
