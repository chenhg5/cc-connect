package core

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression: a model switch that arrives over the management API (panel,
// scripts, quota hooks) only updated the in-memory selection and the
// persisted config. A live agent process keeps the --model it was spawned
// with, so without a teardown the switch silently did not apply until some
// unrelated restart: the hook switched the model, the next message still ran
// the old one, until a manual /model tore the session down.
func TestResetActiveSessionsForModelSwitch_TearsDownLiveSessions(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("sw1")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p}
	e.interactiveMu.Unlock()

	n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x")
	if n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	e.interactiveMu.Lock()
	_, stillThere := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if stillThere {
		t.Fatal("interactive state survived the model-switch reset; the live process would keep serving the old model")
	}
}

func TestResetActiveSessionsForModelSwitch_NoActiveSessions(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 0 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (0, true)", n, completed)
	}
}

// The teardown deletes the map entry only for the state it actually
// observed. A spawn that slips in between the close barrier finishing and
// the delete installs a fresh session for the same key; that replacement
// must survive the reset, otherwise the engine would orphan a live agent
// process it no longer tracks (and the next message would spawn yet another
// process on top of it).
func TestResetActiveSessionsForModelSwitch_ReplacementSurvivesCloseWindow(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"

	old := newBlockingCloseSession("old-proc")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: old, platform: p}
	e.interactiveMu.Unlock()

	resetDone := make(chan int, 1)
	go func() {
		n, _ := e.ResetActiveSessionsForModelSwitch("gpt-x")
		resetDone <- n
	}()

	// Wait until the teardown is inside the close barrier.
	select {
	case <-old.closeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("teardown never reached the session close")
	}

	// A concurrent spawn installs a fresh state for the same key while the
	// old session is still closing.
	replacement := &interactiveState{agentSession: newQueuingSession("new-proc"), platform: p}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = replacement
	e.interactiveMu.Unlock()

	close(old.releaseClose) // let the old session finish closing
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("reset did not finish after the blocked close was released")
	}

	e.interactiveMu.Lock()
	current := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if current != replacement {
		t.Fatal("reset deleted a state it did not observe: the replacement session would be orphaned")
	}
}

// A turn that is running when the switch arrives is cut short mid-stream.
// The chat whose turn was interrupted must be told why (naming the new
// model) instead of watching the answer die in silence — /stop answers the
// equivalent case with MsgExecutionStopped.
func TestResetActiveSessionsForModelSwitch_TellsBusyChatAboutInterruption(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("could not lock session")
	}
	defer session.Unlock(lockGen)

	sess := newQueuingSession("busy1")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx", busySession: session}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	want := e.i18n.Tf(MsgModelSwitchInterrupted, "gpt-x")
	if !slices.Contains(p.getSent(), want) {
		t.Fatalf("replies = %q, want interruption notice %q", p.getSent(), want)
	}
}

// An idle session (no turn in flight) is torn down with a restart notice,
// not an interruption notice: the next message queues behind the teardown
// and can otherwise look like a silent hang for up to ~3 minutes, but
// claiming an interruption would be false — nothing was cut short.
func TestResetActiveSessionsForModelSwitch_IdleChatToldSessionIsRestarting(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("idle1")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	restarting := e.i18n.Tf(MsgModelSwitchRestarting, "gpt-x")
	if !slices.Contains(p.getSent(), restarting) {
		t.Fatalf("replies = %q, want restart notice %q", p.getSent(), restarting)
	}
	interrupted := e.i18n.Tf(MsgModelSwitchInterrupted, "gpt-x")
	if slices.Contains(p.getSent(), interrupted) {
		t.Fatalf("idle session got the interruption notice anyway: %q", p.getSent())
	}
}

// Regression for the reviewer-reported P1: a live session that is idle
// between turns still has busySession installed on its interactive state
// (it is assigned when the state is created and not cleared when the turn
// ends). busySession != nil therefore does not mean a turn is running — the
// in-flight signal is the session's busy lock. Without the Busy() check the
// reset told every idle chat that the task in progress was interrupted: a
// claim that is false and reads as lost work.
func TestResetActiveSessionsForModelSwitch_LiveIdleWithBusySessionGetsNoNotice(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"

	// Production shape: the state carries the session in busySession, but
	// the busy lock was never taken (no turn is running right now).
	session := e.sessions.GetOrCreateActive(key)
	sess := newQueuingSession("idle-installed")
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx", busySession: session}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	want := e.i18n.Tf(MsgModelSwitchInterrupted, "gpt-x")
	if slices.Contains(p.getSent(), want) {
		t.Fatalf("idle session with an installed busySession got the interruption notice anyway: %q", p.getSent())
	}

	// The notice is skipped, but the teardown itself must still happen so
	// the switch actually applies on the next message.
	e.interactiveMu.Lock()
	_, stillThere := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if stillThere {
		t.Fatal("interactive state survived the model-switch reset")
	}
}

