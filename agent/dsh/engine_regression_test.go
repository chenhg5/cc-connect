package dsh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type enginePlatform struct {
	mu       sync.Mutex
	messages []string
}

func (p *enginePlatform) Name() string                    { return "test" }
func (p *enginePlatform) Start(core.MessageHandler) error { return nil }
func (p *enginePlatform) Stop() error                     { return nil }
func (p *enginePlatform) Reply(_ context.Context, _ any, text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.messages = append(p.messages, text)
	return nil
}
func (p *enginePlatform) Send(ctx context.Context, reply any, text string) error {
	return p.Reply(ctx, reply, text)
}
func (p *enginePlatform) contains(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, message := range p.messages {
		if strings.Contains(message, text) {
			return true
		}
	}
	return false
}

func engineMessage(e *core.Engine, p core.Platform, id, text string, permission bool) {
	e.ReceiveMessage(p, &core.Message{SessionKey: "test:user", Platform: p.Name(), UserID: "user", MessageID: id, Content: text, ReplyCtx: "reply", IsPermissionResponse: permission})
}

func (f *remoteFixture) sendInteraction(sessionID, kind string, request map[string]any) {
	f.mu.Lock()
	peers := make([]*remoteFixturePeer, 0, len(f.peers))
	for _, peer := range f.peers {
		peers = append(peers, peer)
	}
	f.mu.Unlock()
	for _, peer := range peers {
		peer.mu.Lock()
		var streams []string
		for id, sid := range peer.streams {
			if sid == "" {
				streams = append(streams, id)
			}
		}
		peer.mu.Unlock()
		for _, id := range streams {
			peer.send(id, map[string]any{"type": "waterfall", "event": kind, "eventId": "pending", "agentId": sessionID, "request": request})
		}
	}
}

func (f *remoteFixture) sendEngineEvent(sessionID string, event map[string]any) {
	f.mu.Lock()
	peers := make([]*remoteFixturePeer, 0, len(f.peers))
	for _, peer := range f.peers {
		peers = append(peers, peer)
	}
	f.mu.Unlock()
	for _, peer := range peers {
		peer.mu.Lock()
		var streams []string
		for id, sid := range peer.streams {
			if sid == sessionID {
				streams = append(streams, id)
			}
		}
		peer.mu.Unlock()
		for _, id := range streams {
			peer.send(id, map[string]any{"type": "event", "event": event})
		}
	}
}

func TestRemote_EngineInteractionSubmissionCanRetry(t *testing.T) {
	for _, decision := range []string{"allow", "deny", "allow all", "question"} {
		t.Run(decision, func(t *testing.T) {
			f := newRemoteFixture(t)
			var attempts atomic.Int32
			started := make(chan string, 1)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/session/prompt" {
					var req struct {
						RPCID   string
						Payload struct {
							Args struct{ Request struct{ SessionID string } }
						}
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						return
					}
					writeServerValue(w, req.RPCID, map[string]any{"accepted": true})
					f.sendEngineEvent(req.Payload.Args.Request.SessionID, evTurnStart(1))
					started <- req.Payload.Args.Request.SessionID
					return
				}
				if r.URL.Path == "/api/$events/result" && attempts.Add(1) == 1 {
					http.Error(w, "temporary failure", http.StatusServiceUnavailable)
					return
				}
				f.handle(w, r)
			}))
			t.Cleanup(proxy.Close)
			a, err := New(map[string]any{"base_url": proxy.URL, "token": "fixture-token", "work_dir": t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			p := &enginePlatform{}
			e := core.NewEngine("test", a, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			engineMessage(e, p, "task", "run the task", false)
			var sid string
			select {
			case sid = <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("prompt not submitted")
			}
			kind := "approval/request"
			request := map[string]any{"toolName": "bash", "reason": "run ls"}
			answer := decision
			if decision == "question" {
				kind = "user-questions/request"
				request = map[string]any{"questions": []any{map[string]any{"id": "one", "question": "Choose first", "options": []any{map[string]any{"label": "A"}}}, map[string]any{"id": "two", "question": "Choose second", "options": []any{map[string]any{"label": "B"}}}}}
				answer = "B"
			}
			f.sendInteraction(sid, kind, request)
			if decision == "question" {
				waitFor(t, 3*time.Second, func() bool { return p.contains("Choose first") }, "first question")
				engineMessage(e, p, "first", "A", false)
				waitFor(t, 3*time.Second, func() bool { return p.contains("Choose second") }, "second question")
			} else {
				waitFor(t, 3*time.Second, func() bool { return p.contains("bash") }, "approval prompt")
			}
			isPermission := decision != "question"
			engineMessage(e, p, "attempt", answer, isPermission)
			waitFor(t, 3*time.Second, func() bool { return p.contains("temporary failure") }, "submission error visible to user")
			engineMessage(e, p, "retry", answer, isPermission)
			waitFor(t, 3*time.Second, func() bool { return attempts.Load() == 2 }, "second click reaches Remote transport")
			f.sendEngineEvent(sid, ev("assistant/message", map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "recovered reply"}}}}))
			f.sendEngineEvent(sid, evTurnEnd(1, "completed"))
			waitFor(t, 3*time.Second, func() bool { return p.contains("recovered reply") }, "reply after successful retry")
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.replies) != 1 {
				t.Fatalf("accepted replies = %d, want 1", len(f.replies))
			}
			value := f.replies[0]["outcome"].(map[string]any)["value"]
			if decision == "question" {
				answers := value.(map[string]any)["answers"].([]any)
				if len(answers) != 2 || fmt.Sprint(answers[0].(map[string]any)["selected"]) != "[A]" || fmt.Sprint(answers[1].(map[string]any)["selected"]) != "[B]" {
					t.Fatalf("lost question answers: %+v", answers)
				}
			} else {
				want := "allowed-once"
				if decision == "deny" {
					want = "rejected"
				}
				if value != want {
					t.Fatalf("decision = %v, want %s", value, want)
				}
			}
		})
	}
}

