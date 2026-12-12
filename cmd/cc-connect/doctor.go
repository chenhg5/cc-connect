package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/chenhg5/cc-connect/config"
	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/daemon"
)

// doctorEntry is intentionally offline: constructors can launch processes or
// contact services, so diagnostic configuration never instantiates plugins.
func runDoctor(args []string) {
	if len(args) > 0 && args[0] == "user-isolation" {
		runDoctorUserIsolation(args[1:])
		return
	}
	os.Exit(doctorEntry(args, os.Stdout, os.Stderr))
}

type doctorStage struct {
	ID     string `json:"id"`
	Status string `json:"status"` // pass, fail or unknown; unknown is never success
	Detail string `json:"detail"`
	Next   string `json:"next"`
}

type doctorReport struct {
	Scope             string                    `json:"scope"`
	Stages            []doctorStage             `json:"stages"`
	DaemonEnvironment *daemon.EnvironmentReport `json:"daemon_environment"`
}

func doctorEntry(args []string, out, errOut io.Writer) int {
	return doctorEntryWithEnvironment(args, out, errOut, daemon.CompareEnvironment)
}

func doctorEntryWithEnvironment(args []string, out, errOut io.Writer, inspect func(context.Context, string, []string) daemon.EnvironmentReport) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(errOut)
	path := fs.String("config", "", "config.toml")
	project := fs.String("project", "", "project")
	format := fs.String("format", "text", "text | json")
	lang := fs.String("lang", "en", "en | zh | zh-TW | ja | es")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	i18n := core.NewI18n(core.Language(*lang))
	if fs.NArg() != 0 || (*format != "text" && *format != "json") {
		_, _ = fmt.Fprintln(errOut, i18n.T(core.MsgDoctorCLIUsage))
		return 2
	}
	cfgPath := resolveConfigPath(*path)
	// Do not echo parser errors: malformed TOML can contain credential values.
	cfg, err := config.LoadPermissive(cfgPath)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, i18n.T(core.MsgDoctorCLIConfig))
		return 1
	}
	if *project != "" {
		found := false
		for _, p := range cfg.Projects {
			found = found || p.Name == *project
		}
		if !found {
			_, _ = fmt.Fprintln(errOut, i18n.T(core.MsgDoctorCLIProject))
			return 1
		}
	}
	report := newDoctorReport(i18n)
	for _, p := range cfg.Projects {
		if *project != "" && p.Name != *project {
			continue
		}
		if !slices.Contains(core.ListRegisteredAgents(), p.Agent.Type) {
			report.Stages[0].Status = "fail"
			report.Stages[0].Detail = i18n.T(core.MsgDoctorCLIAgent)
		}
		for _, platform := range p.Platforms {
			if !slices.Contains(core.ListRegisteredPlatforms(), platform.Type) {
				report.Stages[2].Status = "fail"
				report.Stages[2].Detail = i18n.T(core.MsgDoctorCLIPlatformBuild)
			}
		}
		if len(p.Platforms) == 0 {
			report.Stages[1].Status = "fail"
			report.Stages[1].Detail = i18n.T(core.MsgDoctorCLIPlatform)
		}
	}
	// Metadata only describes installation intent, never live environment or
	// service health. A mismatch is useful evidence; a match remains unknown.
	if meta, loadErr := daemon.LoadMeta(); loadErr == nil && filepath.IsAbs(meta.WorkDir) {
		terminalPath, e1 := filepath.Abs(cfgPath)
		servicePath := filepath.Join(meta.WorkDir, "config.toml")
		terminalInfo, e2 := os.Stat(terminalPath)
		serviceInfo, e3 := os.Stat(servicePath)
		if e1 == nil && e2 == nil && e3 == nil && !os.SameFile(terminalInfo, serviceInfo) {
			report.Stages[3].Status = "fail"
			report.Stages[3].Detail = i18n.T(core.MsgDoctorCLIConfigMismatch)
		}
	}
	// This collector only queries the local service manager/process. It does
	// not construct plugins, refresh credentials or contact remote platforms.
	environment := inspect(context.Background(), cfgPath, nil)
	applyDoctorEnvironment(&report, environment, i18n)
	code := 2 // No runtime proof: distinguish incomplete verification from success.
	for _, stage := range report.Stages {
		if stage.Status == "fail" {
			code = 1
		}
	}
	if *format == "json" {
		if err := json.NewEncoder(out).Encode(report); err != nil {
			return 1
		}
	} else {
		if _, err := fmt.Fprintln(out, report.Scope); err != nil {
			return 1
		}
		for _, stage := range report.Stages {
			if _, err := fmt.Fprintf(out, "\n%s [%s]\n%s\n%s\n", stage.ID, stage.Status, stage.Detail, stage.Next); err != nil {
				return 1
			}
		}
		if _, err := fmt.Fprintf(out, "\ndaemon_environment [%s / %s]\n", environment.Status, environment.Reason); err != nil {
			return 1
		}
		for _, check := range environment.Checks {
			if _, err := fmt.Fprintf(out, "%s: %s\n", check.Name, check.Status); err != nil {
				return 1
			}
		}
		if definition := environment.Definition; definition != nil {
			if _, err := fmt.Fprintf(out, "\nservice_definition [%s / %s / %s]\n", definition.Status, definition.Source, definition.Reason); err != nil {
				return 1
			}
			for _, check := range definition.Checks {
				if _, err := fmt.Fprintf(out, "%s: %s\n", check.Name, check.Status); err != nil {
					return 1
				}
			}
		}
	}
	return code
}

func applyDoctorEnvironment(report *doctorReport, environment daemon.EnvironmentReport, i18n *core.I18n) {
	report.DaemonEnvironment = &environment
	stage := &report.Stages[3]
	stage.Next = i18n.T(core.MsgDaemonDoctorGuidance)
	if environment.Definition != nil {
		stage.Next = i18n.T(core.MsgDaemonDefinitionEvidence)
	}
	// Unknown or future evidence sources cannot override a known configuration
	// prerequisite failure. Installation intent is not a running-process sample.
	if environment.Status != "compared" || environment.Reason != "process_start_environment_only" {
		return
	}
	stage.Status = "unknown"
	stage.Detail = i18n.T(core.MsgDoctorEnvironmentObserved)
	complete := len(environment.Checks) > 0
	seen := map[string]bool{}
	for _, check := range environment.Checks {
		seen[check.Name] = true
		switch check.Status {
		case "same", "same_presence":
		case "different", "daemon_missing", "terminal_missing", "both_missing":
			stage.Status = "fail"
			stage.Detail = i18n.T(core.MsgDoctorEnvironmentMismatch)
		default:
			complete = false
		}
	}
	// A live sample takes precedence over stale installation metadata, but a
	// successful sample only certifies these comparisons, not auth or delivery.
	if stage.Status != "fail" && complete && seen["HOME"] && seen["PATH"] && seen["config_file"] {
		stage.Status = "pass"
	}
}

func newDoctorReport(i18n *core.I18n) doctorReport {
	ids := []string{"authentication", "permissions", "connection", "daemon", "delivery"}
	keys := []core.MsgKey{core.MsgDoctorAuthUnverified, core.MsgDoctorCLIPermissions, core.MsgDoctorCLIConnection, core.MsgDoctorCLIDaemon, core.MsgDoctorCLIDelivery}
	report := doctorReport{Scope: i18n.T(core.MsgDoctorCLIScope)}
	for n, id := range ids {
		report.Stages = append(report.Stages, doctorStage{ID: id, Status: "unknown", Detail: i18n.T(core.MsgDoctorCLIUnverified), Next: i18n.T(keys[n])})
	}
	return report
}
