//go:build windows

package daemon

import "testing"

func TestDoctorServiceDefinitionAcceptsGeneratedScript(t *testing.T) {
	cfg := Config{BinaryPath: `C:\Program Files\cc-connect.exe`, WorkDir: `C:\Users\O'Brien\work`, EnvPATH: `C:\Windows;C:\tools`, EnvExtra: map[string]string{"TOKEN": "private'value"}}
	d := parseDoctorWindowsScript([]byte(buildWindowsTaskScript(cfg)), []string{"TOKEN"})
	if d == nil || d.workDir != cfg.WorkDir || d.paths["PATH"] != cfg.EnvPATH || !d.present["TOKEN"] {
		t.Fatal("generated script not recognized")
	}
}
