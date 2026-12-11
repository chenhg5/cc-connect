package opencode

import (
	"context"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.SessionModelStarter = (*Agent)(nil)
var _ core.PinnedModelProviderResolver = (*Agent)(nil)

func TestStartSessionWithModel_UsesServingProviderWithoutChangingDefault(t *testing.T) {
	a := &Agent{
		cmd:   "opencode",
		model: "anthropic/claude-sonnet-4",
		providers: []core.ProviderConfig{
			{Name: "anthropic", APIKey: "anthropic-key", Model: "anthropic/claude-sonnet-4"},
			{
				Name:   "deepseek",
				APIKey: "deepseek-key",
				Models: []core.ModelOption{{Name: "deepseek/deepseek-chat"}},
				Env:    map[string]string{"OPENAI_BASE_URL": "https://deepseek.example.com/v1"},
			},
		},
		activeIdx: 0,
	}

	as, err := a.StartSessionWithModel(context.Background(), "ses_1", " deepseek/deepseek-chat ")
	if err != nil {
		t.Fatalf("StartSessionWithModel: %v", err)
	}
	s := as.(*opencodeSession)
	defer func() { _ = s.Close() }()

	if s.model != "deepseek/deepseek-chat" {
		t.Fatalf("session model = %q, want deepseek/deepseek-chat", s.model)
	}
	if s.CurrentSessionID() != "ses_1" {
		t.Fatalf("session id = %q, want ses_1", s.CurrentSessionID())
	}
	env := envSliceToMap(s.extraEnv)
	if env["ANTHROPIC_API_KEY"] != "deepseek-key" || env["OPENAI_BASE_URL"] != "https://deepseek.example.com/v1" {
		t.Fatalf("session env = %v, want the deepseek provider env", env)
	}
	if a.GetModel() != "anthropic/claude-sonnet-4" || a.activeIdx != 0 {
		t.Fatalf("agent default changed: model=%q activeIdx=%d", a.GetModel(), a.activeIdx)
	}

	// Without an override the session uses the agent default and active provider.
	as2, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	s2 := as2.(*opencodeSession)
	defer func() { _ = s2.Close() }()
	if s2.model != "anthropic/claude-sonnet-4" {
		t.Fatalf("default session model = %q", s2.model)
	}
	if got := envSliceToMap(s2.extraEnv)["ANTHROPIC_API_KEY"]; got != "anthropic-key" {
		t.Fatalf("default session ANTHROPIC_API_KEY = %q, want anthropic-key", got)
	}
}

func TestProviderEnvForModel_FallsBackToProviderPrefixThenActive(t *testing.T) {
	a := &Agent{
		providers: []core.ProviderConfig{
			{Name: "main", APIKey: "main-key", Model: "main/a"},
			{Name: "other", APIKey: "other-key"},
		},
		activeIdx: 0,
	}
	a.mu.Lock()
	byPrefix := envSliceToMap(a.providerEnvForModelLocked("other/unlisted"))
	fallback := envSliceToMap(a.providerEnvForModelLocked("unknown-model"))
	a.mu.Unlock()
	if byPrefix["ANTHROPIC_API_KEY"] != "other-key" {
		t.Fatalf("prefix match env = %v, want other-key", byPrefix)
	}
	if fallback["ANTHROPIC_API_KEY"] != "main-key" {
		t.Fatalf("fallback env = %v, want active provider main-key", fallback)
	}
}
