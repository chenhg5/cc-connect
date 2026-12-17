package cloudweb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestPlatformHealthLifecycleAndWebSocketState(t *testing.T) {
	tp := newWSTransport("ws://127.0.0.1:1/ws", "t", "cloud_web", "agent-a")
	p := &Platform{
		name:      "cloud_web",
		handler:   func(core.Platform, *core.Message) {},
		tp:        tp,
		replyCtxs: make(map[string]string),
	}

	h := p.PlatformHealth()
	if h.Name != "cloud_web" || h.Connected || !h.Degraded {
		t.Fatalf("expected disconnected ws health, got %+v", h)
	}

	p.notifyUnavailable(errors.New("dial tcp timeout"))
	h = p.PlatformHealth()
	if h.Connected || !h.Degraded || h.DegradedReason != "dial tcp timeout" || h.DegradedSince.IsZero() {
		t.Fatalf("expected degraded health after disconnect, got %+v", h)
	}

	p.notifyReady()
	pollPlat := mustNew(t, map[string]any{
		"token": "t", "transport": "long_poll", "base_url": "http://127.0.0.1",
	})
	pollPlat.handler = func(core.Platform, *core.Message) {}
	pollPlat.notifyReady()
	if ph := pollPlat.PlatformHealth(); !ph.Connected || ph.Degraded {
		t.Fatalf("expected healthy connected long_poll platform, got %+v", ph)
	}

	_ = pollPlat.Stop()
	if ph := pollPlat.PlatformHealth(); ph.Connected {
		t.Fatalf("expected disconnected after Stop(), got %+v", ph)
	}
}

func TestReconstructReplyCtx_StatelessFallback(t *testing.T) {
	p := mustNew(t, map[string]any{
		"token": "t", "transport": "long_poll", "base_url": "http://127.0.0.1",
	})
	p.tp.(*pollTransport).setCaps(capabilitySet([]string{"text", "reconstruct_reply"}))

	for _, key := range []string{"cloud_web:chat-1:user-1", "cloud_web:shared"} {
		rcAny, err := p.ReconstructReplyCtx(key)
		if err != nil {
			t.Fatalf("ReconstructReplyCtx(%q) error = %v", key, err)
		}
		rc, ok := rcAny.(replyContext)
		if !ok || rc.SessionKey != key {
			t.Fatalf("ReconstructReplyCtx(%q) = %#v", key, rcAny)
		}
	}

	for _, bad := range []string{"feishu:oc_1:u1", "cloud_web:", "cloud_web:chat-1:", "invalid"} {
		if _, err := p.ReconstructReplyCtx(bad); err == nil {
			t.Fatalf("expected error for invalid session key %q", bad)
		}
	}
}

func TestSendVideo_NativeAndFileFallbackAndUnsupported(t *testing.T) {
	wires := make(chan map[string]any, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			return
		}
		wires <- msg
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tp := newPollTransport(srv.URL, "t", "cloud_web", "agent-a", "", "", 1000)
	p := &Platform{name: "cloud_web", tp: tp, replyCtxs: make(map[string]string)}
	rc := replyContext{SessionKey: "cloud_web:chat-1:u1", ReplyCtx: "r1"}

	// Native video cap sends type="video".
	tp.setCaps(capabilitySet([]string{"text", capVideo}))
	if err := p.SendVideo(context.Background(), rc, []byte("mp4bytes"), "mp4", ""); err != nil {
		t.Fatalf("SendVideo native error = %v", err)
	}
	w := <-wires
	if w["type"] != "video" || w["file_name"] != "video.mp4" || w["format"] != "mp4" {
		t.Fatalf("unexpected video wire: %#v", w)
	}

	// File fallback sends type="file" with video mime type when capVideo is absent.
	tp.setCaps(capabilitySet([]string{"text", capFile}))
	if err := p.SendVideo(context.Background(), rc, []byte("webmbytes"), ".webm", "clip.webm"); err != nil {
		t.Fatalf("SendVideo fallback error = %v", err)
	}
	w = <-wires
	if w["type"] != "file" || w["file_name"] != "clip.webm" || w["mime_type"] != "video/webm" {
		t.Fatalf("unexpected fallback file wire: %#v", w)
	}

	// Unsupported when neither capVideo nor capFile is present.
	tp.setCaps(capabilitySet([]string{"text"}))
	if err := p.SendVideo(context.Background(), rc, []byte("x"), "mp4", ""); !errors.Is(err, core.ErrNotSupported) {
		t.Fatalf("got %v, want core.ErrNotSupported", err)
	}
}

