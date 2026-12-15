package core

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type strictVoiceTranscriber struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
	text    string
	err     error
}

func (s *strictVoiceTranscriber) Transcribe(_ context.Context, _ []byte, _, _ string) (string, error) {
	s.calls.Add(1)
	if s.started != nil {
		close(s.started)
	}
	if s.release != nil {
		<-s.release
	}
	return s.text, s.err
}

type strictVoiceAgent struct{ session *strictVoiceSession }
type accessControlledStrictVoicePlatform struct {
	*strictLegacyTestPlatform
	allowed atomic.Bool
}

func (*accessControlledStrictVoicePlatform) SessionIsShared(string) bool { return false }
func (p *accessControlledStrictVoicePlatform) SessionActorAllowed(_, _ string) bool {
	return p.allowed.Load()
}

type strictVoiceSession struct {
	*cujAgentSession
	sent chan string
}

func TestStrictVoiceRechecksActorAfterSlowSTT(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	p := &accessControlledStrictVoicePlatform{strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}}
	p.allowed.Store(true)
	agent := &strictVoiceAgent{session: &strictVoiceSession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 2)}}
	stt := &strictVoiceTranscriber{started: make(chan struct{}), release: make(chan struct{}), text: "voice task"}
	e := NewEngine("strict-voice-test", agent, []Platform{p}, path, LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token) }()
	select {
	case <-stt.started:
	case <-time.After(3 * time.Second):
		t.Fatal("STT did not start")
	}
	p.allowed.Store(false)
	close(stt.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(agent.session.sent) != 0 {
		t.Fatal("revoked actor reached Agent")
	}
	claim := newReplayStore(replayStorePath(path)).claims[replayHash("test", "room", "voice")]
	if claim.Delivery != DeliveryNotApplicable {
		t.Fatalf("revoked actor receipt = %q", claim.Delivery)
	}
}

func (a *strictVoiceAgent) Name() string { return "strict-voice-test" }
func (a *strictVoiceAgent) StartSession(context.Context, string) (AgentSession, error) {
	return a.session, nil
}
func (a *strictVoiceAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) { return nil, nil }
func (a *strictVoiceAgent) Stop() error                                              { return nil }
func (s *strictVoiceSession) Send(prompt, id string, images []ImageAttachment, files []FileAttachment) error {
	if err := s.cujAgentSession.Send(prompt, id, images, files); err != nil {
		return err
	}
	s.sent <- prompt
	return nil
}

func newStrictVoiceTestEngine(t *testing.T, path string, stt *strictVoiceTranscriber) (*Engine, *strictLegacyTestPlatform, *strictVoiceAgent) {
	t.Helper()
	p := &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}
	agent := &strictVoiceAgent{session: &strictVoiceSession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 2)}}
	e := NewEngine("strict-voice-test", agent, []Platform{p}, path, LangEnglish)
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	return e, p, agent
}

func strictVoiceRequest(p Platform, id string, ms int64) InboundAdmissionRequest {
	return InboundAdmissionRequest{Platform: p, Namespace: "room", SessionKey: "test:room:alice",
		ActorID: "alice", MessageID: id, CreateTimeMs: ms, TTL: inboundMinTTL}
}

func strictVoiceMessage(id string, ms int64) *Message {
	return &Message{Platform: "test", ChatID: "room", SessionKey: "test:room:alice",
		UserID: "alice", MessageID: id, UserMessageTimeMs: ms, ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}}
}

