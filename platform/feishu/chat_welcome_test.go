package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestChatWelcome_PrivateEntryFiltersAndSends(t *testing.T) {
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "tenant_access_token") {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "welcome-test-token", "expire": 7200})
			return
		}
		if r.URL.Path != "/open-apis/im/v1/messages" {
			t.Errorf("unexpected welcome route: %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["receive_id"] != "oc_private" || !strings.Contains(body["content"].(string), "custom rules") {
			t.Errorf("wrong private recipient/content: %v", body)
		}
		sent.Add(1)
		_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"welcome-message"}}`))
	}))
	defer server.Close()
	platform, err := New(map[string]any{"app_id": "welcome-app", "app_secret": "fake-secret", "domain": server.URL, "allow_from": "ou_alice", "allow_chat": "oc_group_only", "welcome_message": "custom rules"})
	if err != nil {
		t.Fatal(err)
	}
	p := platform.(*interactivePlatform)
	claims := 0
	p.SetChatWelcomeProvider(func(key, actor string) string {
		claims++
		if key != "feishu:oc_private:ou_alice" || actor != "ou_alice" {
			t.Errorf("wrong entry identity: %s / %s", key, actor)
		}
		return "default rules"
	})
	chat, alice, bob := "oc_private", "ou_alice", "ou_bob"
	event := &larkim.P2ChatAccessEventBotP2pChatEnteredV1{Event: &larkim.P2ChatAccessEventBotP2pChatEnteredV1Data{ChatId: &chat, OperatorId: &larkim.UserId{OpenId: &bob}}}
	if err := p.onChatEntered(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	event.Event.OperatorId.OpenId = &alice
	p.groupOnly = true
	if err := p.onChatEntered(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	p.groupOnly = false
	p.welcomeDisabled = true
	if err := p.onChatEntered(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	p.welcomeDisabled = false
	if err := p.onChatEntered(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if claims != 1 || sent.Load() != 1 {
		t.Fatalf("claims=%d sends=%d", claims, sent.Load())
	}
}

var _ core.ChatWelcomeAware = (*Platform)(nil)

func TestChatWelcome_DisabledConfiguration(t *testing.T) {
	p, err := New(map[string]any{"app_id": "welcome-app", "app_secret": "fake-secret", "domain": stubOpenAPIDomain(t), "welcome_enabled": false})
	if err != nil {
		t.Fatal(err)
	}
	if !p.(*interactivePlatform).welcomeDisabled {
		t.Fatal("welcome_enabled=false ignored")
	}
}

func TestChatWelcome_EntryWorkerIsBoundedAndStopped(t *testing.T) {
	platform, err := New(map[string]any{"app_id": "worker-welcome", "app_secret": "fake-secret", "domain": stubOpenAPIDomain(t)})
	if err != nil {
		t.Fatal(err)
	}
	p := platform.(*interactivePlatform)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	p.SetChatWelcomeProvider(func(string, string) string {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return "rules"
	})
	chat, actor := "oc_private", "ou_alice"
	event := &larkim.P2ChatAccessEventBotP2pChatEnteredV1{Event: &larkim.P2ChatAccessEventBotP2pChatEnteredV1Data{ChatId: &chat, OperatorId: &larkim.UserId{OpenId: &actor}}}
	p.queueChatEntered(event)
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("welcome worker not started")
	}
	for i := 0; i < 50; i++ {
		p.queueChatEntered(event)
	}
	if p.welcomeWorkers.Load() > 8 {
		t.Fatal("callback flood queued welcome workers")
	}
	if err := p.Stop(); err != nil {
		t.Error(err)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for p.welcomeWorkers.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if p.welcomeWorkers.Load() != 0 {
		t.Fatal("welcome worker did not stop")
	}
	before := calls.Load()
	p.queueChatEntered(event)
	if calls.Load() != before {
		t.Fatal("stopped adapter started another welcome")
	}
}
