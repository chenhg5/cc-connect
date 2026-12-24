package core

import (
	"strings"
	"sync"
	"testing"
	"time"
)

type metaRecordingSession struct {
	*resultAgentSession
	mu         sync.Mutex
	metas      []PromptMeta
	messageIDs []string
}

func (s *metaRecordingSession) SendWithMeta(prompt, messageID string, images []ImageAttachment, files []FileAttachment, meta PromptMeta) error {
	s.mu.Lock()
	s.metas = append(s.metas, meta)
	s.messageIDs = append(s.messageIDs, messageID)
	s.mu.Unlock()
	return s.resultAgentSession.Send(prompt, messageID, images, files)
}

func (s *metaRecordingSession) waitMeta(t *testing.T, timeout time.Duration) PromptMeta {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if len(s.metas) > 0 {
			m := s.metas[0]
			s.mu.Unlock()
			return m
		}
		s.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("SendWithMeta was not called")
	return PromptMeta{}
}

func (s *metaRecordingSession) waitPrompts(t *testing.T, n int, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		got := len(s.resultAgentSession.sentPrompts)
		s.mu.Unlock()
		if got >= n {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.resultAgentSession.sentPrompts...)
}

func TestEngineDeliversStructuredSenderMetaToPromptMetaSender(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	sess := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer e.Stop()

	e.ReceiveMessage(p, &Message{
		SessionKey: "feishu:oc_chat:ou_user",
		Platform:   "feishu",
		MessageID:  "om_9",
		UserID:     "ou_user",
		UnionID:    "on_union",
		UserName:   "Alice",
		ChatID:     "oc_chat",
		ThreadID:   "omt_topic",
		RootID:     "om_root",
		Mentions: []MentionInfo{
			{ID: "ou_m", UnionID: "on_m", Name: "Bob"},
		},
		Content:    "hello",
		ReplyCtx:   "ctx",
		ChannelKey: "oc_chat",
	})

	meta := sess.waitMeta(t, 2*time.Second)
	if !meta.HasSender() {
		t.Fatalf("meta missing sender: %+v", meta)
	}
	s := meta.Sender
	if s.Platform != "feishu" || s.SenderID != "ou_user" || s.UnionID != "on_union" || s.SenderName != "Alice" {
		t.Fatalf("unexpected identity fields: %+v", s)
	}
	if s.ChatID != "oc_chat" || s.ThreadID != "omt_topic" || s.RootID != "om_root" || s.MessageID != "om_9" {
		t.Fatalf("unexpected context fields: %+v", s)
	}
	if len(s.Mentions) != 1 || s.Mentions[0].UnionID != "on_m" || s.Mentions[0].ID != "ou_m" || s.Mentions[0].Name != "Bob" {
		t.Fatalf("unexpected mentions: %+v", s.Mentions)
	}
}

func TestEngineDoesNotEmitPromptTextEnvelopeWithoutInjectSender(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	sess := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer e.Stop()

	e.ReceiveMessage(p, &Message{
		SessionKey: "feishu:oc_chat:ou_user", Platform: "feishu", MessageID: "om_1",
		UserID: "ou_user", UnionID: "on_union", Content: "hi", ReplyCtx: "ctx",
	})
	prompts := sess.waitPrompts(t, 1, 2*time.Second)
	if len(prompts) == 0 || prompts[0] != "hi" {
		t.Fatalf("prompt = %q, want bare %q", prompts, "hi")
	}
}

func TestCommandPolicyPassthroughWinsOverDisabledAndBuiltin(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	sess := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	e.SetDisabledCommands([]string{"status"})
	e.SetCommandPolicy([]string{"status"}, "", nil)

	e.ReceiveMessage(p, &Message{
		SessionKey: "plain:chat:user", Platform: "plain", MessageID: "m1",
		UserID: "user", Content: "/status", ReplyCtx: "ctx",
	})

	prompts := sess.waitPrompts(t, 1, 2*time.Second)
	if len(prompts) != 1 || prompts[0] != "/status" {
		t.Fatalf("passthrough prompt = %q, want /status", prompts)
	}
	for _, text := range p.getSent() {
		if text != "ok" {
			t.Fatalf("passthrough must not reply with builtin/disabled text, got %q", p.getSent())
		}
	}
}

