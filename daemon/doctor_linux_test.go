//go:build linux

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doctorProcStat(start string) string {
	fields := strings.Fields("S " + strings.Repeat("0 ", 19))
	fields[19] = start
	return "10 (cc-connect (test)) " + strings.Join(fields, " ")
}

func doctorProcFixture(t *testing.T) (string, *Meta) {
	t.Helper()
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(root, "exe")); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	if err := os.Symlink(cwd, filepath.Join(root, "cwd")); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(root, "stat"):       doctorProcStat("123"),
		filepath.Join(root, "cmdline"):    "cc-connect\x00",
		filepath.Join(root, "environ"):    "HOME=/private-home\x00PATH=/private-path\x00TOKEN=sentinel-secret\x00UNREQUESTED=do-not-capture\x00",
		filepath.Join(cwd, "config.toml"): "# config",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root, &Meta{BinaryPath: exe}
}

func TestReadDaemonProcessSnapshot(t *testing.T) {
	root, meta := doctorProcFixture(t)
	snapshot, reason := readProcessEnvironment(root, meta, []string{"TOKEN"})
	if snapshot == nil || reason != "" {
		t.Fatalf("reason=%s", reason)
	}
	if len(snapshot.env) != 3 || snapshot.env["TOKEN"] != "sentinel-secret" {
		t.Fatal("incorrect environment selection")
	}
	if _, ok := snapshot.env["UNREQUESTED"]; ok {
		t.Fatal("unrequested value captured")
	}
}

func TestReadDaemonProcessFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, file, body, want string }{
		{"arguments", "cmdline", "cc-connect\x00--config\x00private-config\x00", "process_arguments_unverified"},
		{"empty-command", "cmdline", "", "process_arguments_unverified"},
		{"stat", "stat", "malformed", "process_identity_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, meta := doctorProcFixture(t)
			if err := os.WriteFile(filepath.Join(root, tc.file), []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			if snapshot, reason := readProcessEnvironment(root, meta, nil); snapshot != nil || reason != tc.want {
				t.Fatalf("reason=%s", reason)
			}
		})
	}
	t.Run("identity", func(t *testing.T) {
		root, meta := doctorProcFixture(t)
		meta.BinaryPath = filepath.Join(root, "stat")
		if snapshot, reason := readProcessEnvironment(root, meta, nil); snapshot != nil || reason != "process_identity_mismatch" {
			t.Fatalf("reason=%s", reason)
		}
	})
	t.Run("pid-reuse", func(t *testing.T) {
		root, meta := doctorProcFixture(t)
		count := 0
		read := func(path string) ([]byte, error) {
			if filepath.Base(path) == "stat" {
				count++
				if count == 2 {
					return []byte(doctorProcStat("456")), nil
				}
			}
			return os.ReadFile(path)
		}
		if snapshot, reason := readProcessEnvironmentWith(root, meta, nil, read); snapshot != nil || reason != "process_identity_changed" {
			t.Fatalf("reason=%s", reason)
		}
	})
	t.Run("environment-access", func(t *testing.T) {
		root, meta := doctorProcFixture(t)
		if err := os.Remove(filepath.Join(root, "environ")); err != nil {
			t.Fatal(err)
		}
		if snapshot, reason := readProcessEnvironment(root, meta, nil); snapshot != nil || reason != "process_environment_unavailable" {
			t.Fatalf("reason=%s", reason)
		}
	})
}

func TestDaemonEnvironmentCancelledQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if snapshot, reason := readDaemonEnvironment(ctx, &Meta{}, nil); snapshot != nil || reason != "service_query_unavailable" {
		t.Fatalf("reason=%s", reason)
	}
}

func TestDoctorServicePID(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want int
	}{
		{"MainPID=123\nActiveState=active\n", 123},
		{"MainPID=123\nActiveState=inactive\n", 0},
		{"MainPID=0\nActiveState=active\n", 0},
		{"MainPID=invalid\nActiveState=active\n", 0},
		{"unexpected", 0},
	} {
		if got := doctorServicePID(tc.out); got != tc.want {
			t.Fatalf("pid=%d want=%d", got, tc.want)
		}
	}
}

func TestDoctorRejectsServiceRestartDuringSnapshot(t *testing.T) {
	for _, after := range []string{"MainPID=456\nActiveState=active", "MainPID=123\nActiveState=inactive", "unavailable"} {
		calls := 0
		query := func() ([]byte, error) {
			calls++
			if calls == 1 {
				return []byte("MainPID=123\nActiveState=active"), nil
			}
			return []byte(after), nil
		}
		read := func(pid int) (*environmentSnapshot, string) {
			if pid != 123 {
				t.Fatalf("pid=%d", pid)
			}
			return &environmentSnapshot{}, ""
		}
		if snapshot, reason := stableServiceEnvironment(query, read); snapshot != nil || reason != "service_identity_changed" {
			t.Fatalf("restart accepted: reason=%s", reason)
		}
	}
	query := func() ([]byte, error) { return []byte("MainPID=123\nActiveState=active"), nil }
	if snapshot, reason := stableServiceEnvironment(query, func(int) (*environmentSnapshot, string) { return &environmentSnapshot{}, "" }); snapshot == nil || reason != "" {
		t.Fatalf("stable service rejected: %s", reason)
	}
}
