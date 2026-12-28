package core

import (
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"
)

const (
	inboundMinTTL       = 12 * time.Minute
	inboundMaxTTL       = 25 * time.Hour
	inboundLeaseTTL     = time.Minute
	inboundTombstoneTTL = 30 * 24 * time.Hour
	inboundMaxPending   = 256
	inboundMaxPerScope  = 2000
	inboundMaxTotal     = 10000
	inboundMaxBatch     = 64
	inboundMaxBytes     = 32 << 20
)

var (
	ErrInboundUnavailable = errors.New("strict inbound admission unavailable")
	ErrInboundDuplicate   = errors.New("inbound provider message already admitted")
	ErrInboundStale       = errors.New("inbound provider message is stale")
	ErrInboundExpired     = errors.New("inbound admission expired")
	ErrInboundCapacity    = errors.New("inbound admission capacity reached")
	ErrInboundLease       = errors.New("inbound admission lease unavailable")
)

// InboundAdmissionRequest is supplied only by a trusted platform adapter.
// Namespace is the stable provider chat/channel ID, independent of the
// logical SessionKey or shared-session setting. ActorID is the actual sender.
type InboundAdmissionRequest struct {
	Platform     Platform
	Namespace    string
	SessionKey   string
	ActorID      string
	MessageID    string
	CreateTimeMs int64
	TTL          time.Duration
}

type inboundAdmissionState uint8

const (
	inboundPending inboundAdmissionState = iota
	inboundReserved
	inboundClaiming
	inboundConsumed
	inboundCancelled
	inboundExpired
	inboundUncertain
)

// InboundAdmission is an opaque, process-local eligibility reservation. It
// is not a durable claim. Its pointer and nonce must match the Engine record.
type InboundAdmission struct {
	owner          *inboundAdmissions
	request        InboundAdmissionRequest
	key            string
	scope          string
	generation     uint64
	nonce          [16]byte
	expiresAt      time.Time
	terminalAt     time.Time
	state          inboundAdmissionState
	lease          *inboundBatchLease
	voicePending   bool // committed voice awaiting its one internal STT continuation
	inboundPending bool // committed ordinary delivery awaiting Agent handoff
	inboundSending bool // committed ordinary delivery reserved during mid-turn send
}

type inboundBatchLease struct {
	owner     *inboundAdmissions
	tokens    []*InboundAdmission
	id        [16]byte
	expiresAt time.Time
	active    bool
}

// InboundCommittedReceipt can only be made by a successful Core claim. Later
// adapter migrations will use this to enter the internal committed route once.
type InboundCommittedReceipt struct {
	owner              *inboundAdmissions
	id                 string
	tokens             []*InboundAdmission
	voiceContinued     bool
	voiceTransferred   bool // processMessage handed the continuation to foreground or queue
	inboundTransferred bool
}

type inboundAdmissions struct {
	mu         sync.Mutex // outermost: then interactiveMu, then state.mu; never reverse
	engine     *Engine
	allowed    []Platform // snapshot: strict mode is fixed before Engine.Start
	records    map[string]*InboundAdmission
	generation map[string]uint64
	// Epochs are allocated globally, so reclaiming an inactive session key
	// cannot make a later token match an old generation.
	nextGeneration uint64
	now            func() time.Time
	bytes          int
	closed         bool
}

// EnableStrictInboundAdmission opts this Engine into the new path. Existing
// message handlers remain unchanged until a platform explicitly migrates.
// In-memory/disabled/unreadable replay ledgers cannot enter strict mode.
func (e *Engine) EnableStrictInboundAdmission() error {
	e.platformLifecycleMu.Lock()
	defer e.platformLifecycleMu.Unlock()
	if e.platformStarted || e.stopping {
		return errors.New("strict inbound admission must be configured before Engine.Start")
	}
	e.dedupMu.RLock()
	enabled := e.replayEnabled
	e.dedupMu.RUnlock()
	if !enabled {
		return fmt.Errorf("%w: durable replay disabled", ErrInboundUnavailable)
	}
	if err := e.replayClaims.validateStrict(); err != nil {
		return fmt.Errorf("%w: %v", ErrInboundUnavailable, err)
	}
	if e.admissions != nil {
		return errors.New("strict inbound admission already enabled")
	}
	e.replayClaims.mu.Lock()
	e.replayClaims.strict = true
	e.replayClaims.mu.Unlock()
	e.admissions = &inboundAdmissions{
		engine: e, records: make(map[string]*InboundAdmission),
		generation: make(map[string]uint64), now: time.Now,
		allowed: append([]Platform(nil), e.platformSnapshot()...),
	}
	return nil
}

