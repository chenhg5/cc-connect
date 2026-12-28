package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestConfiguredModels_BoundaryConditions(t *testing.T) {
	a := &Agent{
		providers: []core.ProviderConfig{
			{Models: []core.ModelOption{{Name: "first"}}},
			{Models: []core.ModelOption{{Name: "second"}}},
		},
	}

	tests := []struct {
		name      string
		activeIdx int
		wantNil   bool
		wantName  string
	}{
		{name: "negative index", activeIdx: -1, wantNil: true},
		{name: "out of range", activeIdx: 2, wantNil: true},
		{name: "valid index", activeIdx: 1, wantName: "second"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a.activeIdx = tt.activeIdx
			got := a.configuredModels()
			if tt.wantNil {
				if got != nil {
					t.Fatalf("configuredModels() = %v, want nil", got)
				}
				return
			}
			if len(got) != 1 || got[0].Name != tt.wantName {
				t.Fatalf("configuredModels() = %v, want %q", got, tt.wantName)
			}
		})
	}
}

func TestGetModel_PrefersActiveProviderModel(t *testing.T) {
	a := &Agent{
		cmd:   writeFakeAgy(t, fakeAgyHelpNew, ""),
		model: "gemini-2.5-flash",
		providers: []core.ProviderConfig{
			{Name: "google", Model: "gemini-2.5-pro"},
		},
		activeIdx: 0,
	}

	if got := a.GetModel(); got != "gemini-2.5-pro" {
		t.Fatalf("GetModel() = %q, want gemini-2.5-pro", got)
	}
}

func TestGetModel_EmptyWhenAgyCannotTakeModel(t *testing.T) {
	// Turns drop --model on this agy, so the configured model must not be
	// reported as the one in use.
	old := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpOld, ""), model: "gemini-3.8-flash", activeIdx: -1}
	if got := old.GetModel(); got != "" {
		t.Fatalf("GetModel() on an agy without --model = %q, want empty", got)
	}
	failed := &Agent{cmd: writeFakeAgy(t, "", ""), model: "gemini-3.8-flash", activeIdx: -1}
	if got := failed.GetModel(); got != "" {
		t.Fatalf("GetModel() when the probe fails = %q, want empty", got)
	}
	supported := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpNew, ""), model: "gemini-3.8-flash", activeIdx: -1}
	if got := supported.GetModel(); got != "gemini-3.8-flash" {
		t.Fatalf("GetModel() on an agy with --model = %q, want gemini-3.8-flash", got)
	}
}

func TestGetModel_NoProbeWithoutModel(t *testing.T) {
	script := writeFakeAgy(t, fakeAgyHelpNew, "")
	a := &Agent{cmd: script, activeIdx: -1}
	if got := a.GetModel(); got != "" {
		t.Fatalf("GetModel() = %q, want empty", got)
	}
	if probes := readLines(t, script+".probes"); len(probes) != 0 {
		t.Fatalf("agy --help ran %d times, want 0 when no model is configured", len(probes))
	}
}

func TestAgyModelFamilies_FollowCLIReasoningSupport(t *testing.T) {
	out := "Fetching available models...\n" +
		"gemini-3.8-flash-high\tGemini 3.8 Flash (High)\n" +
		"gemini-3.8-flash-low\tGemini 3.8 Flash (Low)\n" +
		"gemini-3.8-flash-ultra-high\tGemini 3.8 Flash (Ultra-High)\n" +
		"claude-sonnet-4-6\tClaude Sonnet 4.6 (Thinking)\n" +
		"gemini-pro-orchestrator-neon\tOrchestrator (Neon)\n" +
		"gemini-pro-orchestrator\tOrchestrator (Carbon)\n" +
		"unrelated-high\tUnrelated High\n" +
		"\n"
	models := parseAgyModels(out)
	legacy := parseAgyHelp("--model <model>")
	const current = "gemini-3.8-flash-ultra-high"
	unchanged := collapseAgyModelVariants(models, legacy.supportedEfforts(), current)
	if len(unchanged) != 7 || unchanged[0].Name != "gemini-3.8-flash-high" || unchanged[1].Name != "gemini-3.8-flash-low" {
		t.Fatalf("model variants should remain selectable without --effort, got %+v", unchanged)
	}

	modern := parseAgyHelp("--model <model>\n--effort Reasoning effort (low|high|ultra-high)")
	got := collapseAgyModelVariants(models, modern.supportedEfforts(), current)
	if len(got) != 5 {
		t.Fatalf("model families = %+v, want 5 models", got)
	}
	if got[0].Name != "gemini-3.8-flash" || got[0].Desc != "Gemini 3.8 Flash" {
		t.Fatalf("first model = %+v", got[0])
	}
	if got[0].CurrentVariantID != current {
		t.Fatalf("selected variant ID = %q, want %q", got[0].CurrentVariantID, current)
	}
	if got[1].Name != "claude-sonnet-4-6" || got[2].Name != "gemini-pro-orchestrator-neon" ||
		got[3].Name != "gemini-pro-orchestrator" || got[4].Name != "unrelated-high" {
		t.Fatalf("non-effort variants were changed: %+v", got[1:])
	}
}

