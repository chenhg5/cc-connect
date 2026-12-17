package opencode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestOpencodeSkillPolicyRespectsSessionEnv(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "oc-cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.json"), []byte(`{"tools":{"skill":false}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	envFn := opencodeEnvLookup([]string{
		"OPENCODE_CONFIG_DIR=" + cfgDir,
		"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=true",
	})
	policy, err := resolveOpencodeSkillPolicy(t.TempDir(), "", envFn)
	if err != nil {
		t.Fatal(err)
	}
	if !policy.disabled {
		t.Fatal("expected resolveOpencodeSkillPolicy to honor OPENCODE_CONFIG_DIR/opencode.json")
	}

	dirs := opencodeSkillDirsFiltered(t.TempDir(), envFn)
	wantSkillDir := filepath.Join(cfgDir, "skills")
	var foundCfgSkill, foundClaude bool
	for _, d := range dirs {
		if d == wantSkillDir {
			foundCfgSkill = true
		}
		if isClaudeCompatSkillDir(d) {
			foundClaude = true
		}
	}
	if !foundCfgSkill {
		t.Fatalf("expected %q in filtered skill dirs %v", wantSkillDir, dirs)
	}
	if foundClaude {
		t.Fatalf("expected Claude compat skill dirs excluded when OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=true: %v", dirs)
	}
}

func TestOpencodeStartSessionWithEnv_ConcurrentRunIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	workDir := t.TempDir()
	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-opencode")
	body := `#!/bin/sh
printf '{"type":"text","sessionID":"ses-oc","part":{"text":"dir=%s disable=%s"}}\n' "$OPENCODE_CONFIG_DIR" "$OPENCODE_DISABLE_CLAUDE_CODE_SKILLS"
printf '{"type":"step_finish","sessionID":"ses-oc","part":{"reason":"stop"}}\n'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		workDir:   workDir,
		cmd:       script,
		mode:      "yolo",
		activeIdx: -1,
	}

	const n = 4
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfgDir := filepath.Join(binDir, fmt.Sprintf("oc-%d", idx))
			disableVal := "0"
			if idx%2 == 1 {
				disableVal = "1"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s, err := a.StartSessionWithEnv(ctx, "", []string{
				"OPENCODE_CONFIG_DIR=" + cfgDir,
				"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=" + disableVal,
			})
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
			want := fmt.Sprintf("dir=%s disable=%s", cfgDir, disableVal)
			if gotText != want {
				errs <- fmt.Errorf("session %d got %q, want %q", idx, gotText, want)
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
	_ core.SessionEnvStarter              = (*Agent)(nil)
	_ core.SessionEnvSkillProvider        = (*Agent)(nil)
	_ core.SessionEnvSkillCatalogProvider = (*Agent)(nil)
	_ core.SessionEnvSessionLister        = (*Agent)(nil)
	_ core.SessionEnvSessionDeleter       = (*Agent)(nil)
	_ core.SessionEnvModelProvider        = (*Agent)(nil)
)

func TestOpencodeTwoSessionAndBaseDiscoveryIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("OPENCODE_DISABLE_CLAUDE_CODE_SKILLS", "")

	workDir := t.TempDir()
	writeSkill := func(root, name, desc string) {
		t.Helper()
		dir := filepath.Join(root, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"),
			[]byte("---\nname: "+name+"\ndescription: "+desc+"\n---\nPrompt for "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	baseCfgDir := filepath.Join(fakeHome, ".config", "opencode")
	dirAlpha := filepath.Join(t.TempDir(), "oc-alpha")
	dirBeta := filepath.Join(t.TempDir(), "oc-beta")
	dirPoison := filepath.Join(t.TempDir(), "oc-poison")

	writeSkill(baseCfgDir, "skill-base", "Base skill")
	writeSkill(filepath.Join(fakeHome, ".claude"), "skill-claude-compat", "Claude compat skill")
	writeSkill(dirAlpha, "skill-alpha", "Alpha skill")
	writeSkill(dirBeta, "skill-beta", "Beta skill")
	writeSkill(dirPoison, "skill-poison", "Poison skill")

	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-opencode-disc")
	body := `#!/bin/sh
tag="base"
case "$OPENCODE_CONFIG_DIR" in
  *oc-alpha*) tag="alpha" ;;
  *oc-beta*) tag="beta" ;;
  *oc-poison*) tag="poison" ;;
esac
case "$1" in
  models)
    printf 'prov/%s-model\n' "$tag"
    ;;
  session)
    case "$2" in
      list)
        printf '[{"id":"oc-sess-%s","title":"oc-title-%s","updated":1700000000000,"created":1700000000000}]\n' "$tag" "$tag"
        ;;
      delete)
        want="oc-sess-$tag"
        if [ "$3" != "$want" ]; then
          echo "session $3 not in $tag" >&2
          exit 3
        fi
        ;;
    esac
    ;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		workDir:        workDir,
		cmd:            script,
		activeIdx:      -1,
		modelCachePath: filepath.Join(t.TempDir(), "model-cache.json"),
	}
	defer func() { _ = a.Stop() }()

	ctx := context.Background()
	envBase := []string{}
	envAlpha := []string{"OPENCODE_CONFIG_DIR=" + dirAlpha, "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=1"}
	envBeta := []string{"OPENCODE_CONFIG_DIR=" + dirBeta}

	// Verify SkillDirsWithEnv replaces ~/.config/opencode/skills when OPENCODE_CONFIG_DIR is overridden,
	// and isolates OPENCODE_DISABLE_CLAUDE_CODE_SKILLS per session.
	containsDir := func(dirs []string, target string) bool {
		for _, d := range dirs {
			if d == target {
				return true
			}
		}
		return false
	}
	baseDirs := a.SkillDirsWithEnv(envBase)
	alphaDirs := a.SkillDirsWithEnv(envAlpha)
	betaDirs := a.SkillDirsWithEnv(envBeta)
	if !containsDir(baseDirs, filepath.Join(baseCfgDir, "skills")) || containsDir(baseDirs, filepath.Join(dirAlpha, "skills")) {
		t.Fatalf("Base SkillDirsWithEnv unexpected: %v", baseDirs)
	}
	if !containsDir(alphaDirs, filepath.Join(dirAlpha, "skills")) || containsDir(alphaDirs, filepath.Join(baseCfgDir, "skills")) || containsDir(alphaDirs, filepath.Join(dirBeta, "skills")) {
		t.Fatalf("Alpha SkillDirsWithEnv leaked base or sibling: %v", alphaDirs)
	}
	for _, d := range alphaDirs {
		if isClaudeCompatSkillDir(d) {
			t.Fatalf("Alpha SkillDirsWithEnv leaked claude compat dir %q: %v", d, alphaDirs)
		}
	}
	if !containsDir(betaDirs, filepath.Join(dirBeta, "skills")) || containsDir(betaDirs, filepath.Join(baseCfgDir, "skills")) || containsDir(betaDirs, filepath.Join(dirAlpha, "skills")) {
		t.Fatalf("Beta SkillDirsWithEnv leaked base or sibling: %v", betaDirs)
	}

	// Populate shared persistentModelCache via Base first; isolated sessions must neither read nor overwrite it.
	baseModels := a.AvailableModelsWithEnv(ctx, envBase)
	if !reflect.DeepEqual(baseModels, []core.ModelOption{{Name: "prov/base-model"}}) {
		t.Fatalf("Base AvailableModelsWithEnv = %#v", baseModels)
	}

	cases := []struct {
		name          string
		env           []string
		wantSkill     string
		forbidSkills  []string
		wantSessionID string
		wantModel     string
	}{
		{"Base", envBase, "skill-base", []string{"skill-alpha", "skill-beta", "skill-poison"}, "oc-sess-base", "prov/base-model"},
		{"Alpha", envAlpha, "skill-alpha", []string{"skill-base", "skill-beta", "skill-poison", "skill-claude-compat"}, "oc-sess-alpha", "prov/alpha-model"},
		{"Beta", envBeta, "skill-beta", []string{"skill-base", "skill-alpha", "skill-poison"}, "oc-sess-beta", "prov/beta-model"},
	}

	verifyAll := func(tag string) {
		t.Helper()
		for _, tc := range cases {
			skills, err := a.ListSkillsWithEnv(ctx, tc.env)
			if err != nil {
				t.Fatalf("[%s] %s ListSkillsWithEnv: %v", tag, tc.name, err)
			}
			names := make(map[string]bool, len(skills))
			for _, sk := range skills {
				names[sk.Name] = true
			}
			if !names[tc.wantSkill] {
				t.Fatalf("[%s] %s ListSkillsWithEnv missing %q in %v", tag, tc.name, tc.wantSkill, names)
			}
			for _, bad := range tc.forbidSkills {
				if names[bad] {
					t.Fatalf("[%s] %s ListSkillsWithEnv leaked %q in %v", tag, tc.name, bad, names)
				}
			}

			sessions, err := a.ListSessionsWithEnv(ctx, tc.env)
			if err != nil {
				t.Fatalf("[%s] %s ListSessionsWithEnv: %v", tag, tc.name, err)
			}
			if len(sessions) != 1 || sessions[0].ID != tc.wantSessionID {
				t.Fatalf("[%s] %s ListSessionsWithEnv = %#v, want %s", tag, tc.name, sessions, tc.wantSessionID)
			}

			models := a.AvailableModelsWithEnv(ctx, tc.env)
			if len(models) != 1 || models[0].Name != tc.wantModel {
				t.Fatalf("[%s] %s AvailableModelsWithEnv = %#v, want %s", tag, tc.name, models, tc.wantModel)
			}
		}
	}

	verifyAll("clean")

	// Verify shared persistentModelCache still contains base model (not Alpha or Beta).
	a.mu.RLock()
	if a.persistentModelCache == nil || len(a.persistentModelCache.Models) != 1 || a.persistentModelCache.Models[0].Name != "prov/base-model" {
		cacheCopy := a.persistentModelCache
		a.mu.RUnlock()
		t.Fatalf("persistentModelCache polluted by isolated session: %#v", cacheCopy)
	}
	a.mu.RUnlock()

	// Poisoning a.sessionEnv must not affect explicit session envs, while nil uses a.sessionEnv.
	a.SetSessionEnv([]string{"OPENCODE_CONFIG_DIR=" + dirPoison})
	verifyAll("poisoned-sessionEnv")
	poisonedModels := a.AvailableModels(ctx)
	if len(poisonedModels) != 1 || poisonedModels[0].Name != "prov/poison-model" {
		t.Fatalf("legacy AvailableModels(nil) = %#v, want prov/poison-model", poisonedModels)
	}
	a.SetSessionEnv(nil)

	// Delete isolation.
	if err := a.DeleteSessionWithEnv(ctx, "oc-sess-alpha", envBeta); err == nil || !strings.Contains(err.Error(), "not in beta") {
		t.Fatalf("Beta DeleteSessionWithEnv(alpha) = %v, want failure", err)
	}
	if err := a.DeleteSessionWithEnv(ctx, "oc-sess-alpha", envAlpha); err != nil {
		t.Fatalf("Alpha DeleteSessionWithEnv(alpha) = %v", err)
	}

	// Concurrent discovery under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := 0; i < 10; i++ {
		for _, tc := range cases {
			wg.Add(1)
			go func(name string, env []string, wantSkill, wantSess, wantModel string) {
				defer wg.Done()
				if sk, err := a.ListSkillsWithEnv(ctx, env); err != nil || len(sk) == 0 {
					errs <- fmt.Errorf("%s concurrent skills = (%#v, %v)", name, sk, err)
				} else {
					var found bool
					for _, s := range sk {
						if s.Name == wantSkill {
							found = true
						}
					}
					if !found {
						errs <- fmt.Errorf("%s concurrent skills missing %s", name, wantSkill)
					}
				}
				if ss, err := a.ListSessionsWithEnv(ctx, env); err != nil || len(ss) != 1 || ss[0].ID != wantSess {
					errs <- fmt.Errorf("%s concurrent sessions = (%#v, %v)", name, ss, err)
				}
				if md := a.AvailableModelsWithEnv(ctx, env); len(md) != 1 || md[0].Name != wantModel {
					errs <- fmt.Errorf("%s concurrent models = %#v", name, md)
				}
			}(tc.name, tc.env, tc.wantSkill, tc.wantSessionID, tc.wantModel)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
