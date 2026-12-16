package core

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCmdStatusShowsLiveTurnAndQueueWithoutClaimingHealth(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	const key = "test:person"
	session := e.sessions.GetOrCreateActive(key)
	if got := e.turnRuntimeStatus(key, session); got != "" {
		t.Fatalf("idle turn status = %q, want no runtime line", got)
	}
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(gen)
	state := &interactiveState{
		agentSession:    &stubAgentSession{},
		busySession:     session,
		pendingMessages: []queuedMessage{{}, {}},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	msg := &Message{SessionKey: key, ReplyCtx: "ctx", UserID: "person"}
	e.cmdStatus(p, msg)
	got := strings.Join(p.getSent(), "\n")
	if !strings.Contains(got, "Current turn: running") || !strings.Contains(got, "agent process: alive") || !strings.Contains(got, "queued messages: 2") {
		t.Fatalf("status omitted runtime state: %q", got)
	}
	card := e.renderStatusCard(key, "person")
	if text := card.RenderText(); !strings.Contains(text, "queued messages: 2") {
		t.Fatalf("card status omitted runtime state: %q", text)
	}

	// A dead process holding the lock must be reported as exited, even
	// though the session itself still says busy.
	state.mu.Lock()
	state.agentSession = &controllableAgentSession{alive: false}
	state.mu.Unlock()
	if line := e.turnRuntimeStatus(key, session); !strings.Contains(line, "agent process: exited") {
		t.Fatalf("dead agent reported as healthy: %q", line)
	}
}

func TestTurnRuntimeStatusFollowsDirOverrideInTextAndCard(t *testing.T) {
	e, reply, _, shared := newScopedEngine(t)
	bindScopedTopic(e, "om_root_a", shared)
	override := normalizeWorkspacePath(filepath.Join(filepath.Dir(shared), "repo-other"))
	e.projectState.SetWorkspaceDirOverride(shared+":"+topicKeyA, override)
	e.projectState.Save()

	_, sessions := e.sessionContextForKey(topicKeyA)
	session := sessions.GetOrCreateActive(topicKeyA)
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(gen)
	// /dir keeps the channel binding at shared, while inbound messages
	// actually run under the override's interactive state key.
	state := &interactiveState{
		busySession: session, agentSession: &stubAgentSession{},
		pendingMessages: []queuedMessage{{}, {}},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[override+":"+topicKeyA] = state
	e.interactiveMu.Unlock()

	msg := &Message{Platform: "feishu", ChannelKey: "oc_chat:topic:om_root_a", SessionKey: topicKeyA, ReplyCtx: "ctx", UserID: "person"}
	e.cmdStatus(reply, msg)
	if got := strings.Join(reply.getSent(), "\n"); !strings.Contains(got, "agent process: alive") || !strings.Contains(got, "queued messages: 2") {
		t.Fatalf("text status lost /dir runtime state: %q", got)
	}
	if got := e.renderStatusCard(topicKeyA, "person").RenderText(); !strings.Contains(got, "agent process: alive") || !strings.Contains(got, "queued messages: 2") {
		t.Fatalf("card status lost /dir runtime state: %q", got)
	}
}

func TestTurnRuntimeStatusDoesNotUseOtherSessionState(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangChinese)
	const key = "test:person"
	session := e.sessions.GetOrCreateActive(key)
	other := e.sessions.GetOrCreateActive("test:other")
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(gen)
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{busySession: other, agentSession: &stubAgentSession{}, pendingMessages: []queuedMessage{{}}}
	e.interactiveMu.Unlock()
	line := e.turnRuntimeStatus(key, session)
	if !strings.Contains(line, "Agent 进程：未知") || !strings.Contains(line, "排队消息：0") {
		t.Fatalf("status borrowed another session's agent or queue: %q", line)
	}
}

func TestTurnRuntimeStatusUsesAllFiveTranslations(t *testing.T) {
	e := NewEngine("test", &stubAgent{}, nil, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:person"
	session := e.sessions.GetOrCreateActive(key)
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("session lock unavailable")
	}
	defer session.Unlock(gen)
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		busySession: session, agentSession: &stubAgentSession{},
		pendingMessages: []queuedMessage{{}, {}},
	}
	e.interactiveMu.Unlock()

	for _, tc := range []struct {
		lang Language
		want string
	}{
		{LangEnglish, "Current turn: running"},
		{LangChinese, "当前轮次：运行中"},
		{LangTraditionalChinese, "目前回合：執行中"},
		{LangJapanese, "現在のターン：実行中"},
		{LangSpanish, "Turno actual: en curso"},
	} {
		t.Run(string(tc.lang), func(t *testing.T) {
			e.i18n.SetLang(tc.lang)
			line := e.turnRuntimeStatus(key, session)
			if !strings.Contains(line, tc.want) || !strings.Contains(line, e.i18n.T(MsgTurnProcessAlive)) {
				t.Fatalf("runtime status in %s = %q", tc.lang, line)
			}
			if tc.lang == LangTraditionalChinese {
				if !strings.Contains(line, "Agent 行程：運作中") || !strings.Contains(line, "佇列訊息：2") {
					t.Fatalf("traditional Chinese status missing localized fields: %q", line)
				}
				for _, simplified := range []string{"当前", "运行", "持锁", "进程", "排队"} {
					if strings.Contains(line, simplified) {
						t.Fatalf("traditional Chinese status contains %q: %q", simplified, line)
					}
				}
			}
		})
	}
	for _, key := range []MsgKey{MsgTurnRuntimeStatus, MsgTurnProcessUnknown, MsgTurnProcessStarting, MsgTurnProcessAlive, MsgTurnProcessExited} {
		for _, lang := range []Language{LangEnglish, LangChinese, LangTraditionalChinese, LangJapanese, LangSpanish} {
			if _, ok := messages[key][lang]; !ok {
				t.Errorf("missing translation %s/%s", key, lang)
			}
		}
	}
}