func TestAvailableModels_UsesAgyModels(t *testing.T) {
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\n[ \"$1\" = models ] || exit 1\nprintf 'Fetching available models...\\nmodel-a\\tModel A\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &Agent{cmd: script, activeIdx: -1}
	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "model-a" {
		t.Fatalf("AvailableModels = %+v, want model-a from agy", got)
	}
}

func TestAvailableModels_UsesAgyModelsThroughCmdPrefix(t *testing.T) {
	// cmd = ["env", "<agy>"]: the binary is "env" and agy lives in the extra
	// args, so the listing must run "env <agy> models", not "env models".
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\n[ \"$1\" = models ] || exit 1\nprintf 'model-a\\tModel A\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &Agent{cmd: "env", cliExtraArgs: []string{script}, activeIdx: -1}
	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "model-a" {
		t.Fatalf("AvailableModels = %+v, want model-a from agy through the prefix", got)
	}
}

func TestReasoningEffort(t *testing.T) {
	script := writeFakeAgy(t, "  --effort <low|medium|high>  Reasoning effort\n", "")
	a := &Agent{cmd: script, activeIdx: -1}
	a.SetReasoningEffort("HIGH")
	if got := a.GetReasoningEffort(); got != "high" {
		t.Fatalf("effort = %q, want high", got)
	}
	a.SetReasoningEffort("bogus")
	if got := a.GetReasoningEffort(); got != "" {
		t.Fatalf("effort = %q, want empty for unknown value", got)
	}
}

func TestSkillDirs_IncludesAgentsAndGemini(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	workDir := filepath.Join(t.TempDir(), "ws")

	a := &Agent{workDir: workDir}
	dirs := a.SkillDirs()
	want := []string{
		filepath.Join(workDir, ".agents", "skills"),
		filepath.Join(workDir, ".gemini", "skills"),
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".gemini", "skills"),
	}
	if len(dirs) != len(want) {
		t.Fatalf("SkillDirs() = %v, want %v", dirs, want)
	}
	for i := range want {
		if dirs[i] != want[i] {
			t.Fatalf("SkillDirs()[%d] = %q, want %q", i, dirs[i], want[i])
		}
	}
}

func TestWorkDirConcurrentAccess_NoRace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := &Agent{workDir: t.TempDir()}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if idx%2 == 0 {
					a.SetWorkDir(filepath.Join(t.TempDir(), "ws"))
				} else {
					_ = a.SkillDirs()
					_ = a.CommandDirs()
					_ = a.ProjectMemoryFile()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestAvailableModelsUsesAgySubscriptionCatalog(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	cmd := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nprintf 'gemini-pro-orchestrator-neon\tOrchestrator (Neon)\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	a := &Agent{cmd: cmd, activeIdx: -1, workDir: t.TempDir()}
	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "gemini-pro-orchestrator-neon" {
		t.Fatalf("subscription catalog = %+v", got)
	}
}

func TestValidateModelRejectsInvalidAndAllowsEffortBaseIDs(t *testing.T) {
	a := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpNew, ""), activeIdx: 0, providers: []core.ProviderConfig{{Models: []core.ModelOption{{Name: "gemini-4-neon-high", Desc: "Gemini 4 Neon (High)"}, {Name: "gemini-pro-orchestrator-neon", Desc: "Orchestrator (Neon)"}}}}}
	for _, id := range []string{"gemini-4-neon", "Gemini 4 Neon (High)", "gemini-pro-orchestrator-neon"} {
		if err := a.ValidateModel(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.ValidateModel(context.Background(), "nonexistent-model"); err == nil {
		t.Fatal("accepted invalid model")
	}
	a.effort = "high"
	a.SetModel("gemini-pro-orchestrator-neon")
	if a.GetReasoningEffort() != "" || len(a.AvailableReasoningEfforts()) != 0 {
		t.Fatal("orchestrator kept effort")
	}
}

func TestOrchestratorSettingsAndStaleEffortReachTheSession(t *testing.T) {
	a := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpNew, ""), workDir: t.TempDir(), model: "gemini-pro-orchestrator-neon", effort: "high", planner: "Gemini 4 Neon (High)", executor: "Gemini 4 Hydrogen (High)", mode: "yolo", activeIdx: -1}
	session, err := a.StartSession(context.Background(), "long-native-session")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close test session: %v", err)
		}
	})
	s := session.(*antigravitySession)
	model, effort := s.supportedModelAndEffort()
	args := s.buildAntigravityArgs("long-native-session", true, "yolo", "", model, effort, "continue")
	for _, arg := range args {
		if arg == "--effort" {
			t.Fatal("orchestrator got stale effort")
		}
	}
	for i, arg := range args {
		if arg == "--settings" && i+1 < len(args) {
			var settings map[string]map[string]string
			if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
				t.Fatal(err)
			}
			if settings["orchestrator"]["planner"] != "Gemini 4 Neon (High)" || settings["orchestrator"]["executor"] != "Gemini 4 Hydrogen (High)" {
				t.Fatalf("settings=%v", settings)
			}
			return
		}
	}
	t.Fatal("missing orchestrator settings")
}

