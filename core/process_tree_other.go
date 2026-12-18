//go:build !linux && !windows && !darwin

package core

func collectSessionProcessTree(_ int, _ []int, _ string, _, _, _ string) []SessionProcessInfo {
	return nil
}
