package feishu

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

const (
	// rootCacheTTL bounds how long a message -> parent fact is trusted.
	rootCacheTTL = 7 * 24 * time.Hour
	// rootCacheMax caps memory; an entry is roughly 100 bytes.
	rootCacheMax = 8192
	// rootWalkMaxDepth stops pathological reply chains and cycles.
	rootWalkMaxDepth = 10
	// rootLookupTimeout is the whole budget for one lookup, retries included,
	// so a slow Feishu cannot stall the event loop.
	rootLookupTimeout = 2 * time.Second
	// After this many consecutive failures the breaker opens and lookups fail
	// fast for the cooldown, then one probe is allowed through.
	rootBreakerThreshold = 3
	rootBreakerCooldown  = 30 * time.Second
	// threadRootTTL bounds the thread -> topic-root fact. Threads are
	// long-lived; typos/cross-chat collisions are bounded by the cap.
	threadRootTTL = 7 * 24 * time.Hour
	threadRootMax = 4096
	// provisionalSessionTTL bounds the fallback-root markers. They prevent a
	// rebuilt reply context (permission/ask/cmd card action) from pinning a
	// root the original walk refused to pin.
	provisionalSessionTTL = 7 * 24 * time.Hour
	provisionalSessionMax = 4096
	// sessionRootTTL/cap bound the trigger-message -> session-owner facts used
	// to keep a quick interjection in the topic that is still being created.
	sessionRootTTL = 7 * 24 * time.Hour
	sessionRootMax = 4096
)

var errRootLookupBreaker = errors.New("root lookup circuit open")

// rootEntry records the parent of one message and the topic it belongs to.
// An empty rootID means the message has no parent, i.e. it is the top of its
// reply chain. threadID is empty for messages outside topics.
type rootEntry struct {
	rootID   string
	threadID string
	at       time.Time
}

// threadRootEntry names the first message of a topic. The root is always a
// real message id (never the thread id), so reconstructed reply contexts can
// still call Im.Message.Reply.
type threadRootEntry struct {
	rootID string
	at     time.Time
}

// Note on recording: cache facts only when a lookup is actually needed, or
// when a topic's first message becomes the root later replies will reference.
// New messages are not cached merely because they could become chain heads.
// Deeper replies always resolve to the topic head, never to themselves, so they
// are not recorded.

// rememberRoot records where a message came from. Callers pass fields the
// Feishu event already carries, so this never costs an API call.
func (p *Platform) rememberRoot(messageID, rootID string) {
	p.rememberMessage(messageID, rootID, "")
}

// rememberMessage records a message's parent and topic in one fact. The
// thread id is what lets unified sessions stop a root walk at the topic
// boundary instead of merging a new topic into the message it quotes.
func (p *Platform) rememberMessage(messageID, rootID, threadID string) {
	if messageID == "" {
		return
	}
	if messageID == rootID {
		rootID = ""
	}
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	now := time.Now()
	threadID = firstNonEmpty(threadID, p.cachedThreadLocked(messageID))
	p.storeRootLocked(messageID, rootID, threadID, now)
}

// rememberMessageThread backfills only the topic of an already known message,
// leaving its parent chain intact. It deliberately does not create an entry:
// an uncached message must be fetched to learn its real parent.
func (p *Platform) rememberMessageThread(messageID, threadID string) {
	if messageID == "" || threadID == "" {
		return
	}
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	e, ok := p.rootCache[messageID]
	if !ok {
		return
	}
	e.threadID = threadID
	e.at = time.Now()
	p.storeRootLocked(messageID, e.rootID, e.threadID, e.at)
}

