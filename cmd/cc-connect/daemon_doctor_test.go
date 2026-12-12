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
