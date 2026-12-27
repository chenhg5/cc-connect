package core

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type evidenceDoctorAgent struct {
	stubAgent
	binary string
}

func (a *evidenceDoctorAgent) CLIBinaryName() string  { return a.binary }
func (a *evidenceDoctorAgent) CLIDisplayName() string { return "Test CLI" }

type evidenceHealthPlatform struct {
	stubPlatform
	health PlatformHealthInfo
}

func (p *evidenceHealthPlatform) PlatformHealth() PlatformHealthInfo { return p.health }
func TestDoctorAuth_VersionSuccessDoesNotProveAuthentication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	binary := filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'version 1.0\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	got := checkAgentAuth(context.Background(), &evidenceDoctorAgent{binary: binary})
	if len(got) != 1 || got[0].Status != DoctorWarn {
		t.Fatalf("version-only auth=%+v; want unverified warning", got)
	}
}
func TestDoctorPlatforms_RequireRuntimeEvidence(t *testing.T) {
	cases := []struct {
		name     string
		platform Platform
		want     DoctorStatus
	}{
		{"no health capability", &stubPlatform{n: "test"}, DoctorWarn},
		{"connected", &evidenceHealthPlatform{health: PlatformHealthInfo{Connected: true}}, DoctorPass},
		{"disconnected", &evidenceHealthPlatform{}, DoctorWarn},
		{"degraded", &evidenceHealthPlatform{health: PlatformHealthInfo{Connected: true, Degraded: true, DegradedReason: "test"}}, DoctorWarn}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkPlatforms([]Platform{tc.platform})
			if len(got) != 1 || got[0].Status != tc.want {
				t.Fatalf("got %+v, want %v", got, tc.want)
			}
		})
	}
}
func TestDoctorUnverifiedDetails_AreLocalized(t *testing.T) {
	results := append(checkAgentAuth(context.Background(), &evidenceDoctorAgent{}), checkPlatforms([]Platform{&stubPlatform{n: "test"}})...)
	for _, lang := range []Language{LangEnglish, LangChinese, LangTraditionalChinese, LangJapanese, LangSpanish} {
		i := NewI18n(lang)
		report := FormatDoctorResults(results, i)
		for _, key := range []MsgKey{MsgDoctorAuthUnverified, MsgDoctorPlatformUnverified} {
			if !strings.Contains(report, i.T(key)) {
				t.Fatalf("missing localized detail %s in %s", key, lang)
			}
		}
	}
}
