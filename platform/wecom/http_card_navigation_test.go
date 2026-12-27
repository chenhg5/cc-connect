package wecom

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Regression test: in HTTP callback mode, clicking a navigation button such as
// "back" on the /status card forwarded "nav:/help" to the agent as a prompt
// instead of sending the help card.
func TestHTTPCallback_NavigationButtonSendsCard(t *testing.T) {
	type sentMessage struct {
		ToUser       string `json:"touser"`
		MsgType      string `json:"msgtype"`
		TemplateCard struct {
			ButtonList []struct {
				Key string `json:"key"`
			} `json:"button_list"`
		} `json:"template_card"`
	}
	sent := make(chan sentMessage, 4)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/message/send") {
			var m sentMessage
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				t.Error(err)
			}
			sent <- m
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"errcode":0,"access_token":"test","expires_in":7200}`)
	}))
	defer api.Close()

	created, err := New(map[string]any{
		"corp_id": "corp", "corp_secret": "secret", "agent_id": "1001",
		"callback_token": "cb-token", "callback_aes_key": strings.Repeat("A", 43),
		"allow_from": "alice", "api_base_url": api.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.userNameCache.Store("alice", "Alice")
	messages := make(chan *core.Message, 4)
	p.handler = func(_ core.Platform, msg *core.Message) { messages <- msg }
	engine := core.NewEngine("nav-project", &welcomeWireAgent{}, []core.Platform{p}, "", core.LangEnglish)
	defer func() { _ = engine.Stop() }()
	engine.OnPlatformReady(p)

	click := func(user, key string) {
		t.Helper()
		event := "<Event>template_card_event</Event><EventKey>" + key + "</EventKey><TaskId>task-1</TaskId><ResponseCode>response-1</ResponseCode>"
		req, sig := strictHTTPCallback(t, p, 1, time.Now().Unix(), user, "event", event)
		rec := httptest.NewRecorder()
		p.handleMessage(rec, req, sig, "100", "nonce")
		if rec.Code != http.StatusOK {
			t.Fatalf("callback status=%d", rec.Code)
		}
	}

	click("mallory", "nav:/help")
	select {
	case m := <-sent:
		t.Fatalf("click outside allow_from was answered: %+v", m)
	case msg := <-messages:
		t.Fatalf("click outside allow_from was dispatched: %+v", msg)
	case <-time.After(100 * time.Millisecond):
	}

	click("alice", "nav:/help")
	select {
	case m := <-sent:
		if m.ToUser != "alice" || m.MsgType != "template_card" {
			t.Fatalf("unexpected message: %+v", m)
		}
		hasHelpTab := false
		for _, b := range m.TemplateCard.ButtonList {
			hasHelpTab = hasHelpTab || strings.HasPrefix(b.Key, "nav:/help ")
		}
		if !hasHelpTab {
			t.Fatalf("sent card is not the help card: %+v", m)
		}
	case msg := <-messages:
		t.Fatalf("navigation key was dispatched as a user message: %q", msg.Content)
	case <-time.After(2 * time.Second):
		t.Fatal("navigation click produced no card")
	}

	// Permission buttons keep their existing route.
	click("alice", "perm:allow")
	select {
	case msg := <-messages:
		if msg.Content != "allow" || !msg.IsPermissionResponse {
			t.Fatalf("permission click = (%q, %v)", msg.Content, msg.IsPermissionResponse)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("permission click was not dispatched")
	}
}
