package wecom

import (
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestSessionAccessPolicy_BothTransports(t *testing.T) {
	for _, policy := range []core.SessionAccessPolicy{&Platform{}, &WSPlatform{}} {
		for _, tc := range []struct {
			key, actor string
			want       bool
		}{
			{"wecom:alice", "alice", true},
			{"wecom:room:alice", "alice", true},
			{"wecom:room:alice", "bob", false},
			{"wecom:alice", "bob", false},
			{"other:room:alice", "alice", false},
			{"wecom::alice", "alice", false},
			{"wecom:room:", "alice", false},
			{"wecom:alice", "", false},
		} {
			if policy.SessionIsShared(tc.key) {
				t.Fatalf("WeCom must not infer a shared actor from %q", tc.key)
			}
			if got := policy.SessionActorAllowed(tc.key, tc.actor); got != tc.want {
				t.Errorf("%T actor(%q,%q) = %v", policy, tc.key, tc.actor, got)
			}
		}
	}
}
