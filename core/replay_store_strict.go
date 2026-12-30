package core

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrReplayDuplicate     = errors.New("provider delivery already claimed")
	ErrReplayIndeterminate = errors.New("replay claim persistence is indeterminate")
)

// validateStrict requires an actual writable file-backed ledger. The normal
// replay path deliberately permits an empty path for legacy in-memory use;
// strict inbound admission must never inherit that fallback.
func (s *replayStore) validateStrict() error {
	if s == nil || s.path == "" {
		return errors.New("strict inbound admission requires a persistent replay ledger")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("replay store closed")
	}
	if s.loadErr != nil {
		return s.loadErr
	}
	if err := validateStrictReplayClaims(s.claims); err != nil {
		return fmt.Errorf("invalid strict replay ledger: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare replay ledger directory: %w", err)
	}
	f, err := os.CreateTemp(dir, ".replay-check-*")
	if err != nil {
		return fmt.Errorf("replay ledger is not writable: %w", err)
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

// Legacy claims have neither receipt field. Strict claims must have both a
// receipt identity and a known final-delivery state, starting at UNKNOWN.
// Validate on every strict reload, including after an indeterminate rename.
func validateStrictReplayClaims(claims map[string]replayClaim) error {
	for key, claim := range claims {
		if !validReplayHash(key) || !validReplayHash(claim.Scope) || !validReplayHash(claim.Actor) || claim.ReceivedAt.IsZero() {
			return fmt.Errorf("claim %q has invalid identity or timestamp", key)
		}
		if claim.ReceiptID == "" && claim.Delivery == "" {
			continue // supported pre-strict claim
		}
		if len(claim.ReceiptID) != 32 || !validHex(claim.ReceiptID) {
			return fmt.Errorf("claim %q has invalid receipt identity", key)
		}
		switch claim.Delivery {
		case DeliveryUnknown, DeliveryDelivered, DeliveryFailed, DeliveryNotApplicable:
		default:
			return fmt.Errorf("claim %q has invalid delivery %q", key, claim.Delivery)
		}
	}
	return nil
}

func validReplayHash(value string) bool {
	return len(value) == 64 && validHex(value)
}

func validHex(value string) bool {
	for _, c := range value {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// claimBatchUnknown atomically writes every original member claim together
// with its initial UNKNOWN receipt. A successful return is the durable final
// acceptance point. It never uses AtomicWriteFile's cross-filesystem fallback.
func (s *replayStore) claimBatchUnknown(platform, namespace, legacySessionKey, actor string, ids []string) (string, error) {
	if err := s.validateStrict(); err != nil {
		return "", err
	}
	if platform == "" || namespace == "" || actor == "" || len(ids) == 0 || len(ids) > 64 {
		return "", errors.New("invalid strict replay claim scope or member count")
	}
	unique := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			return "", errors.New("empty provider message ID")
		}
		if _, exists := unique[id]; exists {
			return "", errors.New("duplicate provider message ID in batch")
		}
		unique[id] = struct{}{}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("create replay receipt: %w", err)
	}
	receiptID := hex.EncodeToString(nonce[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errors.New("replay store closed")
	}
	if s.loadErr != nil {
		return "", s.loadErr
	}
	now := time.Now().UTC()
	next := make(map[string]replayClaim, len(s.claims)+len(unique))
	for k, claim := range s.claims {
		if now.Sub(claim.ReceivedAt) <= replayClaimTTL {
			next[k] = claim
		}
	}
	for id := range unique {
		if _, exists := next[replayHash(platform, namespace, id)]; exists {
			return "", ErrReplayDuplicate
		}
		if legacySessionKey != "" && legacySessionKey != namespace {
			if _, exists := next[replayHash(platform, legacySessionKey, id)]; exists {
				return "", ErrReplayDuplicate
			}
		}
	}
	scope := replayHash(platform, namespace, actor)
	perScope := 0
	for _, claim := range next {
		if claim.Scope == scope {
			perScope++
		}
	}
	if len(next)+len(unique) > maxReplayClaims || perScope+len(unique) > maxReplayClaimsPerScope {
		return "", errors.New("replay claim capacity reached")
	}
	for id := range unique {
		next[replayHash(platform, namespace, id)] = replayClaim{
			Scope: scope, Actor: replayHash(actor), ReceivedAt: now,
			ReceiptID: receiptID, Delivery: DeliveryUnknown,
		}
	}
	if err := s.persistStrictLocked(next); err != nil {
		if errors.Is(err, ErrReplayIndeterminate) {
			s.loadErr = err // quarantine until a fresh store reloads the file
		}
		return "", err
	}
	s.claims = next
	return receiptID, nil
}

// finishStrictReceipt records a definite local failure after a claim. A
// missing or uncertain write leaves UNKNOWN for reconciliation; it never
// releases the provider claim or authorizes another dispatch.
func (s *replayStore) finishStrictReceipt(receiptID string, delivery TaskDelivery) error {
	if receiptID == "" || (delivery != DeliveryFailed && delivery != DeliveryNotApplicable) {
		return errors.New("invalid strict receipt completion")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.loadErr != nil {
		return ErrInboundUnavailable
	}
	next := make(map[string]replayClaim, len(s.claims))
	found := false
	for key, claim := range s.claims {
		if claim.ReceiptID == receiptID {
			if claim.Delivery != DeliveryUnknown {
				return errors.New("strict receipt already completed")
			}
			claim.Delivery = delivery
			found = true
		}
		next[key] = claim
	}
	if !found {
		return errors.New("strict receipt missing")
	}
	if err := s.persistStrictLocked(next); err != nil {
		if errors.Is(err, ErrReplayIndeterminate) {
			s.loadErr = err
		}
		return err
	}
	s.claims = next
	return nil
}

// persistStrictLocked writes a complete snapshot beside the target, then
// renames it. Errors before rename are definitive no-write failures; errors
// after rename are indeterminate and require ledger reload/reconciliation.
func (s *replayStore) persistStrictLocked(next map[string]replayClaim) error {
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".replay-claim-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := s.strictWriteStage("after_temp_write", false); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := s.strictWriteStage("after_temp_sync", false); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := s.strictWriteStage("after_temp_close", false); err != nil {
		return err
	}
	if err := s.strictWriteStage("before_rename", false); err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		return err
	}
	if err := s.strictWriteStage("after_rename", true); err != nil {
		return err
	}
	if err := s.strictWriteStage("before_dir_sync", true); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("%w: open ledger directory: %v", ErrReplayIndeterminate, err)
	}
	err = d.Sync()
	closeErr := d.Close()
	if err != nil || closeErr != nil {
		return fmt.Errorf("%w: sync ledger directory: %v, close: %v", ErrReplayIndeterminate, err, closeErr)
	}
	if err := s.strictWriteStage("after_dir_sync", true); err != nil {
		return err
	}
	return nil
}

func (s *replayStore) strictWriteStage(stage string, published bool) error {
	if s.strictWriteHook == nil {
		return nil
	}
	err := s.strictWriteHook(stage)
	if err != nil && published {
		return fmt.Errorf("%w: %v", ErrReplayIndeterminate, err)
	}
	return err
}
