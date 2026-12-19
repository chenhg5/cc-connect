package claudecode

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// /reasoning under model_scope = "session" pins the effort to one session:
// the resumed process gets the session's --effort (keeping its conversation)
// while the agent default, used by other and new sessions, stays unchanged.
func TestAgentStartSessionWithReasoningEffortOverridesEffort(t *testing.T) {
	a := &Agent{cmd: "/bin/echo", workDir: t.TempDir(), model: "claude-sonnet-4", mode: "default", activeIdx: -1}
	var _ core.SessionReasoningEffortStarter = a
	a.SetReasoningEffort("low")

	session, err := a.StartSessionWithReasoningEffort(context.Background(), "agent-session-a", "", "X-High")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	args := strings.Join(session.(*claudeSession).cmd.Args, " ")
	if !strings.Contains(args, "--effort xhigh") || !strings.Contains(args, "--model claude-sonnet-4") || !strings.Contains(args, "--resume agent-session-a") {
		t.Fatalf("args = %q, want --resume agent-session-a --model claude-sonnet-4 --effort xhigh", args)
	}
	if got := a.GetReasoningEffort(); got != "low" {
		t.Fatalf("agent default effort = %q, want unchanged low", got)
	}
	if got := session.(interface{ GetReasoningEffort() string }).GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("session effort = %q, want xhigh for the reply footer", got)
	}
}

func TestAgentStartSessionWithReasoningEffortModelAndDefaults(t *testing.T) {
	a := &Agent{cmd: "/bin/echo", workDir: t.TempDir(), model: "claude-sonnet-4", mode: "default", activeIdx: -1}
	a.SetReasoningEffort("medium")

	// Model and effort pinned together.
	both, err := a.StartSessionWithReasoningEffort(context.Background(), "", " claude-opus-4 ", "max")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	t.Cleanup(func() { _ = both.Close() })
	args := strings.Join(both.(*claudeSession).cmd.Args, " ")
	if !strings.Contains(args, "--model claude-opus-4") || !strings.Contains(args, "--effort max") {
		t.Fatalf("args = %q, want --model claude-opus-4 --effort max", args)
	}

	// An empty effort keeps the agent default with the session model.
	modelOnly, err := a.StartSessionWithReasoningEffort(context.Background(), "", "claude-opus-4", "")
	if err != nil {
		t.Fatalf("StartSessionWithReasoningEffort: %v", err)
	}
	t.Cleanup(func() { _ = modelOnly.Close() })
	args = strings.Join(modelOnly.(*claudeSession).cmd.Args, " ")
	if !strings.Contains(args, "--model claude-opus-4") || !strings.Contains(args, "--effort medium") {
		t.Fatalf("args = %q, want the default effort with the session model", args)
	}

	// A plain start (new session) still uses the agent defaults.
	plain, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	args = strings.Join(plain.(*claudeSession).cmd.Args, " ")
	if !strings.Contains(args, "--model claude-sonnet-4") || !strings.Contains(args, "--effort medium") {
		t.Fatalf("args = %q, want the agent defaults", args)
	}
}
