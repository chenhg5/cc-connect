package codebuddy

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// atomicValue builds an atomic.Value preloaded with a string (test helper).
func atomicValue(s string) atomic.Value {
	var v atomic.Value
	v.Store(s)
	return v
}

// testSessionWithEvents builds a session with live events channel and context
// so handle* methods can be exercised without spawning a process.
func testSessionWithEvents(t *testing.T) *session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &session{
		events:    make(chan core.Event, 8),
		done:      make(chan struct{}),
		ctx:       ctx,
		cancel:    cancel,
		sessionID: atomicValue("sid-1"),
	}
}
