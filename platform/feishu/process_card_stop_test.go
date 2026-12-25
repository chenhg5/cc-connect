package feishu

import (
	"context"
	"strings"
	"testing"
	"time"

	callback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func processCardStopEvent(openID, turnID string) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: openID},
			Action: &callback.CallBackAction{
				Name: "process_card_stop",
				Value: map[string]any{
					"action":      "cmd:/stop",
					"session_key": "feishu:oc_test_chat:ou_allowed",
					"turn_id":     turnID,
				},
			},
			Context: &callback.Context{OpenChatID: "oc_test_chat", OpenMessageID: "om_test_message"},
		},
	}
}

// A click on the stop button of an already-finished turn must NOT dispatch
// cmd:/stop (it would kill the next turn on the same session); it just toasts
// that the turn ended.
func TestOnCardAction_StaleProcessCardStopNotDispatched(t *testing.T) {
	ip, msgCh := newAllowFromTestPlatform(t, "ou_allowed")
	resp, err := ip.onCardAction(processCardStopEvent("ou_allowed", "stale-turn"))
	if err != nil {
		t.Fatalf("onCardAction() error = %v", err)
	}
	waitNoMessage(t, msgCh, 200*time.Millisecond, "stale process card stop")
	if resp == nil || resp.Toast == nil || resp.Toast.Content == "" {
		t.Fatalf("stale stop should return an explanatory toast, got %+v", resp)
	}
}

// An active turn's stop button still dispatches /stop, and the card is
// immediately updated to the stopped (disabled-button) appearance.
func TestOnCardAction_ActiveProcessCardStopDispatchesAndDisables(t *testing.T) {
	ip, msgCh := newAllowFromTestPlatform(t, "ou_allowed")
	c := &captureSeams{}
	st := newProcessCardStreamerWithSeams(c.seams())
	if err := st.Start(context.Background(), replyContext{chatID: "oc_test_chat", sessionKey: "feishu:oc_test_chat:ou_allowed"},
		"turn-active", "Codebuddy", "Process messages", testCardLabels()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ip.processCardStreamers.Store("turn-active", st)

	resp, err := ip.onCardAction(processCardStopEvent("ou_allowed", "turn-active"))
	if err != nil {
		t.Fatalf("onCardAction() error = %v", err)
	}
	msg := waitAnyMessage(t, msgCh, time.Second, "active process card stop")
	if msg.Content != "/stop" {
		t.Fatalf("dispatched content = %q, want /stop", msg.Content)
	}
	if msg.ExpectedTurnID != "turn-active" {
		t.Fatalf("dispatched ExpectedTurnID = %q, want turn-active", msg.ExpectedTurnID)
	}
	if resp == nil || resp.Toast == nil || !strings.Contains(strings.ToLower(resp.Toast.Content), "stop") {
		t.Fatalf("stop toast missing/unexpected: %+v", resp)
	}
	if len(c.updated) == 0 || !strings.Contains(c.updated[len(c.updated)-1], `"disabled":true`) {
		t.Fatalf("active stop click did not immediately disable button: %v", c.updated)
	}
}
