package codex

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestMiniMaxAvailableModelsPreservesSelection(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Any unintended HTTP discovery must not reach a provider.
	a := &Agent{cmd: "/bin/false", activeIdx: 0, providers: []core.ProviderConfig{{BaseURL: "https://api.minimaxi.com/v1", Model: "MiniMax-M2.7"}}}
	want := []core.ModelOption{{Name: "MiniMax-M3.1-Flash"}, {Name: "MiniMax-M3"}, {Name: "MiniMax-M4"}}
	if got := a.AvailableModels(ctx); !reflect.DeepEqual(got, want) {
		t.Fatalf("ordinary MiniMax picker = %v", got)
	}
	if got := a.GetModel(); got != "MiniMax-M2.7" {
		t.Fatalf("saved selection reset to %q", got)
	}
	custom := []core.ModelOption{{Name: "custom-model", Alias: "custom"}, {Name: "MiniMax-M2.7", Alias: "legacy"}}
	a.providers[0].Models = custom
	if got := a.AvailableModels(ctx); !reflect.DeepEqual(got, custom) {
		t.Fatalf("explicit list changed: %v", got)
	}
}

func TestMiniMaxM4ReasoningFollowsSelectedModel(t *testing.T) {
	a := &Agent{workDir: t.TempDir(), activeIdx: 0, reasoningEffort: "minimal",
		providers: []core.ProviderConfig{{Name: "minimax", BaseURL: "https://api.minimax.cn/v1", Model: "MiniMax-M4"}}}
	want := []string{"low", "medium", "high", "xhigh", "max"}
	if got := a.AvailableReasoningEfforts(); !slices.Equal(got, want) {
		t.Fatalf("M4 reasoning menu = %v", got)
	}
	if got := a.GetReasoningEffort(); got != "max" {
		t.Fatalf("M4 effective effort = %q, want max", got)
	}
	a.SetActiveProvider("")
	if got := a.GetReasoningEffort(); got != "minimal" {
		t.Fatalf("switching away changed saved effort to %q", got)
	}
	a.SetActiveProvider("minimax")
	for _, effort := range want {
		a.SetReasoningEffort(effort)
		session, err := a.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if got := session.(*codexSession).effort; got != effort {
			t.Errorf("session effort = %q, want %q", got, effort)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMiniMaxM4OverrideUsesEffectiveModelForReasoning(t *testing.T) {
	a := &Agent{workDir: t.TempDir(), activeIdx: 0, reasoningEffort: "minimal",
		providers: []core.ProviderConfig{{
			Name: "minimax", BaseURL: "https://api.minimax.cn/v1", Model: "MiniMax-M3",
			Models: []core.ModelOption{{Name: "MiniMax-M3"}, {Name: "MiniMax-M4"}},
		}}}
	a.SetModel("MiniMax-M4")
	want := []string{"low", "medium", "high", "xhigh", "max"}
	if got := a.GetModel(); got != "MiniMax-M4" {
		t.Fatalf("effective model = %q, want MiniMax-M4", got)
	}
	if got := a.AvailableReasoningEfforts(); !slices.Equal(got, want) {
		t.Fatalf("M4 override reasoning menu = %v", got)
	}
	if got := a.GetReasoningEffort(); got != "max" {
		t.Fatalf("M4 override effective effort = %q, want max", got)
	}
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := session.(*codexSession).effort; got != "max" {
		t.Errorf("M4 override session effort = %q, want max", got)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	a.SetModel("MiniMax-M3")
	if got := a.AvailableReasoningEfforts(); slices.Equal(got, want) {
		t.Fatalf("M3 reasoning menu kept M4 levels: %v", got)
	}
	if got := a.GetReasoningEffort(); got != "minimal" {
		t.Fatalf("switching model changed saved effort to %q", got)
	}
	a.SetModel("MiniMax-M4")
	a.SetActiveProvider("")
	if got := a.GetReasoningEffort(); got != "minimal" {
		t.Fatalf("switching provider changed saved effort to %q", got)
	}
}
