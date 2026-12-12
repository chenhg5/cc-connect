//go:build !linux

package daemon

import "context"

func readDaemonEnvironment(_ context.Context, _ *Meta, _ []string) (*environmentSnapshot, string) {
	return nil, "runtime_environment_unsupported"
}