type startupReplayAgent struct {
	core.Agent
	t *testing.T
}

func (a startupReplayAgent) StartSession(ctx context.Context, id string) (core.AgentSession, error) {
	session, err := a.Agent.StartSession(ctx, id)
	if err == nil {
		s := session.(*dshSession)
		waitFor(a.t, 3*time.Second, func() bool { return len(s.events) > 0 }, "replayed approval buffered before startup returns")
	}
	return session, err
}

func TestRemote_EngineResumedApprovalSurvivesStartupDrain(t *testing.T) {
	f := newRemoteFixture(t)
	dir := t.TempDir()
	f.sessions["remote-1"] = dir
	f.replayApprovalSession = "remote-1"
	store := filepath.Join(t.TempDir(), "sessions.json")
	saved := core.NewSessionManager(store)
	saved.GetOrCreateActive("test:user").SetAgentSessionID("remote-1", "dsh")
	saved.Save()
	a, err := New(map[string]any{"base_url": f.server.URL, "token": "fixture-token", "work_dir": dir})
	if err != nil {
		t.Fatal(err)
	}
	p := &enginePlatform{}
	e := core.NewEngine("test", startupReplayAgent{Agent: a, t: t}, []core.Platform{p}, store, core.LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	engineMessage(e, p, "continue", "continue", false)
	waitFor(t, 3*time.Second, func() bool { return p.contains("bash") }, "original approval visible after resume")
	engineMessage(e, p, "allow", "allow", true)
	waitFor(t, 3*time.Second, func() bool { return p.contains("reply-1") }, "resumed conversation completes")
	engineMessage(e, p, "next", "next task", false)
	waitFor(t, 3*time.Second, func() bool { return p.contains("reply-2") }, "next user turn completes")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) != 1 || len(f.replies) != 1 {
		t.Fatalf("resume forked or lost approval: sessions=%d replies=%d", len(f.sessions), len(f.replies))
	}
}

func TestSession_StopDisarmsWatchdog(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	a.timeout = time.Second
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("first", "one", nil, nil); err != nil {
		t.Fatal(err)
	}
	done := s.turnDone
	if err := s.CancelTurn(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("cancel left the old watchdog armed")
	}
}

