package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newStrictInboundTestEngine(t *testing.T) (*Engine, *stubPlatformEngine) {
	t.Helper()
	p := &stubPlatformEngine{n: "feishu"}
	e := NewEngine("admission-test", nil, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	return e, p
}

func inboundTestRequest(p Platform, id string, ms int64) InboundAdmissionRequest {
	return InboundAdmissionRequest{Platform: p, Namespace: "oc_chat", SessionKey: "feishu:oc_chat:alice",
		ActorID: "alice", MessageID: id, CreateTimeMs: ms, TTL: inboundMinTTL}
}

func TestStrictInboundRequiresFileBackedReplayLedger(t *testing.T) {
	p := &stubPlatformEngine{n: "feishu"}
	for _, tc := range []struct {
		name string
		make func(*testing.T) *Engine
	}{
		{"memory_only", func(*testing.T) *Engine { return NewEngine("x", nil, []Platform{p}, "", LangEnglish) }},
		{"disabled", func(t *testing.T) *Engine {
			e := NewEngine("x", nil, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			e.SetDedupConfig(false, time.Minute)
			return e
		}},
		{"corrupt", func(t *testing.T) *Engine {
			path := filepath.Join(t.TempDir(), "sessions.json")
			if err := os.WriteFile(replayStorePath(path), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			return NewEngine("x", nil, []Platform{p}, path, LangEnglish)
		}},
		{"unwritable", func(t *testing.T) *Engine {
			parent := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return NewEngine("x", nil, []Platform{p}, filepath.Join(parent, "sessions.json"), LangEnglish)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.make(t)
			if err := e.EnableStrictInboundAdmission(); err == nil {
				t.Fatal("strict mode accepted missing/unusable durable ledger")
			}
			if _, err := e.AdmitInbound(inboundTestRequest(p, "id", 1000)); !errors.Is(err, ErrInboundUnavailable) {
				t.Fatalf("admit after failed enable = %v", err)
			}
		})
	}
}

func TestInboundConcurrentSameIDAndTerminalReissue(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	var winners atomic.Int32
	var winner atomic.Pointer[InboundAdmission]
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := e.AdmitInbound(inboundTestRequest(p, "same", 2000))
			if err == nil {
				winners.Add(1)
				winner.Store(token)
			} else if !errors.Is(err, ErrInboundDuplicate) {
				t.Errorf("admit: %v", err)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("issuances = %d, want one", winners.Load())
	}
	otherActor := inboundTestRequest(p, "same", 2000)
	otherActor.ActorID, otherActor.SessionKey = "bob", "feishu:oc_chat:bob"
	if _, err := e.AdmitInbound(otherActor); !errors.Is(err, ErrInboundDuplicate) {
		t.Fatalf("actor-change reissue: %v", err)
	}
	if _, err := e.AdmitInbound(inboundTestRequest(p, "equal-time", 2000)); err != nil {
		t.Fatalf("equal time, other ID: %v", err)
	}
	if _, err := e.AdmitInbound(inboundTestRequest(p, "old", 1999)); !errors.Is(err, ErrInboundStale) {
		t.Fatalf("old time: %v", err)
	}
	if err := e.admissions.cancel(winner.Load()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AdmitInbound(inboundTestRequest(p, "same", 2000)); !errors.Is(err, ErrInboundDuplicate) {
		t.Fatalf("cancelled reissue: %v", err)
	}
}

func TestCheckInboundDecidesWithoutReserving(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	req := inboundTestRequest(p, "probe", 2000)
	if err := e.CheckInbound(req); err != nil {
		t.Fatalf("CheckInbound refused an admissible request: %v", err)
	}
	// The probe kept no record: the same ID is still admissible, and a probe
	// never makes a later message stale.
	token, err := e.AdmitInbound(req)
	if err != nil {
		t.Fatalf("AdmitInbound after CheckInbound: %v", err)
	}
	if err := e.CheckInbound(req); !errors.Is(err, ErrInboundDuplicate) {
		t.Fatalf("CheckInbound on an admitted ID = %v, want duplicate", err)
	}
	if err := e.CheckInbound(inboundTestRequest(p, "older", 1999)); !errors.Is(err, ErrInboundStale) {
		t.Fatalf("CheckInbound below the watermark = %v, want stale", err)
	}
	if err := e.CancelInbound(token); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < inboundMaxPending+10; i++ {
		if err := e.CheckInbound(inboundTestRequest(p, fmt.Sprintf("probe-%d", i), 3000)); err != nil {
			t.Fatalf("probe %d consumed capacity: %v", i, err)
		}
	}
	// Probed at 3000 but admitted at 2500: only possible if no probe raised
	// the stale watermark or took capacity.
	if _, err := e.AdmitInbound(inboundTestRequest(p, "after-probes", 2500)); err != nil {
		t.Fatalf("probes reserved state (watermark or capacity): %v", err)
	}
}

func TestInboundClaimPersistsMembersAndUnknownTogether(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	image, err := e.AdmitInbound(inboundTestRequest(p, "image", 1000))
	if err != nil {
		t.Fatal(err)
	}
	text, err := e.AdmitInbound(inboundTestRequest(p, "text", 1000))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := e.admissions.reserve([]*InboundAdmission{image, text})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := e.admissions.claim(lease)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.id == "" || image.state != inboundConsumed || text.state != inboundConsumed {
		t.Fatal("claim did not consume all members")
	}
	loaded := newReplayStore(e.replayClaims.path)
	for _, id := range []string{"image", "text"} {
		claim, found := loaded.claims[replayHash(p.Name(), "oc_chat", id)]
		if !found || claim.ReceiptID != receipt.id || claim.Delivery != DeliveryUnknown {
			t.Fatalf("member %q durable claim = %+v, %v", id, claim, found)
		}
	}
	if _, err := loaded.claimBatchUnknown(p.Name(), "oc_chat", "feishu:oc_chat:bob", "bob", []string{"image"}); !errors.Is(err, ErrReplayDuplicate) {
		t.Fatalf("restart/actor-change replay = %v", err)
	}
}

func TestInboundClaimFailureBeforeRenameIsAllOrNone(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	var tokens []*InboundAdmission
	for _, id := range []string{"image", "text"} {
		token, err := e.AdmitInbound(inboundTestRequest(p, id, 1000))
		if err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, token)
	}
	lease, err := e.admissions.reserve(tokens)
	if err != nil {
		t.Fatal(err)
	}
	e.replayClaims.strictWriteHook = func(stage string) error {
		if stage == "before_rename" {
			return errors.New("injected no-write failure")
		}
		return nil
	}
	if _, err := e.admissions.claim(lease); err == nil {
		t.Fatal("claim unexpectedly succeeded")
	}
	loaded := newReplayStore(e.replayClaims.path)
	if len(loaded.claims) != 0 || lease.active {
		t.Fatalf("partial claim or reusable old lease: claims=%d active=%v", len(loaded.claims), lease.active)
	}
	e.replayClaims.strictWriteHook = nil
	lease, err = e.admissions.reserve(tokens)
	if err != nil {
		t.Fatalf("fresh prepare after definite no-write: %v", err)
	}
	if _, err := e.admissions.claim(lease); err != nil {
		t.Fatal(err)
	}
}

func TestInboundClaimAfterRenameFailureQuarantinesBatch(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	token, err := e.AdmitInbound(inboundTestRequest(p, "id", 1000))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatal(err)
	}
	e.replayClaims.strictWriteHook = func(stage string) error {
		if stage == "after_rename" {
			return errors.New("injected indeterminate result")
		}
		return nil
	}
	if _, err := e.admissions.claim(lease); !errors.Is(err, ErrReplayIndeterminate) {
		t.Fatalf("claim = %v", err)
	}
	if token.state != inboundUncertain || !lease.active {
		t.Fatal("uncertain claim released token or lease")
	}
	if _, err := e.admissions.reserve([]*InboundAdmission{token}); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("quarantined token reused: %v", err)
	}
	loaded := newReplayStore(e.replayClaims.path)
	claim := loaded.claims[replayHash(p.Name(), "oc_chat", "id")]
	if claim.Delivery != DeliveryUnknown || claim.ReceiptID == "" {
		t.Fatalf("reopened ledger = %+v", claim)
	}
}

func TestInboundClaimPinsEligibilityAcrossBlockedPersistence(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	var clock atomic.Value
	start := time.Now()
	clock.Store(start)
	e.admissions.now = func() time.Time { return clock.Load().(time.Time) }
	token, err := e.AdmitInbound(inboundTestRequest(p, "id", 1000))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	e.replayClaims.strictWriteHook = func(stage string) error {
		if stage == "before_rename" {
			close(entered)
			<-release
		}
		return nil
	}
	result := make(chan error, 1)
	go func() { _, err := e.admissions.claim(lease); result <- err }()
	<-entered
	clock.Store(start.Add(inboundMaxTTL + time.Hour))
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("pinned claim expired during write: %v", err)
	}
	if token.state != inboundConsumed {
		t.Fatalf("pinned token state = %v", token.state)
	}
}