// modelTestAgent implements Agent + ModelSwitcher so multi-workspace model
// propagation can be tested without a real CLI agent.
type modelTestAgent struct {
	mu    sync.Mutex
	model string
}

const modelTestAgentName = "model-switch-reset-test-agent"

func (a *modelTestAgent) Name() string { return modelTestAgentName }
func (a *modelTestAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	return &stubAgentSession{}, nil
}
func (a *modelTestAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) { return nil, nil }
func (a *modelTestAgent) Stop() error                                                { return nil }
func (a *modelTestAgent) SetModel(m string)                                          { a.mu.Lock(); a.model = m; a.mu.Unlock() }
func (a *modelTestAgent) GetModel() string                                           { a.mu.Lock(); m := a.model; a.mu.Unlock(); return m }
func (a *modelTestAgent) AvailableModels(_ context.Context) []ModelOption            { return nil }

func newModelResetTestEngine(t *testing.T) (*Engine, *modelTestAgent) {
	t.Helper()
	RegisterAgent(modelTestAgentName, func(opts map[string]any) (Agent, error) {
		m, _ := opts["model"].(string)
		return &modelTestAgent{model: m}, nil
	})
	global := &modelTestAgent{model: "old-model"}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", global, []Platform{p}, "", LangEnglish)
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))
	e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.json")))
	return e, global
}

// The management API is the project-wide switch, but in multi-workspace mode
// each chat is served by its workspace's own agent instance. The reset must
// push the new model into the cached workspace agent, otherwise the teardown
// interrupts the workspace chat's turn and its respawn still answers with
// the old model — strictly worse than not resetting it at all.
func TestResetActiveSessionsForModelSwitch_WorkspaceAgentReceivesNewModel(t *testing.T) {
	e, global := newModelResetTestEngine(t)
	p := e.platforms[0].(*stubPlatformEngine)

	wsDir := normalizeWorkspacePath(t.TempDir())
	wsAgent, _, err := e.getOrCreateWorkspaceAgent(wsDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	if got := wsAgent.(*modelTestAgent).GetModel(); got != "old-model" {
		t.Fatalf("workspace agent created with model %q, want old-model", got)
	}

	key := "test:ws:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: newQueuingSession("ws1"), platform: p, replyCtx: "ctx", agent: wsAgent,
	}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("new-model"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	if got := wsAgent.(*modelTestAgent).GetModel(); got != "new-model" {
		t.Fatalf("workspace agent model = %q after the reset, want new-model: the respawn would answer with the old model", got)
	}
	if got := global.GetModel(); got != "old-model" {
		t.Fatalf("global agent model changed by the reset itself: %q", got)
	}
	e.interactiveMu.Lock()
	_, stillThere := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if stillThere {
		t.Fatal("workspace session survived the model-switch reset")
	}
}

// A workspace with an explicit per-workspace model override keeps its pinned
// model: the switch never reaches it, so its session must not be torn down
// (that would only interrupt a turn for nothing) and must not be counted as
// reset.
func TestResetActiveSessionsForModelSwitch_PinnedWorkspaceLeftAlone(t *testing.T) {
	e, _ := newModelResetTestEngine(t)
	p := e.platforms[0].(*stubPlatformEngine)

	wsDir := normalizeWorkspacePath(t.TempDir())
	wsAgent, _, err := e.getOrCreateWorkspaceAgent(wsDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	e.projectState.SetWorkspaceModelOverride(wsDir, "pinned-model")

	wsKey := "test:ws:user1"
	wsState := &interactiveState{
		agentSession: newQueuingSession("ws-pin"), platform: p, replyCtx: "ctx", agent: wsAgent,
	}
	globalKey := "test:user2"
	globalState := &interactiveState{
		agentSession: newQueuingSession("global1"), platform: p, replyCtx: "ctx",
	}
	e.interactiveMu.Lock()
	e.interactiveStates[wsKey] = wsState
	e.interactiveStates[globalKey] = globalState
	e.interactiveMu.Unlock()

	// Only the global-agent session is reset; the pinned workspace session is
	// skipped, so the count reflects what was actually torn down.
	if n, completed := e.ResetActiveSessionsForModelSwitch("new-model"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	if got := wsAgent.(*modelTestAgent).GetModel(); got != "old-model" {
		t.Fatalf("pinned workspace agent model changed to %q; the override must win", got)
	}
	e.interactiveMu.Lock()
	_, wsSurvived := e.interactiveStates[wsKey]
	_, globalSurvived := e.interactiveStates[globalKey]
	e.interactiveMu.Unlock()
	if !wsSurvived {
		t.Fatal("pinned workspace session was torn down even though its agent keeps the old model")
	}
	if globalSurvived {
		t.Fatal("global session survived the reset")
	}
	if got := p.getSent(); len(got) != 1 {
		t.Fatalf("replies = %q, want exactly one notice (for the reset global session)", got)
	}
}

// The reset must register the close barrier for every key before the
// teardown starts, so a message arriving in between cannot reuse the live
// session and start a turn on the old-model process. The widest window is
// the busy chat's notice — a blocking platform send issued before the
// teardown begins — so that is exactly where this test parks the reset and
// checks that a concurrent spawn wait (awaitSessionClose) is already held by
// the barrier.
func TestResetActiveSessionsForModelSwitch_BarrierRegisteredBeforeTeardown(t *testing.T) {
	p := &blockingReplyPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, release: make(chan struct{})}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	key := "test:user1"

	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("could not lock session")
	}
	defer session.Unlock(lockGen)

	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: newQueuingSession("barrier1"), platform: p, replyCtx: "ctx", busySession: session,
	}
	e.interactiveMu.Unlock()

	resetDone := make(chan struct{})
	go func() {
		defer close(resetDone)
		e.ResetActiveSessionsForModelSwitch("gpt-x")
	}()

	// Wait until the reset has snapshotted and registered the barrier, while
	// it is still stuck in the blocking notice send (the teardown itself has
	// not started yet).
	deadline := time.After(2 * time.Second)
	barrierSeen := false
	for !barrierSeen {
		select {
		case <-deadline:
			t.Fatal("reset never reached the blocking notice send")
		default:
		}
		e.closingMu.Lock()
		barrierSeen = e.closingSessions[key] != nil
		e.closingMu.Unlock()
		if !barrierSeen {
			time.Sleep(5 * time.Millisecond)
		}
	}

	// A spawn arriving now must queue behind the barrier even though the
	// teardown itself has not begun.
	waitDone := make(chan bool, 1)
	go func() { waitDone <- e.awaitSessionClose(key) }()

	select {
	case v := <-waitDone:
		t.Fatalf("awaitSessionClose returned %v while the reset was still in its pre-teardown window", v)
	case <-time.After(150 * time.Millisecond):
	}

	close(p.release) // let the notice out; the teardown proceeds
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("reset did not finish")
	}
	select {
	case v := <-waitDone:
		if !v {
			t.Fatal("awaitSessionClose reported an unclean wait")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("awaitSessionClose never returned after the teardown finished")
	}
}

