package core

import (
	"net/url"
	"slices"
	"strings"
)

// MiniMaxM4 is the model ID shared by the direct Messages and Responses presets.
const MiniMaxM4 = "MiniMax-M4"

// GetMiniMaxProviderModels supplies ordinary choices for verified direct MiniMax
// endpoints before external agent discovery can replace them. Explicit lists
// remain authoritative; the selected provider model is never changed.
// A nil result leaves other providers and unverified gateways on their usual path.
// Adapters can add models supported by their native transport.
func GetMiniMaxProviderModels(providers []ProviderConfig, activeIdx int, extraModels ...string) []ModelOption {
	if activeIdx < 0 || activeIdx >= len(providers) {
		return nil
	}
	p := providers[activeIdx]
	if !isMiniMaxEndpoint(p.BaseURL) {
		return nil
	}
	if len(p.Models) > 0 {
		return append([]ModelOption(nil), p.Models...)
	}
	models := []ModelOption{{Name: "MiniMax-M3.1-Flash"}, {Name: "MiniMax-M3"}}
	for _, model := range extraModels {
		models = append(models, ModelOption{Name: model})
	}
	return models
}

func isMiniMaxEndpoint(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Host != "api.minimax.io" && u.Host != "api.minimax.cn" && u.Host != "api.minimaxi.com" {
		return false
	}
	switch strings.TrimRight(u.Path, "/") {
	case "", "/v1", "/anthropic":
		return true
	default:
		return false
	}
}

// MiniMaxM4ReasoningEfforts returns the supported levels when the effective
// model for the active provider is direct M4. model must already be resolved
// (see ResolveModelForProvider), so an explicit M4 override is not shadowed by
// the provider's configured default model.
func MiniMaxM4ReasoningEfforts(providers []ProviderConfig, activeIdx int, model string) []string {
	if activeIdx < 0 || activeIdx >= len(providers) ||
		!strings.EqualFold(model, MiniMaxM4) ||
		!isMiniMaxEndpoint(providers[activeIdx].BaseURL) {
		return nil
	}
	return []string{"low", "medium", "high", "xhigh", "max"}
}

// EffectiveMiniMaxEffort applies M4's default to an unset or incompatible saved level.
// Keep the saved value intact for the next model or provider switch.
func EffectiveMiniMaxEffort(providers []ProviderConfig, activeIdx int, model, saved string) string {
	if levels := MiniMaxM4ReasoningEfforts(providers, activeIdx, model); levels != nil && !slices.Contains(levels, saved) {
		return "max"
	}
	return saved
}
