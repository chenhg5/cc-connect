package matrix

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type strictMatrixAgent struct {
	sent        chan string
	attachments chan [2]int
	started     chan struct{}
}

func (*strictMatrixAgent) Name() string { return "strict-matrix-test" }
func (a *strictMatrixAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictMatrixSession{sent: a.sent, attachments: a.attachments, events: make(chan core.Event, 1)}, nil
}
func (*strictMatrixAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictMatrixAgent) Stop() error { return nil }

type strictMatrixSession struct {
	sent        chan string
	attachments chan [2]int
	events      chan core.Event
}

func (s *strictMatrixSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.sent <- id
	s.attachments <- [2]int{len(images), len(files)}
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictMatrixSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictMatrixSession) Events() <-chan core.Event                           { return s.events }
func (*strictMatrixSession) CurrentSessionID() string                              { return "strict-matrix-test" }
func (*strictMatrixSession) Alive() bool                                           { return true }
func (*strictMatrixSession) Close() error                                          { return nil }

type strictMatrixSTT struct{}

func (strictMatrixSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "transcribed task", nil
}

func strictMatrixHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictMatrixAgent) {
	t.Helper()
	created, err := New(map[string]any{
		"homeserver": "https://matrix.invalid", "access_token": "test", "allow_from": "@alice:server",
		"group_reply_all": true, "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.selfUserID = "@bot:server"
	agent := &strictMatrixAgent{sent: make(chan string, 16), attachments: make(chan [2]int, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-matrix", agent, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictMatrixIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, agent
}

func waitStrictMatrixIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		busy := false
		for _, session := range e.GetSessions().AllSessions() {
			busy = busy || session.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Matrix turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func strictMatrixEvent(eventID, actor string, timestamp int64, kind event.MessageType) *event.Event {
	return &event.Event{
		RoomID: "!room:server", Sender: id.UserID(actor), ID: id.EventID(eventID),
		Type: event.EventMessage, Timestamp: timestamp,
		Content: event.Content{Parsed: &event.MessageEventContent{MsgType: kind, Body: "do work"}},
	}
}

func expectStrictMatrixSend(t *testing.T, agent *strictMatrixAgent, want string) {
	t.Helper()
	select {
	case got := <-agent.sent:
		if got != want {
			t.Fatalf("Agent.Send ID = %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", want)
	}
}

func expectNoStrictMatrixSend(t *testing.T, agent *strictMatrixAgent) {
	t.Helper()
	select {
	case got := <-agent.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictMatrixInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, agent := strictMatrixHarness(t, store)
	now := time.Now().UnixMilli()
	p.handleMessage(context.Background(), strictMatrixEvent("$first", "@alice:server", now, event.MsgText))
	expectStrictMatrixSend(t, agent, "$first")
	p.handleMessage(context.Background(), strictMatrixEvent("$old", "@alice:server", now-60_000, event.MsgText))
	p.handleMessage(context.Background(), strictMatrixEvent("$blocked", "@bob:server", now, event.MsgText))
	p.handleMessage(context.Background(), strictMatrixEvent("", "@alice:server", now, event.MsgText))
	expectNoStrictMatrixSend(t, agent)
	waitStrictMatrixIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, nextAgent := strictMatrixHarness(t, store)
	restarted.handleMessage(context.Background(), strictMatrixEvent("$first", "@alice:server", now, event.MsgText))
	expectNoStrictMatrixSend(t, nextAgent)
	restarted.handleMessage(context.Background(), strictMatrixEvent("$second", "@alice:server", time.Now().UnixMilli(), event.MsgText))
	expectStrictMatrixSend(t, nextAgent, "$second")
}

func TestStrictMatrixClaimAndDownloadFailuresDoNotDispatch(t *testing.T) {
	dir := t.TempDir()
	p, _, agent := strictMatrixHarness(t, filepath.Join(dir, "sessions.json"))
	// The image path attempts a media download only after Core admission;
	// with no connected client the token is cancelled without a durable claim.
	p.handleMessage(context.Background(), strictMatrixEvent("$image-fail", "@alice:server", time.Now().UnixMilli(), event.MsgImage))
	expectNoStrictMatrixSend(t, agent)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("failed download reached durable claim: stat error %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.handleMessage(context.Background(), strictMatrixEvent("$disk-fail", "@alice:server", time.Now().UnixMilli(), event.MsgText))
	expectNoStrictMatrixSend(t, agent)
	select {
	case <-agent.started:
		t.Fatal("failed claim started an Agent session")
	default:
	}
}

func TestStrictMatrixAudioUsesCommittedVoiceHandoff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_matrix/client/v1/media/download/server/media" {
			_, _ = w.Write([]byte("audio"))
			return
		}
		_, _ = w.Write([]byte(`{"chunk":[]}`))
	}))
	defer server.Close()
	p, e, agent := strictMatrixHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	client, err := mautrix.NewClient(server.URL, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.client = client
	p.mu.Unlock()
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: strictMatrixSTT{}})
	evt := strictMatrixEvent("$audio", "@alice:server", time.Now().UnixMilli(), event.MsgAudio)
	content := evt.Content.Parsed.(*event.MessageEventContent)
	content.URL = "mxc://server/media"
	content.Info = &event.FileInfo{MimeType: "audio/wav"}
	p.handleMessage(context.Background(), evt)
	expectStrictMatrixSend(t, agent, "$audio")
}

func TestStrictMatrixMediaUsesCommittedHandoff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_matrix/client/v1/media/download/server/media" {
			_, _ = w.Write([]byte("media"))
			return
		}
		_, _ = w.Write([]byte(`{"chunk":[]}`))
	}))
	defer server.Close()
	p, e, agent := strictMatrixHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	client, err := mautrix.NewClient(server.URL, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.client = client
	p.mu.Unlock()
	for _, tc := range []struct {
		messageID string
		kind      event.MessageType
		want      [2]int
	}{
		{"$image", event.MsgImage, [2]int{1, 0}},
		{"$file", event.MsgFile, [2]int{0, 1}},
	} {
		evt := strictMatrixEvent(tc.messageID, "@alice:server", time.Now().UnixMilli(), tc.kind)
		evt.Content.Parsed.(*event.MessageEventContent).URL = "mxc://server/media"
		p.handleMessage(context.Background(), evt)
		expectStrictMatrixSend(t, agent, tc.messageID)
		select {
		case got := <-agent.attachments:
			if got != tc.want {
				t.Fatalf("%s attachments = %v, want %v", tc.kind, got, tc.want)
			}
		default:
			t.Fatalf("%s had no attachment record", tc.kind)
		}
		waitStrictMatrixIdle(t, e)
	}
}

