package antigravity

import (
	"context"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestStartSessionWithOptions_OverridesPerSessionWithoutMutatingAgent(t *testing.T) {
	dirDefault := t.TempDir()
	dirOverride := t.TempDir()

	// Use "true" (non-ACP command) so StartSessionWithOptions exercises the
	// non-ACP session constructor deterministically without launching agy.
	a := &Agent{
		cmd:       "true",
		workDir:   dirDefault,
		model:     "gemini-default",
		effort:    "high",
		mode:      "yolo",
		activeIdx: -1,
	}

	sRaw, err := a.StartSessionWithOptions(context.Background(), "", core.SessionStartOptions{
		WorkDir:         dirOverride,
		Model:           "gemini-override",
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatalf("StartSessionWithOptions: %v", err)
	}
	defer func() { _ = sRaw.Close() }()

	if got := sRaw.(interface{ GetWorkDir() string }).GetWorkDir(); got != dirOverride {
		t.Fatalf("session GetWorkDir = %q, want %q", got, dirOverride)
	}
	if got := sRaw.(interface{ GetModel() string }).GetModel(); got != "gemini-override" {
		t.Fatalf("session GetModel = %q, want gemini-override", got)
	}
	if got := sRaw.(interface{ GetReasoningEffort() string }).GetReasoningEffort(); got != "low" {
		t.Fatalf("session GetReasoningEffort = %q, want low", got)
	}

	// Agent defaults must remain untouched.
	if a.workDir != dirDefault || a.model != "gemini-default" || a.effort != "high" {
		t.Fatalf("agent defaults mutated: dir=%q model=%q effort=%q", a.workDir, a.model, a.effort)
	}
}
