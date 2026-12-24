//go:build darwin

package daemon

import "testing"

func TestDoctorServiceDefinitionAcceptsGeneratedPlist(t *testing.T) {
	cfg := Config{BinaryPath: "/opt/cc-connect", WorkDir: "/Users/test/O'Brien & work", HomeDir: "/Users/test", EnvPATH: "/usr/bin:/opt/tools", EnvExtra: map[string]string{"TOKEN": "private<&value"}}
	d := parseDoctorPlist([]byte(buildPlist(cfg)), []string{"TOKEN"})
	if d == nil || d.workDir != cfg.WorkDir || d.paths["HOME"] != cfg.HomeDir || !d.present["TOKEN"] {
		t.Fatal("generated plist not recognized")
	}
}