// AdmitInbound reserves one original provider delivery before any asynchronous
// download or staging. A duplicate ID never receives a second token in this
// Engine lifetime, even after cancellation or expiry.
func (e *Engine) AdmitInbound(req InboundAdmissionRequest) (*InboundAdmission, error) {
	e.platformLifecycleMu.Lock()
	a := e.admissions
	e.platformLifecycleMu.Unlock()
	if a == nil {
		return nil, ErrInboundUnavailable
	}
	e.dedupMu.RLock()
	enabled := e.replayEnabled
	e.dedupMu.RUnlock()
	if !enabled {
		return nil, ErrInboundUnavailable
	}
	if err := e.replayClaims.validateStrict(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInboundUnavailable, err)
	}
	return a.admit(req)
}

func sameInboundPlatformInstance(a, b Platform) bool {
	if a == nil || b == nil {
		return false
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	return av.Kind() == reflect.Pointer && bv.Kind() == reflect.Pointer && av.Type() == bv.Type() && av.Pointer() == bv.Pointer()
}

func (a *inboundAdmissions) admit(req InboundAdmissionRequest) (*InboundAdmission, error) {
	registered := false
	for _, p := range a.allowed {
		if sameInboundPlatformInstance(p, req.Platform) {
			registered = true
			break
		}
	}
	if !registered {
		return nil, ErrInboundUnavailable
	}
	if req.Platform == nil || req.Namespace == "" || req.SessionKey == "" || req.ActorID == "" || req.MessageID == "" || req.CreateTimeMs <= 0 ||
		len(req.Namespace) > 256 || len(req.SessionKey) > 256 || len(req.ActorID) > 256 || len(req.MessageID) > 256 || len(req.Platform.Name()) > 256 {
		return nil, errors.New("invalid inbound admission identity or time")
	}
	if req.TTL < inboundMinTTL || req.TTL > inboundMaxTTL {
		return nil, errors.New("inbound admission TTL outside configured bounds")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.engine.ctx.Err() != nil {
		return nil, ErrInboundUnavailable
	}
	now := a.now()
	a.expireLocked(now)
	key := replayHash(req.Platform.Name(), req.Namespace, req.MessageID)
	if _, found := a.records[key]; found {
		return nil, ErrInboundDuplicate
	}
	// The Engine's existing accepted/queued watermark and this Engine's pending
	// reservations share the same admission gate. No main-path lock takes a.mu.
	interactiveKey := a.engine.interactiveKeyForSessionKey(req.SessionKey)
	wm := a.engine.acceptedWatermarkForInbound(interactiveKey)
	for _, record := range a.records {
		if record.request.SessionKey == req.SessionKey && (record.state == inboundPending || record.state == inboundReserved || record.state == inboundClaiming) && record.request.CreateTimeMs > wm {
			wm = record.request.CreateTimeMs
		}
	}
	if req.CreateTimeMs < wm {
		return nil, ErrInboundStale
	}
	scope := replayHash(req.Platform.Name(), req.Namespace, req.ActorID)
	pending, perScope, total := 0, 0, len(a.records)
	for _, record := range a.records {
		if record.scope == scope {
			perScope++
			if record.state == inboundPending || record.state == inboundReserved || record.state == inboundClaiming {
				pending++
			}
		}
	}
	_, hasGeneration := a.generation[req.SessionKey]
	extraBytes := inboundRecordBytes(req)
	if !hasGeneration {
		extraBytes += inboundGenerationBytes(req.SessionKey)
	}
	if pending >= inboundMaxPending || perScope >= inboundMaxPerScope || total >= inboundMaxTotal || a.bytes+extraBytes > inboundMaxBytes || (!hasGeneration && a.nextGeneration == ^uint64(0)) {
		return nil, ErrInboundCapacity
	}
	generation := a.generation[req.SessionKey]
	if !hasGeneration {
		a.nextGeneration++
		generation = a.nextGeneration
		a.generation[req.SessionKey] = generation
		a.bytes += inboundGenerationBytes(req.SessionKey)
	}
	t := &InboundAdmission{owner: a, request: req, key: key, scope: scope,
		generation: generation, expiresAt: now.Add(req.TTL), state: inboundPending}
	if _, err := rand.Read(t.nonce[:]); err != nil {
		if !hasGeneration {
			delete(a.generation, req.SessionKey)
			a.bytes -= inboundGenerationBytes(req.SessionKey)
		}
		return nil, err
	}
	a.records[key] = t
	a.bytes += inboundRecordBytes(req)
	return t, nil
}

// A deliberately conservative upper bound includes map/string and token
// overhead, so the metadata budget is enforced before any media is retained.
func inboundRecordBytes(req InboundAdmissionRequest) int {
	return 2048 + len(req.Platform.Name()) + len(req.Namespace) + len(req.SessionKey) + len(req.ActorID) + len(req.MessageID)
}

func inboundGenerationBytes(sessionKey string) int {
	return 512 + len(sessionKey)
}

// acceptedWatermarkForInbound is only called under admission.mu. The lock
// order is admission.mu -> interactiveMu -> state.mu.
func (e *Engine) acceptedWatermarkForInbound(interactiveKey string) int64 {
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return 0
	}
	state.mu.Lock()
	wm := latestUserMessageWatermarkLocked(state)
	state.mu.Unlock()
	return wm
}

func (a *inboundAdmissions) expireLocked(now time.Time) {
	for key, t := range a.records {
		if t.state == inboundClaiming || t.state == inboundUncertain {
			continue // a prepared durable write pins its validity
		}
		if t.state == inboundReserved && t.lease != nil && !now.Before(t.lease.expiresAt) {
			a.releaseLocked(t.lease)
		}
		if t.state == inboundPending || t.state == inboundReserved {
			if !now.Before(t.expiresAt) {
				t.state, t.terminalAt = inboundExpired, now
				if t.lease != nil {
					a.releaseLocked(t.lease)
				}
			}
		} else if now.Sub(t.terminalAt) >= inboundTombstoneTTL {
			delete(a.records, key)
			a.bytes -= inboundRecordBytes(t.request)
		}
	}
	a.reclaimGenerationsLocked()
}

// Only sessions with live, uncommitted qualifications retain a generation
// entry. The Engine-wide counter never decrements, even after reclamation.
func (a *inboundAdmissions) reclaimGenerationsLocked() {
	active := make(map[string]bool)
	for _, t := range a.records {
		if t.state == inboundPending || t.state == inboundReserved || t.state == inboundClaiming || t.state == inboundUncertain || t.voicePending || t.inboundPending || t.inboundSending {
			active[t.request.SessionKey] = true
		}
	}
	for key := range a.generation {
		if !active[key] {
			delete(a.generation, key)
			a.bytes -= inboundGenerationBytes(key)
		}
	}
}

// cancel is called when an admitted delivery is withdrawn or its preparation
// fails. It retains the ID tombstone and releases any unclaimed lease.
func (a *inboundAdmissions) cancel(t *InboundAdmission) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.validLocked(t) || t.state != inboundPending && t.state != inboundReserved {
		return ErrInboundUnavailable
	}
	if t.lease != nil {
		a.releaseLocked(t.lease)
	}
	t.state, t.terminalAt = inboundCancelled, a.now()
	a.reclaimGenerationsLocked()
	return nil
}