func TestStrictMatrixOldFirstDeliveryDoesNotClaim(t *testing.T) {
	dir := t.TempDir()
	p, _, agent := strictMatrixHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleMessage(context.Background(), strictMatrixEvent("$old-first", "@alice:server", time.Now().Add(-time.Minute).UnixMilli(), event.MsgText))
	expectNoStrictMatrixSend(t, agent)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: stat error %v", err)
	}
}

func TestStrictMatrixSessionActorPolicy(t *testing.T) {
	p := &Platform{strictInbound: true, allowFrom: "@alice:server"}
	if !p.SessionActorAllowed("matrix:!room:server:@alice:server", "@alice:server") ||
		p.SessionActorAllowed("matrix:!room:server:@alice:server", "@bob:server") ||
		p.SessionIsShared("matrix:!room:server:@alice:server") {
		t.Fatal("private actor policy failed")
	}
	if !p.SessionIsShared("matrix:!room:server") ||
		!p.SessionActorAllowed("matrix:!room:server", "@alice:server") ||
		p.SessionActorAllowed("matrix:!room:server", "@bob:server") {
		t.Fatal("shared room actor policy failed")
	}
}

func TestMatrixStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"homeserver": "https://matrix.invalid", "access_token": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound admission changed the default")
	}
}
