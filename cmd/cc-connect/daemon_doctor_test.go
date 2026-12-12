package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDaemonDoctorWithoutMetadata(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("token='sentinel-secret'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := daemonDoctorEntry([]string{"--config", path, "--env", "TOKEN"}, &out, &errs); code != 2 {
		t.Fatalf("exit=%d output=%s", code, &out)
	}
	var report map[string]any
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report["status"] != "unknown" || report["reason"] != "installation_metadata_unavailable" {
		t.Fatalf("report=%v", report)
	}
	if strings.Contains(out.String()+errs.String(), "sentinel-secret") {
		t.Fatal("config value leaked")
	}
}

func TestDaemonDoctorRedactsParseFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("token='sentinel-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := daemonDoctorEntry([]string{"--config", path}, &out, &errs); code != 2 {
		t.Fatalf("exit=%d", code)
	}
	if strings.Contains(out.String()+errs.String(), "sentinel-secret") {
		t.Fatal("parser output leaked")
	}
}

func TestDaemonDoctorCompleteStartupHasNoSideEffects(t *testing.T) {
	for _, logState := range []string{"unset", "new", "existing", "invalid_parent"} {
		t.Run(logState, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(path, []byte("token='sentinel-secret'\n"), 0600); err != nil {
				t.Fatal(err)
			}
			logFile := filepath.Join(dir, "logs", "daemon.log")
			switch logState {
			case "unset":
				logFile = ""
			case "existing":
				logFile = filepath.Join(dir, "daemon.log")
				for _, name := range []string{logFile, logFile + ".1"} {
					if err := os.WriteFile(name, []byte("original log\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "invalid_parent":
				parent := filepath.Join(dir, "not-a-directory")
				if err := os.WriteFile(parent, []byte("original file"), 0600); err != nil {
					t.Fatal(err)
				}
				logFile = filepath.Join(parent, "daemon.log")
			}
			stdout, stderr, code := runOfflineDoctorProcess(t, dir, dir, logFile, "daemon", "--log-max-size=invalid", "daemon", "doctor", "--config", path)
			if code != 2 || stderr != "" {
				t.Fatalf("code=%d stderr=%s stdout=%s", code, stderr, stdout)
			}
			var report map[string]any
			if err := json.Unmarshal([]byte(stdout), &report); err != nil || report["status"] != "unknown" || report["reason"] != "installation_metadata_unavailable" {
				t.Fatalf("invalid report: %v %s", err, stdout)
			}
			if logState == "new" {
				if _, err := os.Stat(filepath.Dir(logFile)); !os.IsNotExist(err) {
					t.Fatalf("created log directory: %v", err)
				}
			}
			if logState == "existing" {
				for _, name := range []string{logFile, logFile + ".1"} {
					data, err := os.ReadFile(name)
					if err != nil || string(data) != "original log\n" {
						t.Fatalf("log modified: %q %v", data, err)
					}
				}
			}
		})
	}
}
