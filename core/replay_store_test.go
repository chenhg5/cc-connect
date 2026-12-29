package core

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplayStorePersistsClaimAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay.json")
	store := newReplayStore(path)
	claimed, err := store.Claim("feishu", "chat", "alice", "om_1")
	if err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	store.Close()

	restarted := newReplayStore(path)
	for _, actor := range []string{"alice", "bob"} {
		claimed, err := restarted.Claim("feishu", "chat", actor, "om_1")
		if err != nil || claimed {
			t.Fatalf("replay by %q = %v, %v; want duplicate", actor, claimed, err)
		}
	}
	if claimed, err := restarted.Claim("feishu", "chat", "alice", "om_2"); err != nil || !claimed {
		t.Fatalf("new delivery = %v, %v", claimed, err)
	}
}

func TestReplayStoreConcurrentClaimHasOneWinner(t *testing.T) {
	store := newReplayStore("")
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, err := store.Claim("feishu", "chat", "alice", "same-id")
			if err != nil {
				t.Errorf("claim: %v", err)
			} else if claimed {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("claim winners = %d, want 1", got)
	}
}

func TestReplayStoreClaimsAggregateAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay.json")
	store := newReplayStore(path)
	if ok, err := store.ClaimBatch("feishu", "oc_chat", "alice", []string{"image", "text", "text"}); err != nil || !ok {
		t.Fatalf("aggregate claim = %v, %v", ok, err)
	}
	store.Close()
	restarted := newReplayStore(path)
	if ok, err := restarted.ClaimBatch("feishu", "oc_chat", "alice", []string{"image", "new"}); err != nil || ok {
		t.Fatalf("aggregate with claimed member = %v, %v", ok, err)
	}
	if ok, err := restarted.Claim("feishu", "oc_chat", "alice", "new"); err != nil || !ok {
		t.Fatalf("rejected aggregate persisted an unclaimed member = %v, %v", ok, err)
	}
	if ok, err := restarted.Claim("feishu", "other_chat", "alice", "image"); err != nil || !ok {
		t.Fatalf("same ID in a different chat = %v, %v", ok, err)
	}
}

func TestReplayStoreFailsClosedOnUnreadableOrUnwritableState(t *testing.T) {
	base := t.TempDir()
	corrupt := filepath.Join(base, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if claimed, err := newReplayStore(corrupt).Claim("feishu", "chat", "alice", "id"); err == nil || claimed {
		t.Fatalf("corrupt store claim = %v, %v; want fail closed", claimed, err)
	}

	parentFile := filepath.Join(base, "not-a-directory")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newReplayStore(filepath.Join(parentFile, "claims.json"))
	if claimed, err := store.Claim("feishu", "chat", "alice", "id"); err == nil || claimed {
		t.Fatalf("unwritable store claim = %v, %v; want fail closed", claimed, err)
	}
	laterParent := filepath.Join(base, "later-file")
	later := newReplayStore(filepath.Join(laterParent, "claims.json"))
	if err := os.WriteFile(laterParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if claimed, err := later.Claim("feishu", "chat", "alice", "id"); err == nil || claimed {
		t.Fatalf("failed persistence claim = %v, %v; want fail closed", claimed, err)
	}
	if len(later.claims) != 0 {
		t.Fatal("failed persistence left a claim in memory")
	}
}

func TestReplayStoreExpiredClaimCanBeReplaced(t *testing.T) {
	store := newReplayStore("")
	key := replayHash("feishu", "chat", "id")
	store.claims[key] = replayClaim{ReceivedAt: time.Now().Add(-replayClaimTTL - time.Hour)}
	if claimed, err := store.Claim("feishu", "chat", "alice", "id"); err != nil || !claimed {
		t.Fatalf("expired claim = %v, %v; want accepted", claimed, err)
	}
}
