package core

import (
	"context"
	"testing"
	"time"
)

type blockingVoiceTranscriber struct {
	started chan struct{}
	release chan struct{}
}

type countingVoiceTranscriber struct{ calls int }

func (c *countingVoiceTranscriber) Transcribe(_ context.Context, _ []byte, _, _ string) (string, error) {
	c.calls++
	return "replayed voice", nil
}

func (b blockingVoiceTranscriber) Transcribe(_ context.Context, _ []byte, _, _ string) (string, error) {
	close(b.started)
	<-b.release
	return "voice task", nil
}

// A voice delivery has already arrived when transcription begins. A newer
// text can be accepted while STT runs, but must not make the voice stale.
func TestTranscribedVoiceAcceptedAfterNewerText(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetDedupConfig(true, time.Minute)
	stt := blockingVoiceTranscriber{started: make(chan struct{}), release: make(chan struct{})}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})

	const sessionKey = "test:user"
	voiceDone := make(chan struct{})
	go func() {
		defer close(voiceDone)
		e.handleMessage(p, &Message{
			Platform: "test", SessionKey: sessionKey, UserID: "user", MessageID: "voice-1", ReplyCtx: "ctx",
			Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
		})
	}()
	select {
	case <-stt.started:
	case <-time.After(5 * time.Second):
		t.Fatal("voice transcription did not start")
	}
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: sessionKey, UserID: "user", MessageID: "text-2", ReplyCtx: "ctx",
		Content: "newer text", UserMessageTimeMs: 2_000,
	})
	close(stt.release)
	select {
	case <-voiceDone:
	case <-time.After(5 * time.Second):
		t.Fatal("voice transcription did not complete")
	}
	status, ok := e.taskStatuses.Get(sessionKey, "voice-1")
	if !ok || status.Phase != TaskReceived {
		t.Fatalf("transcribed voice was not accepted after newer text: status=%+v, found=%t", status, ok)
	}
	e.interactiveMu.Lock()
	state := e.interactiveStates[sessionKey]
	e.interactiveMu.Unlock()
	if state == nil {
		t.Fatal("interactive state missing")
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.pendingMessages) != 1 || state.pendingMessages[0].messageID != "voice-1" || !state.pendingMessages[0].fromVoice {
		t.Fatalf("transcribed voice was not queued once: %+v", state.pendingMessages)
	}
}

func TestStaleVoiceWithFreshMessageIDRejectedBeforeTranscription(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	stt := &countingVoiceTranscriber{}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	const sessionKey = "test:user"
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: sessionKey, UserID: "user", MessageID: "text-new", ReplyCtx: "ctx",
		Content: "newer text", UserMessageTimeMs: 2_000,
	})
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: sessionKey, UserID: "user", MessageID: "voice-replay-new-id", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
	})
	if stt.calls != 0 {
		t.Fatalf("stale voice reached STT %d times", stt.calls)
	}
	if _, ok := e.taskStatuses.Get(sessionKey, "voice-replay-new-id"); ok {
		t.Fatal("stale voice entered task lifecycle")
	}
}

// A newly accepted text turn records its timestamp on the startup placeholder.
// Force the replacement-to-first-turn window without relying on scheduling.
func TestStaleVoiceRejectedAcrossStartupStateReplacement(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	stt := &countingVoiceTranscriber{}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	const sessionKey = "test:user"
	e.ensureInteractiveStateForQueueing(sessionKey, p, "ctx")
	e.noteUserMessageAccepted(sessionKey, 2_000)

	e.interactiveMu.Lock()
	startupState := &interactiveState{platform: p, replyCtx: "ctx"}
	adoptPendingFromPlaceholder(e.interactiveStates[sessionKey], startupState)
	e.interactiveStates[sessionKey] = startupState
	e.interactiveMu.Unlock()

	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: sessionKey, UserID: "user", MessageID: "voice-replay-new-id", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
	})
	if stt.calls != 0 {
		t.Fatalf("stale voice reached STT %d times after state replacement", stt.calls)
	}
}

func TestRestartPlaceholderKeepsAdmissionState(t *testing.T) {
	placeholder := &interactiveState{
		currentTurnUserMessageTimeMs:   2_000,
		lastCompletedUserMessageTimeMs: 1_500,
		steerInputTimeMs:               1_800,
		steerUncertain:                 true,
		steerAdmissionClosed:           true,
		steerHandoff:                   true,
	}
	newState := &interactiveState{}
	adoptPendingFromPlaceholder(placeholder, newState)
	if newState.currentTurnUserMessageTimeMs != 2_000 || newState.lastCompletedUserMessageTimeMs != 1_500 {
		t.Fatalf("replacement lost message watermark: processing=%d completed=%d",
			newState.currentTurnUserMessageTimeMs, newState.lastCompletedUserMessageTimeMs)
	}
	if newState.steerInputTimeMs != 1_800 {
		t.Fatalf("replacement lost accepted steer timestamp: %d", newState.steerInputTimeMs)
	}
	if !newState.steerUncertain || !newState.steerAdmissionClosed || !newState.steerHandoff {
		t.Fatal("replacement reopened admission after uncertain delivery")
	}
}

