package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCommandRegistry_AddAndResolve(t *testing.T) {
	r := NewCommandRegistry()
	r.Add("greet", "Say hello", "Hello {{1}}", "", "", "config")

	cmd, ok := r.Resolve("greet")
	if !ok {
		t.Fatal("expected to resolve 'greet'")
	}
	if cmd.Name != "greet" {
		t.Errorf("Name = %q, want greet", cmd.Name)
	}
	if cmd.Prompt != "Hello {{1}}" {
		t.Errorf("Prompt = %q", cmd.Prompt)
	}
}

func TestCommandRegistry_AddWithOptionsTimeout(t *testing.T) {
	r := NewCommandRegistry()
	// Legacy Add keeps the zero value so existing callers are unaffected.
	r.Add("legacy", "desc", "prompt", "", "", "config")
	legacy, ok := r.Resolve("legacy")
	if !ok {
		t.Fatal("expected to resolve 'legacy'")
	}
	if legacy.Timeout != 0 {
		t.Errorf("legacy Add Timeout = %d, want 0", legacy.Timeout)
	}

	r.AddWithOptions("slow", "desc", "", "sleep 1", "", "config", CommandOptions{Timeout: 300})
	slow, ok := r.Resolve("slow")
	if !ok {
		t.Fatal("expected to resolve 'slow'")
	}
	if slow.Timeout != 300 {
		t.Errorf("AddWithOptions Timeout = %d, want 300", slow.Timeout)
	}
	if slow.Exec != "sleep 1" {
		t.Errorf("AddWithOptions Exec = %q, want %q", slow.Exec, "sleep 1")
	}
}

func TestCommandRegistry_CaseInsensitive(t *testing.T) {
	r := NewCommandRegistry()
	r.Add("Hello", "test", "prompt", "", "", "config")

	_, ok := r.Resolve("hello")
	if !ok {
		t.Error("resolve should be case-insensitive")
	}
}

func TestCommandRegistry_Remove(t *testing.T) {
	r := NewCommandRegistry()
	r.Add("tmp", "temp", "prompt", "", "", "config")

	if !r.Remove("tmp") {
		t.Error("Remove should return true")
	}
	if r.Remove("tmp") {
		t.Error("second Remove should return false")
	}
	if _, ok := r.Resolve("tmp"); ok {
		t.Error("should not resolve after remove")
	}
}

func TestCommandRegistry_ClearSource(t *testing.T) {
	r := NewCommandRegistry()
	r.Add("a", "", "", "", "", "config")
	r.Add("b", "", "", "", "", "config")
	r.Add("c", "", "", "", "", "agent")

	r.ClearSource("config")

	if _, ok := r.Resolve("a"); ok {
		t.Error("'a' should be cleared")
	}
	if _, ok := r.Resolve("c"); !ok {
		t.Error("'c' from agent source should remain")
	}
}

func TestCommandRegistry_AgentDirResolve(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "deploy.md"), []byte("Deploy to production"), 0644)

	r := NewCommandRegistry()
	r.SetAgentDirs([]string{dir})

	cmd, ok := r.Resolve("deploy")
	if !ok {
		t.Fatal("expected to resolve 'deploy' from agent dir")
	}
	if cmd.Source != "agent" {
		t.Errorf("Source = %q, want agent", cmd.Source)
	}
	if cmd.Prompt != "Deploy to production" {
		t.Errorf("Prompt = %q", cmd.Prompt)
	}
}

func TestCommandRegistry_ConfigOverridesAgent(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "deploy.md"), []byte("agent prompt"), 0644)

	r := NewCommandRegistry()
	r.SetAgentDirs([]string{dir})
	r.Add("deploy", "config deploy", "config prompt", "", "", "config")

	cmd, ok := r.Resolve("deploy")
	if !ok {
		t.Fatal("expected to resolve")
	}
	if cmd.Source != "config" {
		t.Errorf("config command should take priority, got source=%q", cmd.Source)
	}
}

func TestCommandRegistry_PathTraversal(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Dir(dir)
	os.WriteFile(filepath.Join(parent, "secret.md"), []byte("secret"), 0644)

	r := NewCommandRegistry()
	r.SetAgentDirs([]string{dir})

	_, ok := r.Resolve("../secret")
	if ok {
		t.Error("path traversal should be blocked")
	}
}

