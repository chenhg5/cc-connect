package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type inboundHookOnlyStubPlatform struct {
	stubPlatformEngine
	hookOnly bool
}

func (p *inboundHookOnlyStubPlatform) InboundHookOnly() bool { return p.hookOnly }

func TestHandleMessage_InboundHookOnlyStopsAfterHook(t *testing.T) {
	p := &inboundHookOnlyStubPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "feishu"},
		hookOnly:           true,
	}
	e := NewEngine("p", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()

	outFile := filepath.Join(t.TempDir(), "hook.out")
	asyncFalse := false
	e.hooks = NewHookManager("p", []HookConfig{{
		Event:   string(HookEventMessageReceived),
		Type:    "command",
		Command: "printf '%s|%s' \"$CC_HOOK_SESSION_KEY\" \"$CC_HOOK_CONTENT\" > " + outFile,
		Async:   &asyncFalse,
	}}, "sh", "-c", "")

	msg := &Message{
		SessionKey: "feishu:oc_p2p:root:om_1",
		Platform:   "feishu",
		MessageID:  "om_1",
		UserID:     "ou_1",
		UserName:   "Alice",
		Content:    "hello hook only",
		ReplyCtx:   "ctx",
	}
	e.handleMessage(p, msg)

	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("expected synchronous message.received hook output: %v", err)
	}
	if got := string(data); !strings.Contains(got, msg.SessionKey) || !strings.Contains(got, msg.Content) {
		t.Fatalf("unexpected hook output: %q", got)
	}
	if n := len(p.getSent()); n != 0 {
		t.Fatalf("platform sent count = %d, want 0", n)
	}
	if s := e.sessions.GetOrCreateActive(msg.SessionKey); s.HistoryLen() != 0 {
		t.Fatalf("session history len = %d, want 0", s.HistoryLen())
	}
}

func TestInboundHookOnlyWrappedPlatform(t *testing.T) {
	base := &inboundHookOnlyStubPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "feishu"},
		hookOnly:           true,
	}
	wrapped := struct{ *inboundHookOnlyStubPlatform }{base}
	var asCore Platform = wrapped
	ihp, ok := asCore.(InboundHookOnlyPlatform)
	if !ok || !ihp.InboundHookOnly() {
		t.Fatal("wrapped platform did not satisfy InboundHookOnlyPlatform")
	}
	if _, ok := any(struct{}{}).(InboundHookOnlyPlatform); ok {
		t.Fatal("unexpected InboundHookOnlyPlatform match")
	}
}
