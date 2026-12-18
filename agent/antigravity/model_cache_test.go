package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAvailableModels_CachesCLIResult(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "agy")
	body := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + counter + "\n" +
		"printf 'gemini-4-neon-high\\tGemini 4 Neon (High)\\n'\n" +
		"printf 'claude-opus-5-5-high\\tClaude Opus 5.5 (High)\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cmd: script, activeIdx: -1}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first := a.AvailableModels(ctx)
	if len(first) != 2 || first[0].Name != "gemini-4-neon-high" {
		t.Fatalf("first call = %+v", first)
	}
	second := a.AvailableModels(ctx)
	if len(second) != 2 || second[1].Name != "claude-opus-5-5-high" {
		t.Fatalf("second call = %+v", second)
	}

	calls, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := strings.Count(strings.TrimSpace(string(calls)), "\n") + 1; got != 1 {
		t.Fatalf("CLI invoked %d times, want 1 (second call must hit cache): %q", got, calls)
	}
}

func TestAvailableModels_ServesStaleCacheWhenRefreshFails(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	a := &Agent{cmd: filepath.Join(t.TempDir(), "missing-agy"), activeIdx: -1}
	a.modelCache = map[string]modelCacheEntry{
		"": {models: []core.ModelOption{{Name: "gemini-4-neon-high"}}, at: time.Now().Add(-2 * modelCacheTTL)},
	}

	models := a.AvailableModels(context.Background())
	if len(models) != 1 || models[0].Name != "gemini-4-neon-high" {
		t.Fatalf("stale cache not served: %+v", models)
	}
}

func TestAvailableModels_CacheIsScopedToProvider(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "agy")
	body := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + counter + "\n" +
		"case \"$PROVIDER_TAG\" in\n" +
		"  alpha) printf 'alpha-model\\tAlpha\\n' ;;\n" +
		"  beta) printf 'beta-model\\tBeta\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		cmd:       script,
		activeIdx: -1,
		providers: []core.ProviderConfig{
			{Name: "alpha", Env: map[string]string{"PROVIDER_TAG": "alpha"}},
			{Name: "beta", Env: map[string]string{"PROVIDER_TAG": "beta"}},
		},
	}
	if !a.SetActiveProvider("alpha") {
		t.Fatal("failed to activate alpha")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if got := a.AvailableModels(ctx); len(got) != 1 || got[0].Name != "alpha-model" {
		t.Fatalf("alpha models = %+v", got)
	}
	if got := a.AvailableModels(ctx); len(got) != 1 || got[0].Name != "alpha-model" {
		t.Fatalf("cached alpha models = %+v", got)
	}

	if !a.SetActiveProvider("beta") {
		t.Fatal("failed to activate beta")
	}
	if got := a.AvailableModels(ctx); len(got) != 1 || got[0].Name != "beta-model" {
		t.Fatalf("beta models = %+v (cached alpha models leaked across providers?)", got)
	}

	if !a.SetActiveProvider("alpha") {
		t.Fatal("failed to reactivate alpha")
	}
	if got := a.AvailableModels(ctx); len(got) != 1 || got[0].Name != "alpha-model" {
		t.Fatalf("reactivated alpha models = %+v", got)
	}

	calls, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := strings.Count(strings.TrimSpace(string(calls)), "\n") + 1; got != 2 {
		t.Fatalf("CLI invoked %d times, want 2 (one per provider, cached on switches): %q", got, calls)
	}
}
