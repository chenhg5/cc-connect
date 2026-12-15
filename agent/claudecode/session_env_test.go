package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestClaudeConfigHomeFromEnv_SessionEnvOverridesConfigEnv(t *testing.T) {
	env := []string{
		"CLAUDE_CONFIG_DIR=/tmp/from-config",
		"OTHER=1",
		"CLAUDE_CONFIG_DIR=/tmp/from-session",
	}
	if got := configHomeFromEnv(env); got != "/tmp/from-session" {
		t.Fatalf("configHomeFromEnv = %q, want /tmp/from-session", got)
	}
}

func TestClaudeValidateSessionIDWithEnv_IsolatedDirs(t *testing.T) {
	workDir := t.TempDir()
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		t.Fatal(err)
	}
	dirA := filepath.Join(t.TempDir(), "claude-a")
	dirB := filepath.Join(t.TempDir(), "claude-b")

	encoded := encodeClaudeProjectKey(absWorkDir)
	projDirA := filepath.Join(dirA, "projects", encoded)
	if err := os.MkdirAll(projDirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDirA, "sess-a.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		workDir:   workDir,
		configEnv: []string{"CLAUDE_CONFIG_DIR=" + dirB},
		activeIdx: -1,
	}

	// Default configEnv points to dirB where sess-a does not exist.
	if a.ValidateSessionID(context.Background(), "sess-a", "") {
		t.Fatal("ValidateSessionID should not find sess-a under dirB")
	}
	// Session-scoped env pointing to dirA must override configEnv and succeed.
	if !a.ValidateSessionIDWithEnv(context.Background(), "sess-a", "", []string{"CLAUDE_CONFIG_DIR=" + dirA}) {
		t.Fatal("ValidateSessionIDWithEnv(dirA) = false, want true")
	}
	// Session-scoped env pointing elsewhere must return false without mutating shared agent state.
	if a.ValidateSessionIDWithEnv(context.Background(), "sess-a", "", []string{"CLAUDE_CONFIG_DIR=" + dirB}) {
		t.Fatal("ValidateSessionIDWithEnv(dirB) = true, want false")
	}

	// Verify SkillDirs reflects sessionEnv override when present.
	a.SetSessionEnv([]string{"CLAUDE_CONFIG_DIR=" + dirA})
	skills := a.SkillDirs()
	wantSkill := filepath.Join(dirA, "skills")
	found := false
	for _, d := range skills {
		if d == wantSkill {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("SkillDirs %v did not include %q", skills, wantSkill)
	}
}

