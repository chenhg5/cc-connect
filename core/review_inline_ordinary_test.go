package core

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type reviewInlineOrdinarySession struct {
	*cujAgentSession
	sent chan string
}

func (s *reviewInlineOrdinarySession) Send(_ string, id string, _ []ImageAttachment, _ []FileAttachment) error {
	s.sent <- id
	if id == "voice" {
		s.events <- Event{Type: EventResult, Content: "done", Done: true}
	}
	return nil
}

type reviewInlineOrdinaryAgent struct {
	stubAgent
	s *reviewInlineOrdinarySession
}

func (a *reviewInlineOrdinaryAgent) StartSession(context.Context, string) (AgentSession, error) {
	return a.s, nil
}
func TestReviewInlineOrdinaryRetainsAdmission(t *testing.T) {
	for _, change := range []string{"newer_watermark"} {
		t.Run(change, func(t *testing.T) {
			p := &accessControlledStrictVoicePlatform{strictLegacyTestPlatform: &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}}
			p.allowed.Store(true)
			s := &reviewInlineOrdinarySession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 4)}
			e := NewEngine("review", &reviewInlineOrdinaryAgent{s: s}, []Platform{p}, filepath.Join(t.TempDir(), "s.json"), LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			if err := e.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: &strictVoiceTranscriber{text: "voice task"}})
			m := legacyInboundMessage("first")
			m.ProviderTimestampAbsent = true
			m.Content = "first task"
			e.ReceiveMessage(p, m)
			select {
			case <-s.sent:
			case <-time.After(3 * time.Second):
				t.Fatal("initial turn not sent")
			}
			tok, err := e.AdmitInbound(strictVoiceRequest(p, "voice", 1000))
			if err != nil {
				t.Fatal(err)
			}
			e.noteUserMessageAccepted(m.SessionKey, 2000)
			ordinary := strictVoiceMessage("voice", 1000)
			ordinary.Audio = nil
			ordinary.Content = "ordinary task"
			if err = e.ReceiveAdmittedMessage(p, ordinary, []*InboundAdmission{tok}); err != nil {
				t.Fatal(err)
			}
			e.interactiveMu.Lock()
			state := e.interactiveStates[m.SessionKey]
			e.interactiveMu.Unlock()
			state.mu.Lock()
			n := len(state.pendingMessages)
			state.mu.Unlock()
			if n != 1 {
				t.Fatalf("queue=%d", n)
			}
			_ = change
			s.events <- Event{Type: EventResult, Content: "first complete", Done: true}
			sess := e.sessions.GetOrCreateActive(m.SessionKey)
			deadline := time.Now().Add(3 * time.Second)
			for sess.Busy() && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if sess.Busy() {
				t.Fatal("event loop did not settle")
			}
			select {
			case <-s.sent:
			default:
				t.Fatal("already admitted ordinary delivery was discarded by inline stale drain")
			}
		})
	}
}