func TestCommandRegistry_ListAll(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "build.md"), []byte("Build project"), 0644)

	r := NewCommandRegistry()
	r.Add("test", "Run tests", "go test ./...", "", "", "config")
	r.SetAgentDirs([]string{dir})

	all := r.ListAll()
	if len(all) < 2 {
		t.Errorf("expected at least 2 commands, got %d", len(all))
	}

	names := map[string]bool{}
	for _, c := range all {
		names[c.Name] = true
	}
	if !names["test"] {
		t.Error("missing 'test' command")
	}
	if !names["build"] {
		t.Error("missing 'build' command from agent dir")
	}
}

func TestExpandPrompt_NoPlaceholders(t *testing.T) {
	got := ExpandPrompt("Do the thing", []string{"arg1"})
	if got != "Do the thing\n\narg1" {
		t.Errorf("got %q", got)
	}
}

func TestExpandPrompt_NoArgs(t *testing.T) {
	got := ExpandPrompt("Just a template", nil)
	if got != "Just a template" {
		t.Errorf("got %q", got)
	}
}

func TestExpandPrompt_Positional(t *testing.T) {
	got := ExpandPrompt("Find user {{1}} in {{2}}", []string{"john", "prod"})
	if got != "Find user john in prod" {
		t.Errorf("got %q", got)
	}
}

func TestExpandPrompt_PositionalDefault(t *testing.T) {
	got := ExpandPrompt("Deploy to {{1:staging}}", nil)
	if got != "Deploy to staging" {
		t.Errorf("got %q", got)
	}
}

func TestExpandPrompt_Star(t *testing.T) {
	got := ExpandPrompt("Search: {{2*}}", []string{"prefix", "foo", "bar", "baz"})
	if got != "Search: foo bar baz" {
		t.Errorf("got %q", got)
	}
}

func TestExpandPrompt_Args(t *testing.T) {
	got := ExpandPrompt("Run with: {{args}}", []string{"a", "b", "c"})
	if got != "Run with: a b c" {
		t.Errorf("got %q", got)
	}
}

func TestExpandPrompt_ArgsDefault(t *testing.T) {
	got := ExpandPrompt("Run with: {{args:defaults}}", nil)
	if got != "Run with: defaults" {
		t.Errorf("got %q", got)
	}
}