func TestCommandPolicyNamespaceStripsPrefix(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	sess := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	e.SetCommandPolicy(nil, "agent", nil)

	e.ReceiveMessage(p, &Message{
		SessionKey: "plain:chat:user", Platform: "plain", MessageID: "m2",
		UserID: "user", Content: "/agent/switch proj-a --fast", ReplyCtx: "ctx",
	})

	prompts := sess.waitPrompts(t, 1, 2*time.Second)
	if len(prompts) != 1 || prompts[0] != "/switch proj-a --fast" {
		t.Fatalf("namespace prompt = %q, want /switch proj-a --fast", prompts)
	}
	for _, text := range p.getSent() {
		if text != "ok" {
			t.Fatalf("namespace forward must not emit extra reply, got %q", p.getSent())
		}
	}
}

func TestCommandPolicyUnknownCommandNoticeToggle(t *testing.T) {
	// Default (nil) keeps the legacy notice.
	p := &stubPlatformEngine{n: "plain"}
	sess := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	e.SetCommandPolicy(nil, "", nil)
	e.ReceiveMessage(p, &Message{
		SessionKey: "plain:chat:user", Platform: "plain", MessageID: "m3",
		UserID: "user", Content: "/nope arg", ReplyCtx: "ctx",
	})
	prompts := sess.waitPrompts(t, 1, 2*time.Second)
	if len(prompts) != 1 || prompts[0] != "/nope arg" {
		t.Fatalf("unknown command prompt = %q", prompts)
	}
	sent := waitForPlatformSend(p, 2, 2*time.Second)
	foundNotice := false
	for _, text := range sent {
		if strings.Contains(text, "/nope") {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Fatalf("expected legacy unknown-command notice, got %q", sent)
	}

	// Disabled notice still forwards the command to the agent without noise.
	p2 := &stubPlatformEngine{n: "plain"}
	sess2 := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e2 := NewEngine("test", &resultAgent{session: sess2}, []Platform{p2}, "", LangEnglish)
	defer e2.Stop()
	off := false
	e2.SetCommandPolicy(nil, "", &off)
	e2.ReceiveMessage(p2, &Message{
		SessionKey: "plain:chat:user", Platform: "plain", MessageID: "m4",
		UserID: "user", Content: "/nope arg", ReplyCtx: "ctx",
	})
	prompts2 := sess2.waitPrompts(t, 1, 2*time.Second)
	if len(prompts2) != 1 || prompts2[0] != "/nope arg" {
		t.Fatalf("unknown command prompt = %q", prompts2)
	}
	for _, text := range p2.getSent() {
		if strings.Contains(text, "/nope") {
			t.Fatalf("unknown_command_notice=false must suppress notice, got %q", p2.getSent())
		}
	}
}

func TestCustomCommandPromptTemplateMapsToNamespacedCommand(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	sess := &metaRecordingSession{resultAgentSession: newResultAgentSession("ok")}
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	// A custom command with a prompt template disambiguates a colliding name:
	// "/pstatus beta" forwards "/status beta" to the agent without touching
	// cc-connect's builtin /status.
	e.AddCommand("pstatus", "project status", "/status {{args}}", "", "", "config")

	e.ReceiveMessage(p, &Message{
		SessionKey: "plain:chat:user", Platform: "plain", MessageID: "m5",
		UserID: "user", Content: "/pstatus beta", ReplyCtx: "ctx",
	})
	prompts := sess.waitPrompts(t, 1, 2*time.Second)
	if len(prompts) != 1 || prompts[0] != "/status beta" {
		t.Fatalf("custom command prompt = %q, want /status beta", prompts)
	}
}

func TestSenderMetaFallsBackToSessionKeyChannel(t *testing.T) {
	m := &Message{SessionKey: "feishu:oc_chat:ou_user", Platform: "feishu", UserID: "ou_user"}
	meta := m.SenderMeta()
	if meta.ChatID != "oc_chat" {
		t.Fatalf("ChatID = %q, want oc_chat", meta.ChatID)
	}
	if !(PromptMeta{Sender: meta}).HasSender() {
		t.Fatalf("HasSender should be true for platform+sender_id")
	}
	if (PromptMeta{Sender: SenderMeta{Platform: "feishu"}}).HasSender() {
		t.Fatal("HasSender should be false without sender_id/union_id")
	}
}
