package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"strings"

	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/daemon"
)

func daemonDoctor(args []string) {
	os.Exit(daemonDoctorEntry(args, os.Stdout, os.Stderr))
}

func daemonDoctorEntry(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("daemon doctor", flag.ContinueOnError)
	fs.SetOutput(errOut)
	path := fs.String("config", "", "config.toml")
	extra := fs.String("env", "", "additional environment variable names, comma-separated")
	lang := fs.String("lang", "en", "en | zh | zh-TW | ja | es")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		return 2
	}
	var required []string
	if *extra != "" {
		required = strings.Split(*extra, ",")
	}
	r := daemon.CompareEnvironment(context.Background(), resolveConfigPath(*path), required)
	guidance := core.MsgDaemonDoctorGuidance
	if r.Definition != nil {
		guidance = core.MsgDaemonDefinitionEvidence
	}
	report := struct {
		daemon.EnvironmentReport
		Next string `json:"next"`
	}{EnvironmentReport: r, Next: core.NewI18n(core.Language(*lang)).T(guidance)}
	if err := json.NewEncoder(out).Encode(report); err != nil {
		return 1
	}
	if r.Status != "compared" {
		return 2
	}
	code := 0
	for _, check := range r.Checks {
		switch check.Status {
		case "same", "same_presence":
		case "unknown":
			if code == 0 {
				code = 2
			}
		default:
			code = 1
		}
	}
	return code
}
