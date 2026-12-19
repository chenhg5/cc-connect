//go:build !no_rovo && no_acp && no_kimi

package main

import (
	"slices"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Rovo uses the ACP transport, which in turn imports Kimi history helpers.
// Neither dependency should enable an agent excluded from the build.
func TestRovoSelectiveRegistration(t *testing.T) {
	names := core.ListRegisteredAgents()
	if !slices.Contains(names, "rovo") || slices.Contains(names, "acp") || slices.Contains(names, "kimi") {
		t.Fatalf("expected rovo without acp or kimi, got %v", names)
	}
}
