package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxCardUUIDLen is the longest /send card uuid, in characters (Feishu's
// limit on its message uuid).
const MaxCardUUIDLen = 50

// MaxCardBytes is the largest card /send and /cards/update accept. Platform
// card limits are tens of kilobytes (Feishu: 30 KB), so this only keeps a
// card request from claiming the attachment-sized /send body limit.
const MaxCardBytes = 1 << 20 // 1 MiB

// cardUpdateBodyLimit bounds a /cards/update body: one card plus the other
// fields.
const cardUpdateBodyLimit = MaxCardBytes + 64<<10

// CardSendStatusOK and CardSendStatusNoID are the "status" of a successful
// card send: "ok" comes with the card's message_id, "sent_without_id" means
// the platform accepted the card but reported no message id, so the card
// cannot be updated through /cards/update. Neither should be retried.
const (
	CardSendStatusOK   = "ok"
	CardSendStatusNoID = "sent_without_id"
)

// errCardTarget marks a /cards/update request whose platform cannot be
// determined (unknown name, or several card platforms and no session key).
var errCardTarget = errors.New("cannot determine the card platform")

// errCardUUIDReused marks a card send whose uuid was already used, within
// the platform's deduplication window, for a different card or session.
var errCardUUIDReused = errors.New("uuid already used")

// isJSONObject reports whether raw holds a JSON object. It only scans raw;
// the card itself is never decoded.
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

// cardUUIDWindow is how long a card uuid stays bound to its first card:
// Feishu's deduplication window for a message uuid.
const cardUUIDWindow = time.Hour

// maxCardUUIDs bounds the card uuids an engine remembers.
const maxCardUUIDs = 4096

type cardUUIDEntry struct {
	digest  [sha256.Size]byte
	at      time.Time
	pending int  // claims not yet settled
	sent    bool // a send with this uuid has gone to the platform
}

// cardUUIDGuard binds each recent card uuid to the session and card it was
// first sent with. The platform deduplicates by uuid alone, so a reused uuid
// with a different card would be answered as a success while the chat keeps
// the first card; the guard turns that into an error instead. It is local to
// the process and bounded; the zero value is ready to use.
type cardUUIDGuard struct {
	mu      sync.Mutex
	now     func() time.Time // nil means time.Now; tests override it
	entries map[string]cardUUIDEntry
}

// cardDigest identifies a card send: the session key plus the card with
// insignificant whitespace removed.
func cardDigest(sessionKey string, card json.RawMessage) [sha256.Size]byte {
	var buf bytes.Buffer
	buf.WriteString(sessionKey)
	buf.WriteByte(0)
	if err := json.Compact(&buf, card); err != nil {
		buf.Write(card)
	}
	return sha256.Sum256(buf.Bytes())
}

// claim binds uuid to digest. It fails with errCardUUIDReused when uuid is
// still bound to another digest. Every successful claim must be settled.
func (g *cardUUIDGuard) claim(uuid string, digest [sha256.Size]byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.now != nil {
		now = g.now()
	}
	if entry, ok := g.entries[uuid]; ok && now.Sub(entry.at) < cardUUIDWindow {
		if entry.digest != digest {
			return fmt.Errorf("%w for a different card or session in the last hour; the platform would keep the first card, so use a new uuid for new content", errCardUUIDReused)
		}
		entry.pending++
		g.entries[uuid] = entry
		return nil
	}
	if g.entries == nil {
		g.entries = make(map[string]cardUUIDEntry)
	}
	if len(g.entries) >= maxCardUUIDs {
		g.evictLocked(now)
	}
	g.entries[uuid] = cardUUIDEntry{digest: digest, at: now, pending: 1}
	return nil
}

// settle ends a claim. sent says whether the send went on to the platform:
// the binding is then kept even if the send fails, because the platform may
// have consumed the uuid already. A send that stopped before the platform
// saw the uuid drops the binding, unless another send of the same card holds
// or has used it, so a corrected card can take the uuid.
func (g *cardUUIDGuard) settle(uuid string, digest [sha256.Size]byte, sent bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.entries[uuid]
	if !ok || entry.digest != digest {
		return
	}
	if entry.pending > 0 {
		entry.pending--
	}
	entry.sent = entry.sent || sent
	if !entry.sent && entry.pending == 0 {
		delete(g.entries, uuid)
		return
	}
	g.entries[uuid] = entry
}

// evictLocked drops expired uuids, and the oldest one if none has expired.
func (g *cardUUIDGuard) evictLocked(now time.Time) {
	oldest := ""
	var oldestAt time.Time
	for uuid, entry := range g.entries {
		if now.Sub(entry.at) >= cardUUIDWindow {
			delete(g.entries, uuid)
			continue
		}
		if oldest == "" || entry.at.Before(oldestAt) {
			oldest, oldestAt = uuid, entry.at
		}
	}
	if len(g.entries) >= maxCardUUIDs {
		delete(g.entries, oldest)
	}
}

// SendCardToSession sends a caller-authored card into a session and returns
// its message id, which is empty when the platform reported none. The
// session is resolved like a text send: its live state, else a reply
// context rebuilt from the key. uuid, when set, deduplicates the send on
// the platform; reusing it within the platform's window for a different
// card or session fails with errCardUUIDReused.
func (e *Engine) SendCardToSession(sessionKey string, card json.RawMessage, uuid string) (string, error) {
	_, p, replyCtx, err := e.resolveOutboundSessionTarget(sessionKey, false)
	if err != nil {
		return "", err
	}
	sender, ok := p.(RawCardSender)
	if !ok {
		return "", fmt.Errorf("platform %s cannot send cards: %w", p.Name(), ErrNotSupported)
	}
	var digest [sha256.Size]byte
	if uuid != "" {
		digest = cardDigest(sessionKey, card)
		if err := e.cardUUIDs.claim(uuid, digest); err != nil {
			return "", err
		}
	}
	err = e.waitOutgoing(p)
	if uuid != "" {
		// A send that never reached the platform (the engine is stopping)
		// leaves the uuid unused; one that does may consume it even if it
		// then fails.
		e.cardUUIDs.settle(uuid, digest, err == nil)
	}
	if err != nil {
		return "", err
	}
	return sender.SendRawCard(e.ctx, replyCtx, card, uuid)
}

// hasCard reports whether a /send request carries a card (an explicit JSON
// null counts as none).
func (r SendRequest) hasCard() bool {
	trimmed := bytes.TrimSpace(r.Card)
	return len(trimmed) > 0 && string(trimmed) != "null"
}

// sendCard serves a /send request that carries a card.
func (s *APIServer) sendCard(w http.ResponseWriter, req SendRequest) {
	if len(req.Card) > MaxCardBytes {
		http.Error(w, fmt.Sprintf("card exceeds %d bytes", MaxCardBytes), http.StatusRequestEntityTooLarge)
		return
	}
	if !isJSONObject(req.Card) {
		http.Error(w, "card must be a JSON object", http.StatusBadRequest)
		return
	}
	if req.Message != "" || strings.TrimSpace(req.TTSText) != "" || len(req.Images) > 0 || len(req.Files) > 0 || len(req.Audios) > 0 || len(req.Videos) > 0 {
		http.Error(w, "card cannot be combined with message, tts_text or attachments", http.StatusBadRequest)
		return
	}
	if len(req.AtUsers) > 0 || req.AtAll {
		// A card is sent as authored; mentions belong inside the card.
		http.Error(w, "card cannot be combined with at_users or at_all", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.WorkDir) != "" || strings.TrimSpace(req.CWD) != "" {
		// work_dir starts or binds an agent session for a message; a card
		// only posts into the session's chat, so the field would be ignored.
		http.Error(w, "card cannot be combined with work_dir or cwd", http.StatusBadRequest)
		return
	}
	if !validCardUUID(req.UUID) {
		http.Error(w, fmt.Sprintf("uuid must be at most %d characters", MaxCardUUIDLen), http.StatusBadRequest)
		return
	}
	engine := s.resolveEngine(w, req.Project)
	if engine == nil {
		return
	}
	messageID, err := engine.SendCardToSession(req.SessionKey, req.Card, req.UUID)
	if err != nil {
		http.Error(w, err.Error(), cardErrorStatus(err))
		return
	}
	status := CardSendStatusOK
	if messageID == "" {
		status = CardSendStatusNoID
	}
	apiJSON(w, http.StatusOK, map[string]string{"status": status, "message_id": messageID})
}

// validCardUUID reports whether uuid fits MaxCardUUIDLen.
func validCardUUID(uuid string) bool {
	return utf8.RuneCountInString(uuid) <= MaxCardUUIDLen
}

// cardPlatformForSessionKey finds the platform a session key belongs to: the
// one named by the key's first segment, else -- for a key that multi-workspace
// mode prefixed with the workspace path, such as
// "/root/work:feishu:oc_1:u_1" -- the first platform whose ":name:" the key
// contains (same heuristic as ExecuteCronJob / ExecuteHeartbeat). It also
// returns the key without that workspace prefix. The platform is nil when
// none matches. This mirrors the configured-platform selection in
// resolveOutboundSessionTarget without reconstructing a reply context,
// which is not required for updating an existing card.
func (e *Engine) cardPlatformForSessionKey(sessionKey string) (Platform, string) {
	if sessionKey == "" {
		return nil, sessionKey
	}
	if name, _, ok := strings.Cut(sessionKey, ":"); ok && name != "" {
		for _, candidate := range e.platformSnapshot() {
			if candidate.Name() == name {
				return candidate, sessionKey
			}
		}
	}
	for _, candidate := range e.platformSnapshot() {
		if idx := strings.Index(sessionKey, ":"+candidate.Name()+":"); idx >= 0 {
			return candidate, sessionKey[idx+1:]
		}
	}
	return nil, sessionKey
}

// UpdateCard replaces the card message messageID in place. sessionKey, when
// set, picks the platform the way a send to that session does (see
// cardPlatformForSessionKey, so a workspace-prefixed key works too); otherwise
// the project must have exactly one platform that can update cards.
func (e *Engine) UpdateCard(sessionKey, messageID string, card json.RawMessage) error {
	platformName := ""
	if sessionKey != "" {
		p, _ := e.cardPlatformForSessionKey(sessionKey)
		if p == nil {
			return fmt.Errorf("%w: no platform found for session key %q", errCardTarget, sessionKey)
		}
		platformName = p.Name()
	}
	var updater RawCardUpdater
	var target Platform
	var names []string
	for _, p := range e.platformSnapshot() {
		if platformName != "" && p.Name() != platformName {
			continue
		}
		names = append(names, p.Name())
		if u, ok := p.(RawCardUpdater); ok {
			if updater != nil {
				if platformName != "" {
					// A session key names a platform, so it cannot tell
					// two platforms of the same name apart.
					return fmt.Errorf("%w: several platforms named %q can update cards and a session key cannot tell them apart", errCardTarget, platformName)
				}
				return fmt.Errorf("%w: several platforms can update cards; pass session_key to pick one", errCardTarget)
			}
			updater, target = u, p
		}
	}
	if updater == nil {
		return fmt.Errorf("platform %s cannot update cards: %w", strings.Join(names, ", "), ErrNotSupported)
	}
	if err := e.waitOutgoing(target); err != nil {
		return err
	}
	return updater.UpdateRawCard(e.ctx, messageID, card)
}

// CardUpdateRequest is the JSON body for POST /cards/update.
type CardUpdateRequest struct {
	Project string `json:"project,omitempty"`
	// SessionKey optionally names the session (and so the platform) the
	// card was sent to; needed only when a project has several card
	// platforms.
	SessionKey string          `json:"session_key,omitempty"`
	MessageID  string          `json:"message_id"`
	Card       json.RawMessage `json:"card"`
}

// cardErrorStatus maps a card send/update failure to an HTTP status: a
// platform without cards is 501, an undeterminable platform 400, a uuid
// reused for a different card 409, anything else (the platform API failed)
// 500.
func cardErrorStatus(err error) int {
	switch {
	case errors.Is(err, ErrNotSupported):
		return http.StatusNotImplemented
	case errors.Is(err, errCardTarget):
		return http.StatusBadRequest
	case errors.Is(err, errCardUUIDReused):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *APIServer) handleCardsUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req CardUpdateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, cardUpdateBodyLimit)).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, fmt.Sprintf("card exceeds %d bytes", MaxCardBytes), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Card) > MaxCardBytes {
		// Same card limit as /send, so a card that can be sent can be updated.
		http.Error(w, fmt.Sprintf("card exceeds %d bytes", MaxCardBytes), http.StatusRequestEntityTooLarge)
		return
	}
	if strings.TrimSpace(req.MessageID) == "" {
		http.Error(w, "message_id is required", http.StatusBadRequest)
		return
	}
	if !isJSONObject(req.Card) {
		http.Error(w, "card must be a JSON object", http.StatusBadRequest)
		return
	}
	engine := s.resolveEngine(w, req.Project)
	if engine == nil {
		return
	}
	if err := engine.UpdateCard(req.SessionKey, strings.TrimSpace(req.MessageID), req.Card); err != nil {
		http.Error(w, err.Error(), cardErrorStatus(err))
		return
	}
	apiJSON(w, http.StatusOK, map[string]string{"status": "ok", "message_id": strings.TrimSpace(req.MessageID)})
}
