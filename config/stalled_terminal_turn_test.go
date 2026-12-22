package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRecoverStalledTerminalTurnConfigDefaultsOff(t *testing.T) {
	const project = `
[[projects]]
name = "fixture"
[projects.agent]
type = "fixture"
[[projects.platforms]]
type = "fixture"
`
	for _, tc := range []struct {
		name    string
		setting string
		want    bool
	}{
		{name: "omitted"},
		{name: "explicit false", setting: "recover_stalled_terminal_turn = false"},
		{name: "explicit true", setting: "recover_stalled_terminal_turn = true", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.setting+project), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.RecoverStalledTerminalTurn != tc.want {
				t.Fatalf("recover_stalled_terminal_turn = %t, want %t", cfg.RecoverStalledTerminalTurn, tc.want)
			}
		})
	}
}