func (a *inboundAdmissions) validLocked(t *InboundAdmission) bool {
	return t != nil && t.owner == a && a.records[t.key] == t && t.generation == a.generation[t.request.SessionKey]
}

func (a *inboundAdmissions) reserve(tokens []*InboundAdmission) (*inboundBatchLease, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.expireLocked(now)
	if a.closed || len(tokens) == 0 || len(tokens) > inboundMaxBatch {
		return nil, ErrInboundLease
	}
	first := tokens[0]
	seen := make(map[*InboundAdmission]bool, len(tokens))
	deadline := now.Add(inboundLeaseTTL)
	for _, t := range tokens {
		if !a.validLocked(t) || seen[t] || t.state != inboundPending ||
			t.request.Platform != first.request.Platform || t.request.Namespace != first.request.Namespace ||
			t.request.SessionKey != first.request.SessionKey || t.request.ActorID != first.request.ActorID {
			return nil, ErrInboundLease
		}
		seen[t] = true
		if t.expiresAt.Before(deadline) {
			deadline = t.expiresAt
		}
	}
	lease := &inboundBatchLease{owner: a, tokens: append([]*InboundAdmission(nil), tokens...), expiresAt: deadline, active: true}
	if _, err := rand.Read(lease.id[:]); err != nil {
		return nil, err
	}
	for _, t := range tokens {
		t.state, t.lease = inboundReserved, lease
	}
	return lease, nil
}

