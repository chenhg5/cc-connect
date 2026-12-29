//go:build !linux

package codex

// Without /proc a tool process cannot be attributed to its thread: activity
// treats the error as "active".
func listProcesses() ([]sharedProcInfo, error) { return nil, errProcessAttribution }

func processExe(int) string { return "" }

func verifyProcessStart(int, string) bool { return false }

func termProcess(int, string) error { return errProcessAttribution }

func killProcess(int, string) error { return errProcessAttribution }

func termProcessGroup(int) error { return errProcessAttribution }

func killProcessGroup(int) error { return errProcessAttribution }

func ownProcessGroup() int { return 0 }
