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
	Scope      string    `json:"scope"`
	Actor      string    `json:"actor"`
	ReceivedAt time.Time `json:"received_at"`
}

type replayStore struct {
	mu      sync.Mutex
	path    string
	claims  map[string]replayClaim
	loadErr error
	closed  bool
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

// Claim atomically records an inbound delivery before it can affect a task or
// command. false means the same platform delivery was already seen.
func (s *replayStore) Claim(platform, sessionKey, actor, messageID string) (bool, error) {
	if s == nil || messageID == "" {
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
	key := replayHash(platform, sessionKey, messageID)
	if _, exists := s.claims[key]; exists {
		return false, nil
	}
	scope := replayHash(platform, sessionKey, actor)
	perScope := 0
	for _, claim := range s.claims {
		if claim.Scope == scope {
			perScope++
		}
	}
	if len(s.claims) >= maxReplayClaims || perScope >= maxReplayClaimsPerScope {
		return false, errors.New("replay claim capacity reached")
	}
	s.claims[key] = replayClaim{Scope: scope, Actor: replayHash(actor), ReceivedAt: now}
	if err := s.saveLocked(); err != nil {
		delete(s.claims, key)
		return false, fmt.Errorf("persist replay claim: %w", err)
	}
	return true, nil
}

func (s *replayStore) saveLocked() error {
	if s.path == "" {
		return nil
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