func (a *inboundAdmissions) releaseLocked(lease *inboundBatchLease) {
	if lease == nil || lease.owner != a || !lease.active {
		return
	}
	lease.active = false
	for _, t := range lease.tokens {
		if t.lease == lease {
			t.lease = nil
			if t.state == inboundReserved {
				t.state = inboundPending
			}
		}
	}
}

func (a *inboundAdmissions) claim(lease *inboundBatchLease) (*InboundCommittedReceipt, error) {
	return a.claimPrepared(lease, nil, false)
}

func (a *inboundAdmissions) claimVoice(lease *inboundBatchLease, prepare func() (func(), error)) (*InboundCommittedReceipt, error) {
	return a.claimPrepared(lease, prepare, true)
}

// prepare runs under the admission gate after all token checks and before
// persistence. It may reserve a queue slot using the documented lock order.
// Its rollback runs on every unsuccessful persistence outcome.
func (a *inboundAdmissions) claimPrepared(lease *inboundBatchLease, prepare func() (func(), error), voice bool) (*InboundCommittedReceipt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.engine.dedupMu.RLock()
	enabled := a.engine.replayEnabled
	a.engine.dedupMu.RUnlock()
	if !enabled {
		return nil, ErrInboundUnavailable
	}
	now := a.now()
	a.expireLocked(now)
	if a.closed || lease == nil || lease.owner != a || !lease.active || !now.Before(lease.expiresAt) {
		return nil, ErrInboundLease
	}
	first := lease.tokens[0]
	ids := make([]string, 0, len(lease.tokens))
	for _, t := range lease.tokens {
		if !a.validLocked(t) || t.lease != lease || t.state != inboundReserved || !now.Before(t.expiresAt) {
			return nil, ErrInboundExpired
		}
		ids = append(ids, t.request.MessageID)
	}
	var rollback func()
	if prepare != nil {
		var err error
		rollback, err = prepare()
		if err != nil {
			a.releaseLocked(lease)
			return nil, err
		}
	}
	for _, t := range lease.tokens {
		t.state = inboundClaiming // pin eligibility across the durable write
	}
	receiptID, err := a.engine.replayClaims.claimBatchUnknown(first.request.Platform.Name(), first.request.Namespace, first.request.SessionKey, first.request.ActorID, ids)
	if err != nil {
		if rollback != nil {
			rollback()
		}
		if errors.Is(err, ErrReplayIndeterminate) {
			for _, t := range lease.tokens {
				t.state = inboundUncertain
			}
			return nil, err // quarantine: do not make the stage lease reusable
		}
		if errors.Is(err, ErrReplayDuplicate) {
			a.releaseLocked(lease)
			for _, t := range lease.tokens {
				t.state, t.terminalAt = inboundCancelled, a.now()
			}
			a.reclaimGenerationsLocked()
			return nil, err
		}
		for _, t := range lease.tokens {
			t.state = inboundReserved
		}
		a.releaseLocked(lease)
		a.expireLocked(a.now())
		return nil, err
	}
	lease.active = false
	for _, t := range lease.tokens {
		t.lease, t.state, t.terminalAt, t.voicePending, t.inboundPending = nil, inboundConsumed, a.now(), voice, !voice
	}
	a.reclaimGenerationsLocked()
	return &InboundCommittedReceipt{owner: a, id: receiptID, tokens: lease.tokens}, nil
}

