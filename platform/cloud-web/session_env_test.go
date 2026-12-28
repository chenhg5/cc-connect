package cloudweb

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestBuildRegisterPayload_AdvertisesSessionEnvCapability(t *testing.T) {
	reg := buildRegisterPayload("cloud_web", "agent-a", "websocket")
	if reg.Metadata[capSessionEnv] != true {
		t.Fatalf("register metadata missing %s=true: %#v", capSessionEnv, reg.Metadata)
	}
}

func TestCloudWebInboundMessage_SessionEnvSanitizedForwarding(t *testing.T) {
	p := &Platform{
		name:      "cloud_web",
		allowFrom: "*",
		replyCtxs: make(map[string]string),
	}
	var got *core.Message
	p.handler = func(_ core.Platform, msg *core.Message) {
		got = msg
	}

	raw, err := json.Marshal(wireInboundMessage{
		Type:       "message",
		MsgID:      "msg-env-1",
		SessionKey: "cloud_web:chat-1:user-1",
		UserID:     "user-1",
		Content:    "hello",
		ReplyCtx:   "rctx-1",
		SessionEnv: map[string]string{
			"CLAUDE_CONFIG_DIR":                   "/tmp/harnesses/claude/h1/",
			"CODEX_HOME":                          "/tmp/harnesses/codex/h1",
			"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": "true",
			"PATH":                                "/tmp/hijack",
			"LD_PRELOAD":                          "/tmp/evil.so",
			"PI_CODING_AGENT_DIR":                 "relative/pi",
			"AGY_GEMINI_DIR":                      "/tmp/bad\x00path",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.handleWire(raw)

	if got == nil {
		t.Fatal("expected Platform handler to receive message")
	}
	want := map[string]string{
		"CLAUDE_CONFIG_DIR":                   "/tmp/harnesses/claude/h1",
		"CODEX_HOME":                          "/tmp/harnesses/codex/h1",
		"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": "true",
	}
	if !reflect.DeepEqual(got.SessionEnv, want) {
		t.Fatalf("core.Message.SessionEnv = %#v, want %#v", got.SessionEnv, want)
	}
}