func (p *Platform) cachedThreadLocked(messageID string) string {
	if p.rootCache == nil {
		return ""
	}
	return p.rootCache[messageID].threadID
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (p *Platform) storeRootLocked(messageID, rootID, threadID string, now time.Time) {
	if p.rootCache == nil {
		p.rootCache = make(map[string]rootEntry)
	}
	p.rootCache[messageID] = rootEntry{rootID: rootID, threadID: threadID, at: now}
	if len(p.rootCache) <= rootCacheMax {
		return
	}
	before := len(p.rootCache)
	for id, e := range p.rootCache {
		if now.Sub(e.at) > rootCacheTTL {
			delete(p.rootCache, id)
		}
	}
	for id := range p.rootCache {
		if len(p.rootCache) <= rootCacheMax*3/4 {
			break
		}
		delete(p.rootCache, id)
	}
	slog.Debug(p.tag()+": root cache pruned",
		"before", before, "after", len(p.rootCache), "max", rootCacheMax)
}

func (p *Platform) cachedRoot(messageID string) (rootEntry, bool) {
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	e, ok := p.rootCache[messageID]
	if !ok {
		return rootEntry{}, false
	}
	if time.Since(e.at) > rootCacheTTL {
		delete(p.rootCache, messageID)
		return rootEntry{}, false
	}
	return e, true
}

// canonicalRoot walks parent links up to the message that started the chain,
// so every message in one topic resolves to the same session even when Feishu
// reports a different immediate root for the first message and the rest.
func (p *Platform) canonicalRoot(ctx context.Context, messageID string) string {
	if messageID == "" {
		return ""
	}
	start := time.Now()
	cur := messageID
	visited := make(map[string]struct{}, 4)
	for depth := 0; depth < rootWalkMaxDepth; depth++ {
		if _, seen := visited[cur]; seen {
			slog.Warn(p.tag()+": root chain cycle detected, using current id",
				"message_id", messageID, "node", cur, "hops", depth,
				"elapsed_ms", time.Since(start).Milliseconds())
			return cur
		}
		visited[cur] = struct{}{}

		e, ok := p.cachedRoot(cur)
		if !ok {
			info, err := p.lookupMessageInfo(ctx, cur)
			if err != nil {
				slog.Warn(p.tag()+": root lookup failed, using current id",
					"message_id", cur, "root_of", messageID, "hops", depth,
					"elapsed_ms", time.Since(start).Milliseconds(), "error", err)
				return cur
			}
			e = info
		}
		if e.rootID == "" {
			return cur
		}
		cur = e.rootID
	}
	slog.Warn(p.tag()+": root chain too deep, using current id",
		"message_id", messageID, "hops", rootWalkMaxDepth,
		"elapsed_ms", time.Since(start).Milliseconds())
	return cur
}

// topicRoot returns the message id that should own the session for threadID.
// It walks the reply chain but stops at the first message that belongs to a
// different topic: a new topic that quotes an older topic's card must not be
// merged into the older session. The returned id is always a real message id,
// so ReconstructReplyCtx can still reply to it.
func (p *Platform) topicRoot(ctx context.Context, messageID, rootID, threadID string) (string, string) {
	if threadID == "" {
		return p.canonicalRoot(ctx, rootID), "legacy"
	}
	if root, ok := p.cachedThreadRoot(threadID); ok {
		return root, "thread_cache"
	}
	if rootID == "" {
		p.rememberThreadRoot(threadID, messageID)
		return messageID, "new_root"
	}

	start := time.Now()
	cur := rootID
	candidate := ""
	provenHead := false
	lookupFailed := false
	visited := make(map[string]struct{}, 4)
	for depth := 0; depth < rootWalkMaxDepth; depth++ {
		if _, seen := visited[cur]; seen {
			slog.Warn(p.tag()+": topic root chain cycle detected",
				"message_id", messageID, "node", cur, "thread_id", threadID)
			break
		}
		visited[cur] = struct{}{}

		info, ok := p.cachedRoot(cur)
		if !ok {
			var err error
			info, err = p.lookupMessageInfo(ctx, cur)
			if err != nil {
				slog.Warn(p.tag()+": topic root lookup failed, using current message",
					"message_id", messageID, "node", cur, "thread_id", threadID,
					"elapsed_ms", time.Since(start).Milliseconds(), "error", err)
				lookupFailed = true
				break
			}
		}
		if info.threadID != threadID {
			// This node is outside the topic (or outside all topics). The
			// previous in-topic node is where this topic starts.
			break
		}
		candidate = cur
		if info.rootID == "" {
			provenHead = true
			break
		}
		cur = info.rootID
	}
	if candidate == "" {
		// The quoted chain leaves the topic on the first hop. The current
		// message may be the topic head (a new topic quoting an outside
		// message) or a late-join message quoting outside. We cannot prove
		// which, so use it for this turn but do not pin the whole thread: a
		// later in-topic message walks to the real head and establishes the
		// mapping. This mirrors the lookup-failure path.
		if lookupFailed {
			return messageID, "lookup_failed"
		}
		return messageID, "new_topic"
	}
	if lookupFailed {
		// We could not prove where the topic starts (even if an intermediate
		// ancestor was already cached). Use this candidate for the current
		// turn, but do not pin the whole thread to it: a later message must
		// be allowed to retry the walk.
		return candidate, "lookup_failed"
	}
	if !provenHead {
		// The candidate's parent is outside the topic. It may be the topic
		// head (a new topic quoting an outside message) or a late-join that
		// quotes outside. Pinning it would make a later message that quotes
		// this candidate re-pin the same unproven node. Keep it provisional.
		return candidate, "thread_boundary"
	}
	p.rememberThreadRoot(threadID, candidate)
	return candidate, "thread_walk"
}

// markProvisionalSession records that sessionKey owns a topic for this turn
// but its root is unproven. Replies from rebuilt contexts (card actions,
// reconstructed contexts) consult this set before pinning a thread root.
// rememberSessionRoot records a message that owns a session, so a message
// quoting it before Feishu exposes a thread id can inherit that session.
func (p *Platform) rememberSessionRoot(messageID string) {
	if messageID == "" {
		return
	}
	now := time.Now()
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	if p.sessionRoots == nil {
		p.sessionRoots = make(map[string]time.Time)
	}
	p.sessionRoots[messageID] = now
	if len(p.sessionRoots) > sessionRootMax {
		for id, at := range p.sessionRoots {
			if now.Sub(at) > sessionRootTTL {
				delete(p.sessionRoots, id)
			}
		}
		for id := range p.sessionRoots {
			if len(p.sessionRoots) <= sessionRootMax*3/4 {
				break
			}
			delete(p.sessionRoots, id)
		}
	}
}

func (p *Platform) isSessionRoot(messageID string) bool {
	if messageID == "" {
		return false
	}
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	at, ok := p.sessionRoots[messageID]
	if !ok {
		return false
	}
	if time.Since(at) > sessionRootTTL {
		delete(p.sessionRoots, messageID)
		return false
	}
	return true
}

func (p *Platform) markProvisionalSession(sessionKey string) {
	if sessionKey == "" {
		return
	}
	now := time.Now()
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	if p.provisionalSessions == nil {
		p.provisionalSessions = make(map[string]time.Time)
	}
	p.provisionalSessions[sessionKey] = now
	if len(p.provisionalSessions) > provisionalSessionMax {
		for key, at := range p.provisionalSessions {
			if now.Sub(at) > provisionalSessionTTL {
				delete(p.provisionalSessions, key)
			}
		}
		for key := range p.provisionalSessions {
			if len(p.provisionalSessions) <= provisionalSessionMax*3/4 {
				break
			}
			delete(p.provisionalSessions, key)
		}
	}
}

func (p *Platform) isProvisionalSession(sessionKey string) bool {
	if sessionKey == "" {
		return false
	}
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	at, ok := p.provisionalSessions[sessionKey]
	if !ok {
		return false
	}
	if time.Since(at) > provisionalSessionTTL {
		delete(p.provisionalSessions, sessionKey)
		return false
	}
	return true
}

func (p *Platform) cachedThreadRoot(threadID string) (string, bool) {
	if threadID == "" {
		return "", false
	}
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	e, ok := p.threadRoots[threadID]
	if !ok {
		return "", false
	}
	if time.Since(e.at) > threadRootTTL {
		delete(p.threadRoots, threadID)
		return "", false
	}
	return e.rootID, true
}

func (p *Platform) rememberThreadRoot(threadID, rootID string) {
	if threadID == "" || rootID == "" {
		return
	}
	now := time.Now()
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	if p.threadRoots == nil {
		p.threadRoots = make(map[string]threadRootEntry)
	}
	p.threadRoots[threadID] = threadRootEntry{rootID: rootID, at: now}
	if len(p.threadRoots) <= threadRootMax {
		return
	}
	for id, e := range p.threadRoots {
		if now.Sub(e.at) > threadRootTTL {
			delete(p.threadRoots, id)
		}
	}
	for id := range p.threadRoots {
		if len(p.threadRoots) <= threadRootMax*3/4 {
			break
		}
		delete(p.threadRoots, id)
	}
}

// rememberThreadRootFromSession records the topic owner implied by a turn's
// session key (feishu:<chat>:root:<messageID>). It is called when the bot
// replies into a topic, which is also how a bot-opened topic gets its id.
func (p *Platform) rememberThreadRootFromSession(threadID, sessionKey string) {
	if p.isProvisionalSession(sessionKey) {
		return
	}
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "root:") {
		return
	}
	rootID := strings.TrimPrefix(parts[2], "root:")
	if rootID != "" {
		p.rememberThreadRoot(threadID, rootID)
	}
}