// blockingReplyPlatform parks every Reply until release is closed, simulating
// a slow platform send.
type blockingReplyPlatform struct {
	stubPlatformEngine
	release chan struct{}
}

func (p *blockingReplyPlatform) Reply(ctx context.Context, replyCtx any, content string) error {
	<-p.release
	return p.stubPlatformEngine.Reply(ctx, replyCtx, content)
}

// The interruption notice must go out after the state is marked stopped, so
// it is the last message of the interrupted turn instead of being followed by
// a trailing fragment of the very output it describes.
func TestResetActiveSessionsForModelSwitch_NoticeSentAfterMarkStopped(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	p := &noticeOrderPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	key := "test:user1"

	session := e.sessions.GetOrCreateActive(key)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("could not lock session")
	}
	defer session.Unlock(lockGen)

	st := &interactiveState{
		agentSession: newQueuingSession("order1"), platform: p, replyCtx: "ctx", busySession: session,
	}
	p.state = st
	e.interactiveMu.Lock()
	e.interactiveStates[key] = st
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("gpt-x"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	sent := p.getSent()
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "STOPPED-FIRST:") {
		t.Fatalf("sent = %q, want the notice sent with the state already marked stopped", sent)
	}
}

// noticeOrderPlatform annotates the notice with whether the state was
// already marked stopped when the send began.
type noticeOrderPlatform struct {
	stubPlatformEngine
	state *interactiveState
}

func (p *noticeOrderPlatform) Reply(ctx context.Context, replyCtx any, content string) error {
	if p.state.isStopped() {
		content = "STOPPED-FIRST:" + content
	}
	return p.stubPlatformEngine.Reply(ctx, replyCtx, content)
}

// providerModelTestAgent implements Agent + ModelSwitcher + ProviderSwitcher
// so the provider-backed workspace path (the common deployment shape) can be
// tested: when the active provider carries an explicit model, the runtimes
// resolve "provider model wins over the agent's own model field", so a switch
// that only calls SetModel never reaches the model the session spawns with.
type providerModelTestAgent struct {
	mu        sync.Mutex
	model     string
	providers []ProviderConfig
	activeIdx int
}

const providerModelTestAgentName = "model-switch-provider-reset-test-agent"

