package codex

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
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

func TestCustomProvider_KeyScopedModelDiscovery(t *testing.T) {
	a := nativeModelTestAgent(t, "pages") // Native results are unrelated to a custom gateway account.
	a.providers = []core.ProviderConfig{{
		Name:         "custom-responses",
		APIKey:       "group-a",
		BaseURL:      "https://gateway.example/v1",
		Model:        "gpt-6-astra",
		CodexWireAPI: "responses",
	}}
	if !a.SetActiveProvider("custom-responses") {
		t.Fatal("expected custom-responses provider to activate")
	}
	name, _, wire, headers := a.activeProviderCodexConfig()
	section := buildProviderSection(name, a.providers[0].BaseURL, wire, headers)
	if !strings.Contains(section, `base_url = "https://gateway.example/v1"`) ||
		!strings.Contains(section, `wire_api = "responses"`) || strings.Contains(section, "group-a") {
		t.Fatal("Codex profile should use Responses without embedding the key")
	}

	t.Setenv("OPENAI_API_KEY", "unrelated")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	requests := 0
	http.DefaultTransport = modelRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != http.MethodGet || r.URL.String() != "https://gateway.example/v1/models" {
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

func TestStartSession_KeylessRemoteCustomEndpointKeepsCompatibilityWithWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("OPENAI_API_KEY", "ambient-host-secret")

	prevLogger := slog.Default()
	var logBuf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	a := &Agent{
		workDir:   home,
		codexHome: home,
		backend:   "exec",
		providers: []core.ProviderConfig{{
			Name:         "legacy-proxy",
			BaseURL:      "https://legacy-user:legacy-pass-secret@gateway.example:8443/v1?access_token=query-token-secret",
			Model:        "gpt-default",
			CodexWireAPI: "responses",
		}},
	}
	sess, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession should keep existing keyless remote setup working, got err=%v", err)
	}
	defer func() { _ = sess.Close() }()

	logs := logBuf.String()
	if !strings.Contains(logs, "has no explicit api_key") || !strings.Contains(logs, "legacy-proxy") || !strings.Contains(logs, "https://gateway.example:8443") {
		t.Fatalf("expected deprecation/migration warning with redacted base_url, got logs=%q", logs)
	}
	for _, secret := range []string{"legacy-user", "legacy-pass-secret", "query-token-secret"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("warning leaked URL credential %q in logs=%q", secret, logs)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "config.toml")); err != nil {
		t.Fatalf("expected provider profile config.toml to still be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("expected auth.json not to be created when provider has no explicit key, err=%v", err)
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
			BaseURL: "https://gateway.example/v1",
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
