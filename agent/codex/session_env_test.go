package codex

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

func TestCodexHomeOverridePrecedence(t *testing.T) {
	defaultHome := filepath.Join(t.TempDir(), "default-codex")
	configHome := filepath.Join(t.TempDir(), "config-env-codex")
	virtualHome := filepath.Join(t.TempDir(), "virtual-codex")
	for _, d := range []string{defaultHome, configHome, virtualHome} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if got := resolveEffectiveCodexHome([]string{"CODEX_HOME=" + virtualHome}, defaultHome); got != virtualHome {
		t.Fatalf("resolveEffectiveCodexHome = %q, want %q", got, virtualHome)
	}
	if got := resolveEffectiveCodexHome([]string{"OTHER=1"}, defaultHome); got != defaultHome {
		t.Fatalf("resolveEffectiveCodexHome fallback = %q, want %q", got, defaultHome)
	}

	// Verify applyExplicitCodexHome enforces sessionEnv > opts["codex_home"] > configEnv["CODEX_HOME"]
	// and deduplicates CODEX_HOME across configEnv and os.Environ().
	mergedSession := applyExplicitCodexHome([]string{"CODEX_HOME=" + configHome}, virtualHome)
	if got := getenvFromList(mergedSession, "CODEX_HOME"); got != virtualHome {
		t.Fatalf("applyExplicitCodexHome(session) = %q, want %q", got, virtualHome)
	}
	mergedOpts := applyExplicitCodexHome([]string{"CODEX_HOME=" + configHome}, defaultHome)
	if got := getenvFromList(mergedOpts, "CODEX_HOME"); got != defaultHome {
		t.Fatalf("applyExplicitCodexHome(opts > configEnv) = %q, want %q", got, defaultHome)
	}
	mergedOS := core.MergeEnv([]string{"CODEX_HOME=/os-env-codex"}, mergedOpts)
	codexCount := 0
	for _, kv := range mergedOS {
		if strings.HasPrefix(kv, "CODEX_HOME=") {
			codexCount++
			if kv != "CODEX_HOME="+defaultHome {
				t.Fatalf("unexpected CODEX_HOME %q, want %q", kv, defaultHome)
			}
		}
	}
	if codexCount != 1 {
		t.Fatalf("expected single CODEX_HOME in mergedOS, got %d: %v", codexCount, mergedOS)
	}

	// Verify SkillDirs follows sessionEnv > opts["codex_home"] > configEnv["CODEX_HOME"].
	a := &Agent{
		workDir:   t.TempDir(),
		codexHome: defaultHome,
		configEnv: []string{"CODEX_HOME=" + configHome},
		activeIdx: -1,
	}
	wantOptsSkill := filepath.Join(defaultHome, "skills")
	found := false
	for _, d := range a.SkillDirs() {
		if d == wantOptsSkill {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("SkillDirs(opts > configEnv) missing %q: %v", wantOptsSkill, a.SkillDirs())
	}
	a.SetSessionEnv([]string{"CODEX_HOME=" + virtualHome})
	wantSkill := filepath.Join(virtualHome, "skills")
	found = false
	for _, d := range a.SkillDirs() {
		if d == wantSkill {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("SkillDirs(sessionEnv > opts) missing %q: %v", wantSkill, a.SkillDirs())
	}

	// Verify loadModelsFromCLI and ListSkills follow sessionEnv > opts["codex_home"] > configEnv["CODEX_HOME"].
	if runtime.GOOS != "windows" {
		binDir := t.TempDir()
		helper := filepath.Join(binDir, "fake-codex-meta")
		helperBody := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([^,}]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"model/list"'*)
      if [ "$CODEX_HOME" != "$EXPECT_CODEX_HOME" ]; then exit 4; fi
      printf '{"id":%s,"result":{"data":[{"id":"gpt-5-test","model":"gpt-5-test","displayName":"gpt-5-test"}]}}\n' "$id"
      ;;
    *'"method":"skills/list"'*)
      if [ "$CODEX_HOME" != "$EXPECT_CODEX_HOME" ]; then exit 4; fi
      printf '{"id":%s,"result":{"data":[{"cwd":"%s","skills":[]}]}}\n' "$id" "$(pwd)"
      ;;
  esac
done
`
		if err := os.WriteFile(helper, []byte(helperBody), 0o755); err != nil {
			t.Fatal(err)
		}
		aMeta := &Agent{
			workDir:   t.TempDir(),
			cmd:       helper,
			codexHome: defaultHome,
			configEnv: []string{"CODEX_HOME=" + configHome, "EXPECT_CODEX_HOME=" + defaultHome},
			activeIdx: -1,
		}
		if models, err := aMeta.loadModelsFromCLI(context.Background()); err != nil || len(models) != 1 {
			t.Fatalf("loadModelsFromCLI(opts > configEnv) = (%v, %v), want 1 model", models, err)
		}
		if _, err := aMeta.ListSkills(context.Background()); err != nil {
			t.Fatalf("ListSkills(opts > configEnv) error: %v", err)
		}
		aMeta.SetSessionEnv([]string{"CODEX_HOME=" + virtualHome, "EXPECT_CODEX_HOME=" + virtualHome})
		if models, err := aMeta.loadModelsFromCLI(context.Background()); err != nil || len(models) != 1 {
			t.Fatalf("loadModelsFromCLI(sessionEnv > opts) = (%v, %v), want 1 model", models, err)
		}
		if _, err := aMeta.ListSkills(context.Background()); err != nil {
			t.Fatalf("ListSkills(sessionEnv > opts) error: %v", err)
		}

		// Verify app_server mode respects opts["codex_home"] > configEnv["CODEX_HOME"], sessionEnv > both.
		appScript := filepath.Join(binDir, "fake-codex-appserver")
		appBody := `#!/bin/sh
printf '%s\n' "$CODEX_HOME" > "$APP_CODEX_HOME_OUT"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([^,}]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"userAgent":"codex-test"}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"th-app-1"},"cwd":"%s","model":"gpt-5"}}\n' "$id" "$(pwd)"
      ;;
  esac
