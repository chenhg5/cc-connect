//go:build !linux && !windows

package core

func newPlatformScopeManager(_, _ string, _ bool) ScopeManager {
	return newFallbackScopeManager()
}

func wirePlatformLedgerCallbacks(_ *ProcessLedger) {}