// lookupMessageInfo queries Feishu for one message. Concurrent callers asking
// for the same message wait for the first lookup instead of hitting the API
// twice. It returns the message's parent and the topic it belongs to.
func (p *Platform) lookupMessageInfo(ctx context.Context, messageID string) (rootEntry, error) {
	p.rootMu.Lock()
	if p.rootInflight == nil {
		p.rootInflight = make(map[string]chan struct{})
	}
	if ch, ok := p.rootInflight[messageID]; ok {
		p.rootMu.Unlock()
		slog.Debug(p.tag()+": waiting for in-flight root lookup", "message_id", messageID)
		select {
		case <-ch:
			if e, ok := p.cachedRoot(messageID); ok {
				return e, nil
			}
			return rootEntry{}, fmt.Errorf("%s: lookup for %s failed", p.tag(), messageID)
		case <-ctx.Done():
			return rootEntry{}, ctx.Err()
		}
	}
	ch := make(chan struct{})
	p.rootInflight[messageID] = ch
	p.rootMu.Unlock()

	rootID, threadID, err := p.fetchMessageInfo(ctx, messageID)

	p.rootMu.Lock()
	if err == nil {
		// Store before closing the channel so waiters can read the result.
		p.storeRootLocked(messageID, rootID, threadID, time.Now())
	}
	delete(p.rootInflight, messageID)
	close(ch)
	p.rootMu.Unlock()
	if err != nil {
		return rootEntry{}, err
	}
	return rootEntry{rootID: rootID, threadID: threadID}, nil
}

