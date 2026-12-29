package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestBridgeCardAction_PreservesAuthenticatedActor(t *testing.T) {
	for _, action := range []string{"perm:allow", "askq:choice", "cmd:/help"} {
		t.Run(action, func(t *testing.T) {
			server := NewBridgeServerInsecure(0, "", "/bridge/ws", nil)
			p := server.NewPlatform("test")
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			server.RegisterEngine("test", e, p)
			messages := make(chan *Message, 1)
			p.handler = func(_ Platform, msg *Message) { messages <- msg }
			a := &bridgeAdapter{server: server, platform: "test"}
			raw, err := json.Marshal(map[string]string{"type": "card_action", "session_key": "test:chat:alice", "user_id": "bob", "action": action})
			if err != nil {
				t.Fatal(err)
			}
			a.handleCardAction(raw)
			select {
			case msg := <-messages:
				if msg.UserID != "bob" || msg.SessionKey != "test:chat:alice" || msg.IsPermissionResponse != (action == "perm:allow") {
					t.Fatalf("callback lost the actual clicker: %#v", msg)
				}
			case <-time.After(time.Second):
				t.Fatal("card callback was not dispatched")
			}
		})
	}
}

func TestBridgeCardAction_NavigationUsesExplicitActor(t *testing.T) {
	server := NewBridgeServerInsecure(0, "", "/bridge/ws", nil)
	p := server.NewPlatform("test")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	server.RegisterEngine("test", e, p)
	actor := ""
	p.SetUserAwareCardNavigationHandler(func(_, _, userID string) *Card { actor = userID; return nil })
	a := &bridgeAdapter{server: server, platform: "test"}
	a.handleCardAction(json.RawMessage(`{"type":"card_action","session_key":"test:chat:alice","user_id":"bob","action":"nav:/help"}`))
	if actor != "bob" {
		t.Fatalf("navigation actor = %q, want bob", actor)
	}
}
