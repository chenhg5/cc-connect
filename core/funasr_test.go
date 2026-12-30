package core

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFunASRDefaults(t *testing.T) {
	stt := NewFunASR("", "", "")
	if stt.BaseURL != "http://127.0.0.1:8000/v1" || stt.Model != "sensevoice" || stt.APIKey != "" {
		t.Fatalf("unexpected local defaults: %s %s", stt.BaseURL, stt.Model)
	}
}

func TestCUJ_A4_FunASRVoiceMessage(t *testing.T) {
	const transcript = "请检查今天的日志"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if len(r.Header.Values("Authorization")) != 0 {
			t.Error("keyless service received an Authorization header")
		}
		if r.FormValue("model") != "sensevoice" || r.FormValue("language") != "zh" || r.FormValue("response_format") != "text" {
			t.Errorf("unexpected fields: %v", r.PostForm)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			http.Error(w, "missing file", http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || string(data) != "voice" || header.Filename != "audio.wav" {
			t.Errorf("unexpected upload: %s (%d bytes), %v", header.Filename, len(data), err)
		}
		_, _ = io.WriteString(w, transcript+"\n")
	}))
	t.Cleanup(srv.Close)
	env := newCUJEnv(t)
	env.engine.SetSpeechConfig(SpeechCfg{
		Enabled: true, Language: "zh", STT: NewFunASR("", srv.URL+"/v1/", ""),
	})
	env.engine.ReceiveMessage(env.plat, &Message{
		SessionKey: "test:voice", Platform: "test", MessageID: "v1",
		UserID: "voice", UserName: "voice", ReplyCtx: "ctx",
		Audio: &AudioAttachment{Format: "wav", MimeType: "audio/wav", Data: []byte("voice")},
	})
	env.waitFor("visible transcript and agent prompt", 3*time.Second, func() bool {
		env.agent.mu.Lock()
		defer env.agent.mu.Unlock()
		return env.sentContains(transcript) && len(env.agent.sessions) == 1 &&
			len(env.agent.sessions[0].getSentPrompts()) > 0
	})
	env.agent.mu.Lock()
	defer env.agent.mu.Unlock()
	if got := env.agent.sessions[0].getSentPrompts(); len(got) != 1 || !strings.Contains(got[0], transcript) {
		t.Fatalf("unexpected agent prompts: %v", got)
	}
}

func TestFunASRCustomService(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/asr/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing custom route or authorization")
		}
		if r.FormValue("model") != "fun-asr-nano" || r.FormValue("language") != "" {
			t.Errorf("unexpected fields: %v", r.PostForm)
		}
		_, _ = io.WriteString(w, "{\"text\":\"\"}")
	}))
	defer srv.Close()
	stt := NewFunASR("test-key", srv.URL+"/asr/v1", "fun-asr-nano")
	text, err := stt.Transcribe(context.Background(), []byte("silence"), "wav", "")
	if err != nil || text != "" {
		t.Fatalf("silence: text=%q, err=%v", text, err)
	}
}

func TestFunASRDoesNotRedirectAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			t.Error("audio forwarded to another endpoint")
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	stt := NewFunASR("", srv.URL+"/v1", "")
	if _, err := stt.Transcribe(context.Background(), []byte("voice"), "wav", ""); err == nil {
		t.Fatal("expected a redirect error")
	}
}
