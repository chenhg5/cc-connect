package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSemverCompare(t *testing.T) {
	tests := []struct {
		a, b string
		want int // >0, <0, or 0
	}{
		{"v1.0.0", "v1.0.0", 0},
		{"v1.0.1", "v1.0.0", 1},
		{"v1.0.0", "v1.0.1", -1},
		{"v2.0.0", "v1.9.9", 1},
		{"v1.1.0", "v1.0.9", 1},

		// pre-release vs release
		{"v1.0.0", "v1.0.0-beta.1", 1},
		{"v1.0.0-beta.1", "v1.0.0", -1},

		// pre-release ordering
		{"v1.0.0-beta.2", "v1.0.0-beta.1", 1},
		{"v1.0.0-beta.1", "v1.0.0-beta.2", -1},
		{"v1.0.0-beta.1", "v1.0.0-beta.1", 0},

		// different pre-release prefixes
		{"v1.0.0-rc.1", "v1.0.0-beta.1", 1}, // "rc" > "beta" lexicographically
		{"v1.0.0-alpha.1", "v1.0.0-beta.1", -1},

		// without 'v' prefix
		{"1.0.0", "1.0.0", 0},
		{"1.0.1", "1.0.0", 1},
	}

	for _, tt := range tests {
		got := semverCompare(tt.a, tt.b)
		if (tt.want > 0 && got <= 0) || (tt.want < 0 && got >= 0) || (tt.want == 0 && got != 0) {
			t.Errorf("semverCompare(%q, %q) = %d, want sign %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestParseSemver(t *testing.T) {
	s := parseSemver("v1.2.3-beta.4")
	if s.major != 1 || s.minor != 2 || s.patch != 3 {
		t.Errorf("parsed %+v, want 1.2.3", s)
	}
	if s.pre != "beta.4" {
		t.Errorf("pre = %q, want beta.4", s.pre)
	}
	if s.preNum != 4 {
		t.Errorf("preNum = %d, want 4", s.preNum)
	}
}

func TestParseSemver_NoPreRelease(t *testing.T) {
	s := parseSemver("v2.0.0")
	if s.major != 2 || s.minor != 0 || s.patch != 0 {
		t.Errorf("parsed %+v, want 2.0.0", s)
	}
	if s.pre != "" {
		t.Errorf("pre = %q, want empty", s.pre)
	}
}

func TestParseSemver_Invalid(t *testing.T) {
	s := parseSemver("not-a-version")
	if s.major != 0 && s.minor != 0 && s.patch != 0 {
		t.Errorf("expected zero semver for invalid input, got %+v", s)
	}
}

// A source build injected with `git describe --tags --dirty` carries a
// "-N-gHASH[-dirty]" suffix after the tag's pre-release. Comparing the raw
// string treated "beta.5" < "beta.5-3-g..." lexicographically, so /upgrade
// reported "already up to date" even when a newer release existed and never
// recognised the build as at-or-after the tag it was cut from.
func TestSemverCompare_GitDescribeSuffix(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		// A build 3 commits past the tag equals the tag for update purposes.
		{"v1.5.7-beta.5-3-g165fa630-dirty", "v1.5.7-beta.5", 0},
		{"v1.5.7-beta.5", "v1.5.7-beta.5-3-g165fa630-dirty", 0},
		// A dirty checkout of the tag itself.
		{"v1.5.7-beta.5-dirty", "v1.5.7-beta.5", 0},
		// A newer release must still be recognised as newer.
		{"v1.5.7-beta.6", "v1.5.7-beta.5-3-g165fa630-dirty", 1},
		{"v1.5.7-beta.5-3-g165fa630-dirty", "v1.5.7-beta.6", -1},
		// Numeric pre-release segments, not lexicographic ("beta.10" > "beta.2").
		{"v1.5.7-beta.10", "v1.5.7-beta.2-3-g165fa630-dirty", 1},
	}
	for _, tt := range tests {
		got := semverCompare(tt.a, tt.b)
		if (tt.want > 0 && got <= 0) || (tt.want < 0 && got >= 0) || (tt.want == 0 && got != 0) {
			t.Errorf("semverCompare(%q, %q) = %d, want sign %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestParseSemver_GitDescribeSuffix(t *testing.T) {
	s := parseSemver("v1.5.7-beta.5-3-g165fa630-dirty")
	if s.major != 1 || s.minor != 5 || s.patch != 7 {
		t.Errorf("parsed %+v, want 1.5.7", s)
	}
	if s.pre != "beta.5" {
		t.Errorf("pre = %q, want beta.5", s.pre)
	}
	if s.preNum != 5 {
		t.Errorf("preNum = %d, want 5", s.preNum)
	}

	dirty := parseSemver("v1.5.7-beta.5-dirty")
	if dirty.pre != "beta.5" {
		t.Errorf("dirty: pre = %q, want beta.5", dirty.pre)
	}

	// A plain describe hash with no tag (no pre-release) is still parseable.
	hash := parseSemver("v1.5.7-3-g165fa630")
	if hash.major != 1 || hash.minor != 5 || hash.patch != 7 || hash.pre != "" {
		t.Errorf("hash build parsed %+v, want 1.5.7 with empty pre", hash)
	}
}

func TestNormalizeVersion(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"1.0.0", "v1.0.0"},
		{"v1.0.0", "v1.0.0"},
		{" v1.0.0 ", "v1.0.0"},
		{"  2.3.4", "v2.3.4"},
	}
	for _, tt := range tests {
		got := normalizeVersion(tt.in)
		if got != tt.want {
			t.Errorf("normalizeVersion(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// The updater must target this fork's releases. Upstream releases do not carry
// fork-only fixes, and upstream's Gitee mirror lagged behind GitHub, so a
// zh-locale /upgrade used to download an older build than GitHub's latest.
func TestUpdateSourceIsThisFork(t *testing.T) {
	const wantRepo = "dengchenlong/cc-connect"
	if updateRepository != wantRepo {
		t.Fatalf("updateRepository = %q, want %q", updateRepository, wantRepo)
	}
	if got := githubReleasesAPI; got != "https://api.github.com/repos/"+wantRepo+"/releases" {
		t.Errorf("githubReleasesAPI = %q", got)
	}
	if got := githubDownload; got != "https://github.com/"+wantRepo+"/releases/download" {
		t.Errorf("githubDownload = %q", got)
	}
}

func TestGiteeDownloadFallbackIsThisFork(t *testing.T) {
	const wantRepo = "deng_chenlong/cc-connect"
	if giteeRepository != wantRepo {
		t.Fatalf("giteeRepository = %q, want %q", giteeRepository, wantRepo)
	}
	if got := giteeDownload; got != "https://gitee.com/"+wantRepo+"/releases/download" {
		t.Errorf("giteeDownload = %q", got)
	}
	// Version discovery must stay on GitHub so a lagging Gitee mirror cannot
	// make the updater pick an older release.
	if got := githubReleasesAPI; got != "https://api.github.com/repos/dengchenlong/cc-connect/releases" {
		t.Errorf("githubReleasesAPI = %q", got)
	}
}

// On Windows a junction in an executable's ancestor path (e.g. an npm prefix
// linked to another drive) makes filepath.EvalSymlinks fail even though the
// path is usable. The update must fall back to the original path instead of
// aborting with "resolve symlinks: The system cannot find the path specified".
func TestResolveExecutablePathFallsBackOnError(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "does-not-exist", "cc-connect.exe")
	if got := resolveExecutablePath(missing); got != missing {
		t.Errorf("resolveExecutablePath(%q) = %q, want original path", missing, got)
	}

	real := filepath.Join(dir, "cc-connect.exe")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := resolveExecutablePath(real); got != real {
		t.Errorf("resolveExecutablePath(%q) = %q, want %q", real, got, real)
	}
}
