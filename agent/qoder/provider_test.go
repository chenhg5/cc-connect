package qoder

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestQoderProviderRespectsConfigDirectory(t *testing.T) {
	t.Setenv("QODER_CONFIG_DIR", t.TempDir())
	t.Setenv("QODER_SERVICE_ACCOUNT_KEY", "")
	a := &Agent{workDir: t.TempDir(), configEnv: []string{"QODER_CONFIG_DIR=project"}}
	if a.configDirLocked() != filepath.Join(a.workDir, "project") {
		t.Fatal("project override ignored")
	}
	for _, args := range [][]string{{"--config-dir", "cli"}, {"--config-dir=cli"}} {
		a.cliExtraArgs = args
		if a.configDirLocked() != filepath.Join(a.workDir, "cli") {
			t.Fatal("CLI override ignored")
		}
	}
}

func TestQoderProviderSwitchUsesCustomModelID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QODER_CONFIG_DIR", dir)
	t.Setenv("QODER_SERVICE_ACCOUNT_KEY", "")
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(
		`{"providers":{"qoder-custom-a":{"model":"flash","baseUrl":"https://example.invalid","apiKey":"test-a"},"qoder-custom-b":{"model":"flash","apiKey":"test-b"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{model: "auto"}
	ps, ok := any(a).(core.ProviderSwitcher)
	if !ok {
		t.Fatal("project providers unavailable")
	}
	first := core.ProviderConfig{Name: "a", Model: "flash", BaseURL: "https://example.invalid/", APIKey: "test-a"}
	second := core.ProviderConfig{Name: "b", Model: "qoder-custom-b/flash"}
	ps.SetProviders([]core.ProviderConfig{first, second})
	sessionModel := func(want string) {
		t.Helper()
		s, err := a.StartSession(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := s.Close(); err != nil {
				t.Errorf("close Qoder session: %v", err)
			}
		}()
		if got := s.(*qoderSession).model; got != want {
			t.Fatalf("model=%q want %q", got, want)
		}
	}
	if !ps.SetActiveProvider("a") {
		t.Fatal("activate a")
	}
	sessionModel("qoder-custom-a/flash")
	ps.SetProviders([]core.ProviderConfig{second, first})
	if ps.GetActiveProvider().Name != "a" {
		t.Fatal("reorder changed provider")
	}
	for _, bad := range []core.ProviderConfig{
		{Name: "bad", Model: "flash"},
		{Name: "bad", Model: "flash", APIKey: "wrong"},
		{Name: "bad", Model: "flash", BaseURL: "https://other.invalid"},
		{Name: "bad"},
	} {
		ps.SetProviders([]core.ProviderConfig{first, second, bad})
		if ps.SetActiveProvider("bad") || ps.GetActiveProvider().Name != "a" {
			t.Fatal("invalid switch changed provider")
		}
	}
	if !ps.SetActiveProvider("b") {
		t.Fatal("activate b")
	}
	sessionModel("qoder-custom-b/flash")
	t.Setenv("QODER_SERVICE_ACCOUNT_KEY", "test-service")
	if _, err := a.StartSession(t.Context(), ""); err == nil {
		t.Fatal("service account must not silently bypass BYOK")
	}
	if !ps.SetActiveProvider("") || ps.GetActiveProvider() != nil {
		t.Fatal("clear provider")
	}
	sessionModel("auto")
}
