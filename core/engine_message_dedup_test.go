package core

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEngineMessageIDDedupDropsRetransmission(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDedupConfig(true, time.Minute)
	msg := &Message{Platform: "test", SessionKey: "test:user", UserID: "user", MessageID: "delivery-1", Content: "/help", ReplyCtx: "ctx"}
	e.handleMessage(p, msg)
	first := len(p.getSent())
	if first == 0 {
		t.Fatal("first delivery produced no reply")
	}
	e.handleMessage(p, msg)
	if got := len(p.getSent()); got != first {
		t.Fatalf("retransmission produced %d replies; want %d", got, first)
	}
}

func TestEngineMessageIDDedupScopedToSession(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDedupConfig(true, time.Minute)
	for _, session := range []string{"test:user-a", "test:user-b"} {
		e.handleMessage(p, &Message{Platform: "test", SessionKey: session, UserID: session, MessageID: "same-id", Content: "/help", ReplyCtx: "ctx"})
	}
	if got := len(p.getSent()); got != 2 {
		t.Fatalf("different sessions produced %d replies; want 2", got)
	}
}

func TestEngineMessageIDDedupCanDisable(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDedupConfig(false, time.Minute)
	msg := &Message{Platform: "test", SessionKey: "test:user", UserID: "user", MessageID: "delivery-1", Content: "/help", ReplyCtx: "ctx"}
	e.handleMessage(p, msg)
	e.handleMessage(p, msg)
	if got := len(p.getSent()); got != 2 {
		t.Fatalf("disabled dedup produced %d replies; want 2", got)
	}
}

func TestEngineMessageIDDedupSkipsEmptyID(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDedupConfig(true, time.Minute)
	msg := &Message{Platform: "test", SessionKey: "test:user", UserID: "user", Content: "/help", ReplyCtx: "ctx"}
	e.handleMessage(p, msg)
	e.handleMessage(p, msg)
	if got := len(p.getSent()); got != 2 {
		t.Fatalf("empty ID produced %d replies; want 2", got)
	}
}

type fixedTranscriber struct{ text string }

func (f fixedTranscriber) Transcribe(context.Context, []byte, string, string) (string, error) {
	return f.text, nil
}

// The transcribed voice message is re-dispatched with the same MessageID; it
// must not be dropped as a duplicate of its own first pass (#2509).
func TestEngineMessageIDDedupKeepsTranscribedVoice(t *testing.T) {
	base := &stubPlatformEngine{n: "test"}
	be := NewEngine("test", &stubAgent{}, []Platform{base}, "", LangEnglish)
	be.handleMessage(base, &Message{Platform: "test", SessionKey: "test:user", UserID: "user", MessageID: "text-1", Content: "/help", ReplyCtx: "ctx"})
	helpReplies := len(base.getSent())
	if helpReplies == 0 {
		t.Fatal("/help produced no reply")
	}

	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDedupConfig(true, time.Minute)
	e.SetSpeechConfig(SpeechCfg{Enabled: true, STT: fixedTranscriber{text: "/help"}})
	hookLog := filepath.Join(t.TempDir(), "received")
	if runtime.GOOS != "windows" {
		e.SetHooks(NewHookManager("test", []HookConfig{{
			Event: "message.received", Type: "command", Command: "echo x >> " + hookLog, Async: boolPtr(false),
		}}, "sh", "-c", ""))
	}
	e.handleMessage(p, &Message{
		Platform: "test", SessionKey: "test:user", UserID: "user", MessageID: "voice-1", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Data: []byte("audio"), Format: "mp3"},
	})
	// "transcribing" + "transcribed: …" echoes, then the answer to the transcribed text.
	if got, want := len(p.getSent()), 2+helpReplies; got != want {
		t.Fatalf("voice message produced %d sends %q; want %d (transcription echoes + reply)", got, p.getSent(), want)
	}
	// One platform delivery is one arrival: the re-dispatch after transcription
	// must not fire message.received again.
	if runtime.GOOS != "windows" {
		data, err := os.ReadFile(hookLog)
		if err != nil {
			t.Fatalf("message.received hook did not fire: %v", err)
		}
		if n := strings.Count(string(data), "x"); n != 1 {
			t.Fatalf("message.received fired %d times for one voice message; want 1", n)
		}
	}
}
