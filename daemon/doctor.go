package daemon

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"

	"github.com/BurntSushi/toml"
	"time"
)

// EnvironmentReport contains comparison results only. Neither environment
// values nor process command lines may be included in diagnostics.
type EnvironmentReport struct {
	Status     string                   `json:"status"`
	Reason     string                   `json:"reason"`
	Checks     []EnvironmentCheck       `json:"checks"`
	Definition *ServiceDefinitionReport `json:"definition,omitempty"`
}

// ServiceDefinitionReport describes recorded installation intent only. It must
// never be promoted to evidence of a running process or its effective secrets.
type ServiceDefinitionReport struct {
	Status string             `json:"status"`
	Source string             `json:"source"`
	Reason string             `json:"reason"`
	Checks []EnvironmentCheck `json:"checks"`
}

type EnvironmentCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// A private snapshot prevents accidental JSON encoding of captured credentials.
type environmentSnapshot struct {
	env        map[string]string
	configPath string
}

var doctorEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CompareEnvironment compares the terminal with a verified daemon process's
// start environment. It never refreshes credentials or modifies the service.
// Unsupported managers, missing permissions and uncertain identity fail closed.
func CompareEnvironment(ctx context.Context, configPath string, required []string) (report EnvironmentReport) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, key := range required {
		if !doctorEnvName.MatchString(key) {
			return EnvironmentReport{Status: "unknown", Reason: "invalid_environment_name", Checks: []EnvironmentCheck{}}
		}
	}
	names, ok := doctorRequiredEnvironment(configPath)
	if !ok {
		return EnvironmentReport{Status: "unknown", Reason: "configuration_unavailable", Checks: []EnvironmentCheck{}}
	}
	required = append(names, required...)
	sort.Strings(required)
	// Installation definitions are a separate evidence source. In particular,
	// missing declarations do not prove a missing inherited runtime variable.
	defer func() { report.Definition = inspectServiceDefinition(configPath, required) }()
	meta, err := LoadMeta()
	if err != nil || !filepath.IsAbs(meta.BinaryPath) {
		return EnvironmentReport{Status: "unknown", Reason: "installation_metadata_unavailable", Checks: []EnvironmentCheck{}}
	}
	snapshot, reason := readDaemonEnvironment(ctx, meta, required)
	if snapshot == nil {
		return EnvironmentReport{Status: "unknown", Reason: reason, Checks: []EnvironmentCheck{}}
	}
	return compareSnapshot(configPath, required, snapshot, os.Getenv)
}

func compareSnapshot(configPath string, required []string, snapshot *environmentSnapshot, getenv func(string) string) EnvironmentReport {
	r := EnvironmentReport{Status: "compared", Reason: "process_start_environment_only", Checks: []EnvironmentCheck{}}
	seen := map[string]bool{}
	for _, key := range append([]string{"HOME", "PATH"}, required...) {
		if !doctorEnvName.MatchString(key) || seen[key] {
			continue
		}
		seen[key] = true
		terminal, service := getenv(key), snapshot.env[key]
		status := "same_presence"
		switch {
		case terminal == "" && service == "":
			status = "both_missing"
		case terminal == "":
			status = "terminal_missing"
		case service == "":
			status = "daemon_missing"
		case key == "HOME" || key == "PATH":
			status = "same"
			if terminal != service {
				status = "different"
			}
		}
		r.Checks = append(r.Checks, EnvironmentCheck{Name: key, Status: status})
	}
	configStatus := "unknown"
	terminalInfo, e1 := os.Stat(configPath)
	serviceInfo, e2 := os.Stat(snapshot.configPath)
	if e1 == nil && e2 == nil {
		configStatus = "different"
		if os.SameFile(terminalInfo, serviceInfo) {
			configStatus = "same"
		}
	}
	r.Checks = append(r.Checks, EnvironmentCheck{Name: "config_file", Status: configStatus})
	return r
}

// Parse TOML before scanning strings: commented-out placeholders are not runtime
// requirements. Never return raw parser errors or credential values.
func doctorRequiredEnvironment(path string) ([]string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var cfg map[string]any
	if err := toml.Unmarshal(raw, &cfg); err != nil {
		return nil, false
	}
	names := map[string]bool{}
	var visit func(reflect.Value)
	visit = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Interface, reflect.Pointer:
			if !v.IsNil() {
				visit(v.Elem())
			}
		case reflect.String:
			for _, m := range configEnvPlaceholderPattern.FindAllStringSubmatch(v.String(), -1) {
				names[m[1]] = true
			}
		case reflect.Slice, reflect.Array:
			for n := 0; n < v.Len(); n++ {
				visit(v.Index(n))
			}
		case reflect.Map:
			iter := v.MapRange()
			for iter.Next() {
				visit(iter.Value())
			}
		}
	}
	visit(reflect.ValueOf(cfg))
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, true
}
