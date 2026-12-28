package pi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestPiSettingsDirAndModelsContextWindowsFromEnv(t *testing.T) {
	piDir := filepath.Join(t.TempDir(), "virtual-pi-agent")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "models.json"), []byte(`{
  "providers": {
    "custom": {
      "models": [{"id": "custom-model", "name": "Custom", "contextWindow": 131072}]
    }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{"PI_CODING_AGENT_DIR=" + piDir}
	if got := piSettingsDirFromEnv(env); got != piDir {
		t.Fatalf("piSettingsDirFromEnv = %q, want %q", got, piDir)
	}
	cw := loadModelsContextWindowsFromEnv(env)
	if cw["custom/custom-model"] != 131072 {
		t.Fatalf("contextWindow = %d, want 131072", cw["custom/custom-model"])
	}
}

func TestPiStartSessionWithEnv_ConcurrentIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	workDir := t.TempDir()
	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-pi")
	body := `#!/bin/sh
printf '{"type":"session","id":"pi-sess-1"}\n'
printf '{"type":"agent_start"}\n'
printf '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"pidir=%s"}}\n' "$PI_CODING_AGENT_DIR"
printf '{"type":"agent_end","messages":[]}\n'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		cmd:     script,
		workDir: workDir,
		mode:    "yolo",
	}

	const n = 4
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			piDir := filepath.Join(binDir, fmt.Sprintf("pi-%d", idx))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s, err := a.StartSessionWithEnv(ctx, "", []string{"PI_CODING_AGENT_DIR=" + piDir})
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = s.Close() }()
			if err := s.Send("ping", "m1", nil, nil); err != nil {
				errs <- err
				return
			}
			var gotText string
			deadline := time.After(4 * time.Second)
		loop:
			for {
				select {
				case ev := <-s.Events():
					if ev.Type == core.EventError {
						errs <- ev.Error
						return
					}
					if ev.Type == core.EventText && ev.Content != "" {
						gotText = ev.Content
					}
					if ev.Done {
						break loop
					}
				case <-deadline:
					errs <- fmt.Errorf("session %d timed out", idx)
					return
				}
			}
			if gotText != "pidir="+piDir {
				errs <- fmt.Errorf("session %d got %q, want %q", idx, gotText, "pidir="+piDir)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

var (
	_ core.SessionEnvStarter         = (*Agent)(nil)
	_ core.SessionEnvSkillProvider   = (*Agent)(nil)
	_ core.SessionEnvSessionLister   = (*Agent)(nil)
	_ core.SessionEnvSessionDeleter  = (*Agent)(nil)
	_ core.SessionEnvHistoryProvider = (*Agent)(nil)
	_ core.SessionEnvModelProvider   = (*Agent)(nil)
)

func TestPiTwoSessionAndBaseDiscoveryIsolation(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("PI_CODING_AGENT_DIR", "")

	workDir := t.TempDir()
	setupPiDir := func(dir, label string) string {
		t.Helper()
		sessID := "pi-sess-" + label
		skillDir := filepath.Join(dir, "skills", "skill-"+label)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
			[]byte("---\nname: skill-"+label+"\ndescription: Desc "+label+"\n---\nPrompt "+label+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sDir := piSessionDirIn(dir, workDir)
		if err := os.MkdirAll(sDir, 0o755); err != nil {
			t.Fatal(err)
		}
		jsonl := `{"type":"session","id":"` + sessID + `","cwd":` + func() string { b, _ := json.Marshal(workDir); return string(b) }() + `}` + "\n" +
			`{"type":"message","message":{"role":"user","content":[{"type":"text","text":"history-` + label + `"}]}}` + "\n"
		if err := os.WriteFile(filepath.Join(sDir, "2026-12-17T00-00-00-000Z_"+sessID+".jsonl"), []byte(jsonl), 0o644); err != nil {
			t.Fatal(err)
		}
		settings, _ := json.Marshal(map[string]any{"enabledModels": []string{"prov-" + label + "/model-" + label}})
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o644); err != nil {
			t.Fatal(err)
		}
		models, _ := json.Marshal(map[string]any{
			"providers": map[string]any{
				"prov-" + label: map[string]any{
					"models": []any{map[string]any{"id": "model-" + label, "name": "Model " + label}},
				},
			},
		})
		if err := os.WriteFile(filepath.Join(dir, "models.json"), models, 0o644); err != nil {
			t.Fatal(err)
		}
		return sessID
	}

	baseDir := filepath.Join(fakeHome, ".pi", "agent")
	dirAlpha := filepath.Join(t.TempDir(), "pi-alpha")
	dirBeta := filepath.Join(t.TempDir(), "pi-beta")
	dirPoison := filepath.Join(t.TempDir(), "pi-poison")

	sessBase := setupPiDir(baseDir, "base")
	sessAlpha := setupPiDir(dirAlpha, "alpha")
	sessBeta := setupPiDir(dirBeta, "beta")
	sessPoison := setupPiDir(dirPoison, "poison")

	a := &Agent{workDir: workDir}
	ctx := context.Background()

	cases := []struct {
		name   string
		env    []string
		dir    string
		label  string
		sessID string
	}{
		{"Base", []string{}, baseDir, "base", sessBase},
		{"Alpha", []string{"PI_CODING_AGENT_DIR=" + dirAlpha}, dirAlpha, "alpha", sessAlpha},
		{"Beta", []string{"PI_CODING_AGENT_DIR=" + dirBeta}, dirBeta, "beta", sessBeta},
	}

	containsDir := func(dirs []string, target string) bool {
		for _, d := range dirs {
			if d == target {
				return true
			}
		}
		return false
	}

	verifyAll := func(tag string) {
		t.Helper()
		for _, tc := range cases {
			dirs := a.SkillDirsWithEnv(tc.env)
			if !containsDir(dirs, filepath.Join(tc.dir, "skills")) {
				t.Fatalf("[%s] %s SkillDirsWithEnv missing %s/skills: %v", tag, tc.name, tc.dir, dirs)
			}
			for _, other := range cases {
				if other.dir != tc.dir && containsDir(dirs, filepath.Join(other.dir, "skills")) {
					t.Fatalf("[%s] %s SkillDirsWithEnv leaked %s/skills: %v", tag, tc.name, other.dir, dirs)
				}
			}

			sessions, err := a.ListSessionsWithEnv(ctx, tc.env)
			if err != nil {
				t.Fatalf("[%s] %s ListSessionsWithEnv: %v", tag, tc.name, err)
			}
			if len(sessions) != 1 || sessions[0].ID != tc.sessID {
				t.Fatalf("[%s] %s ListSessionsWithEnv = %#v, want %s", tag, tc.name, sessions, tc.sessID)
			}

			hist, err := a.GetSessionHistoryWithEnv(ctx, tc.sessID, 10, tc.env)
			if err != nil {
				t.Fatalf("[%s] %s GetSessionHistoryWithEnv: %v", tag, tc.name, err)
			}
			if len(hist) != 1 || hist[0].Content != "history-"+tc.label {
				t.Fatalf("[%s] %s GetSessionHistoryWithEnv = %#v, want history-%s", tag, tc.name, hist, tc.label)
			}

			models := a.AvailableModelsWithEnv(ctx, tc.env)
			wantModel := "prov-" + tc.label + "/model-" + tc.label
			if len(models) != 1 || models[0].Name != wantModel {
				t.Fatalf("[%s] %s AvailableModelsWithEnv = %#v, want %s", tag, tc.name, models, wantModel)
			}
		}
	}

	verifyAll("clean")

	// Poisoning a.sessionEnv must not affect explicit session slices ([]string{}, envAlpha, envBeta),
	// while legacy nil reads a.sessionEnv.
	a.SetSessionEnv([]string{"PI_CODING_AGENT_DIR=" + dirPoison})
	verifyAll("poisoned-sessionEnv")
	poisonedSessions, err := a.ListSessions(ctx)
	if err != nil || len(poisonedSessions) != 1 || poisonedSessions[0].ID != sessPoison {
		t.Fatalf("legacy ListSessions(nil) = (%#v, %v), want %s", poisonedSessions, err, sessPoison)
	}
	a.SetSessionEnv(nil)

	// Concurrent discovery under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := 0; i < 10; i++ {
		for _, tc := range cases {
			wg.Add(1)
			go func(name string, env []string, dir, label, sessID string) {
				defer wg.Done()
				if sd := a.SkillDirsWithEnv(env); !containsDir(sd, filepath.Join(dir, "skills")) {
					errs <- fmt.Errorf("%s concurrent SkillDirs = %v", name, sd)
				}
				if ss, err := a.ListSessionsWithEnv(ctx, env); err != nil || len(ss) != 1 || ss[0].ID != sessID {
					errs <- fmt.Errorf("%s concurrent sessions = (%#v, %v)", name, ss, err)
				}
				if md := a.AvailableModelsWithEnv(ctx, env); len(md) != 1 || md[0].Name != "prov-"+label+"/model-"+label {
					errs <- fmt.Errorf("%s concurrent models = %#v", name, md)
				}
			}(tc.name, tc.env, tc.dir, tc.label, tc.sessID)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Cross-session delete rejection + own-env delete isolation.
	if err := a.DeleteSessionWithEnv(ctx, sessAlpha, cases[2].env); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Beta DeleteSessionWithEnv(alpha) = %v, want not found", err)
	}
	if err := a.DeleteSessionWithEnv(ctx, sessAlpha, cases[1].env); err != nil {
		t.Fatalf("Alpha DeleteSessionWithEnv error: %v", err)
	}
	if ss, err := a.ListSessionsWithEnv(ctx, cases[1].env); err != nil || len(ss) != 0 {
		t.Fatalf("Alpha sessions after delete = (%#v, %v), want empty", ss, err)
	}
	if ss, err := a.ListSessionsWithEnv(ctx, cases[0].env); err != nil || len(ss) != 1 {
		t.Fatalf("Base sessions after Alpha delete = (%#v, %v), want intact", ss, err)
	}
	if ss, err := a.ListSessionsWithEnv(ctx, cases[2].env); err != nil || len(ss) != 1 {
		t.Fatalf("Beta sessions after Alpha delete = (%#v, %v), want intact", ss, err)
	}
}
