// Package build_tags guards the Makefile's selective-compilation contract.
//
// The Makefile decides which plugins are compiled in by deriving `no_<name>`
// build tags from AGENTS / PLATFORMS_INCLUDE / EXCLUDE, using the ALL_AGENTS
// and ALL_PLATFORMS lists as the universe. Both halves of that contract fail
// silently when they drift, so they are pinned here:
//
//   - a plugin tag missing from ALL_* is never emitted, so the plugin cannot be
//     deselected and is silently forced into a PLATFORMS_INCLUDE build;
//   - a second -tags flag on the command line replaces the first instead of
//     adding to it, so any target that appends its own -tags loses the
//     selection computed above.
package build_tags

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// repoRoot walks up from the test's working directory to the module root.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "Makefile")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repo root from %s", dir)
		}
		dir = parent
	}
}

func readMakefile(t *testing.T, root string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	return string(body)
}

// varList returns the whitespace-separated words assigned to name by the
// single := assignment in the Makefile. Duplicate assignments are a bug in
// their own right (the last one silently wins), so that is rejected here.
func varList(t *testing.T, makefile, name string) []string {
	t.Helper()
	line := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\s*:=\s*(.*)$`)
	matches := line.FindAllStringSubmatch(makefile, -1)
	if len(matches) != 1 {
		t.Fatalf("%s is defined %d times in the Makefile, want exactly 1", name, len(matches))
	}
	return strings.Fields(matches[0][1])
}

// dryRunBuild returns the single `go build` command `make -n` would execute.
func dryRunBuild(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("make", append([]string{"-n"}, args...)...)
	cmd.Dir = root
	// Keep the dry run from depending on the caller's environment.
	cmd.Env = append(os.Environ(), "AGENTS=", "PLATFORMS_INCLUDE=", "EXCLUDE=", "NO_WEB=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make -n %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	var builds []string
	for _, ln := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "go build") {
			builds = append(builds, strings.TrimSpace(ln))
		}
	}
	if len(builds) != 1 {
		t.Fatalf("make -n %s produced %d `go build` lines, want 1:\n%s",
			strings.Join(args, " "), len(builds), out)
	}
	return builds[0]
}

var tagsFlag = regexp.MustCompile(`-tags\s+'([^']*)'`)

// tagsOf extracts the build tags from a go build command line and fails when
// -tags is passed more than once, since go keeps only the last occurrence.
func tagsOf(t *testing.T, line string) map[string]bool {
	t.Helper()
	matches := tagsFlag.FindAllStringSubmatch(line, -1)
	if len(matches) != 1 {
		t.Fatalf("-tags passed %d times, want exactly 1 (repeated -tags replaces the earlier value):\n%s",
			len(matches), line)
	}
	tags := map[string]bool{}
	for _, tag := range strings.Fields(matches[0][1]) {
		tags[tag] = true
	}
	return tags
}

func TestMakefileDeclaresEveryPluginTag(t *testing.T) {
	root := repoRoot(t)
	makefile := readMakefile(t, root)

	agents := varList(t, makefile, "ALL_AGENTS")
	platforms := varList(t, makefile, "ALL_PLATFORMS")
	extras := varList(t, makefile, "ALL_EXTRAS")

	declared := map[string]bool{}
	for _, name := range append(append(append([]string{}, agents...), platforms...), extras...) {
		declared[name] = true
	}

	// Every plugin file gates on exactly one `no_<name>` tag; that name has to
	// be in the lists above or the tag can never be emitted.
	files, err := filepath.Glob(filepath.Join(root, "cmd", "cc-connect", "plugin_*.go"))
	if err != nil {
		t.Fatalf("glob plugin_*.go: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no plugin_*.go files found")
	}
	constraint := regexp.MustCompile(`(?m)^//go:build\s+!no_([a-z0-9_]+)\s*$`)
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		m := constraint.FindStringSubmatch(string(body))
		if m == nil {
			t.Errorf("%s: expected a `//go:build !no_<name>` constraint", filepath.Base(file))
			continue
		}
		if !declared[m[1]] {
			t.Errorf("%s gates on `no_%s` but %q is missing from ALL_AGENTS/ALL_PLATFORMS/ALL_EXTRAS; "+
				"the tag is never emitted, so this plugin cannot be deselected",
				filepath.Base(file), m[1], m[1])
		}
	}
}

// TestEveryGatedFileHasDisabledCounterpart guards the other half of the
// no_yuanbao bug: main.go references these symbols unconditionally, so the
// enabled and the disabled file have to agree on the signature. A gated file
// without a counterpart (the old yuanbao.go) means the "excluded" build either
// fails to compile or silently keeps the package.
func TestEveryGatedFileHasDisabledCounterpart(t *testing.T) {
	root := repoRoot(t)

	pairs := []struct{ enabled, disabled string }{
		{"yuanbao.go", "yuanbao_disabled.go"},
		{"antigravity_hook.go", "antigravity_hook_disabled.go"},
		{"tuitui.go", "tuitui_disabled.go"},
	}
	for _, pair := range pairs {
		t.Run(pair.enabled, func(t *testing.T) {
			enabledBody, err := os.ReadFile(filepath.Join(root, "cmd", "cc-connect", pair.enabled))
			if err != nil {
				t.Fatalf("read %s: %v", pair.enabled, err)
			}
			if !strings.Contains(string(enabledBody), "//go:build !no_") {
				t.Errorf("%s imports a platform/agent package but has no `//go:build !no_<name>` constraint, "+
					"so an excluded build still compiles that plugin", pair.enabled)
			}
			if _, err := os.Stat(filepath.Join(root, "cmd", "cc-connect", pair.disabled)); err != nil {
				t.Errorf("%s has no %s counterpart, so building with the `no_` tag fails: %v",
					pair.enabled, pair.disabled, err)
			}
		})
	}
}

