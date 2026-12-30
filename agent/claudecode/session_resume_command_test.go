package claudecode

import "testing"

func TestSessionResumeCommand(t *testing.T) {
	const validID = "228355f9-6bd6-4219-a9b1-a4e13ab2a1a5"
	agent := &Agent{cmd: "/custom/claude"}
	for _, tc := range []struct {
		id   string
		want string
	}{
		{id: validID, want: "claude --resume " + validID},
		{id: ""},
		{id: "not-a-session-id"},
		{id: validID + " --print"},
		{id: validID + "\nother-command"},
	} {
		if got := agent.SessionResumeCommand(tc.id); got != tc.want {
			t.Errorf("SessionResumeCommand(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}
