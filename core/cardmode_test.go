package core

import (
	"context"
	"testing"
)

// TestSummaryMergedContext guards the unified-card alert-summary merge flag:
// the platform must be able to tell "already in the main card" apart from
// "needs a standalone delivery".
func TestSummaryMergedContext(t *testing.T) {
	ctx := context.Background()
	if SummaryMergedFromContext(ctx) {
		t.Fatal("background context must not report a merged summary")
	}
	if !SummaryMergedFromContext(WithSummaryMerged(ctx)) {
		t.Fatal("WithSummaryMerged must set the flag")
	}
}
