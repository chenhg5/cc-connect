package slack

import (
	"context"
	"github.com/chenhg5/cc-connect/core"
	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewSlackDefaultOffSharedPolicy(t *testing.T) {
	for _, scope := range []string{"channel", "thread"} {
		t.Run(scope, func(t *testing.T) {
			p := &Platform{sessionScope: scope}
			key := p.buildSessionKey("C1", "U1", "123.000001")
			if p.SessionIsShared(key) {
				t.Fatalf("feature-off now advertises shared command restriction for %s; parent had no SessionAccessPolicy", key)
			}
		})
	}
}
func TestReviewSlackSlashNewInvalidatesToken(t *testing.T) {
	for _, text := range []string{"", "named"} {
		t.Run(text, func(t *testing.T) {
			p, e, a := strictSlackHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
			ts := strictSlackTS(77)
			token, created, err := p.admitSlackMessage("C1", "slack:C1:U1", "U1", ts)
			if err != nil {
				t.Fatal(err)
			}
			old := e.GetSessions().GetOrCreateActive("slack:C1:U1").ID
			p.handleEvent(socketmode.Event{Type: socketmode.EventTypeSlashCommand, Data: slackapi.SlashCommand{Command: "/new", Text: text, ChannelID: "C1", UserID: "U1", TriggerID: "reset-trigger"}})
			if e.GetSessions().GetOrCreateActive("slack:C1:U1").ID == old {
				t.Fatal("slash reset did not execute")
			}
			err = e.ReceiveAdmittedMessage(p, &core.Message{Platform: "slack", SessionKey: "slack:C1:U1", ChatID: "C1", UserID: "U1", MessageID: ts, UserMessageTimeMs: created, Content: "late media"}, []*core.InboundAdmission{token})
			if err == nil {
				waitStrictSlackIdle(t, e)
				t.Fatal("pre-reset token accepted into new session after slash reset")
			}
			noStrictSlackSend(t, a)
			_ = time.Second
		})
	}
}

type reviewOffSlack struct {
	*Platform
	replies chan string
}

func (p *reviewOffSlack) Reply(_ context.Context, _ any, text string) error {
	p.replies <- text
	return nil
}
func (p *reviewOffSlack) Send(_ context.Context, _ any, text string) error {
	p.replies <- text
	return nil
}
func TestReviewSlackFeatureOffListJourney(t *testing.T) {
	p := &reviewOffSlack{Platform: &Platform{sessionScope: "channel"}, replies: make(chan string, 8)}
	a := &strictSlackAgent{sent: make(chan string, 8)}
	e := core.NewEngine("off", a, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	defer func() { _ = e.Stop() }()
	e.ReceiveMessage(p, &core.Message{Platform: "slack", SessionKey: "slack:C1", UserID: "U1", MessageID: "off-list", Content: "/list"})
	select {
	case got := <-p.replies:
		if strings.Contains(got, "unavailable in shared conversations") {
			t.Fatalf("feature-off /list now refused: %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no /list response")
	}
}