done
`
		if err := os.WriteFile(appScript, []byte(appBody), 0o755); err != nil {
			t.Fatal(err)
		}
		aApp := &Agent{
			workDir:   t.TempDir(),
			cmd:       appScript,
			backend:   "app_server",
			mode:      "yolo",
			codexHome: defaultHome,
			configEnv: []string{"CODEX_HOME=" + configHome},
			activeIdx: -1,
		}
		appOutOpts := filepath.Join(binDir, "app-opts.txt")
		sa1, err := aApp.StartSessionWithEnv(context.Background(), "", []string{"APP_CODEX_HOME_OUT=" + appOutOpts})
		if err != nil {
			t.Fatal(err)
		}
		_ = sa1.Close()
		rawAppOpts, err := os.ReadFile(appOutOpts)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(rawAppOpts)); got != defaultHome {
			t.Fatalf("app_server opts > configEnv saw CODEX_HOME=%q, want %q", got, defaultHome)
		}
		appOutSess := filepath.Join(binDir, "app-sess.txt")
		sa2, err := aApp.StartSessionWithEnv(context.Background(), "", []string{
			"CODEX_HOME=" + virtualHome,
			"APP_CODEX_HOME_OUT=" + appOutSess,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = sa2.Close()
		rawAppSess, err := os.ReadFile(appOutSess)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(rawAppSess)); got != virtualHome {
			t.Fatalf("app_server sessionEnv > opts saw CODEX_HOME=%q, want %q", got, virtualHome)
		}
	}
}

func TestCodexStartSessionWithEnv_ConcurrentExecIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	workDir := t.TempDir()
	binDir := t.TempDir()
	defaultHome := filepath.Join(t.TempDir(), "agent-default-codex")
	script := filepath.Join(binDir, "fake-codex")
	body := `#!/bin/sh
