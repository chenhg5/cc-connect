package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBridgeMessagingTransport(t *testing.T) {
	const project = "[[projects]]\nname = 'demo'\n[projects.agent]\ntype = 'claudecode'\n"
	const platform = "[[projects.platforms]]\ntype = 'telegram'\n"
	const bridge = "[bridge]\nenabled = true\ntoken = 'test-token'\n"
	tests := []struct {
		name, contents, strictError, permissiveError string
	}{
		{"static only", project + platform, "", ""},
		{"bridge only", bridge + project, "", ""},
		{"both", bridge + project + platform, "", ""},
		{"bridge omitted", project, "needs at least one", ""},
		{"bridge disabled", "[bridge]\nenabled = false\n" + project, "needs at least one", ""},
		{"mixed projects", bridge + project + strings.Replace(project+platform, "demo", "static", 1), "", ""},
		{"invalid platform", bridge + project + "[[projects.platforms]]\n", "platforms[0].type is required", "platforms[0].type is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.contents), 0600); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []struct {
				name string
				load func(string) (*Config, error)
				want string
			}{
				{"strict", Load, tc.strictError},
				{"permissive", LoadPermissive, tc.permissiveError},
			} {
				cfg, err := mode.load(path)
				if mode.want == "" {
					if err != nil {
						t.Errorf("%s load: %v", mode.name, err)
					} else if tc.name == "bridge only" && len(cfg.Projects[0].Platforms) != 0 {
						t.Errorf("%s load added a static platform", mode.name)
					}
				} else if err == nil || !strings.Contains(err.Error(), mode.want) {
					t.Errorf("%s load: got %v, want %q", mode.name, err, mode.want)
				}
			}
		})
	}
}
