package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

type desktopLifecycleAgent struct{ cardClickerAgent }

func (*desktopLifecycleAgent) DesktopSessions(context.Context, bool) ([]core.DesktopSession, error) {
	var list []core.DesktopSession
	for i := 1; i <= 6; i++ {
		list = append(list, core.DesktopSession{ID: fmt.Sprintf("task-%d", i), Title: fmt.Sprintf("Project %d", i)})
	}
	return list, nil
}
func (*desktopLifecycleAgent) DesktopRead(_ context.Context, id string, _ bool, _ int) (core.DesktopTurn, error) {
	return core.DesktopTurn{ID: "turn", Answer: "Answer for " + id}, nil
}
func (*desktopLifecycleAgent) DesktopSteer(context.Context, string, string, string, []core.ImageAttachment) error {
	return errors.New("unexpected steer")
}
func (*desktopLifecycleAgent) DesktopInterrupt(context.Context, string, string) error {
	return errors.New("unexpected interrupt")
}

type desktopDelivery struct{ method, path, content string }

func desktopTestAPI(t *testing.T) (string, <-chan desktopDelivery) {
	t.Helper()
	sent := make(chan desktopDelivery, 6)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "token"})
			return
		}
		var body struct{ Content string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		sent <- desktopDelivery{r.Method, r.URL.Path, body.Content}
		writeJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"chat_id": "oc_dm", "message_id": "om_panel"}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, sent
}

func desktopTestButton(t *testing.T, content, label string) map[string]any {
	t.Helper()
	var card struct {
		Elements []struct {
			Actions []struct {
				Text  struct{ Content string }
				Value map[string]any
			}
		}
	}
	if err := json.Unmarshal([]byte(content), &card); err != nil {
		t.Fatal(err)
	}
	for _, row := range card.Elements {
		for _, btn := range row.Actions {
			if btn.Text.Content == label {
				return btn.Value
			}
		}
	}
	t.Fatalf("missing button %q", label)
	return nil
}

// Drive readiness through the shared socket group, just like the running bot.
// Registering the card handler directly hides a mismatch between the adapter
// used for initialization and the one the engine sees on incoming messages.
func TestDesktopCardNextPageAfterWebSocketReadyAndReconnect(t *testing.T) {
	url, sent := desktopTestAPI(t)
	platform, err := newPlatform("feishu", url, map[string]any{"app_id": "cli_desktop_lifecycle", "app_secret": "test", "domain": url, "enable_feishu_card": true, "allow_from": "ou_owner", "desktop_owner": "ou_owner"})
	if err != nil {
		t.Fatal(err)
	}
	p := platform.(*interactivePlatform)
	e := core.NewEngine("desktop", &desktopLifecycleAgent{}, []core.Platform{platform}, t.TempDir()+"/s.json", core.LangEnglish)
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	p.SetLifecycleHandler(e)
	group := sharedWSGroup{platforms: []*Platform{p.Platform}}
	group.setLifecycle(true, nil)
	const key = "feishu:oc_dm:ou_owner"
	rc := replyContext{chatID: "oc_dm", sessionKey: key, desktopPrivate: true}
	e.ReceiveMessage(p.dispatchPlatform(), &core.Message{SessionKey: key, Platform: p.Name(), UserID: "ou_owner", Content: "/pc", ReplyCtx: rc})
	receive := func(method, expected string) string {
		t.Helper()
		select {
		case got := <-sent:
			if got.method != method || !strings.Contains(got.content, expected) || (method == "PATCH" && got.path != "/open-apis/im/v1/messages/om_panel") {
				t.Fatalf("unexpected %s %s: %s", got.method, got.path, got.content)
			}
			return got.content
		case <-time.After(3 * time.Second):
			t.Fatalf("missing %s", method)
		}
		return ""
	}
	press := func(card string, label core.MsgKey) {
		t.Helper()
		value := desktopTestButton(t, card, core.NewI18n(core.LangEnglish).T(label))
		resp, err := p.onCardAction(&callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_owner"}, Context: &callback.Context{OpenChatID: "oc_dm", OpenMessageID: "om_panel"},
			Action: &callback.CallBackAction{Value: value},
		}})
		if err != nil || resp == nil || resp.Toast == nil {
			t.Fatalf("missing callback response: %v", err)
		}
		if resp.Toast.Type != "info" {
			t.Fatalf("fresh card rejected: %s", resp.Toast.Content)
		}
	}
	press(receive("POST", "Project 1"), core.MsgCardNext)
	page := receive("PATCH", "Project 6")
	group.setLifecycle(false, errors.New("disconnected"))
	group.setLifecycle(true, nil)
	press(page, core.MsgBgDetailsButton)
	receive("PATCH", "Answer for task-6")
}
