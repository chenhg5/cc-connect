package core

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

type voiceTranscriberTestPlatform struct {
	stubPlatformEngine
	enabled    bool
	configured bool
	transcribe func(context.Context, *AudioAttachment) (string, error)
}

func (p *voiceTranscriberTestPlatform) SetVoiceTranscriber(fn func(context.Context, *AudioAttachment) (string, error)) {
	p.configured = true
	p.transcribe = fn
}

func (p *voiceTranscriberTestPlatform) Start(MessageHandler) error {
	if !p.configured || (p.transcribe != nil) != p.enabled {
		return fmt.Errorf("unexpected STT capability at platform startup")
	}
	return nil
}

type voiceTranscriberTestSTT struct{}

func (voiceTranscriberTestSTT) Transcribe(_ context.Context, data []byte, format, lang string) (string, error) {
	if string(data) != "synthetic" || format != "wav" || lang != "es" {
		return "", fmt.Errorf("unexpected STT input: %q, %q, %q", data, format, lang)
	}
	return "example transcript", nil
}

func TestEngineBindsVoiceTranscriberBeforePlatformStart(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			p := &voiceTranscriberTestPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, enabled: enabled}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			t.Cleanup(func() {
				if err := e.Stop(); err != nil {
					t.Error(err)
				}
			})
			e.SetSpeechConfig(SpeechCfg{Enabled: enabled, STT: voiceTranscriberTestSTT{}, Language: "es"})
			if err := e.Start(); err != nil {
				t.Fatal(err)
			}
			if enabled {
				text, err := p.transcribe(context.Background(), &AudioAttachment{Data: []byte("synthetic"), Format: "wav"})
				if text != "example transcript" || err != nil {
					t.Fatalf("project STT returned %q, %v", text, err)
				}
				if sent := p.getSent(); len(sent) != 0 {
					t.Fatalf("STT alone sent platform messages: %q", sent)
				}
			}
		})
	}
}
