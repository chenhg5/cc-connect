package daemon

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Private parsed data never leaves this package. Credential values are not
// retained: only selected path values and requested-variable presence survive.
type serviceDefinition struct {
	binary, workDir string
	paths           map[string]string
	present         map[string]bool
}

func inspectServiceDefinition(configPath string, required []string) *ServiceDefinitionReport {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return &ServiceDefinitionReport{Status: "unknown", Reason: "home_unavailable", Checks: []EnvironmentCheck{}}
	}
	return inspectDefinitionFor(runtime.GOOS, home, configPath, required, os.Getenv)
}

func inspectDefinitionFor(goos, home, configPath string, required []string, getenv func(string) string) *ServiceDefinitionReport {
	r := &ServiceDefinitionReport{Status: "unknown", Checks: []EnvironmentCheck{}}
	var paths []string
	switch goos {
	case "darwin":
		r.Source = "launchd_plist"
		paths = []string{filepath.Join(home, "Library", "LaunchAgents", "com.cc-connect.service.plist"), filepath.Join(home, "Library", "LaunchAgents", "com.cc-connect.retry.plist")}
	case "windows":
		r.Source = "windows_task_script"
		paths = []string{filepath.Join(home, ".cc-connect", "cc-connect-daemon.ps1")}
	default:
		r.Reason = "definition_unsupported"
		return r
	}
	var raw []byte
	found := 0
	for _, path := range paths {
		file, err := os.Open(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			r.Reason = "definition_unreadable"
			return r
		}
		data, err := io.ReadAll(io.LimitReader(file, 1024*1024+1))
		_ = file.Close()
		if err != nil || len(data) > 1024*1024 {
			r.Reason = "definition_unreadable"
			return r
		}
		found++
		raw = data
	}
	if found == 0 {
		r.Reason = "definition_not_found"
		return r
	}
	if found > 1 {
		r.Reason = "multiple_service_definitions"
		return r
	}
	var definition *serviceDefinition
	if goos == "darwin" {
		definition = parseDoctorPlist(raw, required)
	} else {
		definition = parseDoctorWindowsScript(raw, required)
	}
	if definition == nil {
		r.Reason = "definition_format_unverified"
		return r
	}
	r.Status = "observed"
	r.Reason = "installation_intent_only_runtime_unverified"
	keys := []string{"HOME", "PATH"}
	if goos == "windows" {
		keys = []string{"USERPROFILE", "PATH"}
	}
	keys = append(keys, required...)
	seen := map[string]bool{}
	for _, key := range keys {
		if !doctorEnvName.MatchString(key) {
			continue
		}
		canonical := key
		if goos == "windows" {
			canonical = strings.ToUpper(key)
		}
		if seen[canonical] {
			continue
		}
		seen[canonical] = true
		status := "not_recorded"
		if definition.present[canonical] {
			status = "recorded_present"
			if value, ok := definition.paths[canonical]; ok {
				status = "recorded_different"
				if value == getenv(key) {
					status = "recorded_same"
				}
			}
		}
		r.Checks = append(r.Checks, EnvironmentCheck{Name: key, Status: status})
	}
	// This compares the current file candidate, not startup file contents or
	// the path actually loaded by an existing service process.
	status := "unknown"
	a, e1 := os.Stat(configPath)
	b, e2 := os.Stat(filepath.Join(definition.workDir, "config.toml"))
	if e1 == nil && e2 == nil {
		status = "recorded_different"
		if os.SameFile(a, b) {
			status = "recorded_same"
		}
	}
	r.Checks = append(r.Checks, EnvironmentCheck{Name: "config_candidate", Status: status})
	status = "unknown"
	if rawMeta, err := os.ReadFile(filepath.Join(home, ".cc-connect", "daemon.json")); err == nil {
		var meta Meta
		if json.Unmarshal(rawMeta, &meta) == nil {
			a, e1 := os.Stat(definition.binary)
			b, e2 := os.Stat(meta.BinaryPath)
			if e1 == nil && e2 == nil && !a.IsDir() && !b.IsDir() {
				status = "recorded_different"
				if os.SameFile(a, b) {
					status = "recorded_same"
				}
			}
		}
	}
	r.Checks = append(r.Checks, EnvironmentCheck{Name: "executable_candidate", Status: status})
	return r
}

func newServiceDefinition() *serviceDefinition {
	return &serviceDefinition{paths: map[string]string{}, present: map[string]bool{}}
}

func (d *serviceDefinition) remember(key, value string, required []string, windows bool) {
	if windows {
		key = strings.ToUpper(key)
	}
	pathKey := key == "HOME" || key == "PATH" || key == "USERPROFILE"
	selected := pathKey
	for _, name := range required {
		if windows {
			name = strings.ToUpper(name)
		}
		selected = selected || name == key
	}
	if !selected {
		return
	}
	d.present[key] = value != ""
	if pathKey {
		d.paths[key] = value
	}
}