func TestInboundLeaseReleaseAndResetDoNotReuseOldHandle(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	token, err := e.AdmitInbound(inboundTestRequest(p, "id", 1000))
	if err != nil {
		t.Fatal(err)
	}
	old, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatal(err)
	}
	e.admissions.mu.Lock()
	e.admissions.releaseLocked(old)
	e.admissions.mu.Unlock()
	newLease, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.admissions.claim(old); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("released lease claim: %v", err)
	}
	if _, err := e.admissions.claim(newLease); err != nil {
		t.Fatalf("new lease claim: %v", err)
	}
	e.admissions.resetGeneration(token.request.SessionKey)
	if _, err := e.admissions.reserve([]*InboundAdmission{token}); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("old-generation token reused: %v", err)
	}
}

func TestInboundUnclaimedProvisionalMayBeReissuedAfterRestart(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	if _, err := e.AdmitInbound(inboundTestRequest(p, "uncommitted", 1000)); err != nil {
		t.Fatal(err)
	}
	e.admissions.close() // a process-local provisional record is lost at Stop
	restarted := NewEngine("restarted", nil, []Platform{p}, e.sessions.storePath, LangEnglish)
	if err := restarted.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.AdmitInbound(inboundTestRequest(p, "uncommitted", 1000)); err != nil {
		t.Fatalf("uncommitted provider retry after restart: %v", err)
	}
	if len(restarted.replayClaims.claims) != 0 {
		t.Fatal("provisional Admit unexpectedly made a durable claim")
	}
}

