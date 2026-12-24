package qoder

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.ProviderSwitcher = (*Agent)(nil)

func (a *Agent) SetProviders(providers []core.ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = slices.Clone(providers)
	if a.active != "" {
		if p := a.activeLocked(); p != nil {
			a.model = p.Model
		} else {
			a.active = ""
			a.model = a.defaultModel
		}
	}
}

func (a *Agent) ListProviders() []core.ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.providers)
}

func (a *Agent) activeLocked() *core.ProviderConfig {
	for _, p := range a.providers {
		if a.active != "" && p.Name == a.active {
			return &p
		}
	}
	return nil
}

func (a *Agent) GetActiveProvider() *core.ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeLocked()
}

func (a *Agent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if name == "" {
		if a.active != "" {
			a.model = a.defaultModel
		}
		a.active = ""
		return true
	}
	for _, p := range a.providers {
		if p.Name != name {
			continue
		}
		if _, err := a.customModelLocked(p); err != nil {
			slog.Warn("qoder: cannot select custom model", "provider", name, "error", err)
			return false
		}
		if a.active == "" {
			a.defaultModel = a.model
		}
		a.active = name
		a.model = p.Model
		return true
	}
	return false
}

func (a *Agent) ValidateProvider(p core.ProviderConfig) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, err := a.customModelLocked(p)
	return err
}

// Match the CLI's config root, including project overrides. Never write BYOK
// credentials or pass them in argv. The CLI owns its Custom model catalog.
func (a *Agent) configDirLocked() string {
	dir := os.Getenv("QODER_CONFIG_DIR")
	service := os.Getenv("QODER_SERVICE_ACCOUNT_KEY")
	for _, env := range [][]string{a.configEnv, a.sessionEnv} {
		for _, entry := range env {
			k, v, _ := strings.Cut(entry, "=")
			switch k {
			case "QODER_CONFIG_DIR":
				dir = v
			case "QODER_SERVICE_ACCOUNT_KEY":
				service = v
			}
		}
	}
	if service != "" {
		return ""
	}
	for i, arg := range a.cliExtraArgs {
		if arg == "--config-dir" && i+1 < len(a.cliExtraArgs) {
			dir = a.cliExtraArgs[i+1]
		}
		if v, ok := strings.CutPrefix(arg, "--config-dir="); ok {
			dir = v
		}
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, ".qoder")
	}
	if !filepath.IsAbs(dir) {
		return filepath.Join(a.workDir, dir)
	}
	return dir
}

// A bare model name must identify exactly one registered model after applying
// credential and endpoint constraints. A full modelID disambiguates duplicates.
func (a *Agent) customModelLocked(p core.ProviderConfig) (string, error) {
	dir := a.configDirLocked()
	if dir == "" || p.Model == "" {
		return "", core.ErrProviderModelUnavailable
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return "", core.ErrProviderModelUnavailable
	}
	var settings struct {
		Providers map[string]struct{ Model, BaseURL, APIKey string }
	}
	if json.Unmarshal(data, &settings) != nil {
		return "", core.ErrProviderModelUnavailable
	}
	match := ""
	for id, c := range settings.Providers {
		full := id + "/" + c.Model
		if id == "" || c.Model == "" || (p.Model != full && p.Model != c.Model) {
			continue
		}
		if p.BaseURL != "" && strings.TrimRight(p.BaseURL, "/") != strings.TrimRight(c.BaseURL, "/") {
			continue
		}
		if p.APIKey != "" && p.APIKey != c.APIKey {
			continue
		}
		if match != "" {
			return "", core.ErrProviderModelUnavailable
		}
		match = full
	}
	if match == "" {
		return "", core.ErrProviderModelUnavailable
	}
	return match, nil
}
