package webex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictWebexAgent struct {
	sent    chan string
	files   chan int
	started chan struct{}
}

func (*strictWebexAgent) Name() string { return "strict-webex-test" }
func (a *strictWebexAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.started <- struct{}{}
	return &strictWebexSession{sent: a.sent, files: a.files, events: make(chan core.Event, 1)}, nil
}
func (*strictWebexAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictWebexAgent) Stop() error { return nil }

type strictWebexSession struct {
	sent   chan string
	files  chan int
	events chan core.Event
}

type failingWebexFileClient struct{ *stubClient }

func (*failingWebexFileClient) DownloadFile(context.Context, string) (*downloadedFile, error) {
	return nil, errors.New("download blocked")
}

func (s *strictWebexSession) Send(_ string, id string, _ []core.ImageAttachment, files []core.FileAttachment) error {
	s.sent <- id
	s.files <- len(files)
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictWebexSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictWebexSession) Events() <-chan core.Event                           { return s.events }
func (*strictWebexSession) CurrentSessionID() string                              { return "strict-webex-test" }
func (*strictWebexSession) Alive() bool                                           { return true }
func (*strictWebexSession) Close() error                                          { return nil }

func strictWebexHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictWebexAgent, *stubClient) {
	t.Helper()
	created, err := New(map[string]any{"token": "test", "allow_from": "alice@example.com", "strict_inbound_admission": true})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	client := &stubClient{file: &downloadedFile{Data: []byte("file"), MimeType: "text/plain", FileName: "note.txt"}}
	p.client = client
	a := &strictWebexAgent{sent: make(chan string, 16), files: make(chan int, 16), started: make(chan struct{}, 16)}
	e := core.NewEngine("strict-webex", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictWebexIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a, client
}
func waitStrictWebexIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("Webex turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}
func strictWebexMessage(id string, created time.Time) *message {
	return &message{ID: id, RoomID: "room1", RoomType: "direct", PersonID: "person1", PersonEmail: "alice@example.com", Text: "do work", Created: created.UTC().Format(time.RFC3339Nano)}
}
func strictWebexFrame(t *testing.T, activityID string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"data": map[string]any{"eventType": "conversation.activity", "activity": map[string]any{"id": activityID, "verb": "post", "actor": map[string]any{"emailAddress": "alice@example.com"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func expectStrictWebexSend(t *testing.T, a *strictWebexAgent, want string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != want {
			t.Fatalf("Agent.Send ID=%q want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", want)
	}
}
func expectNoStrictWebexSend(t *testing.T, a *strictWebexAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictWebexInboundReplayAndIdentity(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a, c := strictWebexHarness(t, store)
	c.msg = strictWebexMessage("first", time.Now())
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-1"))
	expectStrictWebexSend(t, a, "first")
	waitStrictWebexIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next, nextClient := strictWebexHarness(t, store)
	nextClient.msg = strictWebexMessage("first", time.Now())
	restarted.handleFrame(context.Background(), strictWebexFrame(t, "activity-1"))
	expectNoStrictWebexSend(t, next)
	nextClient.msg = strictWebexMessage("second", time.Now())
	restarted.handleFrame(context.Background(), strictWebexFrame(t, "activity-2"))
	expectStrictWebexSend(t, next, "second")
}
func TestStrictWebexOldFirstDeliveryDoesNotClaim(t *testing.T) {
	dir := t.TempDir()
	p, _, a, c := strictWebexHarness(t, filepath.Join(dir, "sessions.json"))
	c.msg = strictWebexMessage("old", time.Now().Add(-time.Minute))
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-old"))
	expectNoStrictWebexSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old first delivery reached durable claim: %v", err)
	}
}
func TestStrictWebexMissingIdentityAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a, c := strictWebexHarness(t, filepath.Join(dir, "sessions.json"))
	c.msg = strictWebexMessage("missing-time", time.Now())
	c.msg.Created = ""
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-1"))
	c.msg = strictWebexMessage("blocked", time.Now())
	c.msg.PersonEmail = "bob@example.com"
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-2"))
	expectNoStrictWebexSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("invalid message reached durable claim: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.msg = strictWebexMessage("disk-fail", time.Now())
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-3"))
	expectNoStrictWebexSend(t, a)
	select {
	case <-a.started:
		t.Fatal("failed claim started Agent session")
	default:
	}
}
func TestStrictWebexFileCommittedHandoff(t *testing.T) {
	p, _, a, c := strictWebexHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	c.msg = strictWebexMessage("file", time.Now())
	c.msg.Text = ""
	c.msg.Files = []string{"https://files.invalid/note.txt"}
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-file"))
	expectStrictWebexSend(t, a, "file")
	if got := <-a.files; got != 1 {
		t.Fatalf("file attachments=%d want 1", got)
	}
}

func TestStrictWebexFailedFileDownloadCancelsAdmission(t *testing.T) {
	dir := t.TempDir()
	p, _, a, c := strictWebexHarness(t, filepath.Join(dir, "sessions.json"))
	c.msg = strictWebexMessage("file-fail", time.Now())
	c.msg.Text = ""
	c.msg.Files = []string{"https://files.invalid/note.txt"}
	p.client = &failingWebexFileClient{stubClient: c}
	p.handleFrame(context.Background(), strictWebexFrame(t, "activity-file-fail"))
	expectNoStrictWebexSend(t, a)
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("failed file download reached durable claim: %v", err)
	}
}
func TestStrictWebexSessionActorPolicy(t *testing.T) {
	p := &Platform{strictInbound: true, allowFrom: []string{"alice@example.com"}}
	if !p.SessionActorAllowed("webex:room1:person1:alice@example.com", "alice@example.com") ||
		p.SessionActorAllowed("webex:room1:person1:alice@example.com", "bob@example.com") ||
		p.SessionActorAllowed("webex:room1:person1:bob@example.com", "alice@example.com") ||
		p.SessionIsShared("webex:room1:person1:alice@example.com") {
		t.Fatal("Webex actor policy failed")
	}
}
func TestWebexStrictModeDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"token": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(core.StrictInboundAdmissionPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict inbound changed default")
	}
}
