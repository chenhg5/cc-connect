package codex

import (
	"os"
	"slices"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Expose the real configuration capability without starting the CLI to load skills.
type contextBackendTestAgent struct {
	core.Agent
	core.NativeContextCompactionSupporter
}

func TestContextCommandAdvertisementUsesConfiguredBackend(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		backend string
		want    bool
	}{
		{name: "default"},
		{name: "explicit exec", backend: "exec"},
		{name: "app server", backend: "app_server", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{"cmd": executable, "work_dir": t.TempDir()}
			if tc.backend != "" {
				opts["backend"] = tc.backend
			}
			agent, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			testAgent := contextBackendTestAgent{Agent: agent, NativeContextCompactionSupporter: agent.(*Agent)}
			e := core.NewEngine("test", testAgent, nil, "", core.LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			got := slices.ContainsFunc(e.GetAllCommands(), func(c core.BotCommandInfo) bool {
				return c.Command == "context"
			})
			if got != tc.want {
				t.Errorf("registered /context = %v, want %v", got, tc.want)
			}
		})
	}
}