func (a *providerModelTestAgent) Name() string { return providerModelTestAgentName }
func (a *providerModelTestAgent) StartSession(_ context.Context, _ string) (AgentSession, error) {
	return &stubAgentSession{}, nil
}
func (a *providerModelTestAgent) ListSessions(_ context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *providerModelTestAgent) Stop() error                                     { return nil }
func (a *providerModelTestAgent) SetModel(m string)                               { a.mu.Lock(); a.model = m; a.mu.Unlock() }
func (a *providerModelTestAgent) GetModel() string                                { a.mu.Lock(); defer a.mu.Unlock(); return a.model }
func (a *providerModelTestAgent) AvailableModels(_ context.Context) []ModelOption { return nil }

func (a *providerModelTestAgent) SetProviders(providers []ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = providers
	if a.activeIdx >= len(a.providers) {
		a.activeIdx = len(a.providers) - 1
	}
}

func (a *providerModelTestAgent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.providers {
		if a.providers[i].Name == name {
			a.activeIdx = i
			return true
		}
	}
	return false
}

func (a *providerModelTestAgent) GetActiveProvider() *ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	active := a.providers[a.activeIdx]
	return &active
}

func (a *providerModelTestAgent) ListProviders() []ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]ProviderConfig, len(a.providers))
	copy(out, a.providers)
	return out
}

// runtimeModel mirrors the resolution every provider-backed runtime does when
// it spawns a session: the active provider's model wins over the agent's own
// model field (e.g. codex: `if m := a.providers[a.activeIdx].Model; m != ""`).
func (a *providerModelTestAgent) runtimeModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return GetProviderModel(a.providers, a.activeIdx, a.model)
}

// Regression for the reviewer-reported P1: with a provider-backed workspace
// agent (a provider carrying an explicit `model = "..."`, the documented and
// common config shape) the non-persisting switch path only set the agent's own
// model field and dropped the updated provider list. The reset then tore the
// workspace session down, announced "model switched", and the respawn still
// answered with the old model — the failure the previous round reported.
func TestResetActiveSessionsForModelSwitch_ProviderBackedWorkspaceUsesNewModel(t *testing.T) {
	RegisterAgent(providerModelTestAgentName, func(opts map[string]any) (Agent, error) {
		m, _ := opts["model"].(string)
		return &providerModelTestAgent{model: m, activeIdx: -1}, nil
	})
	global := &providerModelTestAgent{
		model:     "old-model",
		providers: []ProviderConfig{{Name: "anthropic", Model: "old-model"}},
		activeIdx: 0,
	}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine(providerModelTestAgentName, global, []Platform{p}, "", LangEnglish)
	e.SetMultiWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "bindings.json"))
	e.SetProjectStateStore(NewProjectStateStore(filepath.Join(t.TempDir(), "project.json")))

	wsDir := normalizeWorkspacePath(t.TempDir())
	wsAgent, _, err := e.getOrCreateWorkspaceAgent(wsDir)
	if err != nil {
		t.Fatalf("getOrCreateWorkspaceAgent: %v", err)
	}
	ws := wsAgent.(*providerModelTestAgent)
	if got := ws.runtimeModel(); got != "old-model" {
		t.Fatalf("workspace agent spawns with %q before the switch, want old-model", got)
	}

	key := "test:ws:provider:user1"
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: newQueuingSession("ws-provider"), platform: p, replyCtx: "ctx", agent: wsAgent,
	}
	e.interactiveMu.Unlock()

	if n, completed := e.ResetActiveSessionsForModelSwitch("new-model"); n != 1 || !completed {
		t.Fatalf("ResetActiveSessionsForModelSwitch() = (%d, %v), want (1, true)", n, completed)
	}

	// The model the respawned session would actually use must be the new one;
	// the agent's own model field alone is not enough, since the active
	// provider's model takes precedence in every provider-backed runtime.
	if got := ws.runtimeModel(); got != "new-model" {
		t.Fatalf("workspace agent respawns with %q after the reset, want new-model: the reset interrupted the turn and announced a switch that did not happen", got)
	}
	if active := ws.GetActiveProvider(); active == nil || active.Name != "anthropic" {
		t.Fatalf("workspace agent active provider = %+v, want anthropic", active)
	}
	if got := ws.GetModel(); got != "new-model" {
		t.Fatalf("workspace agent model field = %q, want new-model", got)
	}
	// The reset itself only touches workspace agents; the global one is
	// switched by the management handler that triggers it.
	if got := global.runtimeModel(); got != "old-model" {
		t.Fatalf("global agent changed by the reset itself: %q", got)
	}
	e.interactiveMu.Lock()
	_, stillThere := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if stillThere {
		t.Fatal("workspace session survived the model-switch reset")
	}
}
