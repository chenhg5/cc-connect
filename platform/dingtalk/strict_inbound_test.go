package dingtalk

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"
)

type strictDingTalkAgent struct {
	sent   chan string
	images chan int
	files  chan int
}

func (*strictDingTalkAgent) Name() string { return "strict-dingtalk-test" }
func (a *strictDingTalkAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictDingTalkSession{sent: a.sent, images: a.images, files: a.files, events: make(chan core.Event, 1)}, nil
}
func (*strictDingTalkAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictDingTalkAgent) Stop() error { return nil }

type strictDingTalkSession struct {
	sent   chan string
	images chan int
	files  chan int
	events chan core.Event
}

func (s *strictDingTalkSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.sent <- id
	s.images <- len(images)
	s.files <- len(files)
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictDingTalkSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictDingTalkSession) Events() <-chan core.Event                           { return s.events }
func (*strictDingTalkSession) CurrentSessionID() string                              { return "strict-dingtalk-test" }
func (*strictDingTalkSession) Alive() bool                                           { return true }
func (*strictDingTalkSession) Close() error                                          { return nil }

type strictDingTalkSTT struct{}

func (strictDingTalkSTT) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "transcribed work", nil
}

func strictDingTalkHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictDingTalkAgent, string) {
	t.Helper()
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	t.Cleanup(webhook.Close)
	created, err := New(map[string]any{
		"client_id": "test-client", "client_secret": "test-secret", "robot_code": "test-robot",
		"allow_from": "alice", "reaction_emoji": "none", "done_emoji": "none",
		"strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	a := &strictDingTalkAgent{sent: make(chan string, 16), images: make(chan int, 16), files: make(chan int, 16)}
	e := core.NewEngine("strict-dingtalk", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictDingTalkIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a, webhook.URL
}

func waitStrictDingTalkIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		busy := false
		for _, s := range e.GetSessions().AllSessions() {
			busy = busy || s.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("DingTalk turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func strictDingTalkMessage(id, actor, webhook string, created int64) *chatbot.BotCallbackDataModel {
	return &chatbot.BotCallbackDataModel{
		MsgId: id, Msgtype: "text", CreateAt: created,
		SenderStaffId: actor, SenderNick: actor,
		ConversationId: "conversation-1", ConversationType: "1",
		SessionWebhook: webhook, SessionWebhookExpiredTime: time.Now().Add(time.Hour).UnixMilli(),
		Text: chatbot.BotCallbackDataTextModel{Content: "do work"},
	}
}
func expectStrictDingTalkSend(t *testing.T, a *strictDingTalkAgent, id string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != id {
			t.Fatalf("Agent.Send ID=%q want %q", got, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", id)
	}
}
func expectNoStrictDingTalkSend(t *testing.T, a *strictDingTalkAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictDingTalkTextReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a, webhook := strictDingTalkHarness(t, store)
	now := time.Now().UnixMilli()
	p.onMessage(strictDingTalkMessage("first", "alice", webhook, now), nil, "")
	expectStrictDingTalkSend(t, a, "first")
	waitStrictDingTalkIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next, webhook2 := strictDingTalkHarness(t, store)
	restarted.onMessage(strictDingTalkMessage("first", "alice", webhook2, now), nil, "")
	expectNoStrictDingTalkSend(t, next)
	restarted.onMessage(strictDingTalkMessage("second", "alice", webhook2, time.Now().UnixMilli()), nil, "")
	expectStrictDingTalkSend(t, next, "second")
}

func TestStrictDingTalkOldInvalidAndMediaFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a, webhook := strictDingTalkHarness(t, filepath.Join(dir, "sessions.json"))
	p.onMessage(strictDingTalkMessage("old", "alice", webhook, core.StartTime.Add(-time.Minute).UnixMilli()), nil, "")
	p.onMessage(strictDingTalkMessage("missing-time", "alice", webhook, 0), nil, "")
	p.onMessage(strictDingTalkMessage("blocked", "bob", "", time.Now().UnixMilli()), nil, "")
	image := strictDingTalkMessage("bad-image", "alice", webhook, time.Now().UnixMilli())
	image.Msgtype = "image"
	image.Content = map[string]interface{}{"downloadCode": ""}
	p.onMessage(image, nil, "")
	expectNoStrictDingTalkSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old, invalid or failed media reached durable claim: %v", err)
	}
}

func TestStrictDingTalkClaimFailureStopsAgent(t *testing.T) {
	dir := t.TempDir()
	p, _, a, webhook := strictDingTalkHarness(t, filepath.Join(dir, "sessions.json"))
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.onMessage(strictDingTalkMessage("disk-fail", "alice", webhook, time.Now().UnixMilli()), nil, "")
	expectNoStrictDingTalkSend(t, a)
}

type strictDingTalkTransport func(*http.Request) (*http.Response, error)

func (f strictDingTalkTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestStrictDingTalkImageRecognitionAndVoice(t *testing.T) {
	p, e, a, webhook := strictDingTalkHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/voice" {
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("synthetic audio for the STT stub"))
			return
		}
		if r.URL.Path == "/file" {
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("file contents"))
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("image bytes"))
	}))
	t.Cleanup(media.Close)
	p.accessToken, p.tokenExpiry = "test-access", time.Now().Add(time.Hour)
	p.httpClient = &http.Client{Transport: strictDingTalkTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1.0/robot/messageFiles/download" {
			body, _ := io.ReadAll(req.Body)
			url := media.URL
			if strings.Contains(string(body), "voice-code") {
				url += "/voice"
			} else if strings.Contains(string(body), "file-code") {
				url += "/file"
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"downloadUrl":"` + url + `"}`)), Header: make(http.Header)}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	image := strictDingTalkMessage("image", "alice", webhook, time.Now().UnixMilli())
	image.Msgtype = "image"
	image.Content = map[string]interface{}{"downloadCode": "image-code"}
	p.onMessage(image, nil, "")
	expectStrictDingTalkSend(t, a, "image")
	if got := <-a.images; got != 1 {
		t.Fatalf("image attachments=%d want 1", got)
	}
	<-a.files
	waitStrictDingTalkIdle(t, e)
	// Strict mode commits provider recognition directly without fetching audio.
	p.httpClient = &http.Client{Transport: strictDingTalkTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("provider recognition attempted network request: %s", req.URL.Path)
		return nil, nil
	})}
	voice := strictDingTalkMessage("voice-fallback", "alice", webhook, time.Now().UnixMilli())
	voice.Msgtype = "audio"
	voice.Content = map[string]interface{}{"downloadCode": "bad-code", "recognition": "recognized work"}
	p.onMessage(voice, nil, "")
	expectStrictDingTalkSend(t, a, "voice-fallback")
	<-a.files
	waitStrictDingTalkIdle(t, e)
	e.SetSpeechConfig(core.SpeechCfg{Enabled: true, STT: strictDingTalkSTT{}})
	p.httpClient = &http.Client{Transport: strictDingTalkTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1.0/robot/messageFiles/download" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"downloadUrl":"` + media.URL + `/voice"}`)), Header: make(http.Header)}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	rawVoice := strictDingTalkMessage("raw-voice", "alice", webhook, time.Now().UnixMilli())
	rawVoice.Msgtype = "audio"
	rawVoice.Content = map[string]interface{}{"downloadCode": "voice-code"}
	p.onMessage(rawVoice, nil, "")
	expectStrictDingTalkSend(t, a, "raw-voice")
	<-a.files
	waitStrictDingTalkIdle(t, e)
	file := strictDingTalkMessage("file", "alice", webhook, time.Now().UnixMilli())
	file.Msgtype = "file"
	file.Content = map[string]interface{}{"downloadCode": "file-code", "fileName": "spec.md"}
	p.onMessage(file, nil, "")
	expectStrictDingTalkSend(t, a, "file")
	if got := <-a.files; got != 1 {
		t.Fatalf("file attachments=%d want 1", got)
	}
	waitStrictDingTalkIdle(t, e)
	rich := strictDingTalkMessage("rich", "alice", webhook, time.Now().UnixMilli())
	rich.Msgtype = "richText"
	rich.Content = map[string]interface{}{"richText": []interface{}{map[string]interface{}{"text": "rich work"}}}
	p.onMessage(rich, nil, "")
	expectStrictDingTalkSend(t, a, "rich")
}

func TestStrictDingTalkActorPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"client_id": "c", "client_secret": "s"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict DingTalk admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "alice"}
	if !p.SessionActorAllowed("dingtalk:d:c:alice", "alice") || p.SessionActorAllowed("dingtalk:d:c:alice", "bob") ||
		p.SessionActorAllowed("dingtalk:g:c:bob", "alice") || p.SessionIsShared("dingtalk:d:c:alice") {
		t.Fatal("per-actor DingTalk policy failed")
	}
	p.shareSessionInChannel = true
	if !p.SessionIsShared("dingtalk:g:c") || !p.SessionActorAllowed("dingtalk:g:c", "alice") ||
		p.SessionActorAllowed("dingtalk:g:c", "bob") {
		t.Fatal("shared DingTalk policy failed")
	}
}
