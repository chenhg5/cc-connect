package macos_release

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReleaseAll_MacSigningPrecedesPackaging(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("release packaging requires a Unix shell")
	}
	for _, name := range []string{"make", "tar"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("release tool unavailable: %s", name)
		}
	}

	if _, err := exec.LookPath("sha256sum"); err != nil {
		if _, err := exec.LookPath("shasum"); err != nil {
			t.Skip("no SHA-256 checksum command available")
		}
	}

	for _, tc := range []struct {
		name        string
		verifyExit  string
		wantSuccess bool
	}{
		{"both signatures verified", "0", true},
		{"verification failure aborts packaging", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dist := filepath.Join(dir, "dist")
			shim := func(name, script string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			shim("go", `
while [ "$1" != -o ]; do shift; done
printf '%s\n' built > "$2"
`)
			shim("codesign", `
for binary do :; done
case "$1" in
  --force) printf '%s\n' signed >> "$binary" ;;
  --verify)
    grep -qx signed "$binary"
    exit "$VERIFY_EXIT"
    ;;
  *) exit 1 ;;
esac
`)
			cmd := exec.Command("make", "-o", "web", "-o", "clean", "release-all",
				"PLATFORMS=darwin/amd64 darwin/arm64", "VERSION=test", "DIST="+dist, "MACOS_SIGN=1")
			cmd.Dir = "../../.."
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"MACOS_SIGN_IDENTITY=Test Identity", "VERIFY_EXIT="+tc.verifyExit)
			output, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantSuccess {
				t.Fatalf("release succeeded = %v, want %v\n%s", err == nil, tc.wantSuccess, output)
			}
			checksums := filepath.Join(dist, "checksums.txt")
			if tc.wantSuccess {
				content, err := os.ReadFile(checksums)
				if err != nil || strings.Count(string(content), ".tar.gz") != 2 || strings.Contains(string(content), "checksums.txt") {
					t.Fatalf("unexpected checksums: %s (%v)", content, err)
				}
			} else if _, err := os.Stat(checksums); !os.IsNotExist(err) {
				t.Fatalf("failed signing must not generate checksums: %v", err)
			}
			for _, arch := range []string{"amd64", "arm64"} {
				binary := "cc-connect-test-darwin-" + arch
				archive := filepath.Join(dist, binary+".tar.gz")
				if !tc.wantSuccess {
					if _, err := os.Stat(archive); !os.IsNotExist(err) {
						t.Fatalf("failed signing must precede packaging: %v", err)
					}
					continue
				}
				content, err := exec.Command("tar", "-xOzf", archive, binary).CombinedOutput()
				if err != nil || !strings.Contains(string(content), "signed\n") {
					t.Fatalf("archive missing signed binary: %s (%v)", content, err)
				}
			}
		})
	}
}
