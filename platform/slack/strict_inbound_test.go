package slack

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

type strictSlackAgent struct{ sent chan string }

type strictSlackSTT struct{ calls chan struct{} }

func (s *strictSlackSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	s.calls <- struct{}{}
	return "voice task", nil
}

func (*strictSlackAgent) Name() string { return "strict-slack-test" }
func (a *strictSlackAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictSlackSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictSlackAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictSlackAgent) Stop() error { return nil }

type strictSlackSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictSlackSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictSlackSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictSlackSession) Events() <-chan core.Event                           { return s.events }
func (*strictSlackSession) CurrentSessionID() string                              { return "strict-slack-test" }
func (*strictSlackSession) Alive() bool                                           { return true }
func (*strictSlackSession) Close() error                                          { return nil }

func strictSlackHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictSlackAgent) {
	t.Helper()
	created, err := New(map[string]any{"bot_token": "test", "app_token": "test", "allow_from": "U1", "strict_inbound_admission": true, "require_mention": false})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"channel":"C1","ts":"1.000001"}`))
	}))
	t.Cleanup(server.Close)
	p.client = slackapi.New("test", slackapi.OptionAPIURL(server.URL+"/"))
	p.channelNameCache["C1"] = "test"
	p.userNameCache.Store("U1", "Test")
	a := &strictSlackAgent{sent: make(chan string, 16)}
	e := core.NewEngine("strict-slack", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictSlackIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}

func waitStrictSlackIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		busy := false
		for _, s := range e.GetSessions().AllSessions() {
			busy = busy || s.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Slack turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func strictSlackTS(n int) string { return fmt.Sprintf("%d.%06d", time.Now().Unix(), n) }

func expectStrictSlackSend(t *testing.T, a *strictSlackAgent, id string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != id {
			t.Fatalf("Agent.Send ID=%q, want %q", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", id)
	}
}

func noStrictSlackSend(t *testing.T, a *strictSlackAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictSlackMessageReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictSlackHarness(t, store)
	ts := strictSlackTS(101)
	p.handleEvent(messageEvent("C1", "U1", ts, "do work"))
	expectStrictSlackSend(t, a, ts)
	waitStrictSlackIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, again := strictSlackHarness(t, store)
	restarted.handleEvent(messageEvent("C1", "U1", ts, "do work"))
	noStrictSlackSend(t, again)
	nextTS := strictSlackTS(102)
	restarted.handleEvent(messageEvent("C1", "U1", nextTS, "next"))
	expectStrictSlackSend(t, again, nextTS)
}

func TestStrictSlackOldMalformedAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictSlackHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleEvent(mentionEvent("C1", "U1", fmt.Sprintf("%d.000001", core.StartTime.Add(-time.Minute).Unix()), "<@B> stale"))
	p.handleEvent(messageEvent("C1", "U1", "malformed", "bad"))
	p.handleEvent(messageEvent("C1", "U2", strictSlackTS(3), "unauthorized"))
	noStrictSlackSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected delivery reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
		t.Fatal(err)
	}
	p.handleEvent(messageEvent("C1", "U1", strictSlackTS(4), "blocked claim"))
	noStrictSlackSend(t, a)
}

func TestStrictSlackAdmissionRejectsOldProviderTime(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, _, _ := strictSlackHarness(t, store)
	stale := fmt.Sprintf("%d.000001", core.StartTime.Add(-time.Minute).Unix())
	if token, _, err := p.admitSlackMessage("C1", "slack:C1:U1", "U1", stale); err == nil || token != nil {
		t.Fatal("stale provider timestamp received admission token")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("stale provider timestamp reached durable claim: %v", err)
	}
}

func TestStrictSlackSlashUsesTrustedTriggerID(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, _, a := strictSlackHarness(t, store)
	cmd := slackapi.SlashCommand{Command: "/status", ChannelID: "C1", UserID: "U1", TriggerID: "trigger-1"}
	p.handleEvent(socketmode.Event{Type: socketmode.EventTypeSlashCommand, Data: cmd})
	if _, err := os.Stat(filepath.Join(filepath.Dir(store), "sessions-replay-claims.json")); err != nil {
		t.Fatalf("slash trigger was not durably claimed: %v", err)
	}
	cmd.TriggerID = ""
	p.handleEvent(socketmode.Event{Type: socketmode.EventTypeSlashCommand, Data: cmd})
	noStrictSlackSend(t, a)
}

func TestStrictSlackMediaAdmissionBeforeDownloadAndSTT(t *testing.T) {
	p, e, a := strictSlackHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	var downloads atomic.Int32
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = io.WriteString(w, "media bytes")
	}))
	defer media.Close()
	makeMedia := func(ts, mime string) socketmode.Event {
		event := messageEvent("C1", "U1", ts, "")
		inner := event.Data.(slackevents.EventsAPIEvent)
		inner.InnerEvent.Data.(*slackevents.MessageEvent).Files = []slackevents.File{{ID: "F1", Mimetype: mime, URLPrivateDownload: media.URL + "/file"}}
		return event
	}
	p.handleEvent(makeMedia(fmt.Sprintf("%d.000001", core.StartTime.Add(-time.Minute).Unix()), "image/png"))
	if downloads.Load() != 0 {
		t.Fatal("stale file downloaded before admission")
	}
	photoTS := strictSlackTS(201)
	p.handleEvent(makeMedia(photoTS, "image/png"))
	expectStrictSlackSend(t, a, photoTS)
	waitStrictSlackIdle(t, e)
	if downloads.Load() != 1 {
		t.Fatalf("accepted image downloads=%d, want 1", downloads.Load())
	}
	stt := &strictSlackSTT{calls: make(chan struct{}, 2)}
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: stt})
	voiceTS := strictSlackTS(202)
	p.handleEvent(makeMedia(voiceTS, "audio/mp3"))
	expectStrictSlackSend(t, a, voiceTS)
	select {
	case <-stt.calls:
	default:
		t.Fatal("accepted audio did not reach STT")
	}
	waitStrictSlackIdle(t, e)
	p.handleEvent(makeMedia(voiceTS, "audio/mp3"))
	if downloads.Load() != 2 {
		t.Fatalf("replayed audio downloaded before rejection, count=%d", downloads.Load())
	}
	noStrictSlackSend(t, a)
}

func TestStrictSlackPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"bot_token": "test", "app_token": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "U1", sessionScope: "user"}
	if !p.SessionActorAllowed("slack:C1:U1", "U1") || p.SessionActorAllowed("slack:C1:U1", "U2") || p.SessionIsShared("slack:C1:U1") {
		t.Fatal("user scope policy failed")
	}
	p.sessionScope = "thread"
	if !p.SessionIsShared("slack:C1:t:123.000001") || !p.SessionActorAllowed("slack:C1:t:123.000001", "U1") || p.SessionActorAllowed("slack:C1:t:123.000001", "U2") {
		t.Fatal("thread scope policy failed")
	}
}
