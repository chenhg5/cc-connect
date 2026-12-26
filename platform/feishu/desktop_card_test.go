package feishu

import (
	"context"
	"encoding/json"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func TestDesktopCardCallbackUsesAuthenticatedContext(t *testing.T) {
	p := &interactivePlatform{Platform: &Platform{platformName: "feishu", allowFrom: "ou_a", desktopOwner: "ou_a"}}
	patched := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "token"})
			return
		}
		patched <- r.Method + " " + r.URL.Path
		writeJSON(t, w, map[string]any{"code": 0})
	}))
	defer srv.Close()
	p.client = lark.NewClient("cli_testing", "test", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))
	clicks := make(chan core.DesktopClick, 4)
	p.SetDesktopCardHandler(func(c core.DesktopClick) *core.Card { clicks <- c; return core.NewCard().Markdown("ok").Build() })
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Operator: &callback.Operator{OpenID: "ou_a"},
		Action:   &callback.CallBackAction{Value: map[string]any{"action": "pc:token", "session_key": "forged"}, FormValue: map[string]any{"query": "project"}},
		Context:  &callback.Context{OpenChatID: "oc_private", OpenMessageID: "om_1"},
	}}
	resp, err := p.onCardAction(event)
	if err != nil || resp == nil || resp.Toast == nil || len(clicks) != 1 {
		t.Fatalf("failed to receive callback: %v", err)
	}
	if c := <-clicks; c.Actor != "ou_a" || c.Ref.ChatID != "oc_private" || c.Ref.MessageID != "om_1" || c.Token != "token" || c.Query != "project" {
		t.Fatal(c)
	}
	select {
	case path := <-patched:
		if path != "PATCH /open-apis/im/v1/messages/om_1" {
			t.Fatal(path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing card patch")
	}
	p.SetDesktopCardHandler(func(core.DesktopClick) *core.Card { return nil })
	if stale, err := p.onCardAction(event); err != nil || stale == nil || stale.Toast == nil || stale.Toast.Type != "warning" {
		t.Fatal("silent stale callback")
	}
	event.Event.Operator.OpenID = "ou_b"
	if resp, err := p.onCardAction(event); resp != nil || err != nil {
		t.Fatal("allowed wrong actor")
	}
	event.Event.Operator.OpenID = "ou_a"
	event.Event.Context = nil
	if resp, err := p.onCardAction(event); resp == nil || resp.Toast == nil || err != nil || len(clicks) > 0 {
		t.Fatal("allowed missing context")
	}
}

func TestDesktopCardsUsePrivatePlainTextAndSearchForm(t *testing.T) {
	button := core.PrimaryBtn("Search", "pc:search")
	button.Extra = map[string]string{"input": "search"}
	card := core.NewCard().ListItem("sample", "details", "pc:detail").Markdown("<at id=all></at>").Buttons(button).Build()
	rendered := renderDesktopCard(card)
	if rendered["config"].(map[string]any)["enable_forward"] != false {
		t.Fatal("forwarding enabled")
	}
	elements := rendered["elements"].([]map[string]any)
	if elements[1]["tag"] != "action" || elements[2]["text"].(map[string]any)["tag"] != "plain_text" || elements[3]["tag"] != "form" {
		t.Fatal(elements)
	}
}

func TestDesktopMenuCardRecordsActualDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "token"})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.URL.Query().Get("receive_id_type") != "open_id" || body["receive_id"] != "ou_a" || body["msg_type"] != "interactive" || body["uuid"] == nil {
			t.Error("incorrect destination or card type")
		}
		writeJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"chat_id": "oc_real", "message_id": "om_actual"}})
	}))
	defer srv.Close()
	p := &interactivePlatform{Platform: &Platform{platformName: "feishu", desktopOwner: "ou_a", allowFrom: "ou_a", client: lark.NewClient("cli_desktop_test", "test", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))}}
	rc := replyContext{chatID: "ou_a", sessionKey: "feishu:ou_a:ou_a", receiveIDType: "open_id", desktopPrivate: true}
	card := core.NewCard().Title("Desktop", "blue").Markdown("tasks").Build()
	ref, err := p.SendDesktopCard(context.Background(), rc, card)
	if err != nil || ref.ChatID != "oc_real" || ref.MessageID != "om_actual" {
		t.Fatalf("receipt: %v %v", ref, err)
	}
	rc.desktopPrivate = false
	if _, err := p.SendDesktopCard(context.Background(), rc, card); err == nil {
		t.Fatal("no private context")
	}
}

func TestDesktopMobileFlatButtons(t *testing.T) {
	c := core.NewCard().ButtonsEqual(core.DefaultBtn("All", "pc:a")).ListItem("title", "details", "pc:b").Buttons(core.PrimaryBtn("enter", "pc:c")).Build()
	for _, private := range []bool{false, true} {
		elements := renderCardLayout(c, "", private, true)["elements"].([]map[string]any)
		for _, row := range elements {
			if row["tag"] == "column_set" {
				t.Fatal("nested callbacks")
			}
		}
		if private && len(elements[2]["actions"].([]map[string]any)) != 2 {
			t.Fatal("missing inline actions")
		}
	}
}
