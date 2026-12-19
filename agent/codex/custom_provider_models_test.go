package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestFetchModelsFromAPI_AppendsV1Once(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("model discovery path = %s, want /v1/models", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"gpt-example"},{"id":"openai/gpt-6-astra"},{"id":"openai/gpt-image-1"}]}`)
	}))
	defer server.Close()
	want := []core.ModelOption{{Name: "gpt-example"}, {Name: "openai/gpt-6-astra"}}
	for _, path := range []string{"", "/", "/v1", "/v1/"} {
		a := &Agent{providers: []core.ProviderConfig{{BaseURL: server.URL + path, APIKey: "fixture"}}}
		if got := a.fetchModelsFromAPI(context.Background()); !reflect.DeepEqual(got, want) {
			t.Errorf("base path %q: models = %v, want %v", path, got, want)
		}
	}
}

type modelRoundTrip func(*http.Request) (*http.Response, error)

func (f modelRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCustomProvider_KeyScopedModelDiscoveryAndXinduPreset(t *testing.T) {
	data, err := os.ReadFile("../../provider-presets.json")
	if err != nil {
		t.Fatal(err)
	}
	var presets core.ProviderPresetsResponse
	if err := json.Unmarshal(data, &presets); err != nil {
		t.Fatal(err)
	}
	a := nativeModelTestAgent(t, "pages") // Native results are unrelated to a custom gateway account.
	for _, p := range presets.Providers {
		if p.Name != "xindu" {
			continue
		}
		cfg := p.AgentConfig(a.Name())
		if len(p.Agents) != 1 || cfg == nil || cfg.CodexConfig == nil || cfg.CodexConfig.WireAPI != "responses" ||
			cfg.Model == "" || p.Tier != 3 || p.Description == "" || p.DescriptionZh == "" ||
			cfg.BaseURL != "https://xindu.xyz/v1" || len(cfg.Models) != 0 || p.InviteURL != "" || p.Featured {
			t.Fatalf("unexpected Xindu preset: %+v", p)
		}
		a.providers = append(a.providers, core.ProviderConfig{
			Name: p.Name, APIKey: "group-a", BaseURL: cfg.BaseURL, Model: cfg.Model,
			CodexWireAPI: cfg.CodexConfig.WireAPI,
		})
	}
	if len(a.providers) != 1 || !a.SetActiveProvider("xindu") {
		t.Fatal("expected a single Xindu preset")
	}
	name, _, wire, headers := a.activeProviderCodexConfig()
	section := buildProviderSection(name, a.providers[0].BaseURL, wire, headers)
	if !strings.Contains(section, `base_url = "https://xindu.xyz/v1"`) ||
		!strings.Contains(section, `wire_api = "responses"`) || strings.Contains(section, "group-a") {
		t.Fatal("Codex profile should use Responses without embedding the key")
	}

	t.Setenv("OPENAI_API_KEY", "unrelated")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	requests := 0
	http.DefaultTransport = modelRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != http.MethodGet || r.URL.String() != "https://xindu.xyz/v1/models" {
			t.Fatalf("unexpected model request: %s %s", r.Method, r.URL)
		}
		res := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
		body := `{"data":[{"id":"gpt-z"},{"id":"gpt-a"},{"id":"gpt-z"},{"id":"openai/gpt-6-astra"},{"id":"gpt-image-1"},{"id":"text-embedding-3"}]}`
		switch r.Header.Get("Authorization") {
		case "Bearer group-a":
		case "Bearer group-b":
			body = `{"data":[{"id":"gpt-b"}]}`
		case "Bearer denied":
			res.StatusCode = http.StatusUnauthorized
		case "Bearer redirect":
			res.StatusCode = http.StatusTemporaryRedirect
			res.Header.Set("Location", "https://example.invalid/other")
		default:
			t.Fatal("model discovery used the wrong credential")
		}
		res.Body = io.NopCloser(strings.NewReader(body))
		return res, nil
	})

	ctx := context.Background()
	for _, tc := range []struct {
		key  string
		want []core.ModelOption
	}{
		{"group-a", []core.ModelOption{{Name: "gpt-a"}, {Name: "gpt-z"}, {Name: "openai/gpt-6-astra"}}},
		{"group-b", []core.ModelOption{{Name: "gpt-b"}}},
		{"denied", nil},
		{"redirect", nil},
		{"", nil},
	} {
		a.providers[0].APIKey = tc.key
		if got := a.AvailableModels(ctx); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("key=%q: models = %v, want %v", tc.key, got, tc.want)
		}
	}
	if _, err := a.StartSession(ctx, ""); err == nil {
		t.Fatal("missing provider key must not start a remote custom-endpoint session using ambient credentials")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")); !os.IsNotExist(err) {
		t.Fatal("missing key must not write a Codex profile")
	}

	a.providers[0].Models = []core.ModelOption{{Name: "manual-choice"}}
	if got := a.AvailableModels(ctx); !reflect.DeepEqual(got, a.providers[0].Models) {
		t.Errorf("configured model list lost: %v", got)
	}
	a.SetActiveProvider("")
	if got := a.AvailableModels(ctx); len(got) != 2 || got[0].Name != "native-first" {
		t.Errorf("switching away should restore the native catalog: %v", got)
	}
	if requests != 4 {
		t.Fatalf("requests = %d, want one per nonempty key with no explicit list", requests)
	}
}

func TestCustomProvider_WorkspaceModelUsesDiscoveredCatalog(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	// Use a generic custom gateway URL to verify the mechanism is not provider-hardcoded.
	p := core.ProviderConfig{Name: "custom-gw", BaseURL: "https://gateway.example/v1", APIKey: "group-a", Model: "gpt-default"}
	a := &Agent{workDir: home, codexHome: home, backend: "exec", providers: []core.ProviderConfig{p}}

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	requests := 0
	http.DefaultTransport = modelRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests++
		body := `{"data":[{"id":"gpt-workspace"}]}`
		if r.Header.Get("Authorization") == "Bearer group-b" {
			body = `{"data":[{"id":"gpt-other"}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	checkSession := func(want string, wantRequests int) {
		t.Helper()
		s, err := a.StartSession(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if got := s.(*codexSession).model; got != want || a.GetModel() != want || requests != wantRequests {
			t.Fatalf("session model = %q, displayed = %q, requests = %d, want %q and %d requests", got, a.GetModel(), requests, want, wantRequests)
		}
	}

	// Workspace switches call SetModel without rewriting the provider.
	models := a.AvailableModels(ctx)
	if len(models) != 1 {
		t.Fatalf("unexpected models: %v", models)
	}
	a.SetModel(models[0].Name)
	models[0].Name = "modified-by-caller"
	checkSession("gpt-workspace", 1)
	if got := a.GetActiveProvider(); got.Model != p.Model || len(got.Models) != 0 {
		t.Fatal("workspace switch must not change provider defaults or pin its catalog")
	}

	// A restored workspace can start without first opening the model picker.
	a = &Agent{workDir: home, codexHome: home, backend: "exec", providers: []core.ProviderConfig{p}, model: "gpt-workspace"}
	checkSession("gpt-workspace", 2)

	p.APIKey = "group-b"
	a.SetProviders([]core.ProviderConfig{p})
	checkSession("gpt-default", 3)

	p.Models = []core.ModelOption{{Name: "gpt-workspace"}}
	a.SetProviders([]core.ProviderConfig{p})
	checkSession("gpt-workspace", 3)
}

func TestCustomProvider_DiscardsDiscoveryAfterProviderChange(t *testing.T) {
	p := core.ProviderConfig{Name: "custom-gw", BaseURL: "https://gateway.example/v1", APIKey: "group-a", Model: "gpt-default"}
	a := &Agent{providers: []core.ProviderConfig{p}, model: "gpt-workspace"}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = modelRoundTrip(func(r *http.Request) (*http.Response, error) {
		// Simulate switching accounts before the previous request completes.
		p.APIKey = "group-b"
		a.SetProviders([]core.ProviderConfig{p})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-workspace"}]}`)),
		}, nil
	})
	if got := a.AvailableModels(context.Background()); len(got) != 0 || a.GetModel() != p.Model {
		t.Fatalf("previous key's models survived rotation: %v, active = %s", got, a.GetModel())
	}
}

func TestFetchModelsFromAPI_RefusesRedirectWithCredentials(t *testing.T) {
	redirectTargetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHit = true
		_, _ = fmt.Fprint(w, `{"data":[{"id":"gpt-leaked"}]}`)
	}))
	defer target.Close()

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/models", http.StatusTemporaryRedirect)
	}))
	defer gateway.Close()

	a := &Agent{providers: []core.ProviderConfig{{BaseURL: gateway.URL, APIKey: "fixture-secret"}}}
	if got := a.fetchModelsFromAPI(context.Background()); len(got) != 0 {
		t.Fatalf("expected redirect to be refused, got models %v", got)
	}
	if redirectTargetHit {
		t.Fatal("fetchModelsFromAPI followed redirect and risked replaying credentials")
	}
}

