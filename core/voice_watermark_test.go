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