func TestInboundExpiredLeaseRequiresFreshPrepare(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	var clock atomic.Value
	start := time.Now()
	clock.Store(start)
	e.admissions.now = func() time.Time { return clock.Load().(time.Time) }
	token, err := e.AdmitInbound(inboundTestRequest(p, "id", 1000))
	if err != nil {
		t.Fatal(err)
	}
	old, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatal(err)
	}
	clock.Store(start.Add(inboundLeaseTTL + time.Second))
	if _, err := e.admissions.claim(old); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("expired lease claim = %v", err)
	}
	if old.active || token.state != inboundPending {
		t.Fatal("expired lease stranded a valid token")
	}
	fresh, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatalf("fresh take after lease expiry: %v", err)
	}
	if _, err := e.admissions.claim(fresh); err != nil {
		t.Fatal(err)
	}
}

func TestInboundBlockedClaimSerializesReset(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	token, err := e.AdmitInbound(inboundTestRequest(p, "reset-trigger", 1000))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := e.admissions.reserve([]*InboundAdmission{token})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	e.replayClaims.strictWriteHook = func(stage string) error {
		if stage == "before_rename" {
			close(entered)
			<-release
		}
		return nil
	}
	claimed := make(chan error, 1)
	go func() { _, err := e.admissions.claim(lease); claimed <- err }()
	<-entered // claim holds admission.mu while persistence is blocked
	resetDone := make(chan struct{})
	go func() { e.admissions.resetGeneration(token.request.SessionKey); close(resetDone) }()
	close(release)
	if err := <-claimed; err != nil {
		t.Fatalf("claim lost to concurrent reset: %v", err)
	}
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("reset deadlocked with claim")
	}
	if token.state != inboundConsumed || len(e.admissions.generation) != 0 {
		t.Fatalf("claim/reset order: state=%v generations=%d", token.state, len(e.admissions.generation))
	}
}