type doctorPlistNode struct {
	XMLName  xml.Name
	Text     string            `xml:",chardata"`
	Children []doctorPlistNode `xml:",any"`
}

func doctorPlistDict(node doctorPlistNode) (map[string]doctorPlistNode, bool) {
	if node.XMLName.Local != "dict" || len(node.Children)%2 != 0 {
		return nil, false
	}
	result := map[string]doctorPlistNode{}
	for n := 0; n < len(node.Children); n += 2 {
		key := node.Children[n]
		if key.XMLName.Local != "key" || len(key.Children) != 0 {
			return nil, false
		}
		if _, exists := result[key.Text]; exists {
			return nil, false
		}
		result[key.Text] = node.Children[n+1]
	}
	return result, true
}

func parseDoctorPlist(raw []byte, required []string) *serviceDefinition {
	var root doctorPlistNode
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	if decoder.Decode(&root) != nil || root.XMLName.Local != "plist" || len(root.Children) != 1 {
		return nil
	}
	var extra doctorPlistNode
	if decoder.Decode(&extra) != io.EOF {
		return nil
	}
	fields, ok := doctorPlistDict(root.Children[0])
	if !ok {
		return nil
	}
	allowed := map[string]bool{"Label": true, "ProgramArguments": true, "WorkingDirectory": true, "EnvironmentVariables": true, "RunAtLoad": true, "ProcessType": true, "LimitLoadToSessionType": true, "KeepAlive": true, "StandardOutPath": true, "StandardErrorPath": true}
	for key := range fields {
		if !allowed[key] {
			return nil
		}
	}
	label := fields["Label"]
	if label.XMLName.Local != "string" || (label.Text != "com.cc-connect.service" && label.Text != "com.cc-connect.retry") {
		return nil
	}
	args := fields["ProgramArguments"]
	if args.XMLName.Local != "array" || len(args.Children) != 1 || args.Children[0].XMLName.Local != "string" {
		return nil
	}
	work := fields["WorkingDirectory"]
	if work.XMLName.Local != "string" || work.Text == "" || args.Children[0].Text == "" {
		return nil
	}
	env, ok := doctorPlistDict(fields["EnvironmentVariables"])
	if !ok {
		return nil
	}
	d := newServiceDefinition()
	d.binary = args.Children[0].Text
	d.workDir = work.Text
	for key, value := range env {
		if !doctorEnvName.MatchString(key) || value.XMLName.Local != "string" {
			return nil
		}
		d.remember(key, value.Text, required, false)
	}
	return d
}

func doctorPowerShellLiteral(value string) (string, bool) {
	if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
		return "", false
	}
	var out strings.Builder
	for n := 1; n < len(value)-1; n++ {
		if value[n] == '\'' {
			n++
			if n >= len(value)-1 || value[n] != '\'' {
				return "", false
			}
		}
		out.WriteByte(value[n])
	}
	return out.String(), true
}

// Parse only the fixed launcher grammar generated by daemon install. Never
// execute PowerShell, interpolate variables, or guess at a customized script.
func parseDoctorWindowsScript(raw []byte, required []string) *serviceDefinition {
	text := strings.TrimPrefix(string(raw), "\ufeff")
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	if len(lines) < 8 || lines[0] != "$ErrorActionPreference = 'Stop'" {
		return nil
	}
	d := newServiceDefinition()
	n := 1
	for n < len(lines) && strings.HasPrefix(lines[n], "$env:") {
		key, value, ok := strings.Cut(strings.TrimPrefix(lines[n], "$env:"), " = ")
		if !ok || !doctorEnvName.MatchString(key) {
			return nil
		}
		literal, ok := doctorPowerShellLiteral(value)
		if !ok {
			return nil
		}
		d.remember(key, literal, required, true)
		n++
	}
	if n+7 != len(lines) || !strings.HasPrefix(lines[n], "Set-Location -LiteralPath ") {
		return nil
	}
	work, ok := doctorPowerShellLiteral(strings.TrimPrefix(lines[n], "Set-Location -LiteralPath "))
	if !ok || work == "" {
		return nil
	}
	d.workDir = work
	n++
	if lines[n] != "while ($true) {" || !strings.HasPrefix(lines[n+1], "  & ") {
		return nil
	}
	binary, ok := doctorPowerShellLiteral(strings.TrimPrefix(lines[n+1], "  & "))
	if !ok || binary == "" {
		return nil
	}
	d.binary = binary
	if lines[n+2] != "  $exitCode = $LASTEXITCODE" || lines[n+3] != "  if ($exitCode -eq 0) { exit 0 }" || lines[n+4] != "  Start-Sleep -Seconds 10" || lines[n+5] != "}" {
		return nil
	}
	return d
}