func (p *Platform) fetchMessageInfo(ctx context.Context, messageID string) (string, string, error) {
	if until, open := p.rootBreakerOpen(); open {
		return "", "", fmt.Errorf("%s: %w until %s", p.tag(), errRootLookupBreaker, until.Format(time.RFC3339))
	}

	// One budget for the whole lookup: retries and token refresh cannot
	// stretch past it, so an unhealthy Feishu never blocks message handling.
	cctx, cancel := context.WithTimeout(ctx, rootLookupTimeout)
	defer cancel()

	startedAt := time.Now()
	req := larkim.NewGetMessageReqBuilder().MessageId(messageID).Build()
	var rootID, threadID string
	err := p.withTransientRetry(cctx, "root_lookup", func() error {
		return p.fetchMessageInfoOnce(cctx, req, messageID, &rootID, &threadID)
	})
	if err != nil {
		if ctx.Err() == nil {
			p.noteRootLookupFailure(messageID, err)
		}
		return "", "", err
	}
	p.noteRootLookupSuccess()
	slog.Info(p.tag()+": root lookup resolved",
		"message_id", messageID, "root_id", rootID, "thread_id", threadID,
		"elapsed_ms", time.Since(startedAt).Milliseconds())
	return rootID, threadID, nil
}

func (p *Platform) fetchMessageInfoOnce(ctx context.Context, req *larkim.GetMessageReq, messageID string, rootOut, threadOut *string) error {
	resp, err := p.client.Im.Message.Get(ctx, req)
	if err != nil || (resp != nil && !resp.Success()) {
		if isTenantAccessTokenInvalid(err) || (resp != nil && resp.Code == 99991663) {
			slog.Warn(p.tag()+": root lookup hit invalid tenant token, retrying with a fresh one",
				"message_id", messageID)
			if token, tokenErr := p.fetchFreshTenantAccessToken(ctx); tokenErr == nil {
				resp, err = p.client.Im.Message.Get(ctx, req, larkcore.WithTenantAccessToken(token))
			} else {
				slog.Warn(p.tag()+": root lookup token refresh failed",
					"message_id", messageID, "error", tokenErr)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%s: get message %s: %w", p.tag(), messageID, err)
	}
	if resp == nil {
		return fmt.Errorf("%s: get message %s: nil response", p.tag(), messageID)
	}
	if !resp.Success() {
		return fmt.Errorf("%s: get message %s failed code=%d msg=%s", p.tag(), messageID, resp.Code, resp.Msg)
	}
	if resp.Data == nil || len(resp.Data.Items) == 0 || resp.Data.Items[0] == nil {
		return fmt.Errorf("%s: get message %s: empty data", p.tag(), messageID)
	}
	item := resp.Data.Items[0]
	rootID := stringValue(item.RootId)
	if rootID == messageID {
		// Defensive: a self-referencing root_id would look like a cycle.
		rootID = ""
	}
	*rootOut = rootID
	*threadOut = stringValue(item.ThreadId)
	return nil
}

func (p *Platform) rootBreakerOpen() (time.Time, bool) {
	p.rootMu.Lock()
	defer p.rootMu.Unlock()
	if p.rootBrokenUntil.IsZero() || time.Now().After(p.rootBrokenUntil) {
		return time.Time{}, false
	}
	return p.rootBrokenUntil, true
}

func (p *Platform) noteRootLookupFailure(messageID string, err error) {
	p.rootMu.Lock()
	p.rootFailStreak++
	open := false
	if p.rootFailStreak >= rootBreakerThreshold || !p.rootBrokenUntil.IsZero() {
		p.rootBrokenUntil = time.Now().Add(rootBreakerCooldown)
		p.rootFailStreak = 0
		open = true
	}
	p.rootMu.Unlock()
	if open {
		slog.Warn(p.tag()+": root lookup circuit opened, failing fast",
			"cooldown", rootBreakerCooldown.String(),
			"message_id", messageID, "error", err)
	}
}

func (p *Platform) noteRootLookupSuccess() {
	p.rootMu.Lock()
	wasBroken := !p.rootBrokenUntil.IsZero()
	p.rootFailStreak = 0
	p.rootBrokenUntil = time.Time{}
	p.rootMu.Unlock()
	if wasBroken {
		slog.Info(p.tag() + ": root lookup circuit closed")
	}
}
