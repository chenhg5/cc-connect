package wecom

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictWeComAgent struct{ sent chan string }

func (*strictWeComAgent) Name() string { return "strict-wecom-test" }
func (a *strictWeComAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictWeComSession{sent: a.sent, events: make(chan core.Event, 1)}, nil
}
func (*strictWeComAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictWeComAgent) Stop() error { return nil }

type strictWeComSession struct {
	sent   chan string
	events chan core.Event
}

func (s *strictWeComSession) Send(_ string, id string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.sent <- id
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictWeComSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictWeComSession) Events() <-chan core.Event                           { return s.events }
func (*strictWeComSession) CurrentSessionID() string                              { return "strict-wecom-test" }
func (*strictWeComSession) Alive() bool                                           { return true }
func (*strictWeComSession) Close() error                                          { return nil }

func strictWeComEngine(t *testing.T, p core.Platform, store string) (*core.Engine, *strictWeComAgent) {
	t.Helper()
	a := &strictWeComAgent{sent: make(chan string, 16)}
	e := core.NewEngine("strict-wecom", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitStrictWeComIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return e, a
}

func waitStrictWeComIdle(t *testing.T, e *core.Engine) {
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
			t.Fatal("WeCom turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func expectStrictWeComSend(t *testing.T, a *strictWeComAgent, id string) {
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

func noStrictWeComSend(t *testing.T, a *strictWeComAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func strictWeComWS(t *testing.T, store string) (*WSPlatform, *core.Engine, *strictWeComAgent) {
	t.Helper()
	created, err := New(map[string]any{"mode": "websocket", "bot_id": "bot", "bot_secret": "secret", "allow_from": "U1", "strict_inbound_admission": true})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*WSPlatform)
	e, a := strictWeComEngine(t, p, store)
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	return p, e, a
}

func strictWSBody(id string, created int64) wsMsgCallbackBody {
	b := wsMsgCallbackBody{MsgID: id, ChatID: "C1", ChatType: "group", MsgType: "text", CreateTime: created}
	b.From.UserID = "U1"
	b.Text.Content = "do work"
	return b
}

func TestStrictWeComWSReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictWeComWS(t, store)
	body := strictWSBody("ws-101", time.Now().Unix())
	p.handleMsgCallback(wsCallbackFrame(t, "req-101", body))
	expectStrictWeComSend(t, a, "ws-101")
	waitStrictWeComIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, again := strictWeComWS(t, store)
	restarted.handleMsgCallback(wsCallbackFrame(t, "req-101", body))
	noStrictWeComSend(t, again)
	body.MsgID = "ws-102"
	restarted.handleMsgCallback(wsCallbackFrame(t, "req-102", body))
	expectStrictWeComSend(t, again, "ws-102")
}

func TestStrictWeComWSOldInvalidAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictWeComWS(t, filepath.Join(dir, "sessions.json"))
	old := strictWSBody("ws-old", core.StartTime.Add(-time.Minute).Unix())
	p.handleMsgCallback(wsCallbackFrame(t, "req-old", old))
	missing := strictWSBody("", time.Now().Unix())
	p.handleMsgCallback(wsCallbackFrame(t, "req-missing", missing))
	unauthorized := strictWSBody("ws-bob", time.Now().Unix())
	unauthorized.From.UserID = "U2"
	p.handleMsgCallback(wsCallbackFrame(t, "req-bob", unauthorized))
	noStrictWeComSend(t, a)
	path := filepath.Join(dir, "sessions-replay-claims.json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected WS delivery reached durable claim: %v", err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	created := time.Now().Unix()
	token, err := admitWeComInbound(p, p.strictEngine, "C1", "wecom:C1:U1", "U1", "ws-fail", created)
	if err != nil {
		t.Fatal(err)
	}
	dispatchWeComInbound(p, p.strictEngine, p.handler, &core.Message{
		Platform: "wecom", SessionKey: "wecom:C1:U1", MessageID: "ws-fail", UserID: "U1", Content: "work",
	}, token, created, "C1")
	noStrictWeComSend(t, a)
}

func TestStrictWeComWSMediaAdmittedBeforeDownload(t *testing.T) {
	p, e, a := strictWeComWS(t, filepath.Join(t.TempDir(), "sessions.json"))
	var downloads atomic.Int32
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = io.WriteString(w, "image bytes")
	}))
	defer media.Close()
	makeBody := func(id string, created int64) wsMsgCallbackBody {
		raw := fmt.Sprintf(`{"msgid":%q,"create_time":%d,"chatid":"C1","chattype":"group","from":{"userid":"U1"},"msgtype":"image","image":{"url":%q}}`, id, created, media.URL+"/image")
		var body wsMsgCallbackBody
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	p.handleMsgCallback(wsCallbackFrame(t, "req-old", makeBody("old", core.StartTime.Add(-time.Minute).Unix())))
	if downloads.Load() != 0 {
		t.Fatal("stale WS media downloaded before admission")
	}
	p.handleMsgCallback(wsCallbackFrame(t, "req-good", makeBody("image-1", time.Now().Unix())))
	expectStrictWeComSend(t, a, "image-1")
	waitStrictWeComIdle(t, e)
	if downloads.Load() != 1 {
		t.Fatalf("accepted WS media downloads=%d, want 1", downloads.Load())
	}
}

