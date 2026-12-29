package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Replay claims survive a daemon restart. These bounds intentionally fail
// closed: silently evicting a claim would allow a late provider retry to run
// the same task again. Providers with longer replay windows need a larger TTL.
const (
	replayClaimTTL          = 30 * 24 * time.Hour
	maxReplayClaims         = 10000
	maxReplayClaimsPerScope = 2000
)

type replayClaim struct {
	Scope      string       `json:"scope"`
	Actor      string       `json:"actor"`
	ReceivedAt time.Time    `json:"received_at"`
	ReceiptID  string       `json:"receipt_id,omitempty"`
	Delivery   TaskDelivery `json:"delivery,omitempty"`
}

type replayStore struct {
	mu              sync.Mutex
	path            string
	claims          map[string]replayClaim
	loadErr         error
	closed          bool
	strict          bool               // all writers use target-directory atomic rename in token mode
	strictWriteHook func(string) error // fault injection; called under mu
}

func replayStorePath(sessionStorePath string) string {
	if sessionStorePath == "" {
		return ""
	}
	base := filepath.Base(sessionStorePath)
	ext := filepath.Ext(base)
	return filepath.Join(filepath.Dir(sessionStorePath), strings.TrimSuffix(base, ext)+"-replay-claims.json")
}

func newReplayStore(path string) *replayStore {
	s := &replayStore{path: path, claims: make(map[string]replayClaim)}
	if path == "" {
		return s
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	if err == nil {
		err = json.Unmarshal(data, &s.claims)
	}
	if err != nil {
		s.loadErr = fmt.Errorf("load replay claims: %w", err)
		slog.Error("replay store unavailable; inbound work will fail closed", "error", s.loadErr)
	}
	if s.claims == nil {
		s.claims = make(map[string]replayClaim)
	}
	return s
}

func replayHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Claim is the single-delivery form of ClaimBatch. The session-key fallback
// strips Telegram's actor suffix for callers that have not supplied its stable
// ChannelKey; production ingress passes the provider channel directly.
func (s *replayStore) Claim(platform, sessionKey, actor, messageID string) (bool, error) {
	if platform == "telegram" && actor != "" && strings.HasSuffix(sessionKey, ":"+actor) {
		sessionKey = strings.TrimSuffix(sessionKey, ":"+actor)
	}
	return s.ClaimBatch(platform, sessionKey, actor, []string{messageID})
}

// ClaimBatch records every provider delivery represented by an aggregate in
// one durable write. If any member has already been claimed, none are added.
func (s *replayStore) ClaimBatch(platform, namespace, actor string, messageIDs []string) (bool, error) {
	return s.claimBatch(platform, namespace, "", actor, messageIDs)
}

// claimBatch also recognizes claims written with the old logical session key
// when that same session is still in use after an upgrade.
func (s *replayStore) claimBatch(platform, namespace, legacySessionKey, actor string, messageIDs []string) (bool, error) {
	if s == nil {
		return true, nil
	}
	unique := make(map[string]struct{}, len(messageIDs))
	for _, id := range messageIDs {
		if id != "" {
			unique[id] = struct{}{}
		}
	}
	if len(unique) == 0 {
		return true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errors.New("replay store closed")
	}
	if s.loadErr != nil {
		return false, s.loadErr
	}
	now := time.Now().UTC()
	for k, claim := range s.claims {
		if now.Sub(claim.ReceivedAt) > replayClaimTTL {
			delete(s.claims, k)
		}
	}
	for id := range unique {
		if _, exists := s.claims[replayHash(platform, namespace, id)]; exists {
			return false, nil
		}
		if legacySessionKey != "" && legacySessionKey != namespace {
			if _, exists := s.claims[replayHash(platform, legacySessionKey, id)]; exists {
				return false, nil
			}
		}
	}
	scope := replayHash(platform, namespace, actor)
	perScope := 0
	for _, claim := range s.claims {
		if claim.Scope == scope {
			perScope++
		}
	}
	if len(s.claims)+len(unique) > maxReplayClaims || perScope+len(unique) > maxReplayClaimsPerScope {
		return false, errors.New("replay claim capacity reached")
	}
	for id := range unique {
		s.claims[replayHash(platform, namespace, id)] = replayClaim{Scope: scope, Actor: replayHash(actor), ReceivedAt: now}
	}
	if err := s.saveLocked(); err != nil {
		for id := range unique {
			delete(s.claims, replayHash(platform, namespace, id))
		}
		return false, fmt.Errorf("persist replay claim: %w", err)
	}
	return true, nil
}

func (s *replayStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if s.strict {
		err := s.persistStrictLocked(s.claims)
		if errors.Is(err, ErrReplayIndeterminate) {
			s.loadErr = err
		}
		return err
	}
	data, err := json.Marshal(s.claims)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return AtomicWriteFile(s.path, data, 0o600)
}

func (s *replayStore) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}
