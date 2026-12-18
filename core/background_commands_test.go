package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Seed a real session bucket and transcript so these tests also exercise the
// same ownership boundary as /fg, without having to schedule live agent turns.
func seedBackgroundConversation(t *testing.T, sm *SessionManager, key, question string, status LaneStatus) *Lane {
	t.Helper()
	fg := sm.ForegroundLane(key)
	s := sm.GetOrCreateActive(fg.Key)
	s.AddHistory("user", question)
	if status == LaneStatusCompleted {
		s.AddHistory("assistant", "result for "+question)
	}
	old, _, err := sm.RotateForeground(key, fg.Key, "default", LaneStatusRunning, question, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	sm.SetLaneStatus(old.Key, status, "")
	return old
}

func TestBackgroundCommands_ListPrioritizesWorkAndKeepsRecentConversations(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 3)
	for i := 1; i <= 4; i++ {
		seedBackgroundConversation(t, e.sessions, key, fmt.Sprintf("finished %d", i), LaneStatusCompleted)
	}
	seedBackgroundConversation(t, e.sessions, key, "older running task", LaneStatusRunning)
	seedBackgroundConversation(t, e.sessions, key, "pending approval", LaneStatusWaitingPermission)
	seedBackgroundConversation(t, e.sessions, key, strings.Repeat("题", 41)+"truncated", LaneStatusIdle)
	send("/bg list")
	got := strings.Join(p.getSent(), "\n")
	for _, want := range []string{"2/3", "#8", "pending approval", "/bg allow 6", "/bg deny 6", "older running task", "/bg stop 5", "/fg 5", "finished 4", "finished 3", strings.Repeat("题", 37), "/bg history"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in overview %q", want, got)
		}
	}
	if strings.Index(got, "pending approval") > strings.Index(got, "older running task") ||
		strings.Index(got, "older running task") > strings.Index(got, "finished 4") ||
		strings.Contains(got, "finished 2") || strings.Contains(got, "truncated") {
		t.Fatalf("unexpected overview order, summary or history limit: %s", got)
	}
}

func TestBackgroundCommands_HistoryPagesAndShowAreReadOnly(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 3)
	for i := 1; i <= 12; i++ {
		seedBackgroundConversation(t, e.sessions, key, fmt.Sprintf("topic %02d", i), LaneStatusCompleted)
	}
	seedBackgroundConversation(t, e.sessions, "test:unrelated", "different user's topic", LaneStatusCompleted)
	fg, count := e.sessions.ForegroundLane(key), len(e.sessions.AllSessions())
	for _, tc := range []struct{ cmd, want, reject string }{
		{"/bg history", "topic 03", "topic 02"},
		{"/bg history 2", "topic 01", "topic 03"},
		{"/bg show 1", "result for topic 01", "topic 02"},
		{"/bg show 50", "not found", "topic 01"},
		{"/bg history 0", "/bg history", "topic "},
	} {
		p.clearSent()
		send(tc.cmd)
		got := strings.Join(p.getSent(), "\n")
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.reject) || strings.Contains(got, "different user's topic") {
			t.Fatalf("%s => %q (want %q, reject %q)", tc.cmd, got, tc.want, tc.reject)
		}
		if e.sessions.ForegroundLane(key).ID != fg.ID || len(e.sessions.AllSessions()) != count {
			t.Fatalf("%s changed session selection or created a session", tc.cmd)
		}
	}
}

func TestBackgroundCommands_OverviewActionsUseTheBuiltinCommands(t *testing.T) {
	e, _, _, key, _ := newBackgroundTestEngine(t, -1)
	seedBackgroundConversation(t, e.sessions, key, "active", LaneStatusRunning)
	msg := &Message{SessionKey: key, Platform: "test", UserID: "bg-user", ReplyCtx: "ctx"}
	cardP := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e.cmdBgList(cardP, msg)
	if len(cardP.repliedCards) != 1 {
		t.Fatalf("expected 1 overview card, got %d", len(cardP.repliedCards))
	}
	inlineP := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e.cmdBgList(inlineP, msg)
	for _, rows := range [][][]ButtonOption{cardP.repliedCards[0].CollectButtons(), inlineP.buttonRows} {
		values := make(map[string]bool)
		for _, row := range rows {
			for _, btn := range row {
				values[btn.Data] = true
			}
		}
		for _, want := range []string{"cmd:/background show 1", "cmd:/foreground 1", "cmd:/background stop 1", "cmd:/background history"} {
			if !values[want] {
				t.Fatalf("missing %q in %v", want, rows)
			}
		}
	}
	if !strings.Contains(inlineP.buttonContent, "1/∞") {
		t.Fatalf("unlimited overview = %q", inlineP.buttonContent)
	}
}

func TestBackgroundCommands_ShowNeverAttributesAnEarlierResultToANewTurn(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 3)
	lane := seedBackgroundConversation(t, e.sessions, key, "old question", LaneStatusCompleted)
	e.sessions.ActiveSession(lane.Key).AddHistory("user", "new question")
	e.sessions.SetLaneQuestion(lane.Key, "new question")
	e.sessions.SetLaneStatus(lane.Key, LaneStatusFailed, "private diagnostic")
	send("/bg show 1")
	got := waitForSentContaining(t, p, "new question", time.Second)
	if strings.Contains(got, "result for old question") || strings.Contains(got, "private diagnostic") {
		t.Fatalf("leaked raw error or stale answer: %q", got)
	}
}