func TestStrictWeComWSCardEventClaimsOriginalClick(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, _, a := strictWeComWS(t, store)
	callback := func(id, actor string) wsFrame {
		body := fmt.Sprintf(`{"msgid":%q,"create_time":%d,"chatid":"C1","from":{"userid":%q},"event":{"eventtype":"template_card_event","event_key":"perm:deny"}}`, id, time.Now().Unix(), actor)
		return wsFrame{Cmd: "aibot_event_callback", Headers: wsFrameHeaders{ReqID: "click"}, Body: json.RawMessage(body)}
	}
	p.handleEventCallback(callback("click-1", "U1"))
	path := filepath.Join(filepath.Dir(store), "sessions-replay-claims.json")
	before := waitStrictWeComLedger(t, path)
	p.handleEventCallback(callback("click-2", "U2"))
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("unauthorized card click changed claim: %v", err)
	}
	noStrictWeComSend(t, a)
}

func waitStrictWeComLedger(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && bytes.Contains(data, []byte(`"receipt_id"`)) {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("durable claim did not appear: %v", err)
		}
		runtime.Gosched()
	}
}

func strictWeComHTTP(t *testing.T, store string) (*Platform, *core.Engine, *strictWeComAgent) {
	t.Helper()
	created, err := New(map[string]any{
		"corp_id": "corp", "corp_secret": "secret", "agent_id": "1001",
		"callback_token": "cb-token", "callback_aes_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"allow_from": "U1", "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.userNameCache.Store("U1", "Test")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"test","expires_in":7200}`)
	}))
	t.Cleanup(api.Close)
	p.apiBaseURL = api.URL
	p.apiClient = api.Client()
	e, a := strictWeComEngine(t, p, store)
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	return p, e, a
}

// Use the same authenticated encrypted callback envelope as the HTTP entry.
func strictHTTPCallback(t *testing.T, p *Platform, id, created int64, actor, kind string, eventOverride ...string) (*http.Request, string) {
	t.Helper()
	eventFields := ""
	if kind == "event" {
		// Real HTTP card callbacks have TaskId and a single-use ResponseCode,
		// but no MsgId (unlike ordinary messages).
		eventFields = fmt.Sprintf("<Event>template_card_event</Event><EventKey>perm:deny</EventKey><TaskId>task-1</TaskId><ResponseCode>response-%d</ResponseCode>", id)
	}
	if len(eventOverride) != 0 {
		eventFields = eventOverride[0]
	}
	msgIDField := fmt.Sprintf("<MsgId>%d</MsgId>", id)
	if kind == "event" {
		msgIDField = ""
	}
	plainXML := fmt.Sprintf("<xml><FromUserName>%s</FromUserName><CreateTime>%d</CreateTime><MsgType>%s</MsgType>%s<Content>do work</Content><MediaId>media-1</MediaId>%s</xml>", actor, created, kind, eventFields, msgIDField)
	plain := append(make([]byte, 16), make([]byte, 4)...)
	binary.BigEndian.PutUint32(plain[16:20], uint32(len(plainXML)))
	plain = append(plain, []byte(plainXML)...)
	plain = append(plain, []byte(p.corpID)...)
	pad := 32 - len(plain)%32
	plain = append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher(p.aesKey)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, p.aesKey[:16]).CryptBlocks(ciphertext, plain)
	encrypted := base64.StdEncoding.EncodeToString(ciphertext)
	parts := []string{p.token, "100", "nonce", encrypted}
	sort.Strings(parts)
	sig := fmt.Sprintf("%x", sha1.Sum([]byte(strings.Join(parts, ""))))
	outer := fmt.Sprintf("<xml><Encrypt>%s</Encrypt></xml>", encrypted)
	return httptest.NewRequest(http.MethodPost, "/wecom/callback", strings.NewReader(outer)), sig
}

func TestStrictWeComHTTPReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictWeComHTTP(t, store)
	created := time.Now().Unix()
	req, sig := strictHTTPCallback(t, p, 101, created, "U1", "text")
	rec := httptest.NewRecorder()
	p.handleMessage(rec, req, sig, "100", "nonce")
	if rec.Code != http.StatusOK {
		t.Fatalf("callback status=%d", rec.Code)
	}
	expectStrictWeComSend(t, a, "101")
	waitStrictWeComIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, again := strictWeComHTTP(t, store)
	req, sig = strictHTTPCallback(t, restarted, 101, created, "U1", "text")
	restarted.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	noStrictWeComSend(t, again)
	req, sig = strictHTTPCallback(t, restarted, 102, time.Now().Unix(), "U1", "text")
	restarted.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	expectStrictWeComSend(t, again, "102")
}

func TestStrictWeComHTTPOldInvalidAndClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictWeComHTTP(t, filepath.Join(dir, "sessions.json"))
	for _, tc := range []struct {
		id      int64
		created int64
		actor   string
	}{
		{1, core.StartTime.Add(-time.Minute).Unix(), "U1"},
		{0, time.Now().Unix(), "U1"},
		{3, time.Now().Unix(), "U2"},
	} {
		req, sig := strictHTTPCallback(t, p, tc.id, tc.created, tc.actor, "text")
		p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	}
	noStrictWeComSend(t, a)
	path := filepath.Join(dir, "sessions-replay-claims.json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected HTTP delivery reached durable claim: %v", err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	created := time.Now().Unix()
	token, err := admitWeComInbound(p, p.strictEngine, "U1", "wecom:U1", "U1", "4", created)
	if err != nil {
		t.Fatal(err)
	}
	dispatchWeComInbound(p, p.strictEngine, p.handler, &core.Message{
		Platform: "wecom", SessionKey: "wecom:U1", MessageID: "4", UserID: "U1", Content: "work",
	}, token, created, "U1")
	noStrictWeComSend(t, a)
}

func TestStrictWeComHTTPMediaAdmittedBeforeDownload(t *testing.T) {
	p, e, a := strictWeComHTTP(t, filepath.Join(t.TempDir(), "sessions.json"))
	var downloads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cgi-bin/media/get" {
			downloads.Add(1)
			_, _ = io.WriteString(w, "image bytes")
			return
		}
		_, _ = io.WriteString(w, `{"errcode":0}`)
	}))
	defer api.Close()
	p.apiBaseURL = api.URL
	p.apiClient = api.Client()
	p.tokenCache.token = "test"
	p.tokenCache.expiresAt = time.Now().Add(time.Hour)
	req, sig := strictHTTPCallback(t, p, 201, core.StartTime.Add(-time.Minute).Unix(), "U1", "image")
	p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	if downloads.Load() != 0 {
		t.Fatal("stale HTTP media downloaded before admission")
	}
	req, sig = strictHTTPCallback(t, p, 202, time.Now().Unix(), "U1", "image")
	p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	expectStrictWeComSend(t, a, "202")
	waitStrictWeComIdle(t, e)
	if downloads.Load() != 1 {
		t.Fatalf("accepted HTTP media downloads=%d, want 1", downloads.Load())
	}
}

func TestStrictWeComHTTPCardEventClaimsOriginalClick(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, _, a := strictWeComHTTP(t, store)
	req, sig := strictHTTPCallback(t, p, 301, time.Now().Unix(), "U1", "event")
	p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	path := filepath.Join(filepath.Dir(store), "sessions-replay-claims.json")
	before := waitStrictWeComLedger(t, path)
	// Provider retry of the same card click must not publish another claim.
	req, sig = strictHTTPCallback(t, p, 301, time.Now().Unix(), "U1", "event")
	p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	replayed, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, replayed) {
		t.Fatalf("HTTP card retry changed durable claim: %v", err)
	}
	req, sig = strictHTTPCallback(t, p, 302, time.Now().Unix(), "U2", "event")
	p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("unauthorized card click changed claim: %v", err)
	}
	noStrictWeComSend(t, a)
}

func TestStrictWeComHTTPCardEventClaimFailure(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictWeComHTTP(t, filepath.Join(dir, "sessions.json"))
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
		t.Fatal(err)
	}
	req, sig := strictHTTPCallback(t, p, 303, time.Now().Unix(), "U1", "event")
	p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
	noStrictWeComSend(t, a)
}

func TestStrictWeComHTTPCardEventRequiresProviderIdentity(t *testing.T) {
	for _, fields := range []string{
		"<Event>template_card_event</Event><EventKey>perm:deny</EventKey><TaskId>task-1</TaskId>",
		"<Event>template_card_event</Event><EventKey>perm:deny</EventKey><ResponseCode>response-1</ResponseCode>",
	} {
		t.Run(fields, func(t *testing.T) {
			dir := t.TempDir()
			p, _, _ := strictWeComHTTP(t, filepath.Join(dir, "sessions.json"))
			req, sig := strictHTTPCallback(t, p, 304, time.Now().Unix(), "U1", "event", fields)
			p.handleMessage(httptest.NewRecorder(), req, sig, "100", "nonce")
			if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
				t.Fatalf("card with missing provider identity reached durable claim: %v", err)
			}
		})
	}
}

func TestStrictWeComPolicyAndDefaultOff(t *testing.T) {
	created, err := New(map[string]any{"mode": "websocket", "bot_id": "bot", "bot_secret": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*WSPlatform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	if !weComHTTPActorAllowed("U1", "wecom:U1", "U1") || weComHTTPActorAllowed("U1", "wecom:U1", "U2") ||
		!weComWSActorAllowed("U1", "wecom:C1:U1", "U1") || weComWSActorAllowed("U1", "wecom:C1:U1", "U2") {
		t.Fatal("WeCom actor policy failed")
	}
}

func TestStrictWeComAdmissionRejectsOldProviderTime(t *testing.T) {
	p, _, _ := strictWeComWS(t, filepath.Join(t.TempDir(), "sessions.json"))
	if token, err := admitWeComInbound(p, p.strictEngine, "C1", "wecom:C1:U1", "U1", "stale", core.StartTime.Add(-time.Minute).Unix()); err == nil || token != nil {
		t.Fatal("stale provider timestamp received admission token")
	}
}