echo '{"type":"thread.started","thread_id":"th-1"}'
printf '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"home=%s"}}\n' "$CODEX_HOME"
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		workDir:   workDir,
		cmd:       script,
		backend:   "exec",
		mode:      "yolo",
		codexHome: defaultHome,
		activeIdx: -1,
	}

	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			vHome := filepath.Join(binDir, fmt.Sprintf("codex-%d", idx))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s, err := a.StartSessionWithEnv(ctx, "", []string{"CODEX_HOME=" + vHome})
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
			if gotText != "home="+vHome {
				errs <- fmt.Errorf("session %d got %q, want %q", idx, gotText, "home="+vHome)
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
	_ core.SessionEnvHistoryProvider      = (*Agent)(nil)
	_ core.SessionEnvModelProvider        = (*Agent)(nil)
)

func TestCodexTwoSessionAndBaseDiscoveryIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	t.Setenv("CODEX_HOME", "")
	t.Setenv("OPENAI_API_KEY", "")
	workDir := t.TempDir()
	setupHome := func(label string) (home string, sessID string) {
		t.Helper()
		home = filepath.Join(t.TempDir(), "codex-"+label)
		sessID = "sess-" + label
		skillDir := filepath.Join(home, "skills", "skill-"+label)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
			[]byte("---\nname: skill-"+label+"\ndescription: Desc "+label+"\n---\nPrompt "+label+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sessDir := filepath.Join(home, "sessions", "2026", "12", "17")
		if err := os.MkdirAll(sessDir, 0o755); err != nil {
			t.Fatal(err)
		}
		workDirJSON, err := json.Marshal(workDir)
		if err != nil {
			t.Fatal(err)
		}
		rollout := `{"type":"session_meta","payload":{"id":"` + sessID + `","cwd":` + string(workDirJSON) + `,"source":"vscode"}}` + "\n" +
			`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"history-` + label + `"}]}}` + "\n"
		if err := os.WriteFile(filepath.Join(sessDir, "rollout-2026-12-17T00-00-00-"+sessID+".jsonl"), []byte(rollout), 0o644); err != nil {
			t.Fatal(err)
		}
		cache := `{"models":[{"slug":"cache-model-` + label + `","visibility":"list","supported_in_api":true}]}`
		if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(cache), 0o644); err != nil {
			t.Fatal(err)
		}
		return home, sessID
	}

	homeBase, sessBase := setupHome("base")
	homeAlpha, sessAlpha := setupHome("alpha")
	homeBeta, sessBeta := setupHome("beta")
	homePoison, sessPoison := setupHome("poison")

	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-codex-disc")
	body := `#!/bin/sh
tag="unknown"
case "$CODEX_HOME" in
  *codex-base*) tag="base" ;;
  *codex-alpha*) tag="alpha" ;;
  *codex-beta*) tag="beta" ;;
  *codex-poison*) tag="poison" ;;
esac
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([^,}]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"model/list"'*)
      printf '{"id":%s,"result":{"data":[{"id":"cli-model-%s","model":"cli-model-%s","displayName":"cli-model-%s"}]}}\n' "$id" "$tag" "$tag" "$tag"
      ;;
    *'"method":"skills/list"'*)
      printf '{"id":%s,"result":{"data":[{"cwd":"%s","skills":[{"name":"skill-%s","description":"Desc %s","path":"%s/skills/skill-%s/SKILL.md","enabled":true}]}]}}\n' "$id" "$(pwd)" "$tag" "$tag" "$CODEX_HOME" "$tag"
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		workDir:   workDir,
		cmd:       script,
		codexHome: homeBase,
		activeIdx: -1,
	}

	ctx := context.Background()
	cases := []struct {
		name   string
		env    []string
		home   string
		label  string
		sessID string
	}{
		{"Base", []string{}, homeBase, "base", sessBase},
		{"Alpha", []string{"CODEX_HOME=" + homeAlpha}, homeAlpha, "alpha", sessAlpha},
		{"Beta", []string{"CODEX_HOME=" + homeBeta}, homeBeta, "beta", sessBeta},
	}

	allHomes := []string{homeBase, homeAlpha, homeBeta, homePoison}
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
			if !containsDir(dirs, filepath.Join(tc.home, "skills")) {
				t.Fatalf("[%s] %s SkillDirsWithEnv missing %s/skills: %v", tag, tc.name, tc.home, dirs)
			}
			for _, other := range allHomes {
				if other != tc.home && containsDir(dirs, filepath.Join(other, "skills")) {
					t.Fatalf("[%s] %s SkillDirsWithEnv leaked %s/skills: %v", tag, tc.name, other, dirs)
				}
			}
			skills, err := a.ListSkillsWithEnv(ctx, tc.env)
			if err != nil {
				t.Fatalf("[%s] %s ListSkillsWithEnv: %v", tag, tc.name, err)
			}
			if len(skills) != 1 || skills[0].Name != "skill-"+tc.label {
				t.Fatalf("[%s] %s ListSkillsWithEnv = %#v, want skill-%s", tag, tc.name, skills, tc.label)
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
			if len(models) != 1 || models[0].Name != "cli-model-"+tc.label {
				t.Fatalf("[%s] %s AvailableModelsWithEnv = %#v, want cli-model-%s", tag, tc.name, models, tc.label)
			}
		}
	}

	verifyAll("clean")

	// Poisoning a.sessionEnv must not affect explicit session slices ([]string{}, envAlpha, envBeta),
	// while legacy nil delegates to a.sessionEnv.
	a.SetSessionEnv([]string{"CODEX_HOME=" + homePoison})
	verifyAll("poisoned-sessionEnv")
	poisonedSessions, err := a.ListSessions(ctx)
	if err != nil || len(poisonedSessions) != 1 || poisonedSessions[0].ID != sessPoison {
		t.Fatalf("legacy ListSessions(nil) = (%#v, %v), want %s", poisonedSessions, err, sessPoison)
	}
	a.SetSessionEnv(nil)

	// Offline models_cache.json fallback isolates per CODEX_HOME without cross-session leakage.
	aCache := &Agent{
		workDir:   workDir,
		cmd:       filepath.Join(binDir, "missing-codex"),
		codexHome: homeBase,
		activeIdx: -1,
	}
	for _, tc := range cases {
		models := aCache.AvailableModelsWithEnv(ctx, tc.env)
		if len(models) != 1 || models[0].Name != "cache-model-"+tc.label {
			t.Fatalf("%s offline AvailableModelsWithEnv = %#v, want cache-model-%s", tc.name, models, tc.label)
		}
	}

	// Concurrent discovery across Base, Alpha, Beta under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := 0; i < 10; i++ {
		for _, tc := range cases {
			wg.Add(1)
			go func(name string, env []string, label, sessID string) {
				defer wg.Done()
				if sk, err := a.ListSkillsWithEnv(ctx, env); err != nil || len(sk) != 1 || sk[0].Name != "skill-"+label {
					errs <- fmt.Errorf("%s concurrent skills = (%#v, %v)", name, sk, err)
				}
				if ss, err := a.ListSessionsWithEnv(ctx, env); err != nil || len(ss) != 1 || ss[0].ID != sessID {
					errs <- fmt.Errorf("%s concurrent sessions = (%#v, %v)", name, ss, err)
				}
				if md := a.AvailableModelsWithEnv(ctx, env); len(md) != 1 || md[0].Name != "cli-model-"+label {
					errs <- fmt.Errorf("%s concurrent models = %#v", name, md)
				}
			}(tc.name, tc.env, tc.label, tc.sessID)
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
	if err := a.DeleteSessionWithEnv(ctx, sessAlpha, cases[2].env); err == nil {
		t.Fatal("Beta should not delete Alpha's session")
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
