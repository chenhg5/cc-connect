package wecom

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

func TestChatWelcome_EnterEventUsesDedicatedFrame(t *testing.T) {
	frames := make(chan wsFrame, 2)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var f wsFrame
			if err := conn.ReadJSON(&f); err != nil {
				return
			}
			frames <- f
		}
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	p := &WSPlatform{conn: conn, botID: "bot", allowFrom: "alice", welcomeMessage: "custom intro"}
	var calls atomic.Int32
	p.SetChatWelcomeProvider(func(key, actor string) string {
		calls.Add(1)
		if key != "wecom:alice:alice" || actor != "alice" {
			t.Errorf("wrong identity: %s / %s", key, actor)
		}
		return "rules"
	})
	p.handler = func(core.Platform, *core.Message) { t.Error("welcome entered agent message path") }
	frame := func(actor, chatType, bot string) wsFrame {
		body, _ := json.Marshal(map[string]any{"aibotid": bot, "chattype": chatType, "from": map[string]string{"userid": actor}, "msgtype": "event", "event": map[string]string{"eventtype": "enter_chat"}})
		return wsFrame{Cmd: "aibot_event_callback", Headers: wsFrameHeaders{ReqID: "welcome-request"}, Body: body}
	}
	for _, f := range []wsFrame{frame("bob", "single", "bot"), frame("alice", "group", "bot"), frame("alice", "single", "wrong-bot")} {
		p.handleEventCallback(f)
	}
	p.welcomeDisabled = true
	p.handleEventCallback(frame("alice", "single", "bot"))
	p.welcomeDisabled = false
	start := time.Now()
	p.handleEventCallback(frame("alice", "single", "bot"))
	if time.Since(start) > time.Second {
		t.Fatal("welcome waited for an ACK in the callback reader")
	}
	select {
	case got := <-frames:
		if got.Cmd != "aibot_respond_welcome_msg" || got.Headers.ReqID != "welcome-request" || !strings.Contains(string(got.Body), "custom intro") {
			t.Fatalf("wrong welcome wire frame: %#v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("welcome frame not delivered")
	}
	if calls.Load() != 1 {
		t.Fatalf("unauthorized/group/disabled entry invoked provider: %d", calls.Load())
	}
}

func TestChatWelcome_BusyWriterDoesNotWait(t *testing.T) {
	p := &WSPlatform{botID: "bot", allowFrom: "alice"}
	p.SetChatWelcomeProvider(func(string, string) string { return "rules" })
	p.mu.Lock()
	defer p.mu.Unlock()
	start := time.Now()
	p.onChatEntered(wsFrame{Headers: wsFrameHeaders{ReqID: "entry"}}, "alice", "", "single", "bot", "event")
	if time.Since(start) > time.Second {
		t.Fatal("welcome blocked behind a busy writer")
	}
}

var _ core.ChatWelcomeAware = (*WSPlatform)(nil)

func TestChatWelcome_DisabledConfiguration(t *testing.T) {
	p, err := newWebSocket(map[string]any{"bot_id": "bot", "bot_secret": "fake-secret", "welcome_enabled": false})
	if err != nil {
		t.Fatal(err)
	}
	if !p.(*WSPlatform).welcomeDisabled {
		t.Fatal("welcome_enabled=false ignored")
	}
}

func TestChatWelcome_EntryCallbackDoesNotBlockOrQueue(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	p := &WSPlatform{botID: "bot", allowFrom: "*"}
	var calls atomic.Int32
	p.SetChatWelcomeProvider(func(string, string) string {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return ""
	})
	body := json.RawMessage(`{"aibotid":"bot","chattype":"single","from":{"userid":"alice"},"msgtype":"event","event":{"eventtype":"enter_chat"}}`)
	f := wsFrame{Cmd: "aibot_event_callback", Headers: wsFrameHeaders{ReqID: "entry"}, Body: body}
	begin := time.Now()
	p.handleFrame(f)
	if time.Since(begin) > time.Second {
		t.Fatal("entry callback waited for welcome work")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("welcome worker not started")
	}
	for i := 0; i < 50; i++ {
		p.handleFrame(f)
	}
	if p.welcomeWorkers.Load() > 8 {
		t.Fatal("callback flood queued welcome workers")
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for p.welcomeWorkers.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if p.welcomeWorkers.Load() != 0 {
		t.Fatal("welcome worker did not finish")
	}
}