func waitStrictVoiceTurn(t *testing.T, e *Engine, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		status, found := e.taskStatuses.Get("test:room:alice", id)
		if found && status.Phase == TaskCompleted && !e.sessions.GetOrCreateActive("test:room:alice").Busy() {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("committed voice turn did not finish")
}

func TestStrictVoiceClaimedOnceKeepsOriginalTimeAcrossSlowSTT(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stt := &strictVoiceTranscriber{started: make(chan struct{}), release: make(chan struct{}), text: "voice task"}
	e, p, agent := newStrictVoiceTestEngine(t, path, stt)
	t.Cleanup(func() { _ = e.Stop() })
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token) }()
	select {
	case <-stt.started:
	case <-time.After(3 * time.Second):
		t.Fatal("STT did not start")
	}
	// A newer admitted original does not turn the already-claimed voice stale.
	newer, err := e.AdmitInbound(strictVoiceRequest(p, "newer", 2000))
	if err != nil {
		t.Fatalf("newer message was not admitted during STT: %v", err)
	}
	defer func() { _ = e.admissions.cancel(newer) }()
	if _, err := e.AdmitInbound(strictVoiceRequest(p, "older", 999)); !errors.Is(err, ErrInboundStale) {
		t.Fatalf("older message bypassed active voice watermark: %v", err)
	}
	close(stt.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case prompt := <-agent.session.sent:
		if !strings.Contains(prompt, "voice task") {
			t.Fatalf("Agent received %q", prompt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Agent did not receive committed voice")
	}
	waitStrictVoiceTurn(t, e, "voice")
	if got := stt.calls.Load(); got != 1 {
		t.Fatalf("STT calls = %d, want one", got)
	}
	if got := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); !errors.Is(got, ErrInboundLease) {
		t.Fatalf("reused token = %v, want lease rejection", got)
	}
	claim := newReplayStore(replayStorePath(path)).claims[replayHash("test", "room", "voice")]
	if claim.ReceiptID == "" || claim.Delivery != DeliveryUnknown {
		t.Fatalf("durable voice claim = %+v", claim)
	}
}

func TestStrictVoiceRejectsBadIdentityAndStaleBeforeSTT(t *testing.T) {
	stt := &strictVoiceTranscriber{text: "voice task"}
	e, p, _ := newStrictVoiceTestEngine(t, filepath.Join(t.TempDir(), "sessions.json"), stt)
	t.Cleanup(func() { _ = e.Stop() })
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []*Message{
		func() *Message { m := strictVoiceMessage("voice", 1000); m.UserID = "bob"; return m }(),
		func() *Message { m := strictVoiceMessage("voice", 1000); m.UserMessageTimeMs = 0; return m }(),
		func() *Message { m := strictVoiceMessage("voice", 1000); m.MessageID = "other"; return m }(),
		func() *Message { m := strictVoiceMessage("voice", 1000); m.ReplayIDs = []string{"other"}; return m }(),
	} {
		if err := e.ReceiveAdmittedVoice(p, bad, token); !errors.Is(err, ErrInboundUnavailable) {
			t.Fatalf("bad identity accepted: %v", err)
		}
	}
	forged := *token
	if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), &forged); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("copied token reached STT: %v", err)
	}
	if _, err := e.AdmitInbound(strictVoiceRequest(p, "newer", 2000)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AdmitInbound(strictVoiceRequest(p, "old", 999)); !errors.Is(err, ErrInboundStale) {
		t.Fatalf("old voice admission = %v", err)
	}
	if got := stt.calls.Load(); got != 0 {
		t.Fatalf("rejected voice reached STT %d times", got)
	}
	if got := len(newReplayStore(e.replayClaims.path).claims); got != 0 {
		t.Fatalf("rejected voice published %d claims", got)
	}
}