func TestBackgroundCommands_DeliveryAndInputAreIndependentOfExecution(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 1)
	old := seedBackgroundConversation(t, e.sessions, key, "older task", LaneStatusCompleted)
	e.sessions.finishLane(old.Key, LaneStatusCompleted, "", DeliveryUnknown, time.Now(), true)
	seedBackgroundConversation(t, e.sessions, key, "running task", LaneStatusRunning)
	e.interactiveStates[old.Key] = &interactiveState{
		baseSessionKey: key, laneKey: old.Key,
		pendingUserInput: &pendingUserInput{questions: []UserQuestion{{Question: "Choose"}}},
	}
	for _, cmd := range []string{"/bg", "/fg", "/bg list"} {
		p.clearSent()
		send(cmd)
		got := strings.Join(p.getSent(), "\n")
		if !strings.Contains(got, "1/1") || !strings.Contains(got, "waiting for an answer") ||
			!strings.Contains(got, "delivery unconfirmed") || strings.Contains(got, "/bg allow") ||
			strings.Index(got, "older task") > strings.Index(got, "running task") {
			t.Fatalf("%s did not surface the pending question and running task separately: %q", cmd, got)
		}
	}
	p.clearSent()
	send("/bg show 1")
	got := strings.Join(p.getSent(), "\n")
	if !strings.Contains(got, "delivery unconfirmed") || !strings.Contains(got, "result for older task") {
		t.Fatalf("missing the saved answer or uncertain delivery notice: %q", got)
	}
}

func TestBackgroundCommands_HistoryCanReadArchivedFirstConversation(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 3)
	for i := 1; i <= maxLaneRecords+1; i++ {
		seedBackgroundConversation(t, e.sessions, key, fmt.Sprintf("question %03d", i), LaneStatusCompleted)
	}
	if e.sessions.LaneByID(key, 1) != nil {
		t.Fatal("expected oldest task to leave the live index")
	}
	for _, cmd := range []string{"/bg history 6", "/bg show 1"} {
		p.clearSent()
		send(cmd)
		got := strings.Join(p.getSent(), "\n")
		if !strings.Contains(got, "archived") || !strings.Contains(got, "question 001") {
			t.Fatalf("%s missing archived conversation: %q", cmd, got)
		}
		if e.sessions.LaneByID(key, 1) != nil {
			t.Fatalf("%s unexpectedly reactivated archived task", cmd)
		}
	}
}

func TestBackgroundCommands_ShowLongAnswerAndAmbiguousOwnership(t *testing.T) {
	e, _, p, key, send := newBackgroundTestEngine(t, 3)
	l := seedBackgroundConversation(t, e.sessions, key, "first question", LaneStatusCompleted)
	s := e.sessions.ActiveSession(l.Key)
	s.SetAgentSessionID("session-one", "test")
	s.AddHistory("user", "second question")
	s.AddHistory("assistant", strings.Repeat("结", maxPlatformMessageLen)+"final words")
	send("/bg show 1")
	got := strings.Join(p.getSent(), "")
	if len(p.getSent()) < 2 || !strings.Contains(got, "final words") || !strings.Contains(got, "second question") {
		t.Fatal("long answer was lost or the wrong question was selected")
	}
	e.sessions.GetOrCreateActive("test:other").SetAgentSessionID("session-one", "test")
	p.clearSent()
	send("/bg show 1")
	if got := strings.Join(p.getSent(), ""); got != e.i18n.T(MsgSessionOwnershipUnknown) {
		t.Fatalf("ambiguous agent transcript ownership was not denied: %q", got)
	}
}

func TestBackgroundCommands_DurationsAndPromptsAreLocalized(t *testing.T) {
	for _, lang := range []Language{LangEnglish, LangChinese, LangTraditionalChinese, LangJapanese, LangSpanish} {
		t.Run(string(lang), func(t *testing.T) {
			e, _, p, key, send := newBackgroundTestEngine(t, 3)
			e.i18n.SetLang(lang)
			seedBackgroundConversation(t, e.sessions, key, "topic", LaneStatusWaitingPermission)
			e.sessions.mu.Lock()
			e.sessions.chatLanes[key].Lanes[key].StartedAt = time.Now().Add(-12 * time.Minute)
			e.sessions.mu.Unlock()
			send("/bg list")
			send("/bg show 1")
			got := strings.Join(p.getSent(), "\n")
			want := formatDurationI18n(12*time.Minute, lang)
			if strings.Count(got, want) < 2 || !strings.Contains(got, e.i18n.Tf(MsgBgElapsed, want)) || strings.Contains(got, "%!") {
				t.Fatalf("unexpected duration formatting: %q", got)
			}
			prompt := e.i18n.Tf(MsgBgPermissionPrefix, 7, 7)
			if strings.Contains(prompt, "%!") || !strings.Contains(prompt, "/bg allow 7") || !strings.Contains(prompt, "/bg deny 7") {
				t.Fatalf("ambiguous permission prompt: %q", prompt)
			}
		})
	}
}
