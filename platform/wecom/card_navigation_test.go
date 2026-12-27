package wecom

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

// Regression test for #2851: clicking a navigation button (for example "back"
// on the /status card) must send the target card to the chat. The key must
// never be forwarded to the agent as a prompt.
func TestWSEventCallback_NavigationButtonSendsCard(t *testing.T) {
	frames := make(chan wsFrame, 4)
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

	created, err := newWebSocket(map[string]any{"bot_id": "bot", "bot_secret": "fake-secret", "allow_from": "alice"})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*WSPlatform)
	p.conn = conn
	messages := make(chan *core.Message, 4)
	p.handler = func(_ core.Platform, msg *core.Message) { messages <- msg }
	engine := core.NewEngine("nav-project", &welcomeWireAgent{}, []core.Platform{p}, "", core.LangEnglish)
	defer func() { _ = engine.Stop() }()
	engine.OnPlatformReady(p)

	click := func(user, key string) wsFrame {
		body, err := json.Marshal(map[string]any{
			"msgid": "click-" + user, "aibotid": "bot", "chatid": "room", "chattype": "group",
			"from": map[string]string{"userid": user}, "msgtype": "event",
			"event": map[string]any{
				"eventtype": "template_card_event",
				"template_card_event": map[string]string{
					"card_type": "button_interaction", "event_key": key, "task_id": "task_abc",
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return wsFrame{Cmd: "aibot_event_callback", Headers: wsFrameHeaders{ReqID: "click"}, Body: body}
	}

	p.handleFrame(click("mallory", "nav:/help"))
	select {
	case f := <-frames:
		t.Fatalf("click outside allow_from was answered: %s", f.Body)
	case msg := <-messages:
		t.Fatalf("click outside allow_from was dispatched: %+v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	p.handleFrame(click("alice", "nav:/help"))
	select {
	case f := <-frames:
		var body struct {
			ChatID       string `json:"chatid"`
			MsgType      string `json:"msgtype"`
			TemplateCard struct {
				ButtonList []struct {
					Key string `json:"key"`
				} `json:"button_list"`
			} `json:"template_card"`
		}
		if err := json.Unmarshal(f.Body, &body); err != nil {
			t.Fatal(err)
		}
		if f.Cmd != "aibot_send_msg" || body.ChatID != "room" || body.MsgType != "template_card" {
			t.Fatalf("unexpected frame: cmd=%s body=%s", f.Cmd, f.Body)
		}
		hasHelpTab := false
		for _, b := range body.TemplateCard.ButtonList {
			hasHelpTab = hasHelpTab || strings.HasPrefix(b.Key, "nav:/help ")
		}
		if !hasHelpTab {
			t.Fatalf("sent card is not the help card: %s", f.Body)
		}
		ok := 0
		p.handleFrame(wsFrame{Headers: f.Headers, ErrCode: &ok})
	case msg := <-messages:
		t.Fatalf("navigation key was dispatched as a user message: %q", msg.Content)
	case <-time.After(2 * time.Second):
		t.Fatal("navigation click produced no card")
	}
	select {
	case msg := <-messages:
		t.Fatalf("navigation key was also dispatched as a user message: %q", msg.Content)
	default:
	}
}