func TestStrictVoiceClaimFaultsNeverTranscribeUncommittedAudio(t *testing.T) {
	for _, stage := range []string{"before_rename", "after_rename"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.json")
			stt := &strictVoiceTranscriber{text: "voice task"}
			e, p, _ := newStrictVoiceTestEngine(t, path, stt)
			token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
			if err != nil {
				t.Fatal(err)
			}
			e.replayClaims.strictWriteHook = func(at string) error {
				if at == stage {
					return errors.New("injected persistence failure")
				}
				return nil
			}
			if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); err == nil {
				t.Fatal("faulted claim started STT")
			}
			if stt.calls.Load() != 0 {
				t.Fatal("STT ran without a confirmed claim")
			}
			if err := e.Stop(); err != nil {
				t.Fatal(err)
			}
			claims := newReplayStore(replayStorePath(path)).claims
			want := 0
			if stage == "after_rename" {
				want = 1
			}
			if len(claims) != want {
				t.Fatalf("fault left %d durable claims, want %d", len(claims), want)
			}
			freshSTT := &strictVoiceTranscriber{text: "voice task"}
			restarted, p2, restartedAgent := newStrictVoiceTestEngine(t, path, freshSTT)
			t.Cleanup(func() { _ = restarted.Stop() })
			retry, err := restarted.AdmitInbound(strictVoiceRequest(p2, "voice", 1000))
			if err != nil {
				t.Fatal(err)
			}
			err = restarted.ReceiveAdmittedVoice(p2, strictVoiceMessage("voice", 1000), retry)
			if stage == "after_rename" {
				if !errors.Is(err, ErrReplayDuplicate) || freshSTT.calls.Load() != 0 {
					t.Fatalf("published claim replay = %v, STT calls %d", err, freshSTT.calls.Load())
				}
			} else if err != nil || freshSTT.calls.Load() != 1 {
				t.Fatalf("unpublished claim retry = %v, STT calls %d", err, freshSTT.calls.Load())
			}
			if stage == "before_rename" {
				select {
				case <-restartedAgent.session.sent:
				case <-time.After(3 * time.Second):
					t.Fatal("retried voice never reached Agent")
				}
				waitStrictVoiceTurn(t, restarted, "voice")
			}
		})
	}
}

func TestStrictVoiceFailureRecordsDefiniteSTTFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stt := &strictVoiceTranscriber{err: errors.New("transcriber unavailable")}
	e, p, agent := newStrictVoiceTestEngine(t, path, stt)
	t.Cleanup(func() { _ = e.Stop() })
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); err != nil {
		t.Fatal(err)
	}
	if len(agent.session.sent) != 0 {
		t.Fatal("failed transcription reached Agent")
	}
	claim := newReplayStore(replayStorePath(path)).claims[replayHash("test", "room", "voice")]
	if claim.Delivery != DeliveryFailed {
		t.Fatalf("definite STT failure delivery = %q", claim.Delivery)
	}
}

func TestStrictVoiceQueueCapacityCheckedBeforeClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stt := &strictVoiceTranscriber{text: "voice task"}
	e, p, agent := newStrictVoiceTestEngine(t, path, stt)
	t.Cleanup(func() { _ = e.Stop() })
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	e.maxQueuedMessages = 0
	if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); !errors.Is(err, ErrInboundCapacity) {
		t.Fatalf("full queue = %v", err)
	}
	if stt.calls.Load() != 0 || len(newReplayStore(replayStorePath(path)).claims) != 0 {
		t.Fatal("queue-capacity failure reached STT or published a claim")
	}
	e.maxQueuedMessages = 5
	if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); err != nil {
		t.Fatalf("same still-valid token could not retry: %v", err)
	}
	select {
	case <-agent.session.sent:
	case <-time.After(3 * time.Second):
		t.Fatal("retried voice never reached Agent")
	}
	waitStrictVoiceTurn(t, e, "voice")
}

