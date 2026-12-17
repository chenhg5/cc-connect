package core

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type reviewVoiceHandoffPlatform struct {
	*accessControlledStrictVoicePlatform
	entered chan struct{}
	release chan struct{}
}

func (p *reviewVoiceHandoffPlatform) Send(ctx context.Context, reply any, content string) error {
	if strings.Contains(content, "review voice transcript") {
		close(p.entered)
		<-p.release
	}
	return p.stubPlatformEngine.Send(ctx, reply, content)
}

func TestReviewStrictVoiceHandoffRevalidatesBeforeDispatch(t *testing.T) {
	for _, change := range []string{"reset", "revoke"} {
		t.Run(change, func(t *testing.T) {
			p := &reviewVoiceHandoffPlatform{accessControlledStrictVoicePlatform: &accessControlledStrictVoicePlatform{strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}}, entered: make(chan struct{}), release: make(chan struct{})}
			p.allowed.Store(true)
			agent := &strictVoiceAgent{session: &strictVoiceSession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 2)}}
			e := NewEngine("review", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			if err := e.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: &strictVoiceTranscriber{text: "review voice transcript"}})
			token, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- e.ReceiveAdmittedVoice(p, strictVoiceMessage("voice", 1000), token) }()
			select {
			case <-p.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("transcript notification did not reach handoff barrier")
			}
			if change == "reset" {
				e.admissions.resetGeneration("test:room:alice")
			} else {
				p.allowed.Store(false)
			}
			close(p.release)
			<-done // Either rejection return or silent rejection may satisfy the contract.
			// processMessage acquires Busy before launching its Agent goroutine.
			// Wait for real closure, so a scheduled-but-not-yet-run Send cannot pass.
			session := e.sessions.GetOrCreateActive("test:room:alice")
			deadline := time.Now().Add(3 * time.Second)
			for session.Busy() && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if session.Busy() {
				t.Fatal("voice dispatch never settled")
			}
			if len(agent.session.sent) != 0 {
				t.Fatalf("%s during completion handoff still reached Agent.Send", change)
			}
		})
	}
}
