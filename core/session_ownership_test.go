package core

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
)

func ownedIDs(sm *SessionManager, key string) []string {
	ids := make([]string, 0)
	for id := range sm.OwnedAgentSessionIDs(key) {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func TestOwnedAgentSessionIDs_SeparatesConversationKeys(t *testing.T) {
	for _, keys := range [][2]string{
		{"feishu:chat:ou_alice", "feishu:chat:ou_bob"},
		{"wecom:chat:alice", "wecom:chat:bob"},
		{"wecom:alice", "wecom:bob"},
		{"feishu:chat-a:ou_alice", "feishu:chat-b:ou_alice"},
	} {
		t.Run(keys[0], func(t *testing.T) {
			sm := NewSessionManager("")
			sm.GetOrCreateActive(keys[0]).SetAgentSessionID("alice-id", "test")
			sm.GetOrCreateActive(keys[1]).SetAgentSessionID("bob-id", "test")
			if got := ownedIDs(sm, keys[0]); !reflect.DeepEqual(got, []string{"alice-id"}) {
				t.Fatalf("Alice ownership = %v", got)
			}
			if got := ownedIDs(sm, keys[1]); !reflect.DeepEqual(got, []string{"bob-id"}) {
				t.Fatalf("Bob ownership = %v", got)
			}
			if got := ownedIDs(sm, "unknown"); len(got) != 0 {
				t.Fatalf("unknown caller ownership = %v", got)
			}
		})
	}
}

func TestOwnedAgentSessionIDs_IncludesHistoryAndSameOwnerReuse(t *testing.T) {
	sm := NewSessionManager("")
	session := sm.GetOrCreateActive("alice")
	session.SetAgentSessionID("first", "test")
	session.SetAgentSessionID("second", "test")
	sm.NewSideSession("alice", "resumed copy").SetAgentSessionID("first", "test")
	sm.NewSession("alice", "fresh").SetAgentSessionID("third", "test")
	if got := ownedIDs(sm, "alice"); !reflect.DeepEqual(got, []string{"first", "second", "third"}) {
		t.Fatalf("owned history = %v", got)
	}
}

func TestOwnedAgentSessionIDs_AmbiguousCurrentAndPastFailClosed(t *testing.T) {
	for _, past := range []bool{false, true} {
		t.Run(fmt.Sprintf("past=%v", past), func(t *testing.T) {
			sm := NewSessionManager("")
			alice := sm.GetOrCreateActive("alice")
			alice.SetAgentSessionID("duplicate", "test")
			if past {
				alice.SetAgentSessionID("alice-current", "test")
			}
			sm.GetOrCreateActive("bob").SetAgentSessionID("duplicate", "test")
			// A third owner and repeated queries catch accidental map-order winners.
			sm.GetOrCreateActive("carol").SetAgentSessionID("duplicate", "test")
			for range 100 {
				for _, key := range []string{"alice", "bob", "carol"} {
					if _, ok := sm.OwnedAgentSessionIDs(key)["duplicate"]; ok {
						t.Fatalf("ambiguous ID visible to %s", key)
					}
				}
			}
			if past {
				if got := ownedIDs(sm, "alice"); !reflect.DeepEqual(got, []string{"alice-current"}) {
					t.Fatalf("unambiguous current ID lost: %v", got)
				}
			}
		})
	}
}

func TestOwnedAgentSessionIDs_EmptyAndSentinelIDsCannotGrantAccess(t *testing.T) {
	sm := NewSessionManager("")
	s := sm.GetOrCreateActive("alice")
	// Malformed legacy snapshots can contain fields setters no longer write.
	s.AgentSessionID = ContinueSession
	s.PastAgentSessionIDs = []string{"", ContinueSession}
	if got := ownedIDs(sm, "alice"); len(got) != 0 {
		t.Fatalf("sentinel ownership = %v", got)
	}
	sm.NewSession("", "missing owner").SetAgentSessionID("orphan", "test")
	if got := ownedIDs(sm, ""); len(got) != 0 {
		t.Fatalf("missing caller ownership = %v", got)
	}
	if got := ownedIDs(nil, "alice"); len(got) != 0 {
		t.Fatalf("nil manager ownership = %v", got)
	}
	s.SetAgentSessionID("orphan", "test")
	if got := ownedIDs(sm, "alice"); len(got) != 0 {
		t.Fatalf("ID also referenced by an empty owner must be denied: %v", got)
	}
}

func TestOwnedAgentSessionIDs_LegacyStoreOnlyExposesRecordedIDs(t *testing.T) {
	sm := NewSessionManager("")
	sm.GetOrCreateActive("old-user") // Has no recoverable provider ID.
	sm.GetOrCreateActive("alice").SetAgentSessionID("tracked", "test")
	sm.legacyData = true
	if sm.KnownAgentSessionIDs() != nil {
		t.Fatal("fixture must exercise the legacy pass-through condition")
	}
	if got := ownedIDs(sm, "alice"); !reflect.DeepEqual(got, []string{"tracked"}) {
		t.Fatalf("explicitly tracked legacy ownership = %v", got)
	}
	if got := ownedIDs(sm, "old-user"); len(got) != 0 {
		t.Fatalf("untracked legacy IDs must not be guessed: %v", got)
	}
}

func TestOwnedAgentSessionIDs_PreservesBoundaryAcrossReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm := NewSessionManager(path)
	s := sm.GetOrCreateActive("alice")
	s.SetAgentSessionID("past", "test")
	s.SetAgentSessionID("current", "test")
	sm.GetOrCreateActive("bob").SetAgentSessionID("past", "test")
	sm.NewSession("untracked-legacy", "empty")
	sm.Save()
	reloaded := NewSessionManager(path)
	if got := ownedIDs(reloaded, "alice"); !reflect.DeepEqual(got, []string{"current"}) {
		t.Fatalf("reloaded ownership = %v", got)
	}
	if got := ownedIDs(reloaded, "bob"); len(got) != 0 {
		t.Fatalf("ambiguity lost on reload: %v", got)
	}
}

func TestOwnedAgentSessionIDs_ReturnsIndependentSet(t *testing.T) {
	sm := NewSessionManager("")
	sm.GetOrCreateActive("alice").SetAgentSessionID("alice-id", "test")
	owned := sm.OwnedAgentSessionIDs("alice")
	delete(owned, "alice-id")
	owned["foreign"] = struct{}{}
	if got := ownedIDs(sm, "alice"); !reflect.DeepEqual(got, []string{"alice-id"}) {
		t.Fatalf("caller mutated ownership: %v", got)
	}
}

func TestOwnedAgentSessionIDs_ConcurrentUpdates(t *testing.T) {
	sm := NewSessionManager("")
	alice := sm.GetOrCreateActive("alice")
	sm.GetOrCreateActive("bob").SetAgentSessionID("bob-id", "test")
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 100 {
			alice.SetAgentSessionID(fmt.Sprintf("alice-%d", i), "test")
			sm.NewSideSession("carol", "unrelated")
		}
	})
	for range 100 {
		if _, leaked := sm.OwnedAgentSessionIDs("alice")["bob-id"]; leaked {
			t.Error("another user's ID became visible")
		}
	}
	wg.Wait()
	if got := ownedIDs(sm, "bob"); !reflect.DeepEqual(got, []string{"bob-id"}) {
		t.Fatalf("unrelated ownership changed: %v", got)
	}
}
