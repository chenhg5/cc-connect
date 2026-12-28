package core

import "testing"

func TestGetProviderModels(t *testing.T) {
	providers := []ProviderConfig{
		{Models: []ModelOption{{Name: "one"}}},
		{Models: []ModelOption{{Name: "two"}}},
	}

	tests := []struct {
		name      string
		activeIdx int
		wantNil   bool
		wantName  string
	}{
		{name: "negative index", activeIdx: -1, wantNil: true},
		{name: "empty providers", activeIdx: 0, wantNil: true},
		{name: "out of range", activeIdx: len(providers), wantNil: true},
		{name: "valid index", activeIdx: 1, wantName: "two"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := providers
			if tt.name == "empty providers" {
				input = nil
			}

			got := GetProviderModels(input, tt.activeIdx)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("GetProviderModels() = %v, want nil", got)
				}
				return
			}
			if len(got) != 1 || got[0].Name != tt.wantName {
				t.Fatalf("GetProviderModels() = %v, want %q", got, tt.wantName)
			}
		})
	}
}

func TestGetProviderModel(t *testing.T) {
	providers := []ProviderConfig{
		{Model: "gpt-4.1"},
		{Model: "gpt-5.4"},
	}

	tests := []struct {
		name      string
		activeIdx int
		fallback  string
		want      string
	}{
		{name: "negative index uses fallback", activeIdx: -1, fallback: "default-model", want: "default-model"},
		{name: "out of range uses fallback", activeIdx: len(providers), fallback: "default-model", want: "default-model"},
		{name: "empty provider model uses fallback", activeIdx: 0, fallback: "default-model", want: "gpt-4.1"},
		{name: "active provider model wins", activeIdx: 1, fallback: "default-model", want: "gpt-5.4"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetProviderModel(providers, tt.activeIdx, tt.fallback)
			if got != tt.want {
				t.Fatalf("GetProviderModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSetProviderModel(t *testing.T) {
	providers := []ProviderConfig{
		{Name: "openai", Model: "gpt-4.1"},
		{Name: "backup", Model: "gpt-4.1-mini"},
	}

	updated, ok := SetProviderModel(providers, "openai", "gpt-5.4")
	if !ok {
		t.Fatal("SetProviderModel() did not find existing provider")
	}
	if updated[0].Model != "gpt-5.4" {
		t.Fatalf("updated provider model = %q, want gpt-5.4", updated[0].Model)
	}
	if providers[0].Model != "gpt-4.1" {
		t.Fatalf("original providers mutated = %q, want gpt-4.1", providers[0].Model)
	}

	updated, ok = SetProviderModel(providers, "missing", "gpt-5.4")
	if ok {
		t.Fatal("SetProviderModel() unexpectedly found missing provider")
	}
	if updated[0].Model != providers[0].Model {
		t.Fatalf("missing provider should leave copy unchanged, got %q want %q", updated[0].Model, providers[0].Model)
	}
}

// A stored workspace model is pinned on a provider entry only when that provider
// offers it, so the lookup has to recognise the configured model, a listed model and
// an alias (resolved to the listed name).
func TestProviderModelFor(t *testing.T) {
	provider := ProviderConfig{
		Name:  "chatgpt",
		Model: "openai/gpt-5.6-sol",
		Models: []ModelOption{
			{Name: "openai/gpt-6.1-sol", Alias: "sol"},
			{Name: "openai/gpt-5.6-sol"},
		},
	}

	tests := []struct {
		name      string
		model     string
		wantName  string
		wantFound bool
	}{
		{name: "the configured model", model: "openai/gpt-5.6-sol", wantName: "openai/gpt-5.6-sol", wantFound: true},
		{name: "a listed model", model: "openai/gpt-6.1-sol", wantName: "openai/gpt-6.1-sol", wantFound: true},
		{name: "an alias resolves to the listed name", model: "sol", wantName: "openai/gpt-6.1-sol", wantFound: true},
		{name: "another provider's model", model: "deepseek/deepseek-flash", wantFound: false},
		{name: "a bare name the provider does not list", model: "sonnet", wantFound: false},
		{name: "an empty value", model: "", wantFound: false},
	}
	for _, tc := range tests {
		gotName, gotFound := ProviderModelFor(provider, tc.model)
		if gotFound != tc.wantFound || (tc.wantFound && gotName != tc.wantName) {
			t.Fatalf("%s: ProviderModelFor(%q) = (%q, %v), want (%q, %v)",
				tc.name, tc.model, gotName, gotFound, tc.wantName, tc.wantFound)
		}
	}
}

// "/providergoto <provider>/<model>" resolves the typed model through the provider's
// own list (name or alias) instead of guessing a transport name. A scoped agent
// (opencode) stores the provider-qualified name for bare entries but must not
// turn an already transport-scoped name into "chatgpt/openai/gpt-5.6-sol".
func TestResolveProviderModel(t *testing.T) {
	chatgpt := ProviderConfig{
		Name:  "chatgpt",
		Model: "openai/gpt-5.6-sol",
		Models: []ModelOption{
			{Name: "openai/gpt-5.6-sol"},
			{Name: "openai/gpt-6.1-sol", Alias: "sol"},
		},
	}
	aiapi := ProviderConfig{
		Name:   "aiapi",
		Models: []ModelOption{{Name: "glm-5.3", Alias: "glm"}},
	}
	// The live config stores the provider-qualified name while both the typed
	// target and the picker payload carry the bare model ("/providergoto aiapi/<model>").
	prefixed := ProviderConfig{
		Name:   "aiapi",
		Model:  "aiapi/deepseek-v4.1-flash",
		Models: []ModelOption{{Name: "aiapi/deepseek-v4.1-flash"}},
	}
	freeform := ProviderConfig{Name: "gateway"}

	tests := []struct {
		name     string
		provider ProviderConfig
		typed    string
		scoped   bool
		want     string
		wantOK   bool
	}{
		{name: "transport scoped name is kept", provider: chatgpt, typed: "openai/gpt-6.1-sol", scoped: true, want: "openai/gpt-6.1-sol", wantOK: true},
		{name: "alias resolves to the listed name", provider: chatgpt, typed: "sol", scoped: true, want: "openai/gpt-6.1-sol", wantOK: true},
		{name: "bare name is provider-qualified for scoped agents", provider: aiapi, typed: "glm-5.3", scoped: true, want: "aiapi/glm-5.3", wantOK: true},
		{name: "already qualified name stays single-prefixed", provider: aiapi, typed: "aiapi/glm-5.3", scoped: true, want: "aiapi/glm-5.3", wantOK: true},
		{name: "bare agent stores the listed name", provider: aiapi, typed: "glm", scoped: false, want: "glm-5.3", wantOK: true},
		{name: "bare name matches a provider-qualified stored name", provider: prefixed, typed: "deepseek-v4.1-flash", scoped: true, want: "aiapi/deepseek-v4.1-flash", wantOK: true},
		{name: "qualified name matches a provider-qualified stored name", provider: prefixed, typed: "aiapi/deepseek-v4.1-flash", scoped: true, want: "aiapi/deepseek-v4.1-flash", wantOK: true},
		{name: "unlisted model is rejected", provider: aiapi, typed: "gpt-5.6-sol", scoped: true, wantOK: false},
		{name: "provider without a list only accepts its configured model", provider: freeform, typed: "anything", scoped: false, wantOK: false},
	}
	for _, tc := range tests {
		got, ok := ResolveProviderModel(tc.provider, tc.provider.Name, tc.typed, tc.scoped)
		if ok != tc.wantOK || (tc.wantOK && got != tc.want) {
			t.Fatalf("%s: ResolveProviderModel(%q, scoped=%v) = (%q, %v), want (%q, %v)",
				tc.name, tc.typed, tc.scoped, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestResolveModelForProvider(t *testing.T) {
	providers := []ProviderConfig{
		{
			Name:   "aiapi",
			Model:  "aiapi/deepseek-v4.1-flash",
			Models: []ModelOption{{Name: "aiapi/gpt-5.6-sol", Alias: "gpt-5.6-sol"}},
		},
		{Name: "custom"},
	}

	tests := []struct {
		name         string
		activeIdx    int
		explicit     string
		want         string
		wantMismatch bool
	}{
		{name: "explicit model offered wins", activeIdx: 0, explicit: "aiapi/gpt-5.6-sol", want: "aiapi/gpt-5.6-sol"},
		{name: "alias resolves to model name", activeIdx: 0, explicit: "gpt-5.6-sol", want: "aiapi/gpt-5.6-sol"},
		{name: "unoffered explicit falls back", activeIdx: 0, explicit: "openai/gpt-6.2-sol", want: "aiapi/deepseek-v4.1-flash", wantMismatch: true},
		{name: "empty explicit uses provider default", activeIdx: 0, want: "aiapi/deepseek-v4.1-flash"},
		{name: "provider without default keeps explicit", activeIdx: 1, explicit: "custom/model", want: "custom/model"},
		{name: "no active provider keeps explicit", activeIdx: -1, explicit: "aiapi/gpt-5.6-sol", want: "aiapi/gpt-5.6-sol"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, mismatch := ResolveModelForProvider(providers, tt.activeIdx, tt.explicit)
			if got != tt.want {
				t.Fatalf("ResolveModelForProvider() = %q, want %q", got, tt.want)
			}
			if mismatch != tt.wantMismatch {
				t.Fatalf("ResolveModelForProvider() mismatch = %v, want %v", mismatch, tt.wantMismatch)
			}
		})
	}
}
