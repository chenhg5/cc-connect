package core

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type presetNamedAgent struct {
	stubProviderAgent
	name string
}

func (a *presetNamedAgent) Name() string { return a.name }

// The MartLLM preset is published under its former name, "uberllm", because
// released clients match presets by exact name. This runs the shipped JSON
// through that same exact-name lookup, for the command and the card action.
func TestProviderAddUberLLMStillResolves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "../provider-presets.json")
	}))
	defer srv.Close()
	SetPresetsURL(srv.URL)
	defer SetPresetsURL("")

	for agentType, baseURL := range map[string]string{
		"claudecode": "https://api.martllm.com",
		"codex":      "https://api.martllm.com/v1",
		"opencode":   "https://api.martllm.com/v1",
	} {
		t.Run(agentType, func(t *testing.T) {
			agent := &presetNamedAgent{name: agentType}
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)

			if !e.tryProviderAddPreset(p, &Message{SessionKey: "cmd", ReplyCtx: "ctx"}, agent, "uberllm") {
				t.Fatal("/provider add uberllm did not match a preset")
			}
			e.executeCardAction("/provider/add", "uberllm", "card")

			for _, key := range []string{"cmd", "card"} {
				pa := e.getPendingProviderAdd(key)
				if pa == nil {
					t.Fatalf("%s: no pending provider", key)
				}
				if pa.phase != "preset" || pa.name != "uberllm" || pa.baseURL != baseURL || pa.model == "" {
					t.Errorf("%s: pending provider = %+v", key, pa)
				}
			}
		})
	}
}