// continueVoice is the only transition from a claimed voice into transcript
// processing. Reset, Stop, or a duplicate callback cannot reuse the receipt.
func (a *inboundAdmissions) continueVoice(receipt *InboundCommittedReceipt) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || receipt == nil || receipt.owner != a || receipt.voiceContinued || len(receipt.tokens) != 1 {
		return ErrInboundUnavailable
	}
	t := receipt.tokens[0]
	if !a.validLocked(t) || t.state != inboundConsumed || !t.voicePending || t.request.Platform == nil {
		return ErrInboundUnavailable
	}
	receipt.voiceContinued = true
	return nil
}

// handoffVoice is the last Core authorization point before AgentSession.Send.
// Recall/network checks have already completed outside this gate. Reset and
// handoff are ordered by a.mu; neither can revive a consumed provider claim.
func (a *inboundAdmissions) handoffVoice(receipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || receipt == nil || receipt.owner != a || !receipt.voiceContinued || len(receipt.tokens) != 1 {
		return ErrInboundUnavailable
	}
	t := receipt.tokens[0]
	if !a.validLocked(t) || t.state != inboundConsumed || !t.voicePending ||
		!sameInboundPlatformInstance(p, t.request.Platform) || t.request.SessionKey != sessionKey || t.request.ActorID != actorID ||
		!sessionActorAllowed(p, sessionKey, actorID) || !a.engine.activeSessionOwned(a.engine.sessions, sessionKey) {
		return ErrInboundUnavailable
	}
	t.voicePending = false
	a.reclaimGenerationsLocked()
	return nil
}

func (a *inboundAdmissions) abandonVoice(receipt *InboundCommittedReceipt) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if receipt == nil || receipt.owner != a || len(receipt.tokens) != 1 {
		return
	}
	receipt.tokens[0].voicePending = false
	a.reclaimGenerationsLocked()
}

// canHandoffInbound checks whether a committed inbound receipt is still valid
// for handoff without consuming its pending markers. Used as a fast precheck
// before emitting queued input receipts; reserveInboundHandoff enforces the
// gate immediately before mid-turn delivery.
func (a *inboundAdmissions) canHandoffInbound(receipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.validateInboundHandoffLocked(receipt, p, sessionKey, actorID)
}

// reserveInboundHandoff atomically validates a committed inbound receipt and
// transitions its tokens from pending to sending so the generation stays pinned
// during a mid-turn delivery attempt without permitting concurrent handoffs.
func (a *inboundAdmissions) reserveInboundHandoff(receipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.validateInboundHandoffLocked(receipt, p, sessionKey, actorID); err != nil {
		return err
	}
	for _, t := range receipt.tokens {
		t.inboundPending = false
		t.inboundSending = true
	}
	return nil
}

// finishInboundHandoff clears the in-flight reservation after a successful
// mid-turn delivery and reclaims inactive generations.
func (a *inboundAdmissions) finishInboundHandoff(receipt *InboundCommittedReceipt) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if receipt == nil || receipt.owner != a {
		return
	}
	for _, t := range receipt.tokens {
		t.inboundSending = false
	}
	a.reclaimGenerationsLocked()
}

