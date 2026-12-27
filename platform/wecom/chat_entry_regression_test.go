package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

type welcomeWireAgent struct{ starts atomic.Int32 }

func (a *welcomeWireAgent) Name() string { return "welcome-agent" }
func (a *welcomeWireAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.starts.Add(1)
	return nil, errors.New("welcome must not start an agent")
}
func (a *welcomeWireAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (a *welcomeWireAgent) Stop() error { return nil }

// This regression also runs unchanged on the pre-feature tree: there the real
// event handler ignores enter_chat and no welcome response reaches the socket.
func TestChatWelcome_EntryReachesEngineWithoutAgent(t *testing.T) {
	frames := make(chan wsFrame, 4)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var frame wsFrame
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			frames <- frame
		}
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	platform, err := newWebSocket(map[string]any{"bot_id": "welcome-bot", "bot_secret": "fake-secret", "allow_from": "alice"})
	if err != nil {
		t.Fatal(err)
	}
	p := platform.(*WSPlatform)
	p.conn = conn
	agent := &welcomeWireAgent{}
	engine := core.NewEngine("welcome-project", agent, []core.Platform{p}, "", core.LangEnglish)
	defer func() { _ = engine.Stop() }()
	engine.OnPlatformReady(p)
	p.handleFrame(wsFrame{Cmd: "aibot_event_callback", Headers: wsFrameHeaders{ReqID: "welcome-entry"}, Body: json.RawMessage(`{"aibotid":"welcome-bot","msgtype":"event","from":{"userid":"alice"},"event":{"eventtype":"enter_chat"}}`)})
	select {
	case frame := <-frames:
		if frame.Cmd != "aibot_respond_welcome_msg" || frame.Headers.ReqID != "welcome-entry" || !strings.Contains(string(frame.Body), "welcome-project") || !strings.Contains(string(frame.Body), "/help") {
			t.Fatalf("wrong welcome response: %#v", frame)
		}
	case <-time.After(time.Second):
		t.Fatal("private entry did not produce a welcome response")
	}
	if agent.starts.Load() != 0 {
		t.Fatal("entry started an agent")
	}
}
