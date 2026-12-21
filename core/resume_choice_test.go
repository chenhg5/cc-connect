package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type choicePlatform struct {
	stubInlineButtonPlatform
	shown chan struct{}
}

func (p *choicePlatform) SendWithButtons(ctx context.Context, rc any, text string, rows [][]ButtonOption) error {
	err := p.stubInlineButtonPlatform.SendWithButtons(ctx, rc, text, rows)
	if p.shown != nil {
		p.shown <- struct{}{}
	}
	return err
}

func (*choicePlatform) SupportsResumeChoices() bool { return true }

func failedChoice(t *testing.T) (*Engine, *choicePlatform, *Session, *stubStartSessionAgent) {
	t.Helper()
	p := &choicePlatform{}
	p.n = "test"
	a := &stubStartSessionAgent{failIDs: map[string]error{"saved": errors.New("already has an active writer")}}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	t.Cleanup(e.cancel)
	s := e.sessions.GetOrCreateActive("test:chat:topic")
	s.SetAgentSessionID("saved", a.Name())
	s.AddHistory("user", "previous")
	gen, _ := s.TryLock()
	m := &Message{SessionKey: "test:chat:topic", Platform: "test", UserID: "owner", MessageID: "original", Content: "run once", Files: []FileAttachment{{FileName: "test.txt"}}}
	done := make(chan struct{})
	go func() { defer close(done); e.processInteractiveMessage(p, m, s, gen) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("unexpected fresh turn after failed resume")
	}
	if len(p.buttonRows) == 0 || len(a.calls) != 1 || s.GetAgentSessionID() != "saved" || s.HistoryLen() != 1 {
		t.Fatal("expected recovery controls and unchanged binding/history")
	}
	return e, p, s, a
}

func TestResumeChoicesPreserveSelection(t *testing.T) {
	_, p, _, _ := failedChoice(t)
	if !strings.Contains(p.buttonContent, "another client") {
		t.Fatal(p.buttonContent)
	}
}

type recoveringAgent struct {
	*stubStartSessionAgent
	turn *cujAgentSession
}

func (a *recoveringAgent) StartSession(ctx context.Context, id string) (AgentSession, error) {
	if _, err := a.stubStartSessionAgent.StartSession(ctx, id); err != nil {
		return nil, err
	}
	if id != "" {
		a.turn.id = id
	}
	return a.turn, nil
}

func choiceClick(p *choicePlatform, row, col int, id string) *Message {
	return &Message{SessionKey: "test:chat:topic", Platform: "test", UserID: "owner", MessageID: id, Content: strings.TrimPrefix(p.buttonRows[row][col].Data, "cmd:")}
}

func TestResumeChoicesSendOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		col  int
		want string
	}{{"retry", 0, "saved"}, {"fresh", 1, ""}} {
		t.Run(tc.name, func(t *testing.T) {
			e, p, old, a := failedChoice(t)
			delete(a.failIDs, "saved")
			turn := newCUJAgentSession()
			e.agent = &recoveringAgent{a, turn}
			first, second := choiceClick(p, 0, tc.col, "one"), choiceClick(p, 0, tc.col, "two")
			var wg sync.WaitGroup
			for _, m := range []*Message{first, second} {
				wg.Go(func() { e.handleMessage(p, m) })
			}
			wg.Wait()
			s := e.sessions.GetOrCreateActive(first.SessionKey)
			deadline := time.Now().Add(5 * time.Second)
			for s.Busy() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if s.Busy() {
				t.Fatal("turn still active")
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if len(a.calls) != 2 || a.calls[1] != tc.want {
				t.Fatalf("starts = %v", a.calls)
			}
			turn.mu.Lock()
			defer turn.mu.Unlock()
			if len(turn.sentPrompts) != 1 || turn.sentPrompts[0] != "run once" || len(turn.sentFiles[0]) != 1 || turn.sentFiles[0][0].FileName != "test.txt" {
				t.Fatalf("sent %v, %v", turn.sentPrompts, turn.sentFiles)
			}
			if tc.col == 1 && (old == s || old.HistoryLen() != 1 || old.GetAgentSessionID() != "saved") {
				t.Fatal("new replaced saved conversation")
			}
		})
	}
}