// rollbackInboundHandoff restores pending markers after a failed mid-turn
// delivery attempt so queue fallback can hand off the receipt later, unless
// the receipt was reset, abandoned, or the actor/session lost access.
func (a *inboundAdmissions) rollbackInboundHandoff(receipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || receipt == nil || receipt.owner != a || len(receipt.tokens) == 0 {
		return false
	}
	valid := sessionActorAllowed(p, sessionKey, actorID) && a.engine.activeSessionOwned(a.engine.sessions, sessionKey)
	if valid {
		for _, t := range receipt.tokens {
			if !a.validLocked(t) || t.state != inboundConsumed || !t.inboundSending ||
				!sameInboundPlatformInstance(p, t.request.Platform) || t.request.SessionKey != sessionKey || t.request.ActorID != actorID {
				valid = false
				break
			}
		}
	}
	for _, t := range receipt.tokens {
		t.inboundSending = false
		t.inboundPending = valid
	}
	a.reclaimGenerationsLocked()
	return valid
}

func (a *inboundAdmissions) validateInboundHandoffLocked(receipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	if a.closed || receipt == nil || receipt.owner != a || len(receipt.tokens) == 0 {
		return ErrInboundUnavailable
	}
	for _, t := range receipt.tokens {
		if !a.validLocked(t) || t.state != inboundConsumed || !t.inboundPending ||
			!sameInboundPlatformInstance(p, t.request.Platform) || t.request.SessionKey != sessionKey || t.request.ActorID != actorID {
			return ErrInboundUnavailable
		}
	}
	if !sessionActorAllowed(p, sessionKey, actorID) || !a.engine.activeSessionOwned(a.engine.sessions, sessionKey) {
		return ErrInboundUnavailable
	}
	return nil
}

// handoffInbound closes the permission and reset window immediately before
// AgentSession.Send. All batch members must still belong to this actor and
// generation; consumed provider claims are never released on failure.
func (a *inboundAdmissions) handoffInbound(receipt *InboundCommittedReceipt, p Platform, sessionKey, actorID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.validateInboundHandoffLocked(receipt, p, sessionKey, actorID); err != nil {
		return err
	}
	for _, t := range receipt.tokens {
		t.inboundPending = false
	}
	a.reclaimGenerationsLocked()
	return nil
}

func (a *inboundAdmissions) abandonInbound(receipt *InboundCommittedReceipt) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if receipt == nil || receipt.owner != a {
		return
	}
	for _, t := range receipt.tokens {
		t.inboundPending = false
		t.inboundSending = false
	}
	a.reclaimGenerationsLocked()
}

// resetGeneration invalidates all uncommitted tokens for this logical
// session. A migrated /new path calls it only after its trigger was durably
// claimed; it never runs for a stale or failed trigger.
func (a *inboundAdmissions) resetGeneration(sessionKey string) {
	a.resetGenerationWith(sessionKey, nil)
}

// resetGenerationWith keeps an adapter's stage clear in the same admission
// transaction. The callback may only take the adapter's stage mutex and must
// not perform I/O or call back into Core.
func (a *inboundAdmissions) resetGenerationWith(sessionKey string, clearStage func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.records {
		if t.request.SessionKey == sessionKey && (t.state == inboundPending || t.state == inboundReserved) {
			if t.lease != nil {
				a.releaseLocked(t.lease)
			}
			t.state, t.terminalAt = inboundCancelled, a.now()
		}
		if t.request.SessionKey == sessionKey {
			if t.voicePending {
				a.engine.releaseCommittedVoiceSlot(a.engine.interactiveKeyForSessionKey(sessionKey), t.key)
			}
			t.voicePending = false
			t.inboundPending = false
			t.inboundSending = false
		}
	}
	if clearStage != nil {
		clearStage()
	}
	a.reclaimGenerationsLocked()
}

func (a *inboundAdmissions) close() {
	a.mu.Lock()
	a.closed = true
	for _, t := range a.records {
		if t.lease != nil {
			a.releaseLocked(t.lease)
		}
	}
	a.records = nil
	a.generation = nil
	a.bytes = 0 // Stop ends the process-local reservation and tombstone lifetime.
	a.mu.Unlock()
}
