package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/daemon"
)

func TestDoctorEnvironmentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason, want string
		checks                     []daemon.EnvironmentCheck
	}{
		{"matching", "compared", "process_start_environment_only", "pass", []daemon.EnvironmentCheck{{Name: "HOME", Status: "same"}, {Name: "PATH", Status: "same"}, {Name: "config_file", Status: "same"}}},
		{"different", "compared", "process_start_environment_only", "fail", []daemon.EnvironmentCheck{{Name: "PATH", Status: "different"}}},
		{"missing", "compared", "process_start_environment_only", "fail", []daemon.EnvironmentCheck{{Name: "TOKEN", Status: "daemon_missing"}}},
		{"partial", "compared", "process_start_environment_only", "unknown", []daemon.EnvironmentCheck{{Name: "HOME", Status: "same"}}},
		{"empty", "compared", "process_start_environment_only", "unknown", nil},
		{"definition", "definition_only", "installed_definition_only", "unknown", []daemon.EnvironmentCheck{{Name: "HOME", Status: "same"}}},
		{"future-source", "compared", "new_source", "unknown", nil},
		{"unsupported", "unknown", "runtime_environment_unsupported", "unknown", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i18n := core.NewI18n(core.LangEnglish)
			r := newDoctorReport(i18n)
			applyDoctorEnvironment(&r, daemon.EnvironmentReport{Status: tc.status, Reason: tc.reason, Checks: tc.checks}, i18n)
			if r.Stages[3].Status != tc.want {
				t.Fatalf("stage=%+v", r.Stages[3])
			}
			for _, n := range []int{0, 1, 2, 4} {
				if r.Stages[n].Status != "unknown" {
					t.Fatalf("unrelated stage changed: %+v", r.Stages[n])
				}
			}
		})
	}
}

func TestDoctorEmbedsEnvironmentAndPreservesIncompleteExit(t *testing.T) {
	path := doctorFixture(t)
	inspect := func(_ context.Context, got string, _ []string) daemon.EnvironmentReport {
		if got != path {
			t.Fatalf("config=%s", got)
		}
		return daemon.EnvironmentReport{Status: "compared", Reason: "process_start_environment_only", Checks: []daemon.EnvironmentCheck{{Name: "HOME", Status: "same"}, {Name: "PATH", Status: "same"}, {Name: "config_file", Status: "same"}, {Name: "TOKEN", Status: "same_presence"}}}
	}
	var out, errs bytes.Buffer
	if code := doctorEntryWithEnvironment([]string{"--config", path, "--format", "json"}, &out, &errs, inspect); code != 2 {
		t.Fatalf("incomplete report exit=%d stderr=%s", code, &errs)
	}
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.DaemonEnvironment == nil || len(report.DaemonEnvironment.Checks) != 4 || report.Stages[3].Status != "pass" {
		t.Fatalf("report=%+v", report)
	}
	if strings.Contains(out.String(), "sentinel-secret") {
		t.Fatal("credential leaked")
	}
	out.Reset()
	if code := doctorEntryWithEnvironment([]string{"--config", path}, &out, &errs, inspect); code != 2 || !strings.Contains(out.String(), "TOKEN: same_presence") {
		t.Fatalf("text output=%s exit=%d", &out, code)
	}
}

func TestDoctorUnknownDoesNotEraseMetadataFailure(t *testing.T) {
	i18n := core.NewI18n(core.LangEnglish)
	r := newDoctorReport(i18n)
	r.Stages[3].Status = "fail"
	applyDoctorEnvironment(&r, daemon.EnvironmentReport{Status: "unknown"}, i18n)
	if r.Stages[3].Status != "fail" {
		t.Fatal("unknown erased known failure")
	}
	applyDoctorEnvironment(&r, daemon.EnvironmentReport{Status: "compared", Reason: "process_start_environment_only", Checks: []daemon.EnvironmentCheck{{Name: "HOME", Status: "same"}, {Name: "PATH", Status: "same"}, {Name: "config_file", Status: "same"}}}, i18n)
	if r.Stages[3].Status != "pass" {
		t.Fatal("live sample did not supersede stale metadata")
	}
}

func TestDoctorDefinitionRemainsUnverified(t *testing.T) {
	inspect := func(context.Context, string, []string) daemon.EnvironmentReport {
		return daemon.EnvironmentReport{Status: "unknown", Reason: "runtime_environment_unsupported", Definition: &daemon.ServiceDefinitionReport{Status: "observed", Source: "launchd_plist", Reason: "installation_intent_only_runtime_unverified", Checks: []daemon.EnvironmentCheck{{Name: "PATH", Status: "recorded_same"}}}}
	}
	var out, errs bytes.Buffer
	if code := doctorEntryWithEnvironment([]string{"--config", doctorFixture(t)}, &out, &errs, inspect); code != 2 {
		t.Fatalf("definition-only exit=%d", code)
	}
	for _, text := range []string{"launchd_plist", "PATH: recorded_same", "installation intent"} {
		if !strings.Contains(out.String(), text) {
			t.Fatalf("missing %q in output: %s", text, &out)
		}
	}
}
