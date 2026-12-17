package feishu

import "testing"

func TestNormalizeFeishuChatType(t *testing.T) {
	cases := map[string]string{
		"group":    "group",
		"topic":    "group",
		"p2p":      "direct",
		"direct":   "direct",
		"private":  "direct",
		"":         "",
		"unknown":  "",
		"  GROUP ": "group",
	}
	for raw, want := range cases {
		if got := normalizeFeishuChatType(raw); got != want {
			t.Errorf("normalizeFeishuChatType(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestResolveChatTypeUsesCache(t *testing.T) {
	p := &Platform{}
	if got := p.resolveChatType(""); got != "" {
		t.Fatalf("resolveChatType(\"\") = %q, want empty", got)
	}
	p.chatTypeCache.Store("oc_cached", "group")
	if got := p.resolveChatType("oc_cached"); got != "group" {
		t.Fatalf("resolveChatType(cached) = %q, want group", got)
	}
}