func TestSessionEffortForEffectiveModel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		model  string
		effort string
	}{
		{name: "bare Orchestrator", model: "gemini-pro-orchestrator"},
		{name: "suffixed Orchestrator", model: "gemini-pro-orchestrator-neon"},
		{name: "Orchestrator display label", model: "Orchestrator (Carbon)"},
		{name: "ordinary model", model: "gemini-4-neon", effort: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpNew, ""), workDir: t.TempDir(), model: tc.model, effort: "high", activeIdx: -1}
			if got := len(a.AvailableReasoningEfforts()) > 0; got != (tc.effort != "") {
				t.Errorf("offers effort = %t, want %t", got, tc.effort != "")
			}
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := session.Close(); err != nil {
					t.Errorf("close test session: %v", err)
				}
			})
			s := session.(*antigravitySession)
			model, effort := s.supportedModelAndEffort()
			args := s.buildAntigravityArgs("", true, "yolo", "", model, effort, "continue")
			got := ""
			for i, arg := range args {
				if arg == "--effort" {
					if i+1 == len(args) {
						t.Fatal("--effort has no value")
					}
					got = args[i+1]
					break
				}
			}
			if got != tc.effort {
				t.Errorf("CLI effort = %q, want %q", got, tc.effort)
			}
		})
	}
}