func TestClaudeStartSessionWithEnv_ConcurrentIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script fixture")
	}
	workDir := t.TempDir()
	binDir := t.TempDir()
	script := filepath.Join(binDir, "fake-claude")
	// Fake claude stream-json process: prints its CLAUDE_CONFIG_DIR once on first stdin line.
	body := `#!/bin/sh
while IFS= read -r _line; do
  printf '{"type":"assistant","message":{"content":[{"type":"text","text":"cfg=%s"}]}}\n' "$CLAUDE_CONFIG_DIR"
  printf '{"type":"result","subtype":"success","session_id":"sid-1","is_error":false}\n'
done
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{
		workDir:   workDir,
		cmd:       script,
		configEnv: []string{"CLAUDE_CONFIG_DIR=" + filepath.Join(binDir, "default-cfg")},
		activeIdx: -1,
	}

	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfgDir := filepath.Join(binDir, fmt.Sprintf("cfg-%d", idx))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s, err := a.StartSessionWithEnv(ctx, "", []string{"CLAUDE_CONFIG_DIR=" + cfgDir})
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
					if ev.Content != "" {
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
			if gotText != "cfg="+cfgDir {
				errs <- fmt.Errorf("session %d got %q, want %q", idx, gotText, "cfg="+cfgDir)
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

func TestClaudeTwoSessionAndBaseDiscoveryIsolation(t *testing.T) {
	var (
		_ core.SessionEnvStarter            = (*Agent)(nil)
		_ core.SessionEnvValidator          = (*Agent)(nil)
		_ core.SessionEnvSkillProvider      = (*Agent)(nil)
		_ core.SessionEnvCommandDirProvider = (*Agent)(nil)
		_ core.SessionEnvSessionLister      = (*Agent)(nil)
		_ core.SessionEnvSessionDeleter     = (*Agent)(nil)
		_ core.SessionEnvHistoryProvider    = (*Agent)(nil)
		_ core.SessionEnvModelProvider      = (*Agent)(nil)
	)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	baseDir := filepath.Join(home, ".claude")
	dirA := filepath.Join(t.TempDir(), "claude-a")
	dirB := filepath.Join(t.TempDir(), "claude-b")
	workDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		t.Fatal(err)
	}
	encoded := encodeClaudeProjectKey(absWorkDir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("x-api-key") {
		case "key-a":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-model-a", "display_name": "A"}}})
		case "key-b":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-model-b", "display_name": "B"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-model-base", "display_name": "Base"}}})
		}
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_API_KEY", "key-base")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	type ccFix struct {
		dir     string
		skill   string
		cmd     string
		sessID  string
		histMsg string
		model   string
		env     []string
	}
	fixes := []ccFix{
		{dir: baseDir, skill: "cc-skill-base", cmd: "cc-cmd-base", sessID: "cc-sess-base", histMsg: "hist-base", model: "claude-model-base", env: []string{}},
		{dir: dirA, skill: "cc-skill-a", cmd: "cc-cmd-a", sessID: "cc-sess-a", histMsg: "hist-a", model: "claude-model-a", env: []string{"CLAUDE_CONFIG_DIR=" + dirA, "ANTHROPIC_API_KEY=key-a"}},
		{dir: dirB, skill: "cc-skill-b", cmd: "cc-cmd-b", sessID: "cc-sess-b", histMsg: "hist-b", model: "claude-model-b", env: []string{"CLAUDE_CONFIG_DIR=" + dirB, "ANTHROPIC_API_KEY=key-b"}},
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
		projDir := filepath.Join(f.dir, "projects", encoded)
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		jsonl := fmt.Sprintf(`{"type":"user","timestamp":"2026-12-01T00:00:00Z","message":{"role":"user","content":"%s"}}`+"\n", f.histMsg)
		if err := os.WriteFile(filepath.Join(projDir, f.sessID+".jsonl"), []byte(jsonl), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	a := &Agent{
		workDir:   workDir,
		activeIdx: -1,
	}
	// Poison shared a.sessionEnv to ensure explicit per-session queries ignore it.
	a.SetSessionEnv([]string{"CLAUDE_CONFIG_DIR=" + dirA})

	for idx, f := range fixes {
		other1 := fixes[(idx+1)%3]
		other2 := fixes[(idx+2)%3]

		skDirs := a.SkillDirsWithEnv(f.env)
		for _, d := range skDirs {
			if strings.HasPrefix(d, other1.dir) || strings.HasPrefix(d, other2.dir) {
				t.Fatalf("SkillDirsWithEnv(%s) leaked foreign dir %q: %v", f.dir, d, skDirs)
			}
		}
		sk := core.NewSkillRegistry()
		sk.SetDirs(skDirs)
		if sk.Resolve(f.skill) == nil || sk.Resolve(other1.skill) != nil || sk.Resolve(other2.skill) != nil {
			t.Fatalf("SkillDirsWithEnv(%s) skills mismatch: %v", f.dir, sk.ListAll())
		}

		cr := core.NewCommandRegistry()
		cr.SetAgentDirs(a.CommandDirsWithEnv(f.env))
		if _, ok := cr.Resolve(f.cmd); !ok {
			t.Fatalf("CommandDirsWithEnv(%s) missing %s", f.dir, f.cmd)
		}
		if _, ok := cr.Resolve(other1.cmd); ok {
			t.Fatalf("CommandDirsWithEnv(%s) leaked %s", f.dir, other1.cmd)
		}
		if _, ok := cr.Resolve(other2.cmd); ok {
			t.Fatalf("CommandDirsWithEnv(%s) leaked %s", f.dir, other2.cmd)
		}

		if !a.ValidateSessionIDWithEnv(context.Background(), f.sessID, workDir, f.env) {
			t.Fatalf("ValidateSessionIDWithEnv(%s) false for own session", f.dir)
		}
		if a.ValidateSessionIDWithEnv(context.Background(), other1.sessID, workDir, f.env) || a.ValidateSessionIDWithEnv(context.Background(), other2.sessID, workDir, f.env) {
			t.Fatalf("ValidateSessionIDWithEnv(%s) leaked foreign session", f.dir)
		}

		sessions, err := a.ListSessionsWithEnv(context.Background(), f.env)
		if err != nil || len(sessions) != 1 || sessions[0].ID != f.sessID {
			t.Fatalf("ListSessionsWithEnv(%s) = (%+v, %v), want [%s]", f.dir, sessions, err, f.sessID)
		}

		hist, err := a.GetSessionHistoryWithEnv(context.Background(), f.sessID, 10, f.env)
		if err != nil || len(hist) != 1 || hist[0].Content != f.histMsg {
			t.Fatalf("GetSessionHistoryWithEnv(%s) = (%+v, %v), want %q", f.dir, hist, err, f.histMsg)
		}
		if _, err := a.GetSessionHistoryWithEnv(context.Background(), other1.sessID, 10, f.env); err == nil {
			t.Fatalf("GetSessionHistoryWithEnv(%s) read foreign session %s", f.dir, other1.sessID)
		}

		models := a.AvailableModelsWithEnv(context.Background(), f.env)
		if len(models) != 1 || models[0].Name != f.model {
			t.Fatalf("AvailableModelsWithEnv(%s) = %+v, want [%s]", f.dir, models, f.model)
		}
	}

	// Concurrent verification under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		for idx, f := range fixes {
			wg.Add(1)
			go func(idx int, f ccFix) {
				defer wg.Done()
				other1 := fixes[(idx+1)%3]
				other2 := fixes[(idx+2)%3]
				sessions, err := a.ListSessionsWithEnv(context.Background(), f.env)
				if err != nil || len(sessions) != 1 || sessions[0].ID != f.sessID {
					t.Errorf("concurrent ListSessionsWithEnv(%d) = (%+v, %v)", idx, sessions, err)
				}
				sk := core.NewSkillRegistry()
				sk.SetDirs(a.SkillDirsWithEnv(f.env))
				if sk.Resolve(f.skill) == nil || sk.Resolve(other1.skill) != nil || sk.Resolve(other2.skill) != nil {
					t.Errorf("concurrent SkillDirsWithEnv(%d) leak", idx)
				}
				hist, err := a.GetSessionHistoryWithEnv(context.Background(), f.sessID, 10, f.env)
				if err != nil || len(hist) != 1 || hist[0].Content != f.histMsg {
					t.Errorf("concurrent GetSessionHistoryWithEnv(%d) = (%+v, %v)", idx, hist, err)
				}
			}(idx, f)
		}
	}
	wg.Wait()

	// Delete isolation.
	if err := a.DeleteSessionWithEnv(context.Background(), fixes[1].sessID, fixes[2].env); err == nil {
		t.Fatal("expected DeleteSessionWithEnv(sessA, envB) to fail")
	}
	if err := a.DeleteSessionWithEnv(context.Background(), fixes[1].sessID, fixes[1].env); err != nil {
		t.Fatalf("DeleteSessionWithEnv(sessA, envA) = %v", err)
	}
	if gotA, _ := a.ListSessionsWithEnv(context.Background(), fixes[1].env); len(gotA) != 0 {
		t.Fatalf("expected sessA deleted, got %+v", gotA)
	}
	if gotB, _ := a.ListSessionsWithEnv(context.Background(), fixes[2].env); len(gotB) != 1 {
		t.Fatalf("expected dirB untouched, got %+v", gotB)
	}
	if gotBase, _ := a.ListSessionsWithEnv(context.Background(), fixes[0].env); len(gotBase) != 1 {
		t.Fatalf("expected baseDir untouched, got %+v", gotBase)
	}
}
