package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorEnvironmentComparison(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("# test"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": "private-home", "PATH": "private-path", "TOKEN": "terminal-secret", "ONLY_TERMINAL": "private"}
	snapshot := &environmentSnapshot{configPath: path, env: map[string]string{"HOME": "private-home", "PATH": "another-path", "TOKEN": "daemon-secret", "ONLY_DAEMON": "private"}}
	r := compareSnapshot(path, []string{"TOKEN", "TOKEN", "MISSING", "ONLY_TERMINAL", "ONLY_DAEMON"}, snapshot, func(k string) string { return env[k] })
	want := map[string]string{"HOME": "same", "PATH": "different", "TOKEN": "same_presence", "MISSING": "both_missing", "ONLY_TERMINAL": "daemon_missing", "ONLY_DAEMON": "terminal_missing", "config_file": "same"}
	if len(r.Checks) != len(want) {
		t.Fatalf("checks=%v", r.Checks)
	}
	for _, check := range r.Checks {
		if want[check.Name] != check.Status {
			t.Fatalf("check=%+v", check)
		}
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-home", "private-path", "another-path", "terminal-secret", "daemon-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("value leaked: %s", encoded)
		}
	}
}

func TestDoctorEnvironmentConfigIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	other := filepath.Join(t.TempDir(), "config.toml")
	for _, p := range []string{path, other} {
		if err := os.WriteFile(p, []byte("# config"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := compareSnapshot(path, nil, &environmentSnapshot{configPath: other}, func(string) string { return "" })
	if r.Checks[len(r.Checks)-1].Status != "different" {
		t.Fatal(r)
	}
	r = compareSnapshot(path, nil, &environmentSnapshot{configPath: "missing"}, func(string) string { return "" })
	if r.Checks[len(r.Checks)-1].Status != "unknown" {
		t.Fatal(r)
	}
}

func TestDoctorRequiredEnvironmentSkipsComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "# ignored = '${COMMENT_TOKEN}'\nkey = '${TOKEN}'\n[[nested]]\nvalues = ['${OTHER}', '${TOKEN}']\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	names, ok := doctorRequiredEnvironment(path)
	if !ok || strings.Join(names, ",") != "OTHER,TOKEN" {
		t.Fatalf("names=%v ok=%v", names, ok)
	}
	if err := os.WriteFile(path, []byte("key = 'secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := doctorRequiredEnvironment(path); ok {
		t.Fatal("invalid TOML accepted")
	}
}

func TestCompareEnvironmentInvalidName(t *testing.T) {
	r := CompareEnvironment(context.Background(), "unused", []string{"TOKEN=secret"})
	if r.Status != "unknown" || r.Reason != "invalid_environment_name" {
		t.Fatal(r)
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "secret") {
		t.Fatal("invalid input echoed")
	}
}