func TestSession_LateTurnEndDoesNotFinishNewTurn(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprint(started), func(t *testing.T) {
			m := newMockDshServer()
			a := newTestAgent(t, m, t.TempDir())
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			s := session.(*dshSession)
			t.Cleanup(func() { _ = s.Close() })
			if err := s.Send("first", "one", nil, nil); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(evTurnStart(1))
			s.handleSessionEvent(raw)
			if err := s.CancelTurn(); err != nil {
				t.Fatal(err)
			}
			if err := s.Send("second", "two", nil, nil); err != nil {
				t.Fatal(err)
			}
			if started {
				raw, _ = json.Marshal(evTurnStart(2))
				s.handleSessionEvent(raw)
			}
			s.finishTurn(sessionEventData{Turn: 1})
			select {
			case <-s.turnDone:
				t.Fatal("old turn/end stopped the new watchdog")
			default:
			}
			select {
			case event := <-s.events:
				if event.Type != core.EventResult {
					t.Fatalf("unexpected terminal event: %+v", event)
				}
			default:
				t.Fatal("cancelled turn did not deliver its terminal event")
			}
			if !started {
				raw, _ = json.Marshal(evTurnStart(2))
				s.handleSessionEvent(raw)
			}
			done := s.turnDone
			s.finishTurn(sessionEventData{Turn: 2})
			select {
			case <-done:
			default:
				t.Fatal("new turn did not stop its own watchdog")
			}
		})
	}
}

func TestSession_ResultDisarmsWatchdogBeforePublishing(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("work", "one", nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(evTurnStart(1))
	s.handleSessionEvent(raw)
	done := s.turnDone
	for i := 0; i < cap(s.events); i++ {
		s.events <- core.Event{Type: core.EventText, Content: "queued"}
	}
	go s.finishTurn(sessionEventData{Turn: 1})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watchdog remained armed while final result delivery blocked")
	}
}

func TestSession_ResumedTurnWithoutStartFlushesReply(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	// DSH can replay an approval while the assistant itself is idle, so the
	// reconnect snapshot has no active attempt from which to replay turn/start.
	s.handleChunk(&streamChunk{Type: "text-delta", Text: "resumed reply"})
	s.finishTurn(sessionEventData{Turn: 9})
	var text strings.Builder
	for _, event := range drainEvents(t, s, time.Second) {
		if event.Type == core.EventText {
			text.WriteString(event.Content)
		}
	}
	if text.String() != "resumed reply" {
		t.Fatalf("resumed text = %q", text.String())
	}
}

