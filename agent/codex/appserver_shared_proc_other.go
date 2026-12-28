//go:build !linux

package codex

// Without /proc a tool process cannot be attributed to its thread: activity
// treats the error as "active".
func listProcesses() ([]sharedProcInfo, error) { return nil, errProcessAttribution }

func processExe(int) string { return "" }

func killProcess(int, string) error { return errProcessAttribution }
