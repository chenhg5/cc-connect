package wpsxiezuo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictWPSAgent struct {
	sent   chan string
	images chan int
	files  chan int
	events chan core.Event
}

func (*strictWPSAgent) Name() string { return "strict-wps-test" }
func (a *strictWPSAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictWPSSession{a: a, events: make(chan core.Event, 1)}, nil
}
func (*strictWPSAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictWPSAgent) Stop() error { return nil }

type strictWPSSession struct {
	a      *strictWPSAgent
	events chan core.Event
}

func (s *strictWPSSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.a.sent <- id
	s.a.images <- len(images)
	s.a.files <- len(files)
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictWPSSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictWPSSession) Events() <-chan core.Event                           { return s.events }
func (*strictWPSSession) CurrentSessionID() string                              { return "strict-wps-test" }
func (*strictWPSSession) Alive() bool                                           { return true }
func (*strictWPSSession) Close() error                                          { return nil }

func strictWPSHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictWPSAgent) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	t.Cleanup(server.Close)
	created, err := New(map[string]any{"app_id": "test-app", "app_secret": "test-secret", "allow_from": "alice", "strict_inbound_admission": true})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.baseURL = server.URL
	p.token, p.tokenExpire = "test-token", time.Now().Add(time.Hour)
	a := &strictWPSAgent{sent: make(chan string, 16), images: make(chan int, 16), files: make(chan int, 16)}
	e := core.NewEngine("strict-wps", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictWPSWorkers(t, p)
		waitStrictWPSIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}
func waitStrictWPSWorkers(t *testing.T, p *Platform) {
	t.Helper()
	done := make(chan struct{})
	go func() { p.strictWorkers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("WPS inbound worker did not finish")
	}
}
func waitStrictWPSIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		busy := false
		for _, s := range e.GetSessions().AllSessions() {
			busy = busy || s.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("WPS turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictWPSMessage(id, actor, kind string, sec int64, content string) []byte {
	data := wpsMessageData{CompanyID: "company-1", Chat: wpsChatInfo{ID: "chat-1", Type: "p2p"}, Sender: wpsSenderInfo{ID: actor, Type: "user"}, SendTime: sec, Message: wpsMessageInfo{ID: id, Type: kind, Content: json.RawMessage(content)}}
	raw, _ := json.Marshal(data)
	return raw
}
func expectStrictWPSSend(t *testing.T, a *strictWPSAgent, id string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != id {
			t.Fatalf("Agent.Send ID=%q want %q", got, id)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", id)
	}
}
func expectNoStrictWPSSend(t *testing.T, a *strictWPSAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictWPSTextReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictWPSHarness(t, store)
	now := time.Now().Unix()
	p.handleChatMessage(strictWPSMessage("first", "alice", "text", now, `{"text":{"content":"do work"}}`))
	expectStrictWPSSend(t, a, "first")
	waitStrictWPSIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next := strictWPSHarness(t, store)
	restarted.handleChatMessage(strictWPSMessage("first", "alice", "text", now, `{"text":{"content":"do work"}}`))
	waitStrictWPSWorkers(t, restarted)
	expectNoStrictWPSSend(t, next)
	restarted.handleChatMessage(strictWPSMessage("second", "alice", "text", time.Now().Unix(), `{"text":{"content":"another work"}}`))
	expectStrictWPSSend(t, next, "second")
}
func TestStrictWPSOldInvalidAndMediaFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictWPSHarness(t, filepath.Join(dir, "sessions.json"))
	p.handleChatMessage(strictWPSMessage("old", "alice", "text", core.StartTime.Add(-time.Minute).Unix(), `{"text":{"content":"old"}}`))
	p.handleChatMessage(strictWPSMessage("missing-time", "alice", "text", 0, `{"text":{"content":"work"}}`))
	p.handleChatMessage(strictWPSMessage("blocked", "bob", "text", time.Now().Unix(), `{"text":{"content":"work"}}`))
	p.handleChatMessage(strictWPSMessage("bad-image", "alice", "image", time.Now().Unix(), `{"image":{"storage_key":""}}`))
	waitStrictWPSWorkers(t, p)
	expectNoStrictWPSSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected delivery reached durable claim: %v", err)
	}
}
func TestStrictWPSClaimFailureStopsAgent(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictWPSHarness(t, filepath.Join(dir, "sessions.json"))
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
		t.Fatal(err)
	}
	p.handleChatMessage(strictWPSMessage("disk-fail", "alice", "text", time.Now().Unix(), `{"text":{"content":"work"}}`))
	waitStrictWPSWorkers(t, p)
	expectNoStrictWPSSend(t, a)
}

func TestStrictWPSMediaAndRichTextRoutes(t *testing.T) {
	p, e, a := strictWPSHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/blob":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("synthetic attachment"))
		case r.URL.Path == "/v7/messages/create":
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{"url":"` + "http://" + r.Host + `/blob"}}`))
		}
	}))
	t.Cleanup(server.Close)
	p.baseURL = server.URL
	p.token, p.tokenExpire = "test-token", time.Now().Add(time.Hour)
	image := strictWPSMessage("image", "alice", "image", time.Now().Unix(), `{"image":{"storage_key":"image-key","name":"photo.png","size":20,"type":"image/png"}}`)
	p.handleChatMessage(image)
	expectStrictWPSSend(t, a, "image")
	if got := <-a.images; got != 1 {
		t.Fatalf("image attachments=%d want 1", got)
	}
	<-a.files
	waitStrictWPSIdle(t, e)
	file := strictWPSMessage("file", "alice", "file", time.Now().Unix(), `{"file":{"type":"local","local":{"storage_key":"file-key","name":"report.txt","size":20}}}`)
	p.handleChatMessage(file)
	expectStrictWPSSend(t, a, "file")
	<-a.images
	if got := <-a.files; got != 1 {
		t.Fatalf("file attachments=%d want 1", got)
	}
	waitStrictWPSIdle(t, e)
	rich := strictWPSMessage("rich", "alice", "rich_text", time.Now().Unix(), `{"rich_text":{"elements":[{"type":"nl","elements":[{"type":"text","text_content":{"content":"rich work"}}]}]}}`)
	p.handleChatMessage(rich)
	expectStrictWPSSend(t, a, "rich")
}
func TestStrictWPSPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"app_id": "a", "app_secret": "s"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	p := &Platform{strictInbound: true, allowFrom: "alice"}
	if !p.SessionActorAllowed("wps-xiezuo:co:chat:alice", "alice") || p.SessionActorAllowed("wps-xiezuo:co:chat:alice", "bob") || !p.SessionIsShared("wps-xiezuo:co:chat") || p.SessionIsShared("wps-xiezuo:co:chat:alice") {
		t.Fatal("WPS actor policy failed")
	}
}

func TestStrictWPSGroupActor(t *testing.T) {
	p, _, a := strictWPSHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	var data wpsMessageData
	if err := json.Unmarshal(strictWPSMessage("group", "alice", "text", time.Now().Unix(), `{"text":{"content":"group work"}}`), &data); err != nil {
		t.Fatal(err)
	}
	data.Chat.Type = "group"
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	p.handleChatMessage(raw)
	expectStrictWPSSend(t, a, "group")
}
