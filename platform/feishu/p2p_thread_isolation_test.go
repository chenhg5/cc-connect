package feishu

import (
	"testing"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestMakeSessionKey_P2PThreadIsolation(t *testing.T) {
	p2p := "p2p"
	group := "group"
	msgTop := &larkim.EventMessage{
		ChatType:  &p2p,
		MessageId: stringPtr("om_top"),
	}
	threadID := "omt_1"
	rootID := "om_root"
	msgReply := &larkim.EventMessage{
		ChatType:  &p2p,
		MessageId: stringPtr("om_reply"),
		ThreadId:  &threadID,
		RootId:    &rootID,
	}
	msgGroup := &larkim.EventMessage{
		ChatType:  &group,
		MessageId: stringPtr("om_grp"),
	}

	defaultP := &Platform{platformName: "feishu", threadIsolation: true}
	if got := defaultP.makeSessionKey(msgTop, "oc_p2p", "ou_1"); got != "feishu:oc_p2p:ou_1" {
		t.Fatalf("default P2P key = %q, want feishu:oc_p2p:ou_1", got)
	}
	if got := defaultP.makeSessionKey(msgReply, "oc_p2p", "ou_1"); got != "feishu:oc_p2p:ou_1" {
		t.Fatalf("default P2P reply key = %q, want feishu:oc_p2p:ou_1", got)
	}

	unifiedP := &Platform{platformName: "feishu", threadIsolation: true, p2pThreadIsolation: true, inboundHookOnly: true}
	if !unifiedP.InboundHookOnly() {
		t.Fatal("InboundHookOnly() = false, want true")
	}
	var asCore core.Platform = unifiedP
	ihp, ok := asCore.(core.InboundHookOnlyPlatform)
	if !ok || !ihp.InboundHookOnly() {
		t.Fatal("Platform did not satisfy core.InboundHookOnlyPlatform")
	}

	if got := unifiedP.makeSessionKey(msgTop, "oc_p2p", "ou_1"); got != "feishu:oc_p2p:root:om_top" {
		t.Fatalf("p2p top-level key = %q, want feishu:oc_p2p:root:om_top", got)
	}
	if !unifiedP.shouldReplyInThread(replyContext{messageID: "om_top", sessionKey: "feishu:oc_p2p:root:om_top"}) {
		t.Fatal("expected shouldReplyInThread=true for isolated P2P top-level message")
	}
	if got := unifiedP.makeSessionKey(msgReply, "oc_p2p", "ou_1"); got != "feishu:oc_p2p:root:om_root" {
		t.Fatalf("p2p thread reply key = %q, want feishu:oc_p2p:root:om_root", got)
	}
	if got := unifiedP.makeSessionKey(msgGroup, "oc_grp", "ou_1"); got != "feishu:oc_grp:root:om_grp" {
		t.Fatalf("group key = %q, want feishu:oc_grp:root:om_grp", got)
	}
}