func TestCardAction_UserAttribution(t *testing.T) {
	p := mustNew(t, map[string]any{
		"token": "t", "transport": "long_poll", "base_url": "http://127.0.0.1",
	})

	var navUser string
	p.SetUserAwareCardNavigationHandler(func(action, sessionKey, userID string) *core.Card {
		navUser = userID
		return nil
	})
	rawNav, _ := json.Marshal(wireCardAction{
		Type: "card_action", SessionKey: "cloud_web:c:u", Action: "nav:/status", UserID: "user-9",
	})
	p.handleCardAction(rawNav)
	if navUser != "user-9" {
		t.Fatalf("nav userID = %q, want user-9", navUser)
	}

	got := make(chan *core.Message, 2)
	p.handler = func(_ core.Platform, m *core.Message) { got <- m }

	rawCmd, _ := json.Marshal(wireCardAction{
		Type: "card_action", SessionKey: "cloud_web:c:u", Action: "cmd:/help", UserID: "user-9", UserName: "Alice",
	})
	p.handleCardAction(rawCmd)
	select {
	case m := <-got:
		if m.UserID != "user-9" || m.UserName != "Alice" || m.Content != "/help" {
			t.Fatalf("unexpected cmd message: %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for cmd dispatch")
	}

	rawPerm, _ := json.Marshal(wireCardAction{
		Type: "card_action", SessionKey: "cloud_web:c:u", Action: "perm:deny", UserID: "user-9", UserName: "Alice",
	})
	p.handleCardAction(rawPerm)
	select {
	case m := <-got:
		if m.UserID != "user-9" || m.UserName != "Alice" || !m.IsPermissionResponse || m.Content != "deny" {
			t.Fatalf("unexpected perm message: %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for perm dispatch")
	}
}

func TestCardAction_AllowFromEnforcement(t *testing.T) {
	p := mustNew(t, map[string]any{
		"token": "t", "transport": "long_poll", "base_url": "http://127.0.0.1", "allow_from": "user-9",
	})

	dispatched := make(chan *core.Message, 4)
	p.handler = func(_ core.Platform, m *core.Message) { dispatched <- m }
	navCalls := make(chan string, 4)
	p.SetUserAwareCardNavigationHandler(func(action, sessionKey, userID string) *core.Card {
		navCalls <- action + "|" + userID
		return nil
	})

	for _, action := range []string{"perm:allow", "askq:0:1", "cmd:/help", "nav:/help", "act:/mode yolo"} {
		for _, uid := range []string{"", "intruder"} {
			raw, _ := json.Marshal(wireCardAction{
				Type: "card_action", SessionKey: "cloud_web:c:u", Action: action, UserID: uid,
			})
			p.handleCardAction(raw)
		}
	}

	select {
	case m := <-dispatched:
		t.Fatalf("expected unauthorized card_action to be blocked, got dispatch %+v", m)
	case nav := <-navCalls:
		t.Fatalf("expected unauthorized card_action to be blocked, got nav %q", nav)
	case <-time.After(60 * time.Millisecond):
	}

	rawAllowed, _ := json.Marshal(wireCardAction{
		Type: "card_action", SessionKey: "cloud_web:c:u", Action: "nav:/status", UserID: "user-9",
	})
	p.handleCardAction(rawAllowed)
	select {
	case nav := <-navCalls:
		if nav != "nav:/status|user-9" {
			t.Fatalf("got nav %q, want nav:/status|user-9", nav)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for allowed nav action")
	}
}

func TestStartFailureResetsHandlerAndMarksDegraded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	badURL := srv.URL
	srv.Close()

	p := mustNew(t, map[string]any{
		"token": "t", "transport": "long_poll", "base_url": badURL,
	})
	if err := p.Start(func(core.Platform, *core.Message) {}); err == nil {
		t.Fatal("expected Start against closed server to fail")
	}
	h := p.PlatformHealth()
	if h.Connected || !h.Degraded || h.DegradedReason == "" || h.DegradedSince.IsZero() {
		t.Fatalf("expected degraded health after Start failure, got %+v", h)
	}
}