func TestBuildTagsStayInOneFlag(t *testing.T) {
	root := repoRoot(t)

	// deliverable regression: build-noweb used to append its own -tags, which
	// silently discarded whatever AGENTS/PLATFORMS_INCLUDE/EXCLUDE had selected.
	tags := tagsOf(t, dryRunBuild(t, root, "build-noweb", "AGENTS=claudecode", "PLATFORMS_INCLUDE=feishu"))
	for _, want := range []string{"no_web", "no_codex", "no_telegram", "no_yuanbao"} {
		if !tags[want] {
			t.Errorf("build-noweb with AGENTS=claudecode PLATFORMS_INCLUDE=feishu: missing tag %q; got %v",
				want, sortedKeys(tags))
		}
	}
	if tags["no_claudecode"] || tags["no_feishu"] {
		t.Errorf("build-noweb excluded the requested plugins: %v", sortedKeys(tags))
	}
}

func TestPlatformIncludeHonoursHyphenatedNames(t *testing.T) {
	root := repoRoot(t)

	// The registered name is `wps-agentspace` while the build tag is
	// `no_wps_agentspace`. Both spellings have to select it.
	for _, input := range []string{"wps-agentspace", "wps_agentspace"} {
		t.Run(input, func(t *testing.T) {
			tags := tagsOf(t, dryRunBuild(t, root, "build", "PLATFORMS_INCLUDE="+input))
			if tags["no_wps_agentspace"] {
				t.Errorf("PLATFORMS_INCLUDE=%s excluded wps-agentspace: %v", input, sortedKeys(tags))
			}
			if !tags["no_feishu"] {
				t.Errorf("PLATFORMS_INCLUDE=%s did not exclude feishu: %v", input, sortedKeys(tags))
			}
		})
	}
}

func TestPlatformIncludeExcludesUndeclaredPlatforms(t *testing.T) {
	root := repoRoot(t)

	// A platform missing from ALL_PLATFORMS can never be deselected, so it
	// leaks into every PLATFORMS_INCLUDE build.
	tags := tagsOf(t, dryRunBuild(t, root, "build", "PLATFORMS_INCLUDE=feishu"))
	for _, want := range []string{"no_yuanbao", "no_wps_agentspace", "no_wps_xiezuo", "no_telegram"} {
		if !tags[want] {
			t.Errorf("PLATFORMS_INCLUDE=feishu: missing tag %q; got %v", want, sortedKeys(tags))
		}
	}
	if tags["no_feishu"] {
		t.Errorf("PLATFORMS_INCLUDE=feishu excluded feishu: %v", sortedKeys(tags))
	}
}

func TestExcludeEmitsTagForEveryTarget(t *testing.T) {
	root := repoRoot(t)

	tags := tagsOf(t, dryRunBuild(t, root, "build", "EXCLUDE=yuanbao,reasonix,wps-xiezuo"))
	for _, want := range []string{"no_yuanbao", "no_reasonix", "no_wps_xiezuo"} {
		if !tags[want] {
			t.Errorf("EXCLUDE=yuanbao,reasonix,wps-xiezuo: missing tag %q; got %v", want, sortedKeys(tags))
		}
	}

	// Only the requested exclusions, nothing else.
	got := sortedKeys(tags)
	want := []string{"goolm", "no_reasonix", "no_wps_xiezuo", "no_yuanbao"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("EXCLUDE=yuanbao,reasonix,wps-xiezuo tags = %v, want %v", got, want)
	}
}

func TestUnknownPluginNamesAreRejected(t *testing.T) {
	root := repoRoot(t)

	// A typo used to be a no-op: `PLATFORMS_INCLUDE=feshu` silently excluded
	// every platform including the one meant to be built.
	cmd := exec.Command("make", "-n", "build", "PLATFORMS_INCLUDE=feshu")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make -n build PLATFORMS_INCLUDE=feshu: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "unknown agent/platform") {
		t.Errorf("typo'd platform name produced no warning:\n%s", out)
	}
}

// TestExcludedBuildDropsPluginPackage compiles a real build with the exclusion
// tag and checks the plugin package is gone. `no_yuanbao` used to be a no-op:
// the build succeeded and the binary kept every byte of the Yuanbao client,
// because cmd/cc-connect/yuanbao.go imported the package unconditionally.
func TestExcludedBuildDropsPluginPackage(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary; skipped under -short")
	}
	root := repoRoot(t)

	cmd := exec.Command("go", "list", "-tags", "no_yuanbao", "-deps", "./cmd/cc-connect")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "cc-connect/platform/yuanbao") {
		t.Errorf("`go list -tags no_yuanbao` still pulls in platform/yuanbao")
	}
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
