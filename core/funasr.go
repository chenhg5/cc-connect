package core

import (
	"net/http"
	"strings"
)

// FunASR uses the multipart transcription endpoint of a self-hosted funasr-server.
type FunASR struct {
	*OpenAIWhisper
}

func NewFunASR(apiKey, baseURL, model string) *FunASR {
	if baseURL = strings.TrimSpace(baseURL); baseURL == "" {
		baseURL = "http://127.0.0.1:8000/v1"
	}
	if model = strings.TrimSpace(model); model == "" {
		model = "sensevoice"
	}
	client := NewOpenAIWhisper(strings.TrimSpace(apiKey), baseURL, model)
	// A redirect must not forward a private voice note to a different service.
	client.Client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &FunASR{client}
}

// AcceptedFormats lists inputs funasr-server can decode without re-encoding.
func (*FunASR) AcceptedFormats() []string {
	return []string{"wav", "ogg", "mp3", "m4a", "mp4", "webm", "flac"}
}