func TestStartupReplacementKeepsWatermarkBeforeTurnStamp(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	stt := &countingVoiceTranscriber{}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	const key = "test:user"
	e.ensureInteractiveStateForQueueing(key, p, "ctx")
	e.noteUserMessageAccepted(key, 2_000)

	session := e.sessions.GetOrCreateActive(key)
	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	if state == nil || state.agentSession == nil {
		t.Fatal("startup did not replace the placeholder with a live state")
	}
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: key, UserID: "user", MessageID: "old-voice-new-id", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
	})
	if stt.calls != 0 {
		t.Fatal("stale voice reached STT after real startup replacement")
	}
}

func TestSameConversationRecycleKeepsWatermarkBeforeTurnStamp(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	oldProcess := newControllableSession("same-conversation")
	newProcess := newControllableSession("same-conversation")
	agent := &controllableAgent{nextSession: newProcess}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	stt := &countingVoiceTranscriber{}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	const key = "test:user"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID("same-conversation", agent.Name())
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: oldProcess, busySession: session, platform: p, replyCtx: "ctx",
		currentTurnUserMessageTimeMs: 2_000, lastCompletedUserMessageTimeMs: 1_500,
	}
	e.interactiveMu.Unlock()
	e.runtimeConfigGen.Add(1)

	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	if state == nil || state.agentSession != newProcess {
		t.Fatal("runtime config change did not recycle the agent process")
	}
	if state.currentTurnUserMessageTimeMs != 2_000 || state.lastCompletedUserMessageTimeMs != 1_500 {
		t.Fatalf("warm recycle lost watermark: current=%d completed=%d",
			state.currentTurnUserMessageTimeMs, state.lastCompletedUserMessageTimeMs)
	}
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: key, UserID: "user", MessageID: "old-voice-new-id", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
	})
	if stt.calls != 0 {
		t.Fatal("stale voice reached STT after warm recycle")
	}
}

func TestDifferentConversationRecycleDoesNotKeepWatermark(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	oldProcess := newControllableSession("old-conversation")
	newProcess := newControllableSession("new-conversation")
	agent := &controllableAgent{nextSession: newProcess}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:user"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID("new-conversation", agent.Name())
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{
		agentSession: oldProcess, busySession: session, platform: p, replyCtx: "ctx",
		currentTurnUserMessageTimeMs: 2_000, lastCompletedUserMessageTimeMs: 1_500,
	}
	e.interactiveMu.Unlock()

	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	if state == nil || state.agentSession != newProcess {
		t.Fatal("different conversation did not replace the old process")
	}
	if state.currentTurnUserMessageTimeMs != 0 || state.lastCompletedUserMessageTimeMs != 0 {
		t.Fatalf("different conversation inherited old watermark: current=%d completed=%d",
			state.currentTurnUserMessageTimeMs, state.lastCompletedUserMessageTimeMs)
	}
}

func TestRestartKeepsCommittedVoiceSlotThroughReplacement(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetMaxQueuedMessages(2)
	const key = "test:user"
	session := e.sessions.GetOrCreateActive(key)
	voice := &InboundAdmission{key: "voice", request: InboundAdmissionRequest{CreateTimeMs: 3_000}}
	releaseVoice, err := e.reserveCommittedVoiceSlot(key, p, "ctx", voice)
	if err != nil {
		t.Fatal(err)
	}
	e.interactiveMu.Lock()
	oldState := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	oldState.mu.Lock()
	oldState.busySession = session
	oldState.pendingMessages = []queuedMessage{{messageID: "queued", userMessageTimeMs: 2_500}}
	oldState.mu.Unlock()
	e.cleanupInteractiveStateForRestart(key, oldState)

	e.interactiveMu.Lock()
	placeholder := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if placeholder == nil || placeholder == oldState {
		t.Fatal("restart did not publish an admission placeholder")
	}
	placeholder.mu.Lock()
	placeholderSlots := len(placeholder.committedVoiceSlots)
	placeholderWatermark := latestUserMessageWatermarkLocked(placeholder)
	placeholder.mu.Unlock()
	if placeholderSlots != 1 || placeholderWatermark != 3_000 {
		t.Fatalf("restart placeholder lost voice reservation: slots=%d watermark=%d", placeholderSlots, placeholderWatermark)
	}

	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	state.mu.Lock()
	depth := len(state.pendingMessages) + len(state.committedVoiceSlots)
	watermark := latestUserMessageWatermarkLocked(state)
	state.mu.Unlock()
	if depth != 2 || watermark != 3_000 {
		t.Fatalf("replacement lost voice capacity or watermark: depth=%d watermark=%d", depth, watermark)
	}
	other := &InboundAdmission{key: "other", request: InboundAdmissionRequest{CreateTimeMs: 4_000}}
	if _, err := e.reserveCommittedVoiceSlot(key, p, "ctx", other); err != ErrInboundCapacity {
		t.Fatalf("full queue accepted another voice reservation: %v", err)
	}
	releaseVoice() // the original STT reservation releases through the replacement state
	if _, err := e.reserveCommittedVoiceSlot(key, p, "ctx", other); err != nil {
		t.Fatalf("released voice slot did not restore capacity: %v", err)
	}
	e.releaseCommittedVoiceSlot(key, "other")
}