func TestStartSession_BlocksRemoteCustomEndpointWithoutCodexConfigOrKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("OPENAI_API_KEY", "ambient-host-secret")

	// Remote custom endpoint WITHOUT CodexWireAPI / CodexHTTPHeaders and WITHOUT APIKey.
	// activeProviderCodexConfig() returns provName == "", which previously bypassed the guard.
	a := &Agent{
		workDir:   home,
		codexHome: home,
		backend:   "exec",
		providers: []core.ProviderConfig{{
			Name:    "bare-custom-remote",
			BaseURL: "https://gateway.example/v1",
			Model:   "gpt-default",
		}},
	}
	if _, err := a.StartSession(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "requires an API key") {
		t.Fatalf("expected StartSession to reject keyless remote custom provider with ambient OPENAI_API_KEY, got err=%v", err)
	}

	// Even when ambient OPENAI_API_KEY and explicit CODEX_HOME are empty, Send()
	// must refuse to spawn codex CLI so ~/.codex/auth.json is never leaked.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_HOME", "")
	aNoAmbient := &Agent{
		workDir: home,
		cmd:     "/bin/echo",
		backend: "exec",
		providers: []core.ProviderConfig{{
			Name:    "bare-custom-remote",
			BaseURL: "https://gateway.example/v1",
			Model:   "gpt-default",
		}},
	}
	sess, err := aNoAmbient.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession without ambient env failed: %v", err)
	}
	defer func() { _ = sess.Close() }()
	if err := sess.Send("ping", "", nil, nil); err == nil || !strings.Contains(err.Error(), "requires an API key") {
		t.Fatalf("expected Send() to block keyless remote custom subprocess launch, got err=%v", err)
	}
}

func TestStartSession_EnvAPIKeyOverwritesStaleAuthJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := ensureCodexAuth(home, "stale-previous-account-key"); err != nil {
		t.Fatal(err)
	}

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = modelRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer env-group-key" {
			t.Fatalf("expected env key in discovery header, got %q", r.Header.Get("Authorization"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-6-astra"}]}`)),
		}, nil
	})

	a := &Agent{
		workDir:   home,
		codexHome: home,
		backend:   "exec",
		providers: []core.ProviderConfig{{
			Name:    "env-only-gw",
			BaseURL: "https://xindu.xyz/v1",
			Model:   "gpt-6-astra",
			Env:     map[string]string{"OPENAI_API_KEY": "env-group-key"},
		}},
	}
	sess, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession with Env OPENAI_API_KEY failed: %v", err)
	}
	_ = sess.Close()

	authRaw, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	if strings.Contains(string(authRaw), "stale-previous-account-key") || !strings.Contains(string(authRaw), "env-group-key") {
		t.Fatalf("auth.json retained stale key instead of provider Env key: %s", string(authRaw))
	}
}
