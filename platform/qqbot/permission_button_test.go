package qqbot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestExcludedGroupMemberCannotAnswerPermissionButton(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	origClient, origAPI := core.HTTPClient, apiBaseProduction
	core.HTTPClient, apiBaseProduction = server.Client(), server.URL
	t.Cleanup(func() { core.HTTPClient, apiBaseProduction = origClient, origAPI })

	p := &Platform{allowFrom: "allowed-user", token: "test-token", tokenExpiry: time.Now().Add(time.Hour)}
	var forwarded *core.Message
	p.handler = func(_ core.Platform, msg *core.Message) { forwarded = msg }
	payload, _ := json.Marshal(map[string]any{
		"id": "interaction-1", "group_openid": "group-1", "group_member_openid": "excluded-user",
		"chat_type": 1,
		"data":      map[string]any{"resolved": map[string]any{"button_data": "perm:allow:qqbot:group-1:allowed-user"}},
	})
	p.handleInteractionCreate(payload)
	if forwarded != nil {
		t.Fatalf("excluded group member was forwarded as a permission response: user=%q content=%q session=%q", forwarded.UserID, forwarded.Content, forwarded.SessionKey)
	}
}