func TestRestartKeepsSlotOnlyPlaceholder(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetMaxQueuedMessages(1)
	const key = "test:user"
	session := e.sessions.GetOrCreateActive(key)
	voice := &InboundAdmission{key: "voice", request: InboundAdmissionRequest{CreateTimeMs: 3_000}}
	releaseVoice, err := e.reserveCommittedVoiceSlot(key, p, "ctx", voice)
	if err != nil {
		t.Fatal(err)
	}
	e.interactiveMu.Lock()
	oldState := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	oldState.mu.Lock()
	oldState.busySession = session
	oldState.mu.Unlock()
	e.cleanupInteractiveStateForRestart(key, oldState)

	e.interactiveMu.Lock()
	placeholder := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if placeholder == nil || placeholder == oldState {
		t.Fatal("slot-only restart did not retain a placeholder")
	}
	state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", key)
	state.mu.Lock()
	watermark := latestUserMessageWatermarkLocked(state)
	state.mu.Unlock()
	if watermark != 3_000 {
		t.Fatalf("slot-only restart lost watermark: %d", watermark)
	}
	other := &InboundAdmission{key: "other", request: InboundAdmissionRequest{CreateTimeMs: 4_000}}
	if _, err := e.reserveCommittedVoiceSlot(key, p, "ctx", other); err != ErrInboundCapacity {
		t.Fatalf("slot-only restart lost capacity: %v", err)
	}
	releaseVoice() // release the original reservation, not a replacement token
	if _, err := e.reserveCommittedVoiceSlot(key, p, "ctx", other); err != nil {
		t.Fatalf("release after slot-only restart did not restore capacity: %v", err)
	}
	e.releaseCommittedVoiceSlot(key, "other")
}

func TestRestartKeepsWatermarkOnlyPlaceholder(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	stt := &countingVoiceTranscriber{}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	const key = "test:user"
	oldState := &interactiveState{platform: p, replyCtx: "ctx", lastCompletedUserMessageTimeMs: 2_000}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = oldState
	e.interactiveMu.Unlock()
	e.cleanupInteractiveStateForRestart(key, oldState)

	e.interactiveMu.Lock()
	placeholder := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if placeholder == nil || placeholder == oldState {
		t.Fatal("watermark-only restart did not retain a placeholder")
	}
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: key, UserID: "user", MessageID: "old-voice-new-id", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
	})
	if stt.calls != 0 {
		t.Fatal("stale voice reached STT after watermark-only restart")
	}
}

func TestIdleCloseKeepsAdmissionMetadata(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetAgentSessionIdleTimeout(time.Minute)
	stt := &countingVoiceTranscriber{}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: stt})
	const key = "test:user"
	session := e.sessions.GetOrCreateActive(key)
	voice := &InboundAdmission{key: "voice", request: InboundAdmissionRequest{CreateTimeMs: 3_000}}
	releaseVoice, err := e.reserveCommittedVoiceSlot(key, p, "ctx", voice)
	if err != nil {
		t.Fatal(err)
	}
	e.interactiveMu.Lock()
	oldState := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	oldState.mu.Lock()
	oldState.agentSession = newControllableSession("old")
	oldState.busySession = session
	oldState.lastCompletedUserMessageTimeMs = 2_000
	oldState.agentSessionIdleToken = 1
	oldState.mu.Unlock()
	e.cleanupInteractiveStateForIdleToken(key, oldState, 1, time.Minute)

	e.interactiveMu.Lock()
	placeholder := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if placeholder == nil || placeholder == oldState {
		t.Fatal("idle close lost admission metadata")
	}
	placeholder.mu.Lock()
	watermark := latestUserMessageWatermarkLocked(placeholder)
	placeholder.mu.Unlock()
	if watermark != 3_000 {
		t.Fatalf("idle close lost voice reservation: watermark=%d", watermark)
	}
	releaseVoice()
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: key, UserID: "user", MessageID: "old-voice-new-id", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"}, UserMessageTimeMs: 1_000,
	})
	if stt.calls != 0 {
		t.Fatal("stale voice reached STT after idle close")
	}
}
