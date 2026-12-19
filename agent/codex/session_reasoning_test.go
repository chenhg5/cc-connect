package codex

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// /reasoning under model_scope = "session" pins the effort to one session:
// the resumed thread runs with its own model_reasoning_effort while the agent
// default, used by other and new sessions, stays unchanged.
func TestAgentStartSessionWithReasoningEffortOverridesEffort(t *testing.T) {
	a := &Agent{workDir: t.TempDir(), model: "gpt-5", mode: "suggest", activeIdx: -1}
	var _ core.SessionReasoningEffortStarter = a
	a.SetReasoningEffort("low")

	session, err := a.StartSessionWithReasoningEffort(context.Background(), "thread-a", "", "X-High")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	args := strings.Join(session.(*codexSession).buildExecArgs("hi", nil), " ")
	if !strings.Contains(args, `model_reasoning_effort="xhigh"`) || !strings.Contains(args, "--model gpt-5") ||
		!strings.Contains(args, "exec resume") || !strings.Contains(args, "thread-a") {
		t.Fatalf("exec args = %q, want resume of thread-a with --model gpt-5 and model_reasoning_effort=\"xhigh\"", args)
	}
	if got := a.GetReasoningEffort(); got != "low" {
		t.Fatalf("agent default effort = %q, want unchanged low", got)
	}
	if got := session.(interface{ GetReasoningEffort() string }).GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("session effort = %q, want xhigh for the reply footer", got)
	}
}

func TestAgentStartSessionWithReasoningEffortModelAndDefaults(t *testing.T) {
	a := &Agent{workDir: t.TempDir(), model: "gpt-5", mode: "suggest", activeIdx: -1}
	a.SetReasoningEffort("medium")

	// Model and effort pinned together.
	both, err := a.StartSessionWithReasoningEffort(context.Background(), "", " gpt-5-mini ", "high")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	t.Cleanup(func() { _ = both.Close() })
	if cs := both.(*codexSession); cs.model != "gpt-5-mini" || cs.effort != "high" {
		t.Fatalf("session model/effort = %q/%q, want gpt-5-mini/high", cs.model, cs.effort)
	}

	// An empty effort keeps the agent default with the session model.
	modelOnly, err := a.StartSessionWithReasoningEffort(context.Background(), "", "gpt-5-mini", "")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	t.Cleanup(func() { _ = modelOnly.Close() })
	if cs := modelOnly.(*codexSession); cs.model != "gpt-5-mini" || cs.effort != "medium" {
		t.Fatalf("session model/effort = %q/%q, want gpt-5-mini with the default medium", cs.model, cs.effort)
	}

	// A plain start (new session) still uses the agent defaults.
	plain, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	if cs := plain.(*codexSession); cs.model != "gpt-5" || cs.effort != "medium" {
		t.Fatalf("session model/effort = %q/%q, want the agent defaults gpt-5/medium", cs.model, cs.effort)
	}
}
