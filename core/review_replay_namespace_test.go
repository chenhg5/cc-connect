package core

import (
	"path/filepath"
	"testing"
)

func TestReviewReplaySurvivesSharedSessionModeChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claims.json")
	first := newReplayStore(path)
	if ok, err := first.Claim("telegram", "telegram:1234:77", "77", "42"); err != nil || !ok {
		t.Fatalf("first=%v,%v", ok, err)
	}
	first.Close()
	second := newReplayStore(path)
	// Same provider chat, sender and delivery, after enabling shared chat sessions.
	if ok, err := second.Claim("telegram", "telegram:1234", "77", "42"); err != nil || ok {
		t.Fatalf("same chat delivery admitted after session-mode change: claimed=%v err=%v", ok, err)
	}
}