func TestMatchSubCommand(t *testing.T) {
	candidates := []string{"list", "add", "del", "delete"}

	tests := []struct {
		input string
		want  string
	}{
		{"list", "list"},
		{"l", "list"},
		{"a", "add"},
		{"del", "del"},
		{"delete", "delete"},
		{"d", "d"}, // ambiguous: del, delete
		{"xyz", "xyz"},
	}

	for _, tt := range tests {
		got := matchSubCommand(tt.input, candidates)
		if got != tt.want {
			t.Errorf("matchSubCommand(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestMatchPrefix(t *testing.T) {
	candidates := []struct {
		names []string
		id    string
	}{
		{[]string{"help"}, "help"},
		{[]string{"provider", "pro"}, "provider"},
		{[]string{"list", "ls"}, "list"},
		{[]string{"new"}, "new"},
	}

	tests := []struct {
		input string
		want  string
	}{
		{"help", "help"},
		{"h", "help"},
		{"provider", "provider"},
		{"pro", "provider"},
		{"p", "provider"},
		{"list", "list"},
		{"ls", "list"},
		{"l", "list"},
		{"new", "new"},
		{"n", "new"},
		{"xyz", ""},
	}

	for _, tt := range tests {
		got := matchPrefix(tt.input, candidates)
		if got != tt.want {
			t.Errorf("matchPrefix(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// TestBuiltinCommandNames_NoCollisions locks the global command namespace:
// every builtin name/alias must be unique, and /bg, /fg resolve as
// abbreviations of the reserved /background, /foreground full names.
func TestBuiltinCommandNames_NoCollisions(t *testing.T) {
	seen := make(map[string]string)
	for _, c := range builtinCommands {
		for _, name := range c.names {
			if prev, ok := seen[name]; ok && prev != c.id {
				t.Fatalf("builtin command %q is defined by both %q and %q", name, prev, c.id)
			}
			seen[name] = c.id
		}
	}

	for input, want := range map[string]string{
		"bg":         "bg",
		"background": "bg",
		"fg":         "fg",
		"foreground": "fg",
	} {
		if got := matchBuiltinCommand(input); got != want {
			t.Errorf("matchBuiltinCommand(%q) = %q, want %q", input, got, want)
		}
	}
	// The new exact-only commands must not perturb existing prefix shortcuts.
	if got := matchBuiltinCommand("f"); got != "search" {
		t.Errorf("matchBuiltinCommand(\"f\") = %q, want search (via /find)", got)
	}
	if got := matchBuiltinCommand("b"); got != "" {
		t.Errorf("matchBuiltinCommand(\"b\") = %q, want ambiguous (bind/btw)", got)
	}
	if got := matchBuiltinCommand("bt"); got != "ps" {
		t.Errorf("matchBuiltinCommand(\"bt\") = %q, want ps (via /btw)", got)
	}
	if got := matchBuiltinCommand("ba"); got != "" {
		t.Errorf("matchBuiltinCommand(\"ba\") = %q, want no prefix match for exact-only /background", got)
	}
	if got := matchBuiltinCommand("fo"); got != "" {
		t.Errorf("matchBuiltinCommand(\"fo\") = %q, want no prefix match for exact-only /foreground", got)
	}
}

// TestResolveBuiltinCommandID_ExactUserCommandWinsOverAlias ensures an exact
// custom command or skill named bg/fg is never silently shadowed by the
// built-in alias, while the reserved canonical names always stay available.
func TestResolveBuiltinCommandID_ExactUserCommandWinsOverAlias(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetBackgroundConfig(true, 3)
	e.commands.Add("bg", "custom background command", "CUSTOM BG", "", "", "test")
	e.commands.Add("new", "custom new command", "CUSTOM NEW", "", "", "test")

	msg := &Message{SessionKey: "test:user", Platform: p.Name(), UserID: "user", ReplyCtx: "ctx"}

	if got := e.resolveBuiltinCommandID(p, msg, "bg"); got != "" {
		t.Fatalf("resolveBuiltinCommandID(bg) = %q, want custom command precedence", got)
	}
	if got := e.resolveBuiltinCommandID(p, msg, "background"); got != "bg" {
		t.Fatalf("resolveBuiltinCommandID(background) = %q, want builtin bg", got)
	}
	// Exact builtins always win, even when a same-named custom command exists.
	if got := e.resolveBuiltinCommandID(p, msg, "new"); got != "new" {
		t.Fatalf("resolveBuiltinCommandID(new) = %q, want builtin new", got)
	}
	// No custom fg -> abbreviation still resolves.
	if got := e.resolveBuiltinCommandID(p, msg, "fg"); got != "fg" {
		t.Fatalf("resolveBuiltinCommandID(fg) = %q, want builtin fg", got)
	}
}

// TestBackgroundCommands_DefaultUnsetEnabledDisabled pins the opt-in default:
// a fresh Engine has background lanes disabled, an explicit enable advertises
// and routes them, and a disable releases the command names again.
func TestBackgroundCommands_DefaultUnsetEnabledDisabled(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	msg := &Message{SessionKey: "test:user", Platform: p.Name(), UserID: "user", ReplyCtx: "ctx"}

	hasCommand := func(name string) bool {
		for _, c := range e.GetAllCommands() {
			if c.Command == name {
				return true
			}
		}
		return false
	}
	assertDisabled := func(stage string) {
		t.Helper()
		if enabled, limit := e.backgroundSettings(); enabled || limit != 0 {
			t.Fatalf("%s: backgroundSettings = (%v, %d), want (false, 0)", stage, enabled, limit)
		}
		for _, name := range []string{"bg", "fg", "background", "foreground"} {
			if got := e.resolveBuiltinCommandID(p, msg, name); got != "" {
				t.Fatalf("%s: %s resolved to %q, want disabled", stage, name, got)
			}
		}
		for _, name := range []string{"background", "foreground", "bg", "fg"} {
			if hasCommand(name) {
				t.Fatalf("%s: menu still advertises %s", stage, name)
			}
		}
	}

	assertDisabled("unset")

	e.SetBackgroundConfig(true, 3)
	if enabled, limit := e.backgroundSettings(); !enabled || limit != 3 {
		t.Fatalf("enabled: backgroundSettings = (%v, %d), want (true, 3)", enabled, limit)
	}
	for _, name := range []string{"background", "foreground"} {
		if !hasCommand(name) {
			t.Fatalf("enabled: menu does not advertise %s", name)
		}
	}
	if got := e.resolveBuiltinCommandID(p, msg, "background"); got != "bg" {
		t.Fatalf("enabled: resolveBuiltinCommandID(background) = %q, want bg", got)
	}
	if got := e.resolveBuiltinCommandID(p, msg, "foreground"); got != "fg" {
		t.Fatalf("enabled: resolveBuiltinCommandID(foreground) = %q, want fg", got)
	}

	e.SetBackgroundConfig(false, 3)
	assertDisabled("disabled")
}

// TestBackgroundCommands_DisabledFreesNames verifies that turning the feature
// off removes all four command names from the menu and lets them fall through
// instead of being intercepted — including to a same-named custom command.
func TestBackgroundCommands_DisabledFreesNames(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetBackgroundConfig(false, 3)

	msg := &Message{SessionKey: "test:user", Platform: p.Name(), UserID: "user", ReplyCtx: "ctx"}
	for _, cmd := range []string{"/bg", "/fg", "/background", "/foreground"} {
		if e.handleCommand(p, msg, cmd) {
			t.Fatalf("disabled %s should fall through, not be handled", cmd)
		}
	}
	for _, c := range e.GetAllCommands() {
		if c.Command == "background" || c.Command == "foreground" ||
			c.Command == "bg" || c.Command == "fg" {
			t.Fatalf("disabled background commands still advertised: %q", c.Command)
		}
	}

	// A custom command with a freed name must run rather than being swallowed.
	e.commands.Add("bg", "custom background command", "CUSTOM BG", "", "", "test")
	if !e.handleCommand(p, msg, "/bg") {
		t.Fatal("custom /bg should run when the builtin background feature is disabled")
	}
}

// TestResolveBuiltinCommandID_OnlyBgFgAliasesYield locks the intentionally
// narrow precedence change: only the new bg/fg aliases yield to exact custom
// commands or agent skills. Long-standing aliases such as "sessions" keep
// their historical builtin meaning, so adding this feature cannot change them.
func TestResolveBuiltinCommandID_OnlyBgFgAliasesYield(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.commands.Add("sessions", "custom sessions command", "CUSTOM SESSIONS", "", "", "test")
	e.commands.Add("btw", "custom btw command", "CUSTOM BTW", "", "", "test")

	msg := &Message{SessionKey: "test:user", Platform: p.Name(), UserID: "user", ReplyCtx: "ctx"}
	if got := e.resolveBuiltinCommandID(p, msg, "sessions"); got != "list" {
		t.Fatalf("resolveBuiltinCommandID(sessions) = %q, want builtin list", got)
	}
	if got := e.resolveBuiltinCommandID(p, msg, "btw"); got != "ps" {
		t.Fatalf("resolveBuiltinCommandID(btw) = %q, want builtin ps", got)
	}
}

// TestGetAllCommands_ShadowedAliasStillListsBoth verifies menu discoverability
// when a custom command shadows the /bg alias: the builtin is advertised by its
// canonical name and the custom command keeps the short name.
func TestGetAllCommands_ShadowedAliasStillListsBoth(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &resultAgent{session: &stubAgentSession{}}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetBackgroundConfig(true, 3)
	e.commands.Add("bg", "custom background command", "CUSTOM BG", "", "", "test")

	foundCustom, foundCanonical := false, false
	for _, c := range e.GetAllCommands() {
		switch c.Command {
		case "bg":
			foundCustom = true
		case "background":
			foundCanonical = true
		}
	}
	if !foundCustom || !foundCanonical {
		t.Fatalf("menu must list both custom bg and builtin background; got custom=%v canonical=%v", foundCustom, foundCanonical)
	}
}

func TestAllowList(t *testing.T) {
	tests := []struct {
		allow  string
		user   string
		expect bool
	}{
		{"", "anyone", true},
		{"*", "anyone", true},
		{"user1", "user1", true},
		{"user1", "USER1", true},
		{"user1,user2", "user2", true},
		{"user1, user2", "user2", true},
		{"user1", "user3", false},
		{" user1 , user2 ", "user2", true},
	}

	for _, tt := range tests {
		got := AllowList(tt.allow, tt.user)
		if got != tt.expect {
			t.Errorf("AllowList(%q, %q) = %v, want %v", tt.allow, tt.user, got, tt.expect)
		}
	}
}