func TestStrictInboundLedgerRejectsMalformedRecordsOnRestart(t *testing.T) {
	mutations := map[string]func(map[string]any){
		"missing_receipt":  func(c map[string]any) { delete(c, "receipt_id") },
		"missing_delivery": func(c map[string]any) { delete(c, "delivery") },
		"bad_receipt":      func(c map[string]any) { c["receipt_id"] = "not-a-receipt" },
		"unknown_delivery": func(c map[string]any) { c["delivery"] = "accepted" },
		"pending_delivery": func(c map[string]any) { c["delivery"] = "pending" },
		"bad_scope":        func(c map[string]any) { c["scope"] = "wrong" },
		"bad_actor":        func(c map[string]any) { c["actor"] = "wrong" },
		"missing_time":     func(c map[string]any) { delete(c, "received_at") },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			e, p := newStrictInboundTestEngine(t)
			if _, err := e.replayClaims.claimBatchUnknown(p.Name(), "oc_chat", "session", "alice", []string{"image", "text"}); err != nil {
				t.Fatal(err)
			}
			var claims map[string]map[string]any
			path := e.replayClaims.path
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &claims); err != nil {
				t.Fatal(err)
			}
			for _, claim := range claims {
				mutate(claim)
				break
			}
			raw, err = json.Marshal(claims)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			restarted := NewEngine("restart", nil, []Platform{p}, e.sessions.storePath, LangEnglish)
			if err := restarted.EnableStrictInboundAdmission(); err == nil {
				t.Fatal("strict mode accepted a semantically malformed replay ledger")
			}
			if _, err := restarted.AdmitInbound(inboundTestRequest(p, "new", 1000)); !errors.Is(err, ErrInboundUnavailable) {
				t.Fatalf("failed startup admitted new work: %v", err)
			}
		})
	}
	t.Run("bad_claim_hash", func(t *testing.T) {
		e, p := newStrictInboundTestEngine(t)
		if _, err := e.replayClaims.claimBatchUnknown(p.Name(), "oc_chat", "session", "alice", []string{"image"}); err != nil {
			t.Fatal(err)
		}
		path := e.replayClaims.path
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var claims map[string]replayClaim
		if err := json.Unmarshal(raw, &claims); err != nil {
			t.Fatal(err)
		}
		for _, claim := range claims {
			claims = map[string]replayClaim{"bad-key": claim}
			break
		}
		raw, err = json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		restarted := NewEngine("restart", nil, []Platform{p}, e.sessions.storePath, LangEnglish)
		if err := restarted.EnableStrictInboundAdmission(); err == nil {
			t.Fatal("strict mode accepted invalid claim hash")
		}
	})
	t.Run("legacy_claim", func(t *testing.T) {
		p := &stubPlatformEngine{n: "feishu"}
		path := filepath.Join(t.TempDir(), "sessions.json")
		legacy := newReplayStore(replayStorePath(path))
		if ok, err := legacy.ClaimBatch("feishu", "oc_chat", "alice", []string{"old"}); err != nil || !ok {
			t.Fatalf("legacy claim: %v %v", ok, err)
		}
		e := NewEngine("restart", nil, []Platform{p}, path, LangEnglish)
		if err := e.EnableStrictInboundAdmission(); err != nil {
			t.Fatalf("supported legacy claim rejected: %v", err)
		}
	})
}

func TestInboundGenerationMetadataReclaimedWithoutReuse(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	a := e.admissions
	for i := range inboundMaxTotal + 1 {
		a.resetGeneration(fmt.Sprintf("unused-%d", i))
	}
	if len(a.generation) != 0 || a.bytes != 0 {
		t.Fatalf("unused reset retained generation state: entries=%d bytes=%d", len(a.generation), a.bytes)
	}
	first, err := e.AdmitInbound(inboundTestRequest(p, "one", 1000))
	if err != nil {
		t.Fatal(err)
	}
	firstGeneration := first.generation
	if a.bytes < inboundRecordBytes(first.request)+inboundGenerationBytes(first.request.SessionKey) {
		t.Fatal("live generation excluded from metadata budget")
	}
	a.resetGeneration(first.request.SessionKey)
	if len(a.generation) != 0 || a.bytes != inboundRecordBytes(first.request) {
		t.Fatalf("reset did not reclaim auxiliary state: generations=%d bytes=%d", len(a.generation), a.bytes)
	}
	second, err := e.AdmitInbound(inboundTestRequest(p, "two", 1000))
	if err != nil {
		t.Fatal(err)
	}
	if second.generation <= firstGeneration {
		t.Fatal("reclaimed session generation was reused")
	}
	if _, err := a.reserve([]*InboundAdmission{first}); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("old token revived: %v", err)
	}
	if err := a.cancel(second); err != nil {
		t.Fatal(err)
	}
	if len(a.generation) != 0 {
		t.Fatal("terminal token retained generation entry")
	}
}