func TestResumeChoicesCancelAndRejectStale(t *testing.T) {
	e, p, s, a := failedChoice(t)
	wrong := choiceClick(p, 0, 1, "other")
	wrong.UserID = "other"
	e.handleMessage(p, wrong)
	wrong = choiceClick(p, 0, 1, "topic")
	wrong.SessionKey = "test:chat:other"
	e.handleMessage(p, wrong)
	cancel := choiceClick(p, 1, 0, "cancel")
	e.handleMessage(p, cancel)
	e.handleMessage(p, choiceClick(p, 0, 0, "stale"))
	if s.Busy() || len(a.calls) != 1 || e.sessions.GetOrCreateActive(cancel.SessionKey) != s || s.GetAgentSessionID() != "saved" || s.HistoryLen() != 1 {
		t.Fatal("unauthorized or stale input ran")
	}
	if !strings.Contains(strings.Join(p.getSent(), " "), "discarded") {
		t.Fatal(p.getSent())
	}
}

func TestResumeChoicesAfterSwitch(t *testing.T) {
	e, p, _, a := failedChoice(t)
	m := choiceClick(p, 0, 1, "stale")
	next := e.sessions.NewSession(m.SessionKey, "other")
	e.handleMessage(p, m)
	if next != e.sessions.GetOrCreateActive(m.SessionKey) || next.Busy() || len(a.calls) != 1 {
		t.Fatal("stale choice replaced newer selection")
	}
}

func TestCUJResumeChoicesRetryStillLocked(t *testing.T) {
	e, p, s, a := failedChoice(t)
	p.shown = make(chan struct{}, 1)
	retry := choiceClick(p, 0, 0, "retry")
	first := retry.Content
	e.handleMessage(p, retry)
	select {
	case <-p.shown:
	case <-time.After(3 * time.Second):
		t.Fatal("missing renewed choice")
	}
	if choiceClick(p, 0, 0, "again").Content == first || s.Busy() || s.HistoryLen() != 1 || len(a.calls) != 2 || a.calls[1] != "saved" {
		t.Fatal("retry must renew controls without changing history or starting fresh")
	}
}

func TestResumeChoicesRejectQueueAfterFailure(t *testing.T) {
	e, p, s, _ := failedChoice(t)
	m := &Message{SessionKey: "test:chat:topic", Content: "later", UserID: "owner"}
	if e.enqueueBusyInput(p, m, m.SessionKey, true, MsgMessageQueued, s, e.sessions) {
		t.Fatal("accepted more input into a failed session")
	}
}

func TestResumeChoicesNewInForegroundLane(t *testing.T) {
	e, p, base, a := failedChoice(t)
	const key = "test:chat:topic"
	_, lane, err := e.sessions.RotateForeground(key, key, "next", LaneStatusIdle, "", "", 4)
	if err != nil {
		t.Fatal(err)
	}
	s := e.sessions.GetOrCreateActive(lane.Key)
	a.failIDs["lane-saved"] = errors.New("locked")
	s.SetAgentSessionID("lane-saved", a.Name())
	gen, _ := s.TryLock()
	m := &Message{SessionKey: key, LaneKey: lane.Key, LaneID: lane.ID, Platform: "test", UserID: "owner", MessageID: "lane", Content: "run in lane"}
	e.processInteractiveMessage(p, m, s, gen)
	turn := newCUJAgentSession()
	e.agent = &recoveringAgent{a, turn}
	e.handleMessage(p, choiceClick(p, 0, 1, "fresh-lane"))
	next := e.sessions.GetOrCreateActive(lane.Key)
	deadline := time.Now().Add(5 * time.Second)
	for next.Busy() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if next.Busy() || next == s || e.sessions.GetOrCreateActive(key) != base || next.HistoryLen() == 0 {
		t.Fatalf("wrong lane: same=%v history=%d replies=%v", next == s, next.HistoryLen(), p.getSent())
	}
}
