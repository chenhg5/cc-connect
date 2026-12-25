package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/daemon"
)

func doctorFixture(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "config.toml")
	body := "[[projects]]\nname = 'test'\n[projects.agent]\ntype = 'claudecode'\n[projects.agent.options]\nwork_dir = '" + filepath.ToSlash(home) + "'\n[[projects.platforms]]\ntype = 'telegram'\n[projects.platforms.options]\ntoken = 'sentinel-secret'\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDoctorOfflineJourney(t *testing.T) {
	path := doctorFixture(t)
	var out, errs bytes.Buffer
	code := doctorEntry([]string{"--config", path, "--project", "test", "--format", "json"}, &out, &errs)
	if code != 2 {
		t.Fatalf("exit=%d stderr=%s output=%s", code, &errs, &out)
	}
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Stages) != 5 {
		t.Fatalf("stages=%v", report.Stages)
	}
	for _, stage := range report.Stages {
		if stage.Status != "unknown" || stage.Next == "" {
			t.Fatalf("stage=%+v", stage)
		}
	}
	if strings.Contains(out.String()+errs.String(), "sentinel-secret") {
		t.Fatal("credential leaked")
	}
	// Same configuration according to installation metadata is not live proof.
	if err := daemon.SaveMeta(&daemon.Meta{WorkDir: filepath.Dir(path)}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := doctorEntry([]string{"--config", path, "--format", "json"}, &out, &errs); code != 2 {
		t.Fatalf("matching metadata exit=%d: %s", code, &errs)
	}
	// A separate config in the daemon directory must not be mistaken for this one.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "config.toml"), []byte("# other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveMeta(&daemon.Meta{WorkDir: other}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := doctorEntry([]string{"--config", path, "--format", "json"}, &out, &errs); code != 1 {
		t.Fatalf("mismatched metadata exit=%d output=%s", code, &out)
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Stages[3].Status != "fail" {
		t.Fatalf("daemon=%+v", report.Stages[3])
	}
}

func TestDoctorErrorsDoNotEchoConfig(t *testing.T) {
	path := doctorFixture(t)
	if err := os.WriteFile(path, []byte("token = 'sentinel-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := doctorEntry([]string{"--config", path, "--format", "json"}, &out, &errs); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if strings.Contains(out.String()+errs.String(), "sentinel-secret") {
		t.Fatal("parser error leaked credentials")
	}
}

func TestDoctorProjectAndUsageErrors(t *testing.T) {
	path := doctorFixture(t)
	for _, args := range [][]string{{"--config", path, "--project", "absent"}, {"unexpected"}, {"--format", "xml"}} {
		var out, errs bytes.Buffer
		if code := doctorEntry(args, &out, &errs); code == 0 {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestDoctorLanguages(t *testing.T) {
	path := doctorFixture(t)
	for _, lang := range []string{"en", "zh", "zh-TW", "ja", "es"} {
		var out, errs bytes.Buffer
		code := doctorEntry([]string{"--config", path, "--lang", lang}, &out, &errs)
		if code != 2 || strings.Contains(out.String(), "doctor_cli_") {
			t.Fatalf("lang=%s exit=%d output=%s error=%s", lang, code, &out, &errs)
		}
	}
}

func TestDoctorMissingPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		stage          int
	}{
		{"agent", "type = 'claudecode'", "type = 'not-in-this-build'", 0},
		{"platform", "type = 'telegram'", "type = 'not-in-this-build'", 2},
		{"no-platform", "[[projects.platforms]]\ntype = 'telegram'\n[projects.platforms.options]\ntoken = 'sentinel-secret'", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := doctorFixture(t)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(raw), tc.from, tc.to)), 0600); err != nil {
				t.Fatal(err)
			}
			var out, errs bytes.Buffer
			if code := doctorEntry([]string{"--config", path, "--format", "json"}, &out, &errs); code != 1 {
				t.Fatalf("exit=%d output=%s error=%s", code, &out, &errs)
			}
			var report doctorReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.Stages[tc.stage].Status != "fail" {
				t.Fatalf("report=%+v", report)
			}
		})
	}
}

func TestDoctorSameFileAliasIsNotMismatch(t *testing.T) {
	path := doctorFixture(t)
	other := t.TempDir()
	if err := os.Link(path, filepath.Join(other, "config.toml")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if err := daemon.SaveMeta(&daemon.Meta{WorkDir: other}); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := doctorEntry([]string{"--config", path, "--format", "json"}, &out, &errs); code != 2 {
		t.Fatalf("alias incorrectly fails: exit=%d output=%s", code, &out)
	}
}

type doctorBrokenWriter struct{}

func (doctorBrokenWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestDoctorOutputFailure(t *testing.T) {
	path := doctorFixture(t)
	for _, format := range []string{"text", "json"} {
		var errs bytes.Buffer
		if code := doctorEntry([]string{"--config", path, "--format", format}, doctorBrokenWriter{}, &errs); code != 1 {
			t.Fatalf("format=%s exit=%d", format, code)
		}
	}
}

func TestDoctorCompleteStartupHasNoSideEffects(t *testing.T) {
	for _, logState := range []string{"unset", "new", "existing", "invalid_parent"} {
		t.Run(logState, func(t *testing.T) {
			path := doctorFixture(t)
			dir := filepath.Dir(path)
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
			stdout, stderr, code := runOfflineDoctorProcess(t, dir, dir, logFile, "doctor", "--log-max-size=invalid", "doctor", "--config", path, "--format", "json")
			if code != 2 || stderr != "" {
				t.Fatalf("code=%d stderr=%s stdout=%s", code, stderr, stdout)
			}
			var report doctorReport
			if err := json.Unmarshal([]byte(stdout), &report); err != nil || len(report.Stages) != 5 {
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
