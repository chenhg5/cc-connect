package core

import (
	"context"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type reviewVoiceRecallBarrierPlatform struct {
	*accessControlledStrictVoicePlatform
	probes  atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (p *reviewVoiceRecallBarrierPlatform) IsMessageRecalled(context.Context, any) (bool, error) {
	if p.probes.Add(1) == 2 {
		close(p.entered)
		<-p.release
	}
	return false, nil
}

func TestReviewStrictVoiceRevokeDuringCompletionAccessCheck(t *testing.T) {
	p := &reviewVoiceRecallBarrierPlatform{accessControlledStrictVoicePlatform: &accessControlledStrictVoicePlatform{strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}}, entered: make(chan struct{}), release: make(chan struct{})}
	p.allowed.Store(true)
	agent := &strictVoiceAgent{session: &strictVoiceSession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 2)}}
	e := NewEngine("review", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: &strictVoiceTranscriber{text: "voice task"}})
	token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token) }()
	select {
	case <-p.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("completion access check never reached recall barrier")
	}
	// STT has returned, but its final access check has not finished and the
	// committed continuation has not been consumed yet.
	if !token.voicePending {
		t.Fatal("barrier is after consumption, not the intended completion access check")
	}
	p.allowed.Store(false)
	close(p.release)
	<-done
	session := e.sessions.GetOrCreateActive("test:room:alice")
	deadline := time.Now().Add(3 * time.Second)
	for session.Busy() && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if session.Busy() {
		t.Fatal("voice dispatch did not settle")
	}
	if len(agent.session.sent) != 0 {
		t.Fatal("actor revoked before completion access check returned still reached Agent.Send")
	}
}
