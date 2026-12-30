package core

import (
	"strings"
	"testing"
)

type stubSessionResumeAgent struct {
	stubAgent
}

func (a *stubSessionResumeAgent) SessionResumeCommand(sessionID string) string {
	return "agent resume " + sessionID
}

func TestCmdCurrent_ShowsResumeCommand(t *testing.T) {
	const activeID = "active-session"
	const resume = "agent resume " + activeID
	for _, tc := range []struct {
		name      string
		agent     Agent
		sessionID string
		withCard  bool
		want      bool
	}{
		{name: "card", agent: &stubSessionResumeAgent{}, sessionID: activeID, withCard: true, want: true},
		{name: "plain text", agent: &stubSessionResumeAgent{}, sessionID: activeID, want: true},
		{name: "not started", agent: &stubSessionResumeAgent{}, withCard: true},
		{name: "unsupported agent", agent: &stubAgent{}, sessionID: activeID, withCard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain := &stubPlatformEngine{n: "plain"}
			cards := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "cards"}}
			var p Platform = plain
			if tc.withCard {
				p = cards
			}
			e := NewEngine("test", tc.agent, []Platform{p}, "", LangEnglish)
			msg := &Message{Platform: p.Name(), SessionKey: "test:room:user", UserID: "user", Content: "/current", ReplyCtx: "ctx"}
			e.sessions.GetOrCreateActive(msg.SessionKey).SetAgentSessionID(tc.sessionID, "test")

			e.ReceiveMessage(p, msg)

			var response string
			if tc.withCard {
				if len(cards.repliedCards) != 1 {
					t.Fatalf("card replies = %d, want 1", len(cards.repliedCards))
				}
				response = cards.repliedCards[0].RenderText()
			} else {
				sent := plain.getSent()
				if len(sent) != 1 {
					t.Fatalf("text replies = %d, want 1", len(sent))
				}
				response = sent[0]
			}
			if !strings.Contains(response, "Current session") {
				t.Fatalf("/current = %q, want existing session info", response)
			}
			if got := strings.Contains(response, resume); got != tc.want || (!tc.want && strings.Contains(response, "agent resume ")) {
				t.Fatalf("/current = %q, want resume command present = %t", response, tc.want)
			}
		})
	}
}
