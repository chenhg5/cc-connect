package core

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type imageRecordingSession struct {
	mu          sync.Mutex
	sentPrompts []string
	sentImages  [][]ImageAttachment
	events      chan Event
	result      string
}

func newImageRecordingSession(result string) *imageRecordingSession {
	return &imageRecordingSession{
		events: make(chan Event, 4),
		result: result,
	}
}

func (s *imageRecordingSession) Send(prompt string, _ string, images []ImageAttachment, _ []FileAttachment) error {
	s.mu.Lock()
	s.sentPrompts = append(s.sentPrompts, prompt)
	cp := append([]ImageAttachment(nil), images...)
	s.sentImages = append(s.sentImages, cp)
	s.mu.Unlock()
	s.events <- Event{Type: EventResult, Content: s.result, Done: true}
	return nil
}

func (s *imageRecordingSession) RespondPermission(_ string, _ PermissionResult) error { return nil }
func (s *imageRecordingSession) Events() <-chan Event                                 { return s.events }
func (s *imageRecordingSession) CurrentSessionID() string                             { return "img-rec-session" }
func (s *imageRecordingSession) Alive() bool                                          { return true }
func (s *imageRecordingSession) Close() error                                         { return nil }

func (s *imageRecordingSession) counts() (prompts []string, images [][]ImageAttachment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sentPrompts...), append([][]ImageAttachment(nil), s.sentImages...)
}

func TestProcessMessage_SlashCommandWithImages_ExecutesCommand(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newImageRecordingSession("agent should not run")
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()

	e.ReceiveMessage(p, &Message{
		SessionKey:   "test:ch1:u1",
		Platform:     "test",
		UserID:       "u1",
		UserName:     "user",
		Content:      "/list",
		ExtraContent: "[quoted message]",
		Images:       []ImageAttachment{{MimeType: "image/png", Data: []byte("png-bytes")}},
		ReplyCtx:     "ctx",
	})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) == 0 {
		t.Fatal("expected /list to reply to platform, got no messages")
	}
	for _, msg := range sent {
		if strings.Contains(msg, "agent should not run") {
			t.Fatalf("/list fell through to agent: %v", sent)
		}
	}
	prompts, _ := sess.counts()
	if len(prompts) != 0 {
		t.Fatalf("expected agent not to be called for /list with images, got prompts: %v", prompts)
	}
}

func TestProcessMessage_UnknownSlashCommandWithImages_FallsThroughSilently(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newImageRecordingSession("agent handled it")
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:ch1:u1",
		Platform:   "test",
		UserID:     "u1",
		UserName:   "user",
		Content:    "/notacommand check this image",
		Images:     []ImageAttachment{{MimeType: "image/png", Data: []byte("png-bytes")}},
		ReplyCtx:   "ctx",
	})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) == 0 {
		t.Fatal("expected agent response on platform, got none")
	}
	unknownNoticePrefix := strings.Split(e.i18n.T(MsgUnknownCommand), "%s")[0]
	for _, msg := range sent {
		if unknownNoticePrefix != "" && strings.Contains(msg, unknownNoticePrefix) {
			t.Fatalf("expected unknown command notice to be skipped when images are attached, got: %v", sent)
		}
	}
	if !strings.Contains(strings.Join(sent, "\n"), "agent handled it") {
		t.Fatalf("expected agent response in platform output, got: %v", sent)
	}
	prompts, images := sess.counts()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "/notacommand check this image") {
		t.Fatalf("expected agent to receive prompt, got: %v", prompts)
	}
	if len(images) != 1 || len(images[0]) != 1 {
		t.Fatalf("expected agent to receive 1 image, got: %v", images)
	}
}

func TestProcessMessage_UnknownSlashCommandWithoutImages_SendsNoticeAndFallsThrough(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newImageRecordingSession("agent handled it")
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:ch1:u1",
		Platform:   "test",
		UserID:     "u1",
		UserName:   "user",
		Content:    "/notacommand",
		ReplyCtx:   "ctx",
	})

	sent := waitForPlatformSend(p, 2, 2*time.Second)
	joined := strings.Join(sent, "\n")
	if !strings.Contains(joined, "/notacommand") {
		t.Fatalf("expected unknown command notice without attachments, got: %v", sent)
	}
	if !strings.Contains(joined, "agent handled it") {
		t.Fatalf("expected agent response after notice, got: %v", sent)
	}
}

func TestProcessMessage_ShellShortcutWithImages_ExecutesShell(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newImageRecordingSession("agent should not run")
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	e.SetAdminFrom("u1")
	defer func() { _ = e.Stop() }()

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:ch1:u1",
		Platform:   "test",
		UserID:     "u1",
		UserName:   "user",
		Content:    "!echo hello-from-shell",
		Images:     []ImageAttachment{{MimeType: "image/png", Data: []byte("png-bytes")}},
		ReplyCtx:   "ctx",
	})

	deadline := time.After(3 * time.Second)
	for !strings.Contains(strings.Join(p.getSent(), "\n"), "hello-from-shell") {
		select {
		case <-deadline:
			t.Fatalf("expected shell command output containing hello-from-shell, got: %v", p.getSent())
		case <-time.After(10 * time.Millisecond):
		}
	}
	prompts, _ := sess.counts()
	if len(prompts) != 0 {
		t.Fatalf("expected agent not to be called for ! shell command with images, got prompts: %v", prompts)
	}
}

func TestProcessMessage_MultiWorkspaceCommandWithImages_ExecutesWorkspaceCommand(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newImageRecordingSession("agent should not run")
	e := NewEngine("test", &resultAgent{session: sess}, []Platform{p}, "", LangEnglish)
	defer func() { _ = e.Stop() }()

	baseDir := t.TempDir()
	e.SetMultiWorkspace(baseDir, filepath.Join(t.TempDir(), "bindings.json"))

	e.ReceiveMessage(p, &Message{
		SessionKey: "test:ch1:u1",
		Platform:   "test",
		UserID:     "u1",
		UserName:   "user",
		Content:    "/workspace",
		Images:     []ImageAttachment{{MimeType: "image/png", Data: []byte("png-bytes")}},
		ReplyCtx:   "ctx",
	})

	sent := waitForPlatformSend(p, 1, 2*time.Second)
	if len(sent) == 0 {
		t.Fatal("expected /workspace to reply to platform, got none")
	}
	prompts, _ := sess.counts()
	if len(prompts) != 0 {
		t.Fatalf("expected agent not to be called for /workspace with images, got prompts: %v", prompts)
	}
}