func TestStrictVoiceResetBeforeSTTCompletionCannotResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stt := &strictVoiceTranscriber{started: make(chan struct{}), release: make(chan struct{}), text: "voice task"}
	e, p, agent := newStrictVoiceTestEngine(t, path, stt)
	t.Cleanup(func() { _ = e.Stop() })
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token) }()
	select {
	case <-stt.started:
	case <-time.After(3 * time.Second):
		t.Fatal("STT did not start")
	}
	e.admissions.resetGeneration("test:room:alice")
	close(stt.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(agent.session.sent) != 0 {
		t.Fatal("reset voice resumed into Agent")
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates["test:room:alice"]
	e.interactiveMu.Unlock()
	state.mu.Lock()
	slots := len(state.committedVoiceSlots)
	state.mu.Unlock()
	if slots != 0 {
		t.Fatalf("reset left %d committed STT slots", slots)
	}
	claim := newReplayStore(replayStorePath(path)).claims[replayHash("test", "room", "voice")]
	if claim.Delivery != DeliveryUnknown {
		t.Fatalf("reset after claim changed crash-reconciliation receipt: %q", claim.Delivery)
	}
}

func TestStrictVoiceQueuedAfterNewerWatermarkKeepsOriginalTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	stt := &strictVoiceTranscriber{text: "voice task"}
	e, p, agent := newStrictVoiceTestEngine(t, path, stt)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:room:alice"
	e.ensureInteractiveStateForQueueing(key, p, "ctx")
	session := e.sessions.GetOrCreateActive(key)
	gen, locked := session.TryLock()
	if !locked {
		t.Fatal("could not hold busy session")
	}
	defer session.Unlock(gen)
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	e.noteUserMessageAccepted(key, 2000) // a newer accepted turn while voice waits for STT
	if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); err != nil {
		t.Fatal(err)
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	state.mu.Lock()
	queued := append([]queuedMessage(nil), state.pendingMessages...)
	slots := len(state.committedVoiceSlots)
	state.mu.Unlock()
	if len(queued) != 1 || queued[0].messageID != "voice" || queued[0].userMessageTimeMs != 1000 || !queued[0].committedVoice || slots != 0 {
		t.Fatalf("committed voice queue=%+v, active slots=%d", queued, slots)
	}
	if len(agent.session.sent) != 0 {
		t.Fatal("busy session sent voice before drain")
	}
}

func TestStrictVoiceQueuedHandoffRechecksResetAndActor(t *testing.T) {
	for _, change := range []string{"reset", "revoke"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.json")
			p := &accessControlledStrictVoicePlatform{strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}}
			p.allowed.Store(true)
			agent := &strictVoiceAgent{session: &strictVoiceSession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 2)}}
			e := NewEngine("strict-voice-test", agent, []Platform{p}, path, LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			if err := e.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: &strictVoiceTranscriber{text: "voice task"}})
			const key = "test:room:alice"
			e.ensureInteractiveStateForQueueing(key, p, "ctx")
			session := e.sessions.GetOrCreateActive(key)
			gen, locked := session.TryLock()
			if !locked {
				t.Fatal("could not hold busy session")
			}
			token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
			if err != nil {
				t.Fatal(err)
			}
			if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); err != nil {
				t.Fatal(err)
			}
			e.interactiveMu.Lock()
			state := e.interactiveStates[key]
			e.interactiveMu.Unlock()
			state.mu.Lock()
			queued := len(state.pendingMessages)
			state.mu.Unlock()
			if queued != 1 {
				t.Fatalf("queued messages = %d", queued)
			}
			if change == "reset" {
				e.admissions.resetGeneration(key)
			} else {
				p.allowed.Store(false)
			}
			session.Unlock(gen)
			nextGen, locked := session.TryLock()
			if !locked {
				t.Fatal("could not start queued drain")
			}
			e.drainOrphanedQueue(session, e.sessions, key, agent, "", nextGen)
			if len(agent.session.sent) != 0 {
				t.Fatalf("%s queued voice reached Agent.Send", change)
			}
			claim := newReplayStore(replayStorePath(path)).claims[replayHash("test", "room", "voice")]
			if claim.Delivery != DeliveryUnknown {
				t.Fatalf("%s changed durable claim status to %q", change, claim.Delivery)
			}
		})
	}
}

func TestStrictVoiceTranscriptUsesAuthorizedPromptRoute(t *testing.T) {
	for _, transcript := range []string{"/ps status", "!whoami"} {
		t.Run(transcript, func(t *testing.T) {
			stt := &strictVoiceTranscriber{text: transcript}
			e, p, agent := newStrictVoiceTestEngine(t, filepath.Join(t.TempDir(), "sessions.json"), stt)
			t.Cleanup(func() { _ = e.Stop() })
			token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
			if err != nil {
				t.Fatal(err)
			}
			if err := e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token); err != nil {
				t.Fatal(err)
			}
			select {
			case prompt := <-agent.session.sent:
				if !strings.Contains(prompt, transcript) {
					t.Fatalf("Agent prompt %q omits transcript %q", prompt, transcript)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("strict transcript bypassed authorized prompt handoff")
			}
			waitStrictVoiceTurn(t, e, "voice")
		})
	}
}
