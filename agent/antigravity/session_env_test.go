package antigravity

import (
	"context"
	"encoding/json"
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

func TestAntigravityACPGeminiDirAndStateRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	workDir := t.TempDir()
	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-agy-acp")
	body := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "1.5.13"
  exit 0
fi
printf '%s\n' "$*" > "$AGY_ARGS_OUT"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([^,}]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server","version":"1.5.13"}}}\n' "$id"
      ;;
    *'"method":"session/new"'*|*'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp-sess-1"}}\n' "$id"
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
			geminiDir := filepath.Join(binDir, fmt.Sprintf("gemini-%d", idx))
			argsOut := filepath.Join(binDir, fmt.Sprintf("args-%d.txt", idx))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s, err := a.StartSessionWithEnv(ctx, "", []string{
				"AGY_GEMINI_DIR=" + geminiDir,
				"AGY_ARGS_OUT=" + argsOut,
			})
			if err != nil {
				errs <- err
				return
			}
			_ = s.Close()
			rawArgs, err := os.ReadFile(argsOut)
			if err != nil {
				errs <- err
				return
			}
			wantFlag := "--gemini_dir=" + geminiDir
			if !strings.Contains(string(rawArgs), wantFlag) {
				errs <- fmt.Errorf("ACP args = %q, want %q", strings.TrimSpace(string(rawArgs)), wantFlag)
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

	// Verify resolveAgyStateRoot and conversation snapshot helpers honor AGY_GEMINI_DIR.
	virtualGemini := filepath.Join(t.TempDir(), "virtual-agy-gemini")
	if got := resolveAgyStateRoot([]string{"HOME=" + t.TempDir(), "AGY_GEMINI_DIR=" + virtualGemini}); got != virtualGemini {
		t.Fatalf("resolveAgyStateRoot = %q, want %q", got, virtualGemini)
	}
	convDir := agyConversationsDirFor(virtualGemini)
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pre := snapshotAgyConversationsIn(virtualGemini)
	started := time.Now().Add(-time.Second)
	if err := os.WriteFile(filepath.Join(convDir, "conv-isolated.db"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	id, reason := detectNewAgyConversationIn(virtualGemini, pre, started, time.Now().Add(time.Second))
	if id != "conv-isolated" {
		t.Fatalf("detectNewAgyConversationIn = (%q, %q), want conv-isolated", id, reason)
	}
}

func TestAntigravityPrintModeGeminiDirAndPermissionOverlay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	workDir := t.TempDir()
	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-agy-print")
	body := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "1.4.0"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "agy --output-format --print-timeout"
  exit 0
fi
printf '%s\n' "$*" > "$AGY_PRINT_ARGS_OUT"
echo '{"type":"result","conversation_id":"conv-print-1","response":"ok","usage":{"input_tokens":5,"output_tokens":2}}'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	virtualGemini := filepath.Join(t.TempDir(), "virtual-gemini")
	if err := os.MkdirAll(filepath.Join(virtualGemini, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(virtualGemini, "custom_marker.txt"), []byte("isolated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(virtualGemini, "config", "hooks.json"), []byte(`{"otherHook":{"PreToolUse":[]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. yolo mode passes --gemini_dir=<AGY_GEMINI_DIR> directly.
	argsOutYolo := filepath.Join(binDir, "yolo-args.txt")
	aYolo := &Agent{workDir: workDir, cmd: script, mode: "yolo", activeIdx: -1}
	sYolo, err := aYolo.StartSessionWithEnv(context.Background(), "", []string{
		"AGY_GEMINI_DIR=" + virtualGemini,
		"AGY_PRINT_ARGS_OUT=" + argsOutYolo,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sYolo.Send("hi", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-sYolo.Events():
			if ev.Done {
				goto yoloDone
			}
		case <-deadline:
			t.Fatal("timed out waiting for print mode yolo turn")
		}
	}
yoloDone:
	_ = sYolo.Close()
	rawYoloArgs, err := os.ReadFile(argsOutYolo)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawYoloArgs), "--gemini_dir="+virtualGemini) {
		t.Fatalf("yolo print args = %q, want --gemini_dir=%s", string(rawYoloArgs), virtualGemini)
	}

	// 2. default mode builds permission bridge overlay seeded from AGY_GEMINI_DIR (not ~/.gemini).
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if err := os.MkdirAll(filepath.Join(fakeHome, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".gemini", "home_only.txt"), []byte("home"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".gemini", "config", "hooks.json"), []byte(`{"homeLeakHook":{"PreToolUse":[]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	bridge, err := newAgyPermissionBridgeWithBaseDir(context.Background(), make(chan core.Event, 4), virtualGemini)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	overlayDir := bridge.AgyConfigDir()
	if _, err := os.Stat(filepath.Join(overlayDir, "custom_marker.txt")); err != nil {
		t.Fatalf("expected custom_marker.txt mirrored from AGY_GEMINI_DIR: %v", err)
	}
	if _, err := os.Stat(filepath.Join(overlayDir, "home_only.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected ~/.gemini files NOT mirrored into overlay when AGY_GEMINI_DIR is set, err=%v", err)
	}
	hooksData, err := os.ReadFile(filepath.Join(overlayDir, "config", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]json.RawMessage
	if err := json.Unmarshal(hooksData, &hooks); err != nil {
		t.Fatal(err)
	}
	if _, ok := hooks["otherHook"]; !ok {
		t.Fatalf("expected otherHook preserved from AGY_GEMINI_DIR/config/hooks.json, got %v", hooks)
	}
	if _, ok := hooks[agyPermissionHookName]; !ok {
		t.Fatalf("expected %s written to overlay hooks.json", agyPermissionHookName)
	}
	if _, ok := hooks["homeLeakHook"]; ok {
		t.Fatalf("leaked hook from $HOME/.gemini into overlay: %v", hooks)
	}

	// 3. Brand-new isolated AGY_GEMINI_DIR (without pre-existing antigravity-cli/ or tmp/)
	// must get both subdirs created and symlinked so DBs persist past bridge.Close().
	brandNewGemini := filepath.Join(t.TempDir(), "brand-new-gemini")
	freshBridge, err := newAgyPermissionBridgeWithBaseDir(context.Background(), make(chan core.Event, 4), brandNewGemini)
	if err != nil {
		t.Fatal(err)
	}
	freshOverlay := freshBridge.AgyConfigDir()
	for _, sub := range []string{"antigravity-cli", "tmp"} {
		linkPath := filepath.Join(freshOverlay, sub)
		fi, err := os.Lstat(linkPath)
		if err != nil {
			freshBridge.Close()
			t.Fatalf("expected symlink %s: %v", linkPath, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			freshBridge.Close()
			t.Fatalf("expected %s to be a symlink back to %s, got mode %v", linkPath, brandNewGemini, fi.Mode())
		}
		target, err := os.Readlink(linkPath)
		if err != nil || target != filepath.Join(brandNewGemini, sub) {
			freshBridge.Close()
			t.Fatalf("Readlink(%s) = (%q, %v), want %q", linkPath, target, err, filepath.Join(brandNewGemini, sub))
		}
	}
	convDir := filepath.Join(freshOverlay, "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		freshBridge.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "conv-persisted.db"), []byte("sqlite"), 0o644); err != nil {
		freshBridge.Close()
		t.Fatal(err)
	}
	freshBridge.Close()
	if _, err := os.Stat(filepath.Join(brandNewGemini, "antigravity-cli", "conversations", "conv-persisted.db")); err != nil {
		t.Fatalf("conversation DB written via overlay did not persist past bridge.Close(): %v", err)
	}
}

func TestAntigravityTwoSessionAndBaseDiscoveryIsolation(t *testing.T) {
	var (
		_ core.SessionEnvStarter            = (*Agent)(nil)
		_ core.SessionEnvSkillProvider      = (*Agent)(nil)
		_ core.SessionEnvCommandDirProvider = (*Agent)(nil)
		_ core.SessionEnvSessionLister      = (*Agent)(nil)
		_ core.SessionEnvSessionDeleter     = (*Agent)(nil)
		_ core.SessionEnvModelProvider      = (*Agent)(nil)
	)

	home := t.TempDir()
	setTestHome(t, home)
	baseDir := filepath.Join(home, ".gemini")
	dirA := filepath.Join(t.TempDir(), "agy-a")
	dirB := filepath.Join(t.TempDir(), "agy-b")
	workDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	type agyFix struct {
		dir    string
		skill  string
		cmd    string
		sessID string
		model  string
	}
	fixes := []agyFix{
		{dir: baseDir, skill: "agy-skill-base", cmd: "agy-cmd-base", sessID: "agy-sess-base", model: "agy-model-base"},
		{dir: dirA, skill: "agy-skill-a", cmd: "agy-cmd-a", sessID: "agy-sess-a", model: "agy-model-a"},
		{dir: dirB, skill: "agy-skill-b", cmd: "agy-cmd-b", sessID: "agy-sess-b", model: "agy-model-b"},
	}

	for _, f := range fixes {
		if err := os.MkdirAll(filepath.Join(f.dir, "skills", f.skill), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.dir, "skills", f.skill, "SKILL.md"), []byte("---\ndescription: "+f.skill+"\n---\n"+f.skill), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(f.dir, "commands"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.dir, "commands", f.cmd+".md"), []byte("prompt "+f.cmd), 0o644); err != nil {
			t.Fatal(err)
		}
		cliDir, err := agyCLIDirFor(f.dir)
		if err != nil {
			t.Fatal(err)
		}
		writeAgyIndex(t, cliDir, [][]any{
			{f.sessID, "title-" + f.sessID, "", 3, "2026-11-01 01:02:03+00:00", workspaceURIJSON(t, workDir), ""},
		})
	}

	var script string
	if runtime.GOOS != "windows" {
		script = filepath.Join(t.TempDir(), "fake-agy-models")
		body := `#!/bin/sh
if [ "$1" = "models" ]; then
  if [ -n "$AGY_GEMINI_DIR" ]; then
    case "$AGY_GEMINI_DIR" in
      *agy-a*) printf 'agy-model-a\tModel A\n' ;;
      *agy-b*) printf 'agy-model-b\tModel B\n' ;;
      *) printf 'agy-model-other\tOther\n' ;;
    esac
  else
    printf 'agy-model-base\tModel Base\n'
  fi
fi
`
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	a := &Agent{
		workDir:   workDir,
		cmd:       script,
		activeIdx: -1,
	}
	// Poison shared a.sessionEnv to verify explicit per-session calls (including Base []string{})
	// never read shared a.sessionEnv state.
	a.SetSessionEnv([]string{"AGY_GEMINI_DIR=" + dirA})

	envBase := []string{}
	envA := []string{"AGY_GEMINI_DIR=" + dirA}
	envB := []string{"AGY_GEMINI_DIR=" + dirB}

	checkDir := func(t *testing.T, label string, env []string, want, forbid1, forbid2 agyFix) {
		t.Helper()
		sk := core.NewSkillRegistry()
		sk.SetDirs(a.SkillDirsWithEnv(env))
		if sk.Resolve(want.skill) == nil || sk.Resolve(forbid1.skill) != nil || sk.Resolve(forbid2.skill) != nil {
			t.Fatalf("%s SkillDirsWithEnv leak: dirs=%v skills=%v", label, a.SkillDirsWithEnv(env), sk.ListAll())
		}

		cr := core.NewCommandRegistry()
		cr.SetAgentDirs(a.CommandDirsWithEnv(env))
		if _, ok := cr.Resolve(want.cmd); !ok {
			t.Fatalf("%s CommandDirsWithEnv missing %s: %v", label, want.cmd, a.CommandDirsWithEnv(env))
		}
		if _, ok := cr.Resolve(forbid1.cmd); ok {
			t.Fatalf("%s CommandDirsWithEnv leaked %s", label, forbid1.cmd)
		}
		if _, ok := cr.Resolve(forbid2.cmd); ok {
			t.Fatalf("%s CommandDirsWithEnv leaked %s", label, forbid2.cmd)
		}

		sessions, err := a.ListSessionsWithEnv(context.Background(), env)
		if err != nil {
			t.Fatalf("%s ListSessionsWithEnv: %v", label, err)
		}
		if len(sessions) != 1 || sessions[0].ID != want.sessID {
			t.Fatalf("%s ListSessionsWithEnv = %+v, want [%s]", label, sessions, want.sessID)
		}

		if script != "" {
			models := a.AvailableModelsWithEnv(context.Background(), env)
			if len(models) != 1 || models[0].Name != want.model {
				t.Fatalf("%s AvailableModelsWithEnv = %+v, want [%s]", label, models, want.model)
			}
		}
	}

	checkDir(t, "Base", envBase, fixes[0], fixes[1], fixes[2])
	checkDir(t, "SessionA", envA, fixes[1], fixes[0], fixes[2])
	checkDir(t, "SessionB", envB, fixes[2], fixes[0], fixes[1])

	// Concurrent verification under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		for idx, env := range [][]string{envBase, envA, envB} {
			wg.Add(1)
			go func(idx int, env []string) {
				defer wg.Done()
				want := fixes[idx]
				other1 := fixes[(idx+1)%3]
				other2 := fixes[(idx+2)%3]
				sessions, err := a.ListSessionsWithEnv(context.Background(), env)
				if err != nil || len(sessions) != 1 || sessions[0].ID != want.sessID {
					t.Errorf("concurrent ListSessionsWithEnv(%d) = (%+v, %v)", idx, sessions, err)
				}
				sk := core.NewSkillRegistry()
				sk.SetDirs(a.SkillDirsWithEnv(env))
				if sk.Resolve(want.skill) == nil || sk.Resolve(other1.skill) != nil || sk.Resolve(other2.skill) != nil {
					t.Errorf("concurrent SkillDirsWithEnv(%d) leak", idx)
				}
			}(idx, env)
		}
	}
	wg.Wait()

	// DeleteSessionWithEnv isolation: Session B cannot delete Session A's conversation; Session A deletes only its own.
	if err := a.DeleteSessionWithEnv(context.Background(), fixes[1].sessID, envB); err == nil {
		t.Fatal("expected DeleteSessionWithEnv(sessA, envB) to fail")
	}
	if err := a.DeleteSessionWithEnv(context.Background(), fixes[1].sessID, envA); err != nil {
		t.Fatalf("DeleteSessionWithEnv(sessA, envA) = %v", err)
	}
	if gotA, _ := a.ListSessionsWithEnv(context.Background(), envA); len(gotA) != 0 {
		t.Fatalf("expected sessA deleted in dirA, got %+v", gotA)
	}
	if gotB, _ := a.ListSessionsWithEnv(context.Background(), envB); !reflect.DeepEqual(len(gotB), 1) {
		t.Fatalf("expected dirB untouched, got %+v", gotB)
	}
	if gotBase, _ := a.ListSessionsWithEnv(context.Background(), envBase); len(gotBase) != 1 {
		t.Fatalf("expected baseDir untouched, got %+v", gotBase)
	}
}