func TestValidateModelWithoutCatalogDefersToCLI(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	for _, tc := range []struct {
		name, script string
	}{
		{name: "older CLI shows labels only", script: "printf 'Gemini 4 Neon (High)\n'"},
		{name: "CLI unavailable", script: "exit 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := filepath.Join(dir, "agy")
			if err := os.WriteFile(cmd, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			a := &Agent{cmd: cmd, activeIdx: -1, workDir: dir}
			if err := a.ValidateModel(context.Background(), "Gemini 4 Neon (High)"); err != nil {
				t.Fatalf("cannot accept a manual model without a catalog: %v", err)
			}
			for _, unsafe := range []string{"--help", "model\nname"} {
				if err := a.ValidateModel(context.Background(), unsafe); err == nil {
					t.Errorf("accepted malformed model %q", unsafe)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := a.ValidateModel(ctx, "Gemini 4 Neon (High)"); err != context.Canceled {
				t.Errorf("canceled validation = %v, want context.Canceled", err)
			}
		})
	}
}

func TestValidateModelSlowCatalogDoesNotConsumeSwitchDeadline(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	dir := t.TempDir()
	cmd := filepath.Join(dir, "agy")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nexec sleep 20\n"), 0700); err != nil {
		t.Fatal(err)
	}
	a := &Agent{cmd: cmd, activeIdx: -1, workDir: dir}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := a.ValidateModel(ctx, "Gemini 4 Neon (High)"); err != nil {
		t.Fatalf("slow catalog blocked manual model switch: %v", err)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("catalog consumed caller's deadline: %v", err)
	}
}

// The wrapper waits for a child that inherits stdout. Killing the wrapper
// leaves the child's descriptor open, unlike a wrapper that execs sleep.
func TestValidateModelBoundsDescendantHeldCatalogPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a POSIX shell")
	}
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "manual switch after catalog timeout"},
		{name: "caller cancellation", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := filepath.Join(dir, "agy")
			script := `#!/bin/sh
d=$(dirname "$0")
(
	: > "$d/child-ready"
	i=0
	while [ ! -f "$d/release-child" ] && [ "$i" -lt 120 ]; do
		sleep 0.05
		i=$((i+1))
	done
	: > "$d/child-done"
) &
printf 'some-other-model\tOther Model\n'
wait
`
			if err := os.WriteFile(cmd, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.WriteFile(filepath.Join(dir, "release-child"), nil, 0600); err != nil {
					t.Error(err)
					return
				}
				awaitCatalogFixtureFile(t, dir, "child-done")
			})

			a := &Agent{cmd: cmd, activeIdx: -1, workDir: dir}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result := make(chan error, 1)
			start := time.Now()
			go func() { result <- a.ValidateModel(ctx, "manual-model") }()
			awaitCatalogFixtureFile(t, dir, "child-ready")
			if tc.cancel {
				cancel()
			}
			err := <-result
			if tc.cancel {
				if err != context.Canceled {
					t.Fatalf("canceled validation = %v, want context.Canceled", err)
				}
			} else if err != nil || ctx.Err() != nil {
				t.Fatalf("catalog blocked manual switching: validation = %v, caller = %v", err, ctx.Err())
			}
			if elapsed := time.Since(start); elapsed >= 5*time.Second {
				t.Fatalf("catalog waited %v for a descendant to close stdout", elapsed)
			}
		})
	}
}

func awaitCatalogFixtureFile(t *testing.T, dir, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("fixture did not create %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An unknown reasoning effort comes straight from user input (/reasoning or
// config); the warning must report that it was ignored without echoing it.
func TestNormalizeEffortWarningDoesNotLogRawInput(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Malformed input is dropped by normalizeEffort itself.
	const malformed = "test effort input must not leak"
	if got := normalizeEffort("  " + malformed + "  "); got != "" {
		t.Fatalf("normalizeEffort(malformed) = %q, want empty", got)
	}
	// A well-formed value the installed agy does not list is dropped by
	// SetReasoningEffort after the capability check.
	const unlisted = "test-effort-input-must-not-leak"
	a := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpNew, ""), activeIdx: -1}
	a.SetReasoningEffort(unlisted)
	if got := a.GetReasoningEffort(); got != "" {
		t.Fatalf("SetReasoningEffort(unlisted) kept %q, want empty", got)
	}

	out := buf.String()
	for _, want := range []string{"ignoring unknown reasoning effort", "reasoning effort not supported by this agy"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected warning %q, got log:\n%s", want, out)
		}
	}
	for _, secret := range []string{malformed, unlisted} {
		if strings.Contains(strings.ToLower(out), secret) {
			t.Fatalf("raw reasoning effort input %q leaked into log output:\n%s", secret, out)
		}
	}
}