func TestInboundGenerationBudgetConcurrentBoundary(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	a := e.admissions
	req := inboundTestRequest(p, "id-00", 1000)
	a.mu.Lock()
	a.bytes = inboundMaxBytes - inboundRecordBytes(req) - inboundGenerationBytes(req.SessionKey)
	a.mu.Unlock()
	var wg sync.WaitGroup
	var wins atomic.Int32
	for i := range 12 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := req
			r.MessageID = fmt.Sprintf("id-%02d", i)
			if _, err := e.AdmitInbound(r); err == nil {
				wins.Add(1)
			} else if !errors.Is(err, ErrInboundCapacity) {
				t.Errorf("admit: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 || len(a.generation) != 1 || a.bytes > inboundMaxBytes {
		t.Fatalf("generation budget: wins=%d entries=%d bytes=%d", wins.Load(), len(a.generation), a.bytes)
	}
}

func TestInboundGenerationRepeatedResetAndExpiryReclaimsMetadata(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	a := e.admissions
	var clock atomic.Value
	start := time.Now()
	clock.Store(start)
	a.now = func() time.Time { return clock.Load().(time.Time) }
	for i := range 512 {
		req := inboundTestRequest(p, fmt.Sprintf("id-%d", i), 1000)
		req.SessionKey = fmt.Sprintf("session-%d", i)
		if _, err := e.AdmitInbound(req); err != nil {
			t.Fatal(err)
		}
		a.resetGeneration(req.SessionKey)
		if len(a.generation) != 0 {
			t.Fatalf("reset %d retained an inactive generation", i)
		}
	}
	clock.Store(start.Add(inboundTombstoneTTL + time.Second))
	a.mu.Lock()
	a.expireLocked(a.now())
	records, generations, charged := len(a.records), len(a.generation), a.bytes
	a.mu.Unlock()
	if records != 0 || generations != 0 || charged != 0 {
		t.Fatalf("expired metadata remains: records=%d generations=%d bytes=%d", records, generations, charged)
	}
}

func TestInboundBatchRejectsMixedActorAndForgedTokenWithoutClaim(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	alice, err := e.AdmitInbound(inboundTestRequest(p, "alice-image", 1000))
	if err != nil {
		t.Fatal(err)
	}
	bobReq := inboundTestRequest(p, "bob-text", 1000)
	bobReq.ActorID, bobReq.SessionKey = "bob", "feishu:oc_chat:bob"
	bob, err := e.AdmitInbound(bobReq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.admissions.reserve([]*InboundAdmission{alice, bob}); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("mixed actors = %v", err)
	}
	forged := *alice // pointer copy and copied nonce still cannot match live record
	if _, err := e.admissions.reserve([]*InboundAdmission{&forged}); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("forged token = %v", err)
	}
	if len(newReplayStore(e.replayClaims.path).claims) != 0 || alice.state != inboundPending || bob.state != inboundPending {
		t.Fatal("invalid batch changed token or ledger state")
	}
}

