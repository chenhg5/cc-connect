package acp

import (
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestNew_SeedsModelAndReasoningDefaults(t *testing.T) {
	aRaw, err := New(map[string]any{
		"cmd":              "sh",
		"model":            "model-primary",
		"reasoning_effort": "xhigh",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a := aRaw.(*Agent)

	if got := a.GetModel(); got != "model-primary" {
		t.Fatalf("GetModel = %q, want model-primary", got)
	}
	if got := a.GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("GetReasoningEffort = %q, want xhigh", got)
	}

	// Another thread switching live model/thought level reports back configOptions;
	// the agent's configured defaults must remain unchanged.
	a.reportModels("model-fast", []core.ModelOption{
		{Name: "model-fast"},
		{Name: "model-primary"},
	})
	a.reportThoughtLevels("low", []string{"low", "medium", "high", "xhigh"})

	if got := a.GetModel(); got != "model-primary" {
		t.Fatalf("GetModel clobbered to %q, want model-primary", got)
	}
	if got := a.GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("GetReasoningEffort clobbered to %q, want xhigh", got)
	}
}

func TestAgent_ReportWithoutOverrideKeepsInitialDefault(t *testing.T) {
	a := &Agent{}
	a.reportModels("model-primary", []core.ModelOption{{Name: "model-primary"}, {Name: "model-fast"}})
	a.reportThoughtLevels("high", []string{"low", "high"})

	// Subsequent per-session live switch on another thread must not overwrite default.
	a.reportModels("model-fast", []core.ModelOption{{Name: "model-primary"}, {Name: "model-fast"}})
	a.reportThoughtLevels("low", []string{"low", "high"})

	if got := a.GetModel(); got != "model-primary" {
		t.Fatalf("GetModel = %q, want model-primary", got)
	}
	if got := a.GetReasoningEffort(); got != "high" {
		t.Fatalf("GetReasoningEffort = %q, want high", got)
	}
}

func TestACPSession_PerSessionGetters(t *testing.T) {
	s := &acpSession{
		workDir:             "/workspace/project-a",
		currentModel:        "model-fast",
		currentThoughtLevel: "medium",
	}
	if got := s.GetWorkDir(); got != "/workspace/project-a" {
		t.Fatalf("GetWorkDir = %q, want /workspace/project-a", got)
	}
	if got := s.GetModel(); got != "model-fast" {
		t.Fatalf("GetModel = %q, want model-fast", got)
	}
	if got := s.GetReasoningEffort(); got != "medium" {
		t.Fatalf("GetReasoningEffort = %q, want medium", got)
	}
}