func TestSession_QueuedPromptKeepsPreviousTurnReplyBeforeResult(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("original task", "one", nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(evTurnStart(1))
	s.handleSessionEvent(raw)
	// The original tool is still running when the user submits a continuation.
	if err := s.Send("continue", "two", nil, nil); err != nil {
		t.Fatal(err)
	}
	done := s.turnDone
	s.handleChunk(&streamChunk{Type: "text-delta", Text: "original reply"})
	s.finishTurn(sessionEventData{Turn: 1})
	var text strings.Builder
	for _, event := range drainEvents(t, s, time.Second) {
		if event.Type == core.EventText {
			text.WriteString(event.Content)
		}
	}
	if text.String() != "original reply" {
		t.Fatalf("reply before original result = %q", text.String())
	}
	select {
	case <-done:
		t.Fatal("original result disarmed the queued prompt's watchdog")
	default:
	}
}

func TestSession_LateTurnStartCannotRebindQueuedWatchdog(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	a.timeout = 100 * time.Millisecond
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("first", "one", nil, nil); err != nil {
		t.Fatal(err)
	}
	// HTTP replies need not wait for the websocket reader to consume turn/start.
	if err := s.CancelTurn(); err != nil {
		t.Fatal(err)
	}
	if err := s.Send("second", "two", nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(evTurnStart(1))
	s.handleSessionEvent(raw)
	s.finishTurn(sessionEventData{Turn: 1})
	raw, _ = json.Marshal(evTurnStart(2))
	s.handleSessionEvent(raw)
	time.Sleep(250 * time.Millisecond)
	if got := m.cancelCount(); got != 2 {
		t.Fatalf("new turn outlived its timeout without cancellation: cancels=%d, want 2 (/stop plus new turn timeout)", got)
	}
}

func TestSession_StopCanInterruptAcceptedPromptWithStalledReceipt(t *testing.T) {
	m := newMockDshServer()
	release := make(chan struct{})
	started := make(chan struct{})
	handler := m.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session.prompt" {
			handler.ServeHTTP(w, r)
			return
		}
		receipt := httptest.NewRecorder()
		handler.ServeHTTP(receipt, r) // the backend has already accepted this prompt
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(receipt.Code)
		w.(http.Flusher).Flush()
		close(started)
		<-release // simulate a stalled response body, not a stalled backend
		_, _ = w.Write(receipt.Body.Bytes())
	}))
	defer server.Close()
	a, err := New(map[string]any{"base_url": server.URL, "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	sent := make(chan error, 1)
	go func() { sent <- session.Send("work", "one", nil, nil) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prompt never accepted")
	}
	cancelled := make(chan error, 1)
	go func() { cancelled <- session.(*dshSession).CancelTurn() }()
	select {
	case err := <-cancelled:
		close(release)
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(150 * time.Millisecond):
		close(release)
		<-sent
		<-cancelled
		t.Fatal("CancelTurn cannot reach the accepted turn while Send is stuck reading its receipt")
	}
}

func TestSession_RemoteStopCanInterruptAcceptedPromptWithStalledReceipt(t *testing.T) {
	f := newRemoteFixture(t)
	release := make(chan struct{})
	started := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session/prompt" {
			f.handle(w, r)
			return
		}
		var req struct{ RPCID string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-release
		writeServerValue(w, req.RPCID, map[string]any{"accepted": true})
	}))
	defer proxy.Close()
	a, err := New(map[string]any{"base_url": proxy.URL, "token": "fixture-token", "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	sent := make(chan error, 1)
	go func() { sent <- session.Send("work", "one", nil, nil) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prompt never accepted")
	}
	cancelled := make(chan error, 1)
	go func() { cancelled <- session.(*dshSession).CancelTurn() }()
	select {
	case err := <-cancelled:
		close(release)
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(150 * time.Millisecond):
		close(release)
		<-sent
		<-cancelled
		t.Fatal("Remote CancelTurn cannot run while Send is stuck reading its receipt")
	}
}

func TestSession_RemoteResumeReservesTurnAfterSnapshot(t *testing.T) {
	f := newRemoteFixture(t)
	a, err := New(map[string]any{"base_url": f.server.URL, "token": "fixture-token", "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	f.mu.Lock()
	f.turns["remote-1"] = 9
	f.mu.Unlock()
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	s.turnMu.Lock()
	initialTurn := s.currentTurn
	s.turnMu.Unlock()
	if initialTurn != 9 {
		t.Fatalf("native turn baseline = %d, want 9 before the first submission", initialTurn)
	}
	if err := s.Send("continue", "ten", nil, nil); err != nil {
		t.Fatal(err)
	}
	events := drainEvents(t, s, time.Second)
	if len(events) == 0 || events[len(events)-1].Type != core.EventResult {
		t.Fatal("resumed turn did not finish")
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.currentTurn != 10 || s.turnDone != nil {
		t.Fatalf("resumed completed turn = %d, watchdog armed = %v", s.currentTurn, s.turnDone != nil)
	}
}

func TestSession_TimeoutInterruptsStalledPromptReceipt(t *testing.T) {
	m := newMockDshServer()
	release := make(chan struct{})
	handler := m.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session.prompt" {
			handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	a, err := New(map[string]any{"base_url": server.URL, "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	a.(*Agent).timeout = 50 * time.Millisecond
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	sent := make(chan error, 1)
	go func() { sent <- session.Send("work", "one", nil, nil) }()
	select {
	case err := <-sent:
		if err == nil {
			t.Fatal("stalled receipt unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("watchdog did not interrupt submission")
	}
	waitFor(t, time.Second, func() bool { return m.cancelCount() == 1 }, "watchdog cancellation")
	select {
	case e := <-session.Events():
		if e.Type != core.EventError || e.Error == nil || !strings.Contains(e.Error.Error(), "timed out") {
			t.Fatalf("unexpected watchdog event: %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("missing timeout event")
	}
}

func TestSession_RemoteRejectedPromptRetryDoesNotTimeoutAfterSuccess(t *testing.T) {
	f := newRemoteFixture(t)
	var prompts, cancels atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session/prompt" && prompts.Add(1) == 1 {
			http.Error(w, "temporary failure before acceptance", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/api/session/cancel" {
			cancels.Add(1)
		}
		f.handle(w, r)
	}))
	defer proxy.Close()
	a, err := New(map[string]any{"base_url": proxy.URL, "token": "fixture-token", "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	a.(*Agent).timeout = 100 * time.Millisecond
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if err := session.Send("first attempt", "one", nil, nil); err == nil {
		t.Fatal("first prompt should be rejected")
	}
	if err := session.Send("retry", "two", nil, nil); err != nil {
		t.Fatal(err)
	}
	assertRemoteReply(t, session, "reply-1")
	time.Sleep(250 * time.Millisecond)
	if got := cancels.Load(); got != 0 {
		t.Fatalf("successfully completed retry was later cancelled by its watchdog: cancels=%d, want 0", got)
	}
}

func TestSession_AcceptedPromptErrorKeepsNativeTurnReservation(t *testing.T) {
	for _, observed := range []bool{false, true} {
		t.Run(fmt.Sprint(observed), func(t *testing.T) {
			m := newMockDshServer()
			handler := m.handler()
			var prompts atomic.Int32
			var s *dshSession
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/session.prompt" || prompts.Add(1) != 1 {
					handler.ServeHTTP(w, r)
					return
				}
				receipt := httptest.NewRecorder()
				handler.ServeHTTP(receipt, r)
				if observed {
					raw, _ := json.Marshal(evTurnStart(1))
					s.handleSessionEvent(raw)
					http.Error(w, "failure after native start", http.StatusServiceUnavailable)
				} else {
					// The native server accepted the turn but its success receipt was lost.
					_, _ = w.Write([]byte("invalid receipt"))
				}
			}))
			defer server.Close()
			a, err := New(map[string]any{"base_url": server.URL, "work_dir": t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Stop() })
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			s = session.(*dshSession)
			t.Cleanup(func() { _ = s.Close() })
			if err := s.Send("accepted", "one", nil, nil); err == nil {
				t.Fatal("expected receipt failure")
			}
			if err := s.Send("next", "two", nil, nil); err != nil {
				t.Fatal(err)
			}
			s.turnMu.Lock()
			done := s.turnDone
			turn := s.watchdogTurn
			rpcID := s.watchdogRPCID
			s.turnMu.Unlock()
			if turn != 0 {
				t.Fatalf("watchdog bound before its native RPC echo: turn=%d", turn)
			}
			raw, _ := json.Marshal(evTurnStart(1))
			s.handleSessionEvent(raw)
			s.finishTurn(sessionEventData{Turn: 1})
			select {
			case <-done:
				t.Fatal("old accepted turn closed next watchdog")
			default:
			}
			raw, _ = json.Marshal(evTurnStart(2))
			s.handleSessionEvent(raw)
			raw, _ = json.Marshal(ev("user/message", map[string]any{"source": map[string]any{"kind": "user", "rpcId": rpcID}}))
			s.handleSessionEvent(raw)
			s.finishTurn(sessionEventData{Turn: 2})
			select {
			case <-done:
			default:
				t.Fatal("completed next turn left watchdog armed")
			}
		})
	}
}

func TestSession_RejectedLegacyPromptRetryBindsNativeRPC(t *testing.T) {
	m := newMockDshServer()
	var prompts atomic.Int32
	handler := m.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session.prompt" && prompts.Add(1) == 1 {
			http.Error(w, "rejected before acceptance", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	a, err := New(map[string]any{"base_url": server.URL, "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	a.(*Agent).timeout = 100 * time.Millisecond
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("rejected", "one", nil, nil); err == nil {
		t.Fatal("expected rejection")
	}
	if err := s.Send("retry", "two", nil, nil); err != nil {
		t.Fatal(err)
	}
	m.broadcast("start", frameEvent(s.sessionID, evTurnStart(1)))
	m.broadcast("end", frameEvent(s.sessionID, evTurnEnd(1, "completed")))
	events := drainEvents(t, s, time.Second)
	if len(events) == 0 || events[len(events)-1].Type != core.EventResult {
		t.Fatal("retry did not complete")
	}
	// The failed first receipt reserved a speculative turn. Its correction
	// must also carry forward to the next ordinary successful prompt.
	if err := s.Send("after retry", "three", nil, nil); err != nil {
		t.Fatal(err)
	}
	m.broadcast("start-next", frameEvent(s.sessionID, evTurnStart(2)))
	m.broadcast("end-next", frameEvent(s.sessionID, evTurnEnd(2, "completed")))
	events = drainEvents(t, s, time.Second)
	if len(events) == 0 || events[len(events)-1].Type != core.EventResult {
		t.Fatal("prompt after retry did not complete")
	}
	time.Sleep(150 * time.Millisecond)
	if m.cancelCount() != 0 {
		t.Fatal("completed retry was cancelled")
	}
}

func TestSession_AcceptedHTTPErrorBeforeDelayedStartKeepsReservation(t *testing.T) {
	m := newMockDshServer()
	handler := m.handler()
	var prompts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session.prompt" && prompts.Add(1) == 1 {
			receipt := httptest.NewRecorder()
			handler.ServeHTTP(receipt, r) // backend accepted; gateway loses its success reply
			http.Error(w, "failure after backend acceptance, before local start delivery", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	native, err := New(map[string]any{"base_url": proxy.URL, "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = native.Stop() })
	native.(*Agent).timeout = 100 * time.Millisecond
	session, err := native.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	s := session.(*dshSession)
	if err := s.Send("accepted despite lost receipt", "one", nil, nil); err == nil {
		t.Fatal("expected HTTP receipt failure")
	}
	if m.promptCount() != 1 {
		t.Fatal("first request was not accepted by backend")
	}
	if err := s.Send("next prompt", "two", nil, nil); err != nil {
		t.Fatal(err)
	}
	// WebSocket delivery can lag behind the HTTP error and the next submission.
	m.broadcast("start1", frameEvent(s.sessionID, evTurnStart(1)))
	m.broadcast("end1", frameEvent(s.sessionID, evTurnEnd(1, "completed")))
	m.broadcast("start2", frameEvent(s.sessionID, evTurnStart(2)))
	waitFor(t, time.Second, func() bool { s.turnMu.Lock(); defer s.turnMu.Unlock(); return s.nativeTurn == 2 }, "native second turn started")
	time.Sleep(250 * time.Millisecond)
	if got := m.cancelCount(); got != 1 {
		t.Fatalf("accepted HTTP error lost next turn watchdog: cancels=%d, want 1", got)
	}
}

func TestSession_EnvBootstrapSurvivesRejectedFirstPrompt(t *testing.T) {
	for _, kind := range []string{"rpc", "http"} {
		t.Run(kind, func(t *testing.T) {
			m := newMockDshServer()
			if kind == "rpc" {
				m.failNext["session.prompt"] = 1
			}
			var rejectHTTP atomic.Bool
			rejectHTTP.Store(kind == "http")
			handler := m.handler()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/session.prompt" && rejectHTTP.Swap(false) {
					http.Error(w, "rejected before acceptance", http.StatusServiceUnavailable)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			native, err := New(map[string]any{"base_url": server.URL, "work_dir": t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = native.Stop() })
			a := native.(*Agent)
			a.SetSessionEnv([]string{"CC_PROJECT=retry-project", "CC_SESSION_KEY=test:retry", "CC_DATA_DIR=/test/data"})
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			if err := session.Send("rejected first prompt", "one", nil, nil); err == nil {
				t.Fatal("expected first submission to fail")
			}
			if err := session.Send("retry", "two", nil, nil); err != nil {
				t.Fatal(err)
			}
			if m.promptCount() != 1 {
				t.Fatalf("accepted prompts = %d, want 1", m.promptCount())
			}
			for _, text := range []string{"CC_PROJECT=retry-project", "CC_SESSION_KEY=test:retry", "CC_DATA_DIR=/test/data", "retry"} {
				if !strings.Contains(m.promptAt(0), text) {
					t.Fatalf("retry omitted %q: %q", text, m.promptAt(0))
				}
			}
			if err := session.Send("third", "three", nil, nil); err != nil {
				t.Fatal(err)
			}
			if got := m.promptAt(1); got != "third" {
				t.Fatalf("bootstrap repeated after successful receipt: %q", got)
			}
		})
	}
}

func TestSession_EarlyQueuedEchoDoesNotFinishOnPreviousTurn(t *testing.T) {
	for _, withStart := range []bool{false, true} {
		t.Run(fmt.Sprint(withStart), func(t *testing.T) {
			m := newMockDshServer()
			a := newTestAgent(t, m, t.TempDir())
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			s := session.(*dshSession)
			t.Cleanup(func() { _ = s.Close() })
			if err := s.Send("first", "same-platform-id", nil, nil); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(evTurnStart(1))
			s.handleSessionEvent(raw)
			if err := s.Send("queued", "same-platform-id", nil, nil); err != nil {
				t.Fatal(err)
			}
			s.turnMu.Lock()
			done, rpcID, expected := s.turnDone, s.watchdogRPCID, s.currentTurn
			s.turnMu.Unlock()
			raw, _ = json.Marshal(ev("user/message", map[string]any{"source": map[string]any{"rpcId": rpcID}}))
			s.handleSessionEvent(raw)
			s.turnMu.Lock()
			got := s.currentTurn
			s.turnMu.Unlock()
			if got < expected {
				t.Fatalf("early echo moved currentTurn backwards: got %d, want >= %d", got, expected)
			}
			s.finishTurn(sessionEventData{Turn: 1})
			select {
			case <-done:
				t.Fatal("early queued echo let previous turn finish its watchdog")
			default:
			}
			if withStart {
				raw, _ = json.Marshal(evTurnStart(2))
				s.handleSessionEvent(raw)
			}
			s.finishTurn(sessionEventData{Turn: 2})
			select {
			case <-done:
			default:
				t.Fatal("queued turn left watchdog armed")
			}
		})
	}
}

func TestSession_ReusedMessageIDGetsFreshRPCIdentity(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("first", "external/id with spaces", nil, nil); err != nil {
		t.Fatal(err)
	}
	s.turnMu.Lock()
	oldID := s.watchdogRPCID
	s.turnMu.Unlock()
	if err := s.Send("retry", "external/id with spaces", nil, nil); err != nil {
		t.Fatal(err)
	}
	s.turnMu.Lock()
	newID := s.watchdogRPCID
	before := s.watchdogTurn
	s.turnMu.Unlock()
	if oldID == newID || !strings.HasPrefix(newID, "cc-connect-") {
		t.Fatalf("RPC identities not fresh adapter IDs: %q, %q", oldID, newID)
	}
	raw, _ := json.Marshal(ev("user/message", map[string]any{"source": map[string]any{"rpcId": oldID}}))
	s.handleSessionEvent(raw)
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.watchdogTurn != before {
		t.Fatal("previous submission's echo claimed the retry watchdog")
	}
}

func TestProbeFailureDetailClassifiesReadiness(t *testing.T) {
	for _, tc := range []struct{ err, want string }{
		{"dsh: Remote authentication returned HTTP 401", "check the running server's launch token"},
		{"dsh: missing workspace baseline", "dsh web --init"},
		{"connection refused", "check connectivity"},
	} {
		if got := probeFailureDetail(fmt.Errorf("%s", tc.err)); !strings.Contains(got, tc.want) {
			t.Fatalf("%q: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

type wrappedTestTransport struct{ base http.RoundTripper }

func (t wrappedTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(req)
}

func TestClient_CommandSupportsCustomTransport(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		var req struct{ RPCID string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		writeServerValue(w, req.RPCID, map[string]any{"matched": true})
	}))
	defer server.Close()
	client := newRPCClient(server.URL)
	client.httpClient.Transport = wrappedTestTransport{base: http.DefaultTransport}
	if err := client.callHTTP(context.Background(), "commands/execute", map[string]any{}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("custom transport never reached command endpoint")
	}
}

func TestSession_QueuedEchoBeforeEitherTurnStarts(t *testing.T) {
	m := newMockDshServer()
	a := newTestAgent(t, m, t.TempDir())
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := session.(*dshSession)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("first", "one", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Send("second", "two", nil, nil); err != nil {
		t.Fatal(err)
	}
	s.turnMu.Lock()
	done, rpcID := s.turnDone, s.watchdogRPCID
	s.turnMu.Unlock()
	raw, _ := json.Marshal(ev("user/message", map[string]any{"source": map[string]any{"rpcId": rpcID}}))
	s.handleSessionEvent(raw)
	s.finishTurn(sessionEventData{Turn: 1})
	select {
	case <-done:
		t.Fatal("first queued turn completed the second watchdog")
	default:
	}
	s.finishTurn(sessionEventData{Turn: 2})
	select {
	case <-done:
	default:
		t.Fatal("second queued turn left watchdog armed")
	}
}