func TestInboundAdmitHonorsAcceptedWatermarkAndCapacity(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	key := inboundTestRequest(p, "x", 1000).SessionKey
	e.interactiveMu.Lock()
	e.interactiveStates[key] = &interactiveState{lastCompletedUserMessageTimeMs: 2000}
	e.interactiveMu.Unlock()
	if _, err := e.AdmitInbound(inboundTestRequest(p, "old", 1999)); !errors.Is(err, ErrInboundStale) {
		t.Fatalf("accepted watermark: %v", err)
	}
	if _, err := e.AdmitInbound(inboundTestRequest(p, "equal", 2000)); err != nil {
		t.Fatalf("equal watermark: %v", err)
	}
	e.admissions.mu.Lock()
	e.admissions.bytes = inboundMaxBytes
	e.admissions.mu.Unlock()
	if _, err := e.AdmitInbound(inboundTestRequest(p, "over-capacity", 2000)); !errors.Is(err, ErrInboundCapacity) {
		t.Fatalf("full metadata budget = %v", err)
	}
	if len(newReplayStore(e.replayClaims.path).claims) != 0 {
		t.Fatal("Admit persisted a claim before final acceptance")
	}
}

func TestStrictModeKeepsLegacyAdapterLedgerWritesAtomic(t *testing.T) {
	e, _ := newStrictInboundTestEngine(t)
	if !e.replayClaims.strict {
		t.Fatal("strict mode left legacy writers on the cross-filesystem fallback")
	}
	e.replayClaims.strictWriteHook = func(stage string) error {
		if stage == "before_rename" {
			return errors.New("injected write interruption")
		}
		return nil
	}
	if ok, err := e.replayClaims.ClaimBatch("telegram", "chat", "bob", []string{"id1", "id2"}); err == nil || ok {
		t.Fatalf("legacy claim during strict write interruption = %v, %v", ok, err)
	}
	if got := len(newReplayStore(e.replayClaims.path).claims); got != 0 {
		t.Fatalf("legacy writer left %d partial claims", got)
	}
	e.replayClaims.strictWriteHook = nil
	if ok, err := e.replayClaims.ClaimBatch("telegram", "chat", "bob", []string{"id1", "id2"}); err != nil || !ok {
		t.Fatalf("legacy claim after interruption = %v, %v", ok, err)
	}
	if got := len(newReplayStore(e.replayClaims.path).claims); got != 2 {
		t.Fatalf("legacy writer persisted %d claims, want two", got)
	}
}

func TestInboundExpiryKeepsBoundedProcessTombstone(t *testing.T) {
	e, p := newStrictInboundTestEngine(t)
	var clock atomic.Value
	start := time.Now()
	clock.Store(start)
	e.admissions.now = func() time.Time { return clock.Load().(time.Time) }
	request := inboundTestRequest(p, "same", 1000)
	first, err := e.AdmitInbound(request)
	if err != nil {
		t.Fatal(err)
	}
	clock.Store(start.Add(inboundMinTTL))
	if _, err := e.AdmitInbound(request); !errors.Is(err, ErrInboundDuplicate) || first.state != inboundExpired {
		t.Fatalf("expired provisional was immediately reissued: %v, state=%v", err, first.state)
	}
	clock.Store(start.Add(inboundMinTTL + inboundTombstoneTTL + time.Second))
	if _, err := e.AdmitInbound(request); err != nil {
		t.Fatalf("ID after bounded tombstone retention: %v", err)
	}
}

func TestInboundStrictModeCannotTurnOnAfterStartOrUseUnregisteredPlatform(t *testing.T) {
	e, _ := newStrictInboundTestEngine(t)
	other := &stubPlatformEngine{n: "feishu"}
	if _, err := e.AdmitInbound(inboundTestRequest(other, "id", 1000)); !errors.Is(err, ErrInboundUnavailable) {
		t.Fatalf("unregistered Platform instance = %v", err)
	}
	e.SetDedupConfig(false, time.Minute)
	if !e.replayEnabled {
		t.Fatal("strict mode let legacy adapters disable durable replay")
	}
	if _, err := e.AdmitInbound(inboundTestRequest(e.platforms[0], "id", 1000)); err != nil {
		t.Fatalf("strict mode became unavailable after rejected disable: %v", err)
	}
	standalone := NewEngine("x", nil, nil, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	standalone.platformLifecycleMu.Lock()
	standalone.platformStarted = true
	standalone.platformLifecycleMu.Unlock()
	if err := standalone.EnableStrictInboundAdmission(); err == nil {
		t.Fatal("strict mode enabled after Engine.Start")
	}
}
