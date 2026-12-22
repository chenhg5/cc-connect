package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ContinueSession is a sentinel value for AgentSessionID that tells the agent
// to use --continue (resume most recent session) instead of a specific session ID.
const ContinueSession = "__continue__"

// ExplicitActivationTTL is the hard ceiling for the explicit-activation
// exemption (issue #1731). Even when a user has `/switch`-ed to a session,
// if no real user activity has been recorded for this long, the idle reset
// must still fire so a long-silent session cannot permanently occupy the
// active slot.
const ExplicitActivationTTL = 7 * 24 * time.Hour

// Session tracks one conversation between a user and the agent.
type Session struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// NameAuto marks Name as generated from the chat/sender identity
	// (auto_name_sessions). An auto-generated name is a display label only:
	// it is never copied into the agent-session name table, and an explicit
	// /name replaces it.
	NameAuto bool `json:"name_auto,omitempty"`
	// Implicit marks a session that GetOrCreateActive created on demand
	// rather than one the user asked for with /new. Until it has history it
	// stays out of local session listings. Snapshots written before this
	// field existed use LegacyDefaultSessionName for the same purpose.
	Implicit       bool   `json:"implicit,omitempty"`
	AgentSessionID string `json:"agent_session_id"`
	AgentType      string `json:"agent_type,omitempty"`
	// Project is a user-chosen label (set with /group) that groups this
	// session in /list. It is cc-connect metadata only: it does not change
	// the agent's working directory or create anything on disk.
	Project string `json:"project,omitempty"`
	// AgentCwd is the working directory the agent reported for this session.
	// Resume validation uses it to locate the session's transcript, since the
	// agent process may run in a different directory than the configured
	// work_dir (a custom agent command can cd anywhere).
	AgentCwd            string   `json:"agent_cwd,omitempty"`
	PastAgentSessionIDs []string `json:"past_agent_session_ids,omitempty"`
	// NameFromManagement marks a Name supplied explicitly through the
	// management API. The web console shows it before the agent's native
	// session title; other names (default, /new, scheduled runs) do not.
	NameFromManagement bool `json:"name_from_management,omitempty"`
	// HiddenFromList marks a completed one-off scheduled run. Its transcript
	// remains on disk, but it is omitted from the normal session picker.
	HiddenFromList               bool   `json:"hidden_from_list,omitempty"`
	HistoryBootstrappedAgentType string `json:"history_bootstrapped_agent_type,omitempty"`
	HistoryBootstrapPending      bool   `json:"history_bootstrap_pending,omitempty"`
	// LastAgentPrompt is the exact prompt last sent to the agent, and
	// LastAgentPromptHadAttachments whether that turn carried images or
	// files. /retry uses them to find the turn to revert by exact match and
	// to refuse turns whose attachments it cannot replay.
	LastAgentPrompt               string `json:"last_agent_prompt,omitempty"`
	LastAgentPromptHadAttachments bool   `json:"last_agent_prompt_had_attachments,omitempty"`
	// ActiveProvider is the agent provider name that was active when this
	// session last took a turn. It is restored before --resume so that a
	// cc-connect process restart does not silently drop a user's
	// `/provider switch` (the agent_session_id survives on disk while the
	// in-memory active provider does not). Empty means "no explicit choice
	// — use whatever the agent's default is".
	ActiveProvider string         `json:"active_provider,omitempty"`
	History        []HistoryEntry `json:"history"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	// LastUserActivity records when a real user message was last received.
	// Unlike UpdatedAt (bumped by every session.Unlock including heartbeats and
	// unsolicited agent output), this field is only updated when the engine
	// processes an actual incoming user message. It is used by reset_on_idle_mins
	// so that automated activity cannot prevent idle session rotation.
	LastUserActivity time.Time `json:"last_user_activity,omitempty"`

	// ExplicitActivatedAt records when this session was last explicitly chosen
	// by the user (via /switch, /new against an existing entry, or any other
	// intentional selection). Issue #1731: an explicit choice should override
	// reset_on_idle_mins, otherwise the very first message after /switch into
	// a long-idle session is wrongly routed to a brand-new session.
	// ExplicitActivationTTL caps how long this exemption lasts so abandoned
	// sessions cannot permanently occupy the active slot.
	ExplicitActivatedAt time.Time `json:"explicit_activated_at,omitempty"`

	// manager is set before publication and never changed. Agent-ID mutations
	// take manager.mu before s.mu and wait for any deletion of the target ID.
	manager *SessionManager

	// ResumeGoal records continuation intent; native goal state stays authoritative.
	ResumeGoal bool `json:"resume_goal,omitempty"`

	// Model is the model pinned to this session by `/model switch` when the
	// project uses model_scope = "session". Empty means "use the agent's
	// default model". Never set under the default global scope.
	Model string `json:"model,omitempty"`

	// ReasoningEffort is the reasoning effort pinned to this session by
	// `/reasoning` when the project uses model_scope = "session". Empty means
	// "use the agent's default effort". Never set under the default global scope.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	mu                 sync.Mutex `json:"-"`
	busy               bool       `json:"-"`
	busySince          time.Time  `json:"-"` // custom 2026-09-12: when the busy lock was acquired (stale-lock self-heal)
	lockGen            uint64     `json:"-"` // custom 2026-09-12: lock generation, invalidates late unlocks after BreakStaleLock
	goalStopGeneration uint64     // invalidates Goal commands that began before /stop
}

func (s *Session) SetResumeGoal(active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ResumeGoal = active
}

func (s *Session) GetResumeGoal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ResumeGoal
}

// TryLock acquires the busy lock for a new turn. It returns a generation
// number the holder MUST pass back to Unlock/UnlockWithoutUpdate; an unlock
// carrying a stale generation (the lock was broken and re-acquired by a newer
// turn) is silently dropped so a late unlock can never crosstalk with the
// next turn. A gen of 0 bypasses the check (legacy escape hatch).
// (custom 2026-09-12: busy stale-lock self-heal)
func (s *Session) TryLock() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return 0, false
	}
	s.busy = true
	s.busySince = time.Now()
	s.lockGen++
	return s.lockGen, true
}

// Busy reports whether the session is currently locked for an in-flight turn.
// Used by commands (e.g. /ps) that only make sense while a task is running.
func (s *Session) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

// ownsBusyLock reports whether a foreground turn still owns the generation
// that permits it to dispatch queued work. A watchdog may break a dead
// process's lock while the old foreground goroutine is still unwinding.
func (s *Session) ownsBusyLock(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return gen != 0 && s.busy && s.lockGen == gen
}

func (s *Session) Unlock(gen uint64) {
	s.unlock(true, gen)
}

func (s *Session) UnlockWithoutUpdate(gen uint64) {
	s.unlock(false, gen)
}

func (s *Session) unlock(update bool, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// gen == 0 bypasses generation validation: a compatibility shim for tests
	// written against the old bool Unlock() API. All production callers pass
	// the gen they captured from TryLock. TODO: migrate the remaining
	// Unlock(0) test call sites and drop this shim.
	if gen != 0 && gen != s.lockGen {
		// Late unlock after BreakStaleLock reassigned the lock to a newer
		// turn: dropping it is the only safe option — applying it would clear
		// busy underneath the new holder and let a third turn run concurrently.
		return
	}
	s.busy = false
	s.busySince = time.Time{}
	if update {
		s.UpdatedAt = time.Now()
	}
}

// BreakStaleLock releases a busy lock held longer than maxHeld and bumps
// lockGen so the previous holder's late Unlock is invalidated. The caller
// MUST first verify the agent process is dead — a live agent's legitimate
// long turn must never be broken. The threshold callers should use is
// deliberately above the 120s stop-hook wait cap so a graceful stop can
// never collide with it. (custom 2026-09-12: busy stale-lock self-heal)
func (s *Session) BreakStaleLock(maxHeld time.Duration) (time.Time, bool) {
	return s.breakStaleLockIfGeneration(maxHeld, 0)
}

// busyLockSnapshot identifies the current holder so a delayed recovery cannot
// break a different turn that acquired the lock while the timer was waiting.
func (s *Session) busyLockSnapshot() (uint64, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy {
		return 0, time.Time{}
	}
	return s.lockGen, s.busySince
}

func (s *Session) breakStaleLockIfGeneration(maxHeld time.Duration, expected uint64) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy || s.busySince.IsZero() || (expected != 0 && s.lockGen != expected) {
		return time.Time{}, false
	}
	if time.Since(s.busySince) > maxHeld {
		since := s.busySince
		s.busy = false
		s.busySince = time.Time{}
		s.lockGen++ // invalidate the old holder's late unlock
		return since, true
	}
	return time.Time{}, false
}

// busyStaleLockMaxHeld is how long the busy lock may be held by a dead agent
// process before the next incoming message breaks it (custom 2026-09-12).
// Deliberately above the 120s stop-hook wait cap so a graceful stop can
// never collide with the self-heal.
const busyStaleLockMaxHeld = 2 * time.Minute

// ForceUnlock releases the busy lock unconditionally and bumps lockGen so
// any late Unlock from the interrupted turn is dropped. Intended for paths
// that tear the turn's execution environment down (e.g. /stop): the lock
// holder will never run to its own Unlock. Returns true when a held lock
// was released (#1830).
func (s *Session) ForceUnlock() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy {
		return false
	}
	s.busy = false
	s.busySince = time.Time{}
	s.lockGen++
	return true
}

func (s *Session) AddHistory(role, content string) {
	s.AddHistoryWithMsgID(role, content, "")
}

// AddHistoryWithMsgID appends a conversation entry tagged with the originating
// platform message ID so callers can correlate history entries without rewriting message text.
func (s *Session) AddHistoryWithMsgID(role, content, platformMsgID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.History = append(s.History, HistoryEntry{
		Role:          role,
		Content:       content,
		Timestamp:     time.Now(),
		PlatformMsgID: platformMsgID,
	})
}

// SeedHistoryIfEmpty imports a backend transcript without duplicating history
// already recorded by the bridge or by another concurrent switch.
func (s *Session) SeedHistoryIfEmpty(entries []HistoryEntry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.History) != 0 || len(entries) == 0 {
		return false
	}
	s.History = append([]HistoryEntry(nil), entries...)
	return true
}

// recordPastAgentSessionID saves the current AgentSessionID to PastAgentSessionIDs
// so it remains visible in KnownAgentSessionIDs after the ID is replaced or cleared.
// Must be called with s.mu held.
func (s *Session) recordPastAgentSessionID() {
	if s.AgentSessionID == "" || s.AgentSessionID == ContinueSession {
		return
	}
	for _, past := range s.PastAgentSessionIDs {
		if past == s.AgentSessionID {
			return
		}
	}
	s.PastAgentSessionIDs = append(s.PastAgentSessionIDs, s.AgentSessionID)
}

// lockAgentSessionChange waits outside the manager lock while the target ID
// is being deleted, then takes that lock before publishing a new agent ID.
// Standalone Session values (not owned by a manager) need only their own mutex.
func (s *Session) lockAgentSessionChange(id string) bool {
	return s.manager == nil || s.manager.lockAgentSessionActivation(id)
}

func (s *Session) unlockAgentSessionChange() {
	if s.manager != nil {
		s.manager.mu.Unlock()
	}
}

// SetAgentInfo atomically sets the agent session ID, agent type, and name.
func (s *Session) SetAgentInfo(agentSessionID, agentType, name string) {
	if agentSessionID == ContinueSession {
		agentSessionID = ""
	}
	if !s.lockAgentSessionChange(agentSessionID) {
		return
	}
	defer s.unlockAgentSessionChange()
	s.setAgentInfo(agentSessionID, agentType, name)
}

// setAgentInfo requires the owning manager's lock, when present.
func (s *Session) setAgentInfo(agentSessionID, agentType, name string) {
	if agentSessionID == ContinueSession {
		agentSessionID = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AgentSessionID != agentSessionID {
		s.recordPastAgentSessionID()
	}
	if s.AgentType != "" && s.AgentType != agentType {
		s.HistoryBootstrappedAgentType = ""
		s.HistoryBootstrapPending = true
	}
	s.AgentSessionID = agentSessionID
	s.AgentType = agentType
	s.Name = name
	s.NameAuto = false
}

// GetAgentSessionID atomically reads the agent session ID.
func (s *Session) GetAgentSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.AgentSessionID
}

// SetAgentCwd records the working directory the agent reported for this
// session, used later to locate its transcript for resume validation. Empty
// values are ignored so a missing cwd never clobbers a previously captured one.
func (s *Session) SetAgentCwd(cwd string) {
	if cwd == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AgentCwd = cwd
}

// GetAgentCwd atomically reads the agent working directory (empty if none).
func (s *Session) GetAgentCwd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.AgentCwd
}

// SetName atomically updates the session's display name. The management
// API used to write s.Name directly, which raced with GetName / listing
// handlers that read it under s.mu.
func (s *Session) SetName(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Name = name
	s.NameFromManagement = false
	s.NameAuto = false
}

// SetManagementName sets a name given explicitly through the management API.
func (s *Session) SetManagementName(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Name = name
	s.NameFromManagement = true
	s.NameAuto = false
}

// managementName returns the name and whether the management API set it.
func (s *Session) managementName() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Name, s.NameFromManagement
}

// LegacyDefaultSessionName is the placeholder name that older versions wrote
// into every session created on demand. New sessions are created with an
// empty name instead, so display layers can fall back to the user or chat
// identity. Snapshots on disk may still contain it.
const LegacyDefaultSessionName = "default"

// PendingAgentSessionName returns the name that should be bound to the agent
// session once the agent reports its ID. Placeholder and auto-generated names
// return "" so they do not hide the agent's own summary in /list.
func (s *Session) PendingAgentSessionName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.NameAuto {
		return ""
	}
	switch s.Name {
	case "", "session", LegacyDefaultSessionName:
		return ""
	}
	return s.Name
}

// isPlaceholderLocked reports whether the session was created on demand and
// never named by the user. Callers must hold s.mu.
func (s *Session) isPlaceholderLocked() bool {
	return s.Implicit || s.Name == LegacyDefaultSessionName
}

// GetName atomically reads the session name.
func (s *Session) GetName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Name
}

// TouchUserActivity records the current time as the last user-driven activity
// on this session. Call this once per incoming user message, after the idle
// reset check, so that only real user interactions reset the idle timer.
func (s *Session) TouchUserActivity() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastUserActivity = time.Now()
}

// MarkExplicitlyActivated records that the user explicitly chose this session
// (issue #1731). Use this from /switch, SwitchToAgentSession, and any other
// path that intentionally points the dispatcher at a specific session. The
// idle-reset decision treats ExplicitActivatedAt as the baseline for the
// explicit-activation grace window (capped at ExplicitActivationTTL).
func (s *Session) MarkExplicitlyActivated() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markExplicitlyActivatedLocked()
}

// markExplicitlyActivatedLocked is the lock-free internal variant for
// callers that already hold s.mu (tests, internal invariants).
func (s *Session) markExplicitlyActivatedLocked() {
	s.ExplicitActivatedAt = time.Now()
}

// GetExplicitActivatedAt returns when this session was last explicitly chosen.
func (s *Session) GetExplicitActivatedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ExplicitActivatedAt
}

// GetLastUserActivity returns when the last real user message was received.
// Returns zero time if no user message has been processed yet.
func (s *Session) GetLastUserActivity() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.LastUserActivity
}

func (s *Session) GetUpdatedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.UpdatedAt
}

// SetActiveProvider atomically records the provider name the user last
// switched to for this session. Pass an empty string to clear the choice
// (e.g. on `/provider clear`). Callers are expected to call
// SessionManager.Save() afterwards so the value survives a process restart.
func (s *Session) SetActiveProvider(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ActiveProvider = name
}

// GetActiveProvider atomically reads the provider name the user last
// switched to for this session. Empty means "no explicit choice".
func (s *Session) GetActiveProvider() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ActiveProvider
}

// SetModel pins model to this session without changing the agent default.
// Pass an empty string to fall back to the agent default. Callers are
// expected to call SessionManager.Save() afterwards.
func (s *Session) SetModel(model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Model = strings.TrimSpace(model)
}

// GetModel atomically reads the model pinned to this session. Empty means
// "use the agent default".
func (s *Session) GetModel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Model
}

// SetReasoningEffort pins effort to this session without changing the agent
// default. Pass an empty string to fall back to the agent default. Callers
// are expected to call SessionManager.Save() afterwards.
func (s *Session) SetReasoningEffort(effort string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ReasoningEffort = strings.ToLower(strings.TrimSpace(effort))
}

// GetReasoningEffort atomically reads the reasoning effort pinned to this
// session. Empty means "use the agent default".
func (s *Session) GetReasoningEffort() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ReasoningEffort
}

// SetAgentSessionID atomically sets the agent session ID and agent type.
// The ContinueSession sentinel is never persisted — it is only used transiently
// when starting an agent (see engine); storing it on disk breaks resume (#255).
// When the existing ID is replaced or cleared, it is saved to PastAgentSessionIDs
// so filterOwnedSessions continues to recognise the session.
func (s *Session) SetAgentSessionID(id, agentType string) {
	if id == ContinueSession {
		return
	}
	if !s.lockAgentSessionChange(id) {
		return
	}
	defer s.unlockAgentSessionChange()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AgentSessionID != id {
		s.recordPastAgentSessionID()
	}
	if s.AgentType != "" && s.AgentType != agentType {
		s.HistoryBootstrappedAgentType = ""
		s.HistoryBootstrapPending = true
	}
	s.AgentSessionID = id
	s.AgentType = agentType
}

// clearFailedResume only invalidates the binding that the current writer
// tried to resume. A late error cannot clear a newer turn's thread.
func (s *Session) clearFailedResume(f *ResumeFailure, gen uint64) bool {
	if f == nil || f.RetryFresh == nil || f.SessionID == "" || f.SessionID == ContinueSession {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AgentSessionID != f.SessionID || (gen != 0 && (!s.busy || s.lockGen != gen)) {
		return false
	}
	s.recordPastAgentSessionID()
	s.AgentSessionID = ""
	return true
}

// CompareAndSetAgentSessionID sets the agent session ID only if it is currently
// empty or still holds the erroneous persisted ContinueSession sentinel.
// Returns true if the value was set, false if a real session ID was already stored.
func (s *Session) CompareAndSetAgentSessionID(id, agentType string) bool {
	if id == "" || id == ContinueSession {
		return false
	}
	if !s.lockAgentSessionChange(id) {
		return false
	}
	defer s.unlockAgentSessionChange()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AgentSessionID != "" && s.AgentSessionID != ContinueSession {
		return false
	}
	if s.AgentType != "" && s.AgentType != agentType {
		s.HistoryBootstrappedAgentType = ""
		s.HistoryBootstrapPending = true
	}
	s.AgentSessionID = id
	s.AgentType = agentType
	return true
}

func (s *Session) stripContinueSessionSentinel() {
	s.mu.Lock()
	if s.AgentSessionID == ContinueSession {
		s.AgentSessionID = ""
	}
	s.mu.Unlock()
}

func (s *Session) ClearHistory() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.History = nil
	s.HistoryBootstrapPending = false
}

// HistoryLen returns the current number of history entries.
func (s *Session) HistoryLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.History)
}

// GetHistory returns the last n entries. If n <= 0, returns all.
func (s *Session) GetHistory(n int) []HistoryEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := len(s.History)
	if n <= 0 || n > total {
		n = total
	}
	out := make([]HistoryEntry, n)
	copy(out, s.History[total-n:])
	return out
}

// HistoryForAgentSwitch returns earlier entries when this session has moved
// from another agent type and the new agent has not received them yet. The
// current user message is already the final history entry at this call site.
func (s *Session) HistoryForAgentSwitch(agentType string) []HistoryEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if agentType == "" || !s.HistoryBootstrapPending || s.HistoryBootstrappedAgentType == agentType {
		return nil
	}
	if len(s.History) < 2 {
		s.HistoryBootstrapPending = false
		s.HistoryBootstrappedAgentType = agentType
		return nil
	}
	return append([]HistoryEntry(nil), s.History[:len(s.History)-1]...)
}

func (s *Session) MarkHistoryBootstrapped(agentType string) {
	s.mu.Lock()
	s.HistoryBootstrappedAgentType = agentType
	s.HistoryBootstrapPending = false
	s.mu.Unlock()
}

// LatestUserContent returns the content of the latest user history entry.
func (s *Session) LatestUserContent() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.History) - 1; i >= 0; i-- {
		if s.History[i].Role == "user" {
			return s.History[i].Content, true
		}
	}
	return "", false
}

// RevertLatestTurn removes the latest user entry and everything after it.
// The recorded last agent prompt belonged to that turn, so it is cleared.
func (s *Session) RevertLatestTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.History) - 1; i >= 0; i-- {
		if s.History[i].Role == "user" {
			s.History = s.History[:i]
			s.LastAgentPrompt = ""
			s.LastAgentPromptHadAttachments = false
			return true
		}
	}
	return false
}

// RecordAgentPrompt remembers the exact prompt sent to the agent for the
// current turn and whether it carried attachments.
func (s *Session) RecordAgentPrompt(prompt string, hadAttachments bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastAgentPrompt = prompt
	s.LastAgentPromptHadAttachments = hadAttachments
}

// LastAgentPromptInfo returns what RecordAgentPrompt stored.
// ClearAgentPrompt forgets the recorded prompt, so /retry refuses to roll
// back until a later turn is sent successfully. Used when a turn never
// reached the agent or is not a local user turn.
func (s *Session) ClearAgentPrompt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastAgentPrompt = ""
	s.LastAgentPromptHadAttachments = false
}

func (s *Session) LastAgentPromptInfo() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.LastAgentPrompt, s.LastAgentPromptHadAttachments
}

// DropTrailingUserEntry removes the last history entry when it is a user
// entry with exactly this content, undoing a turn whose send failed.
func (s *Session) DropTrailingUserEntry(content string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.History)
	if n == 0 || s.History[n-1].Role != "user" || s.History[n-1].Content != content {
		return false
	}
	s.History = s.History[:n-1]
	s.LastAgentPrompt = ""
	s.LastAgentPromptHadAttachments = false
	return true
}

// UserMeta stores the identity and display info for a session key.
type UserMeta struct {
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
	ChatID   string `json:"chat_id,omitempty"`
	ChatName string `json:"chat_name,omitempty"`
	ChatType string `json:"chat_type,omitempty"`
}

// snapshotVersion tracks the schema version so we can detect data saved by
// older code that didn't persist all migration flags.
//   - 0 (missing): original format or early PastIDTracking-only format
//   - 1: full LegacyData persistence
//   - 2: background conversation lanes (/bg, /fg)
const snapshotVersion = 2

// legacyDataVersion is the first snapshot version that persisted LegacyData.
// The lane schema bump must not change this gate: a v1 snapshot already
// carries the flag and must not fall into the pre-LegacyData heuristic.
const legacyDataVersion = 1

// sessionSnapshot is the JSON-serializable state of the SessionManager.
type sessionSnapshot struct {
	WelcomeSeen    map[string]bool      `json:"welcome_seen,omitempty"`
	Sessions       map[string]*Session  `json:"sessions"`
	ActiveSession  map[string]string    `json:"active_session"`
	UserSessions   map[string][]string  `json:"user_sessions"`
	Counter        int64                `json:"counter"`
	SessionNames   map[string]string    `json:"session_names,omitempty"`    // agent session ID → custom name
	UserMeta       map[string]*UserMeta `json:"user_meta,omitempty"`        // sessionKey → display info
	PastIDTracking bool                 `json:"past_id_tracking,omitempty"` // true once PastAgentSessionIDs is supported
	LegacyData     bool                 `json:"legacy_data,omitempty"`      // true while pre-fix sessions exist
	Version        int                  `json:"version,omitempty"`          // schema version for migration detection
	// NameSourceTracked is true once sessions record NameFromManagement.
	// Older snapshots cannot tell a management-set name from other names.
	NameSourceTracked bool `json:"name_source_tracked,omitempty"`
	// BackgroundLanes persists /bg lane metadata. Keyed by the platform chat
	// key; lane 1 (the original conversation) is implicit and only written
	// once the user actually rotates the conversation.
	BackgroundLanes map[string]*ChatLanes `json:"background_lanes,omitempty"`
}

// SessionManager supports multiple named sessions per user with active-session tracking.
// It can persist state to a JSON file and reload on startup.
type SessionManager struct {
	welcomeSeen   map[string]bool
	mu            sync.RWMutex
	sessions      map[string]*Session
	activeSession map[string]string
	userSessions  map[string][]string
	sessionNames  map[string]string    // agent session ID → custom name
	userMeta      map[string]*UserMeta // sessionKey → display info
	counter       int64
	storePath     string // empty = no persistence
	pickerScope   string // runtime-only picker generation; never persisted
	closed        bool   // set by Close; later writes are ignored (guarded by mu)

	// Tombstones reject activation from a session list or agent event obtained
	// before deletion. They need only live as long as this manager: stale work
	// cannot survive a process restart. An uncertain outcome quarantines the ID
	// until a later deletion attempt confirms it; quarantined sessions are left
	// out of pruning instead of disabling it. Protected by mu.
	deletedAgentSessionIDs  map[string]struct{}
	deletingAgentSessions   map[string]chan struct{}
	uncertainAgentDeletions map[string]error
	deletionWaitTimeout     time.Duration // immutable after construction; tests may shorten before use

	// saveMu serializes snapshot-and-rename. Save() is called synchronously on
	// turn goroutines and asynchronously from SaveAsync; without this lock two
	// overlapping writers could rename in the wrong order and revert the file
	// to an older snapshot.
	saveMu sync.Mutex

	// asyncSave* coalesce background saves into a single writer goroutine. A
	// request that arrives mid-write is folded into the next iteration, and
	// each iteration re-snapshots, so the last write always reflects the
	// newest state.
	asyncSaveMu      sync.Mutex
	asyncSaveQueued  bool
	asyncSaveRunning bool
	asyncSaveDone    chan struct{}

	// chatLanes holds /bg lane metadata keyed by platform chat key.
	// laneOwners maps a lane bucket key back to its chat for O(1) updates.
	chatLanes  map[string]*ChatLanes
	laneOwners map[string]string

	// legacyData is true when sessions were loaded from a snapshot that
	// predates PastAgentSessionIDs tracking. In this state, many sessions
	// may have lost their AgentSessionID through /new or provider switches.
	// KnownAgentSessionIDs returns nil to disable filterOwnedSessions.
	legacyData bool
}

func NewSessionManager(storePath string) *SessionManager {
	sm := &SessionManager{
		sessions:                make(map[string]*Session),
		activeSession:           make(map[string]string),
		userSessions:            make(map[string][]string),
		sessionNames:            make(map[string]string),
		userMeta:                make(map[string]*UserMeta),
		chatLanes:               make(map[string]*ChatLanes),
		laneOwners:              make(map[string]string),
		storePath:               storePath,
		deletedAgentSessionIDs:  make(map[string]struct{}),
		deletingAgentSessions:   make(map[string]chan struct{}),
		uncertainAgentDeletions: make(map[string]error),
		deletionWaitTimeout:     30 * time.Second,
	}
	if storePath != "" {
		sm.load()
	}
	return sm
}

// StorePath returns the file path used for session persistence.
func (sm *SessionManager) StorePath() string {
	return sm.storePath
}

func (sm *SessionManager) nextID() string {
	sm.counter++
	return fmt.Sprintf("s%d", sm.counter)
}

func (sm *SessionManager) GetOrCreateActive(userKey string) *Session {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if sid, ok := sm.activeSession[userKey]; ok {
		if s, ok := sm.sessions[sid]; ok {
			return s
		}
	}
	s := sm.createLocked(userKey, "")
	s.Implicit = true
	sm.saveLocked()
	return s
}

// ApplyAutoName sets an identity-derived display name on s when the session
// has no name yet. It never replaces a name set by /new, /name, /switch or the
// management API, and reports whether the name changed.
func (sm *SessionManager) ApplyAutoName(s *Session, name string) bool {
	name = strings.TrimSpace(name)
	if s == nil || name == "" {
		return false
	}
	s.mu.Lock()
	if s.Name != "" {
		s.mu.Unlock()
		return false
	}
	s.Name = name
	s.NameAuto = true
	s.mu.Unlock()
	sm.Save()
	return true
}

// ActiveSession returns the active session for a bucket without creating one.
// Commands that only inspect state (/fg, /bg list) use it to avoid materializing
// a "default" session for a never-used lane.
func (sm *SessionManager) ActiveSession(userKey string) *Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	sid, ok := sm.activeSession[userKey]
	if !ok {
		return nil
	}
	return sm.sessions[sid]
}

func (sm *SessionManager) NewSession(userKey, name string) *Session {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s := sm.createLocked(userKey, name)
	sm.saveLocked()
	return s
}

// NewSideSession registers a new session for userKey without changing the active
// session. Used for isolated one-off runs (e.g. cron with session_mode=new_per_run)
// so the user's current chat remains the default target for normal messages.
func (sm *SessionManager) NewSideSession(userKey, name string) *Session {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	id := sm.nextID()
	now := time.Now()
	s := &Session{
		manager:   sm,
		ID:        id,
		Name:      name,
		CreatedAt: now,
		UpdatedAt: now,
	}
	sm.sessions[id] = s
	sm.userSessions[userKey] = append(sm.userSessions[userKey], id)
	sm.saveLocked()
	return s
}

func (sm *SessionManager) createLocked(userKey, name string) *Session {
	id := sm.nextID()
	now := time.Now()
	s := &Session{
		manager:   sm,
		ID:        id,
		Name:      name,
		CreatedAt: now,
		UpdatedAt: now,
	}
	sm.sessions[id] = s
	sm.activeSession[userKey] = id
	sm.userSessions[userKey] = append(sm.userSessions[userKey], id)
	return s
}

func (sm *SessionManager) SwitchSession(userKey, target string) (*Session, error) {
	deadline := sm.deletionDeadline()
	for {
		sm.mu.Lock()
		var deleting <-chan struct{}
		for _, sid := range sm.userSessions[userKey] {
			s := sm.sessions[sid]
			if s == nil || (s.ID != target && s.GetName() != target) {
				continue
			}
			if err := sm.uncertainAgentDeletions[s.GetAgentSessionID()]; err != nil {
				sm.mu.Unlock()
				return nil, err
			}
			deleting = sm.deletingAgentSessions[s.GetAgentSessionID()]
			if deleting != nil {
				break
			}
			sm.activeSession[userKey] = s.ID
			s.MarkExplicitlyActivated()
			sm.saveLocked()
			sm.mu.Unlock()
			return s, nil
		}
		sm.mu.Unlock()
		if deleting == nil {
			return nil, fmt.Errorf("session %q not found", target)
		}
		// Deletion may remove this local session. Resolve it again after the
		// reservation ends instead of activating a pointer obtained earlier.
		if !waitSessionDeletion(deleting, deadline) {
			return nil, ErrAgentSessionDeletionPending
		}
	}
}

var ErrAgentSessionDeletionPending = errors.New("session deletion is still running; try again after it finishes")

// AgentSessionDeletionError reports why activation must remain blocked.
// It never releases a reservation or clears an uncertain deletion outcome.
func (sm *SessionManager) AgentSessionDeletionError(id string) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if err := sm.uncertainAgentDeletions[id]; err != nil {
		return err
	}
	if sm.deletingAgentSessions[id] != nil {
		return ErrAgentSessionDeletionPending
	}
	return nil
}

func (sm *SessionManager) deletionDeadline() time.Time {
	d := sm.deletionWaitTimeout
	if d <= 0 {
		d = 30 * time.Second
	}
	return time.Now().Add(d)
}

func waitSessionDeletion(done <-chan struct{}, deadline time.Time) bool {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// lockAgentSessionActivation returns with mu held on success. Only activation
// of the reserved ID waits; unrelated chats can read and update their sessions
// while an agent's deletion performs filesystem, RPC, or subprocess I/O.
func (sm *SessionManager) lockAgentSessionActivation(agentSID string) bool {
	ok, _ := sm.lockAgentSessionResult(agentSID, false)
	return ok
}

// lockAgentSessionResult is lockAgentSessionActivation with the reason for a
// refusal. retryUncertain lets a deletion re-check a quarantined ID: deleting
// again cannot resurrect it, and only a confirmed deletion lifts the
// quarantine. Activation never passes retryUncertain.
func (sm *SessionManager) lockAgentSessionResult(agentSID string, retryUncertain bool) (bool, error) {
	deadline := sm.deletionDeadline()
	for {
		sm.mu.Lock()
		if err := sm.uncertainAgentDeletions[agentSID]; err != nil && !retryUncertain {
			sm.mu.Unlock()
			return false, err
		}
		if _, deleted := sm.deletedAgentSessionIDs[agentSID]; deleted {
			sm.mu.Unlock()
			return false, nil
		}
		if deleting := sm.deletingAgentSessions[agentSID]; deleting != nil {
			sm.mu.Unlock()
			if !waitSessionDeletion(deleting, deadline) {
				return false, ErrAgentSessionDeletionPending
			}
			continue
		}
		return true, nil
	}
}

// SwitchToAgentSession finds or creates an internal session that maps to the
// given agent session ID. If an existing session already references agentSID,
// it becomes the active session. Otherwise a new session is created so the
// previous session's AgentSessionID is preserved in KnownAgentSessionIDs.
// It returns nil if deletion won a race with a stale session list.
func (sm *SessionManager) SwitchToAgentSession(userKey, agentSID, agentName, summary string) *Session {
	if !sm.lockAgentSessionActivation(agentSID) {
		return nil
	}
	defer sm.mu.Unlock()

	for _, sid := range sm.userSessions[userKey] {
		s := sm.sessions[sid]
		if s == nil {
			continue
		}
		s.mu.Lock()
		aid := s.AgentSessionID
		s.mu.Unlock()
		if aid == agentSID {
			sm.activeSession[userKey] = s.ID
			s.MarkExplicitlyActivated()
			sm.saveLocked()
			return s
		}
	}

	s := sm.createLocked(userKey, summary)
	s.setAgentInfo(agentSID, agentName, summary)
	s.MarkExplicitlyActivated()
	sm.saveLocked()
	return s
}

func (sm *SessionManager) ListSessions(userKey string) []*Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	ids := sm.userSessions[userKey]
	out := make([]*Session, 0, len(ids))
	for _, sid := range ids {
		if s, ok := sm.sessions[sid]; ok {
			out = append(out, s)
		}
	}
	return out
}

// These errors preserve the caller-specific and cross-chat refusal messages.
var (
	ErrAgentSessionActive          = errors.New("agent session is active in this chat")
	ErrAgentSessionActiveElsewhere = errors.New("agent session is active in another chat")
)

// DeleteAgentSessionIfInactive atomically checks active mappings and reserves
// the target against activation. Agent I/O runs without the manager lock; only
// attempts to activate this ID wait for deletion and local cleanup to finish.
// The callback must not activate the reserved ID or recursively delete it.
// A quarantined (uncertain) ID may be deleted again; that attempt is the
// re-check that lifts the quarantine once it confirms the deletion.
func (sm *SessionManager) DeleteAgentSessionIfInactive(agentSessionID, userKey string, deleteAgentSession func() error) error {
	if agentSessionID == "" {
		return errors.New("agent session ID is empty")
	}
	if ok, err := sm.lockAgentSessionResult(agentSessionID, true); !ok {
		return err // nil only when a concurrent deletion completed successfully.
	}
	if s := sm.sessions[sm.activeSession[userKey]]; s != nil && s.GetAgentSessionID() == agentSessionID {
		sm.mu.Unlock()
		return ErrAgentSessionActive
	}
	for key, id := range sm.activeSession {
		if key == userKey {
			continue
		}
		if s := sm.sessions[id]; s != nil && s.GetAgentSessionID() == agentSessionID {
			sm.mu.Unlock()
			return ErrAgentSessionActiveElsewhere
		}
	}
	deleting := make(chan struct{})
	sm.deletingAgentSessions[agentSessionID] = deleting
	sm.mu.Unlock()

	err := deleteAgentSession()

	sm.mu.Lock()
	defer sm.mu.Unlock()
	if errors.Is(err, ErrSessionDeletionUncertain) {
		// Wake waiters, but retain a fail-closed quarantine. A timeout is not
		// evidence that a detached deletion worker stopped or rolled back.
		if sm.uncertainAgentDeletions == nil {
			sm.uncertainAgentDeletions = make(map[string]error)
		}
		sm.uncertainAgentDeletions[agentSessionID] = err
	}
	if err == nil {
		delete(sm.uncertainAgentDeletions, agentSessionID)
		sm.deletedAgentSessionIDs[agentSessionID] = struct{}{}
		sm.deleteByAgentSessionIDLocked(agentSessionID)
		delete(sm.sessionNames, agentSessionID)
		sm.saveLocked()
	}
	delete(sm.deletingAgentSessions, agentSessionID)
	close(deleting)
	return err
}

// AgentSessionActiveElsewhere reports whether agentSessionID is the active
// agent session of any user key other than exceptKey: another chat would
// resume it on its next message.
func (sm *SessionManager) AgentSessionActiveElsewhere(agentSessionID, exceptKey string) bool {
	if agentSessionID == "" {
		return false
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	for key, id := range sm.activeSession {
		if key == exceptKey {
			continue
		}
		if s, ok := sm.sessions[id]; ok && s.GetAgentSessionID() == agentSessionID {
			return true
		}
	}
	return false
}

func (sm *SessionManager) ActiveSessionID(userKey string) string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.activeSession[userKey]
}

// SetSessionName sets a custom display name for an agent session. A
// non-empty name also replaces the auto-generated name of the cc-connect
// session bound to that agent session, so an explicit /name wins everywhere
// the session is shown.
func (sm *SessionManager) SetSessionName(agentSessionID, name string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if _, deleted := sm.deletedAgentSessionIDs[agentSessionID]; deleted {
		return
	}

	if name == "" {
		delete(sm.sessionNames, agentSessionID)
	} else {
		sm.sessionNames[agentSessionID] = name
		for _, s := range sm.sessions {
			s.mu.Lock()
			if s.NameAuto && agentSessionID != "" && s.AgentSessionID == agentSessionID {
				s.Name = name
				s.NameAuto = false
			}
			s.mu.Unlock()
		}
	}
	sm.saveLocked()
}

// GetSessionName returns the custom name for an agent session, or "".
func (sm *SessionManager) GetSessionName(agentSessionID string) string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.sessionNames[agentSessionID]
}

// SetActiveSessionProject labels the user's active session with project.
// An empty project clears the label.
func (sm *SessionManager) SetActiveSessionProject(userKey, project string) *Session {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	var s *Session
	if sid, ok := sm.activeSession[userKey]; ok {
		s = sm.sessions[sid]
	}
	if s == nil {
		s = sm.createLocked(userKey, "default")
	}
	s.mu.Lock()
	s.Project = project
	s.mu.Unlock()
	sm.saveLocked()
	return s
}

// SessionProjects returns the project labels of userKey's sessions, keyed by
// agent session ID and by local session ID. The session that currently holds
// an agent session ID decides its label, even an empty one, over any session
// that only has it in PastAgentSessionIDs.
func (sm *SessionManager) SessionProjects(userKey string) (byAgent, byLocal map[string]string) {
	byAgent = make(map[string]string)
	byLocal = make(map[string]string)
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	current := make(map[string]string)
	past := make(map[string]string)
	for _, sid := range sm.userSessions[userKey] {
		s := sm.sessions[sid]
		if s == nil {
			continue
		}
		s.mu.Lock()
		project, agentID := s.Project, s.AgentSessionID
		pastIDs := append([]string(nil), s.PastAgentSessionIDs...)
		s.mu.Unlock()
		// The session that currently holds an agent ID decides its label,
		// even when that label is empty (never set, or cleared).
		if agentID != "" {
			current[agentID] = project
		}
		if project == "" {
			continue
		}
		byLocal[sid] = project
		for _, id := range pastIDs {
			if _, ok := past[id]; !ok {
				past[id] = project
			}
		}
	}
	for id, project := range past {
		if _, ok := current[id]; !ok {
			current[id] = project
		}
	}
	for id, project := range current {
		if project != "" {
			byAgent[id] = project
		}
	}
	return byAgent, byLocal
}

// UpdateUserMeta updates the human-readable metadata for a session key.
// Only non-empty fields are applied (merge behavior).
func (sm *SessionManager) UpdateUserMeta(sessionKey, userName, chatName string) {
	sm.UpdateUserIdentity(sessionKey, UserMeta{UserName: userName, ChatName: chatName})
}

// UpdateUserIdentity merges non-empty identity fields from an incoming message.
func (sm *SessionManager) UpdateUserIdentity(sessionKey string, incoming UserMeta) {
	if incoming == (UserMeta{}) {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	meta, ok := sm.userMeta[sessionKey]
	if !ok {
		meta = &UserMeta{}
		sm.userMeta[sessionKey] = meta
	}
	if incoming.UserID != "" {
		meta.UserID = incoming.UserID
	}
	if incoming.UserName != "" {
		meta.UserName = incoming.UserName
	}
	if incoming.ChatID != "" {
		meta.ChatID = incoming.ChatID
	}
	if incoming.ChatName != "" {
		meta.ChatName = incoming.ChatName
	}
	if incoming.ChatType != "" {
		meta.ChatType = incoming.ChatType
	}
}

// GetUserMeta returns a copy of the stored metadata for a session key, or nil.
func (sm *SessionManager) GetUserMeta(sessionKey string) *UserMeta {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	m := sm.userMeta[sessionKey]
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

// AllSessions returns all sessions across all user keys.
func (sm *SessionManager) AllSessions() []*Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make([]*Session, 0, len(sm.sessions))
	for _, s := range sm.sessions {
		out = append(out, s)
	}
	return out
}

// KnownAgentSessionIDs returns the set of agent session IDs tracked by cc-connect.
// This is used to filter agent.ListSessions() output to only sessions owned by
// cc-connect, excluding sessions created by external CLI usage in the same work_dir.
// It includes both current and historical agent session IDs so that sessions whose
// IDs were cleared (e.g. after /new or provider switch) remain visible.
//
// Legacy data: when the snapshot was written before PastAgentSessionIDs tracking
// existed, many sessions may have silently lost their IDs through /new or provider
// switches. Returns nil unconditionally while legacyData is true, disabling
// filterOwnedSessions. legacyData is only cleared once every session has at least
// one tracked ID (current or past), meaning the data has been fully migrated.
func (sm *SessionManager) KnownAgentSessionIDs() map[string]struct{} {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.legacyData {
		return nil
	}
	ids := make(map[string]struct{})
	for _, s := range sm.sessions {
		s.mu.Lock()
		if s.AgentSessionID != "" {
			ids[s.AgentSessionID] = struct{}{}
		}
		for _, past := range s.PastAgentSessionIDs {
			ids[past] = struct{}{}
		}
		s.mu.Unlock()
	}
	return ids
}

// HiddenAgentSessionIDs returns transcript IDs belonging to completed
// one-off runs. Legacy sessions have no marker and remain visible.
func (sm *SessionManager) HiddenAgentSessionIDs() map[string]struct{} {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	ids := make(map[string]struct{})
	visible := make(map[string]struct{})
	for _, s := range sm.sessions {
		s.mu.Lock()
		target := visible
		if s.HiddenFromList {
			target = ids
		}
		if s.AgentSessionID != "" {
			target[s.AgentSessionID] = struct{}{}
		}
		for _, past := range s.PastAgentSessionIDs {
			target[past] = struct{}{}
		}
		s.mu.Unlock()
	}
	// A provider may reuse a transcript ID later in an interactive session.
	// The visible owner wins so a completed run cannot hide that chat.
	for id := range visible {
		delete(ids, id)
	}
	return ids
}

// AgentSessionOwners maps each known agent session ID to the user key
// (session_key) that last used it. Agent sessions created directly through the
// CLI have no owner and are absent from the map, so callers can tell "belongs to
// another conversation" apart from "belongs to nobody".
//
// Returns nil while the store predates ID tracking, matching
// KnownAgentSessionIDs.
func (sm *SessionManager) AgentSessionOwners() map[string]string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.legacyData {
		return nil
	}
	owners := make(map[string]string)
	for userKey, ids := range sm.userSessions {
		for _, sid := range ids {
			s, ok := sm.sessions[sid]
			if !ok {
				continue
			}
			s.mu.Lock()
			if s.AgentSessionID != "" {
				owners[s.AgentSessionID] = userKey
			}
			for _, past := range s.PastAgentSessionIDs {
				owners[past] = userKey
			}
			s.mu.Unlock()
		}
	}
	return owners
}

// SessionKeyMap returns a mapping from session ID to the user key (session_key) it belongs to,
// plus active session IDs for each user key.
func (sm *SessionManager) SessionKeyMap() (idToKey map[string]string, activeIDs map[string]bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	idToKey = make(map[string]string, len(sm.sessions))
	activeIDs = make(map[string]bool)
	for userKey, ids := range sm.userSessions {
		for _, sid := range ids {
			idToKey[sid] = userKey
		}
		if aid, ok := sm.activeSession[userKey]; ok {
			activeIDs[aid] = true
		}
	}
	return
}

// FindByID looks up a session by its internal ID across all users.
func (sm *SessionManager) FindByID(id string) *Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.sessions[id]
}

// ErrLocalSessionNotDraft means the local session is not userKey's, or it
// has already talked to the agent and must be deleted by agent session ID.
var ErrLocalSessionNotDraft = errors.New("local session is not a deletable draft")

// DeleteLocalDraftIfInactive removes one of userKey's local sessions that
// has never started an agent session (a /new that has not been used yet).
// The active session of any chat is refused, like an active agent session.
func (sm *SessionManager) DeleteLocalDraftIfInactive(localID, userKey string) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s := sm.sessions[localID]
	owned := false
	for _, sid := range sm.userSessions[userKey] {
		if sid == localID {
			owned = true
			break
		}
	}
	if s == nil || !owned {
		return ErrLocalSessionNotDraft
	}
	s.mu.Lock()
	draft := s.AgentSessionID == "" && len(s.PastAgentSessionIDs) == 0
	s.mu.Unlock()
	if !draft {
		return ErrLocalSessionNotDraft
	}
	for key, id := range sm.activeSession {
		if id != localID {
			continue
		}
		if key == userKey {
			return ErrAgentSessionActive
		}
		return ErrAgentSessionActiveElsewhere
	}
	sm.deleteByIDLocked(localID)
	sm.saveLocked()
	return nil
}

// DeleteByID removes a session by its internal ID from all tracking structures.
func (sm *SessionManager) DeleteByID(id string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if _, ok := sm.sessions[id]; !ok {
		return false
	}
	sm.deleteByIDLocked(id)
	sm.saveLocked()
	return true
}

// DeleteByAgentSessionID removes all local sessions mapped to the given
// agent session ID. It returns the number of removed local sessions.
func (sm *SessionManager) DeleteByAgentSessionID(agentSessionID string) int {
	if agentSessionID == "" {
		return 0
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	removed := sm.deleteByAgentSessionIDLocked(agentSessionID)
	if removed > 0 {
		sm.saveLocked()
	}
	return removed
}

func (sm *SessionManager) deleteByAgentSessionIDLocked(agentSessionID string) int {
	removed := 0
	for id, s := range sm.sessions {
		if s.GetAgentSessionID() != agentSessionID {
			continue
		}
		sm.deleteByIDLocked(id)
		removed++
	}
	return removed
}

func (sm *SessionManager) deleteByIDLocked(id string) {
	delete(sm.sessions, id)
	for userKey, ids := range sm.userSessions {
		for i, sid := range ids {
			if sid == id {
				sm.userSessions[userKey] = append(ids[:i], ids[i+1:]...)
				break
			}
		}
		if sm.activeSession[userKey] == id {
			delete(sm.activeSession, userKey)
		}
	}
}

// Save persists current state to disk. Safe to call from outside (e.g. after message processing).
// Concurrent callers are serialized so a snapshot taken earlier can never
// overwrite a newer one.
func (sm *SessionManager) Save() {
	sm.saveMu.Lock()
	defer sm.saveMu.Unlock()
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	sm.saveLocked()
}

// SaveAsync schedules a background Save without blocking the caller. Only one
// writer goroutine runs at a time and repeated requests are coalesced; because
// each iteration snapshots at write time (and Save holds saveMu), the file can
// never end up holding an older snapshot than a previous write.
func (sm *SessionManager) SaveAsync() {
	if sm.storePath == "" {
		return
	}
	sm.asyncSaveMu.Lock()
	sm.asyncSaveQueued = true
	if sm.asyncSaveRunning {
		sm.asyncSaveMu.Unlock()
		return
	}
	sm.asyncSaveRunning = true
	done := make(chan struct{})
	sm.asyncSaveDone = done
	sm.asyncSaveMu.Unlock()
	finished := false
	finish := func() {
		sm.asyncSaveMu.Lock()
		sm.asyncSaveRunning = false
		sm.asyncSaveDone = nil
		close(done)
		finished = true
		sm.asyncSaveMu.Unlock()
	}
	go func() {
		// A panic in the write path must not leave asyncSaveRunning set, or
		// FlushAsyncSave would block forever and later SaveAsync calls would
		// never start a writer.
		defer func() {
			if !finished {
				finish()
			}
		}()
		for {
			sm.asyncSaveMu.Lock()
			if !sm.asyncSaveQueued {
				// Checking for queued work and clearing the running marker must
				// be one critical section; otherwise SaveAsync can enqueue a new
				// request between the check and the clear and lose its wakeup.
				if hook := asyncSaveExitTransitionHook; hook != nil {
					hook()
				}
				sm.asyncSaveRunning = false
				sm.asyncSaveDone = nil
				close(done)
				finished = true
				sm.asyncSaveMu.Unlock()
				return
			}
			sm.asyncSaveQueued = false
			sm.asyncSaveMu.Unlock()
			sm.Save()
		}
	}()
}

// asyncSaveFlushTimeout bounds how long shutdown waits for a background write
// before giving up (e.g. a wedged fsync) instead of hanging forever.
const asyncSaveFlushTimeout = 10 * time.Second

// FlushAsyncSave waits for the background writer, including anything queued
// while it was running, so callers can shut down without leaving a write that
// lands after their state is gone. It gives up after asyncSaveFlushTimeout.
func (sm *SessionManager) FlushAsyncSave() {
	deadline := time.Now().Add(asyncSaveFlushTimeout)
	for {
		sm.asyncSaveMu.Lock()
		done := sm.asyncSaveDone
		running := sm.asyncSaveRunning
		sm.asyncSaveMu.Unlock()
		if !running || done == nil {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			slog.Warn("session: background save still running at shutdown deadline", "path", sm.storePath)
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
			slog.Warn("session: background save still running at shutdown deadline", "path", sm.storePath)
			return
		}
	}
}

// Close flushes the final state and makes the store reject all later writes.
// It is the engine's shutdown barrier for persistence: because Close takes the
// write lock, a Save already in flight completes before Close returns, and any
// Save that starts afterwards is a no-op. This keeps a late turn or background
// reader from recreating the store directory after t.TempDir() cleanup (or, in
// production, after the daemon has begun exiting).
func (sm *SessionManager) Close() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.closed {
		return
	}
	sm.saveLocked()
	sm.closed = true
}

func (sm *SessionManager) saveLocked() {
	if sm.storePath == "" || sm.closed {
		return
	}

	// Build a deep-copy snapshot to avoid racing with concurrent Session mutations.
	snapSessions := make(map[string]*Session, len(sm.sessions))
	for id, s := range sm.sessions {
		s.mu.Lock()
		agentSID := s.AgentSessionID
		if agentSID == ContinueSession {
			agentSID = ""
			s.AgentSessionID = ""
		}
		snapSessions[id] = &Session{
			ID:                            s.ID,
			Name:                          s.Name,
			NameFromManagement:            s.NameFromManagement,
			NameAuto:                      s.NameAuto,
			Implicit:                      s.Implicit,
			AgentSessionID:                agentSID,
			AgentType:                     s.AgentType,
			Project:                       s.Project,
			AgentCwd:                      s.AgentCwd,
			Model:                         s.Model,
			ReasoningEffort:               s.ReasoningEffort,
			PastAgentSessionIDs:           append([]string(nil), s.PastAgentSessionIDs...),
			HiddenFromList:                s.HiddenFromList,
			HistoryBootstrappedAgentType:  s.HistoryBootstrappedAgentType,
			HistoryBootstrapPending:       s.HistoryBootstrapPending,
			LastAgentPrompt:               s.LastAgentPrompt,
			LastAgentPromptHadAttachments: s.LastAgentPromptHadAttachments,
			History:                       append([]HistoryEntry(nil), s.History...),
			CreatedAt:                     s.CreatedAt,
			UpdatedAt:                     s.UpdatedAt,
			LastUserActivity:              s.LastUserActivity,
			// #1731: explicit-activation timestamp must survive a process
			// restart; otherwise a /switch followed by a crash would lose the
			// exemption and the next message after restart would be rotated.
			ExplicitActivatedAt: s.ExplicitActivatedAt,
			ResumeGoal:          s.ResumeGoal,
		}
		s.mu.Unlock()
	}

	// Auto-clear legacyData once every session has at least one tracked ID.
	if sm.legacyData {
		allTracked := true
		for _, s := range snapSessions {
			if s.AgentSessionID == "" && len(s.PastAgentSessionIDs) == 0 {
				allTracked = false
				break
			}
		}
		if allTracked {
			sm.legacyData = false
			slog.Info("session: legacy data migration complete, filtering re-enabled")
		}
	}

	snap := sessionSnapshot{
		WelcomeSeen:     sm.welcomeSeen,
		Sessions:        snapSessions,
		ActiveSession:   sm.activeSession,
		UserSessions:    sm.userSessions,
		Counter:         sm.counter,
		SessionNames:    sm.sessionNames,
		UserMeta:        sm.userMeta,
		PastIDTracking:  true,
		LegacyData:      sm.legacyData,
		Version:         snapshotVersion,
		BackgroundLanes: cloneChatLanesMap(sm.chatLanes),
		// Every session written here carries its name source.
		NameSourceTracked: true,
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		slog.Error("session: failed to marshal", "error", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(sm.storePath), 0o755); err != nil {
		slog.Error("session: failed to create dir", "error", err)
		return
	}
	if err := writeSessionFile(sm.storePath, data, 0o644); err != nil {
		slog.Error("session: failed to write", "path", sm.storePath, "error", err)
	}
}

// writeSessionFile is overridable in tests so they can hold a write open and
// check that Save serializes writers instead of letting an older snapshot win.
var writeSessionFile = AtomicWriteFile

// asyncSaveExitTransitionHook runs while the async writer holds asyncSaveMu just
// before it transitions from running to idle. Tests use it to deterministically
// enqueue a save at the exit boundary.
var asyncSaveExitTransitionHook func()

func (sm *SessionManager) load() {
	data, err := os.ReadFile(sm.storePath)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("session: failed to read", "path", sm.storePath, "error", err)
		}
		return
	}
	var snap sessionSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		slog.Error("session: failed to unmarshal", "path", sm.storePath, "error", err)
		return
	}
	sm.welcomeSeen = snap.WelcomeSeen
	sm.sessions = snap.Sessions
	sm.activeSession = snap.ActiveSession
	sm.userSessions = snap.UserSessions
	sm.sessionNames = snap.SessionNames
	sm.userMeta = snap.UserMeta
	sm.counter = snap.Counter
	if snap.Version >= legacyDataVersion {
		sm.legacyData = snap.LegacyData
	} else {
		// Snapshot was written before LegacyData persistence existed.
		sm.legacyData = !snap.PastIDTracking
		if !sm.legacyData {
			// PastIDTracking was set by a prior code version but LegacyData
			// wasn't persisted. Check for sessions that lost their IDs before
			// PastAgentSessionIDs tracking was available.
			for _, s := range sm.sessions {
				if s.AgentSessionID == "" && len(s.PastAgentSessionIDs) == 0 {
					sm.legacyData = true
					slog.Info("session: detected untracked sessions from prior data loss, enabling legacy mode")
					break
				}
			}
		}
	}

	if sm.sessions == nil {
		sm.sessions = make(map[string]*Session)
	}
	if !snap.NameSourceTracked {
		// Written before names recorded their source: a name set through
		// the management API is indistinguishable from other names. Keep
		// every real name ahead of the agent's native title, as before.
		for _, s := range sm.sessions {
			// Implicit is not a placeholder test here: a session created on
			// demand keeps implicit=true after it is explicitly named.
			if s != nil && !s.NameAuto {
				switch s.Name {
				case "", "session", LegacyDefaultSessionName:
				default:
					s.NameFromManagement = true
				}
			}
		}
	}
	if sm.activeSession == nil {
		sm.activeSession = make(map[string]string)
	}
	if sm.userSessions == nil {
		sm.userSessions = make(map[string][]string)
	}
	if sm.sessionNames == nil {
		sm.sessionNames = make(map[string]string)
	}
	if sm.userMeta == nil {
		sm.userMeta = make(map[string]*UserMeta)
	}
	sm.chatLanes = snap.BackgroundLanes
	if sm.chatLanes == nil {
		sm.chatLanes = make(map[string]*ChatLanes)
	}
	sm.laneOwners = make(map[string]string)
	for base, cl := range sm.chatLanes {
		if cl == nil {
			delete(sm.chatLanes, base)
			continue
		}
		if cl.Lanes == nil {
			cl.Lanes = make(map[string]*Lane)
		}
		for key, lane := range cl.Lanes {
			if lane == nil {
				delete(cl.Lanes, key)
				continue
			}
			if lane.BaseKey == "" {
				lane.BaseKey = base
			}
			sm.laneOwners[key] = base
		}
	}
	// Live agent processes never survive a daemon restart: any lane that was
	// still running becomes interrupted. The saved agent session ID and
	// question remain available for /fg resume.
	sm.MarkLanesInterrupted()

	for _, s := range sm.sessions {
		s.manager = sm
		s.stripContinueSessionSentinel()
	}

	slog.Info("session: loaded from disk", "path", sm.storePath, "sessions", len(sm.sessions),
		"lane_chats", len(sm.chatLanes))
}

// InvalidateForAgent clears AgentSessionID on all sessions whose AgentType
// does not match the current agent. This handles the case where the user
// switches agent types (e.g. opencode → pi) and stale session IDs from the
// old agent would cause errors.
func (sm *SessionManager) InvalidateForAgent(agentType string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	invalidated := 0
	for _, s := range sm.sessions {
		s.mu.Lock()
		if s.AgentSessionID != "" && s.AgentType != "" && s.AgentType != agentType {
			slog.Info("session: invalidating stale agent session",
				"session", s.ID,
				"old_agent", s.AgentType,
				"new_agent", agentType,
				"old_agent_session_id", s.AgentSessionID,
			)
			s.recordPastAgentSessionID()
			s.AgentSessionID = ""
			s.AgentType = agentType
			s.HistoryBootstrappedAgentType = ""
			s.HistoryBootstrapPending = true
			invalidated++
		}
		s.mu.Unlock()
	}
	if invalidated > 0 {
		sm.saveLocked()
	}
}

// ParseSessionKey extracts the base chat identifier from a sessionKey.
// SessionKey formats:
//   - "platform:chatID:userID" → baseChat="platform:chatID", userOrThread="userID"
//   - "platform:chatID:root:rootID" → baseChat="platform:chatID", userOrThread="root:rootID"
//   - "platform:chatID" → baseChat="platform:chatID", userOrThread=""
func ParseSessionKey(sessionKey string) (platform, baseChat, userOrThread string) {
	sessionKey = BaseKeyForLaneKey(sessionKey)
	parts := strings.SplitN(sessionKey, ":", 4)
	if len(parts) < 2 {
		return sessionKey, "", ""
	}
	platform = parts[0]
	if len(parts) == 2 {
		// "platform:chatID" - shared session mode
		return platform, sessionKey, ""
	}
	if len(parts) == 3 {
		// "platform:chatID:userID" - default mode
		return platform, platform + ":" + parts[1], parts[2]
	}
	// "platform:chatID:root:rootID" - thread isolation mode
	return platform, platform + ":" + parts[1], parts[2] + ":" + parts[3]
}

// PruneResult reports the outcome of a prune operation.
type PruneResult struct {
	RemovedSessions []string // IDs of removed sessions
	MergedHistory   int      // Total history entries merged
	ChatsAffected   int      // Number of chat groups with duplicates
}

// PruneDuplicateSessions removes duplicate sessions for the same chat_id,
// keeping only the most recently active one per base chat. History from
// older sessions is merged into the kept session.
//
// This addresses the issue where the same chat_id can have multiple session
// records due to:
//  1. Different users sending messages (different sessionKeys)
//  2. Thread isolation creating per-thread sessions
//  3. Accidental duplicate creation via race conditions
//
// When mergeHistory=true, history entries from removed sessions are appended
// to the kept session (sorted by timestamp). When false, only empty sessions
// are removed.
//
// Sessions mapped to a quarantined (uncertain) agent session ID are left
// untouched: they are neither kept and activated, nor merged and removed.
func (sm *SessionManager) PruneDuplicateSessions(mergeHistory bool) PruneResult {
	deadline := sm.deletionDeadline()
	for {
		sm.mu.Lock()
		var deleting <-chan struct{}
		for _, done := range sm.deletingAgentSessions {
			deleting = done
			break
		}
		if deleting == nil {
			break
		}
		sm.mu.Unlock()
		if !waitSessionDeletion(deleting, deadline) {
			slog.Warn("session pruning deferred while deletion is still running")
			return PruneResult{}
		}
	}
	defer sm.mu.Unlock()

	// Group sessions by baseChat
	chatSessions := make(map[string][]*Session)  // baseChat -> sessions
	sessionToBaseChat := make(map[string]string) // session.ID -> baseChat

	quarantined := 0
	for userKey, sessionIDs := range sm.userSessions {
		// /bg lanes are independent conversations even though they share the
		// same platform base chat. Merging them here would silently destroy a
		// background task's transcript, so leave lane buckets untouched.
		if IsLaneKey(userKey) {
			continue
		}
		_, baseChat, _ := ParseSessionKey(userKey)
		for _, sid := range sessionIDs {
			s, ok := sm.sessions[sid]
			if !ok || s == nil {
				continue
			}
			if sm.uncertainAgentDeletions[s.GetAgentSessionID()] != nil {
				quarantined++
				continue
			}
			chatSessions[baseChat] = append(chatSessions[baseChat], s)
			sessionToBaseChat[sid] = baseChat
		}
	}

	if quarantined > 0 {
		slog.Warn("session pruning skipped sessions with an uncertain deletion", "sessions", quarantined)
	}

	result := PruneResult{}
	kept := make(map[string]*Session) // baseChat -> session to keep

	// For each baseChat with multiple sessions, decide which to keep
	for baseChat, sessions := range chatSessions {
		if len(sessions) <= 1 {
			continue
		}
		result.ChatsAffected++

		// Sort by UpdatedAt descending (most recent first)
		sort.Slice(sessions, func(i, j int) bool {
			return sessions[i].GetUpdatedAt().After(sessions[j].GetUpdatedAt())
		})

		// Find the best session to keep
		// Priority: most recent session with history, or most recent if none has history
		var keep *Session
		for _, s := range sessions {
			s.mu.Lock()
			hasHistory := len(s.History) > 0
			s.mu.Unlock()
			if hasHistory {
				keep = s
				break
			}
		}
		// If no session has history, keep the most recent one
		if keep == nil {
			keep = sessions[0]
		}
		kept[baseChat] = keep

		// Process other sessions for removal
		for _, old := range sessions {
			if old.ID == keep.ID {
				continue // Skip the one we're keeping
			}

			old.mu.Lock()
			hasHistory := len(old.History) > 0
			oldHistoryLen := len(old.History)
			old.mu.Unlock()

			// When not merging: only remove empty sessions
			if !mergeHistory && hasHistory {
				continue // Keep sessions with history when not merging
			}

			// Merge history before removal
			if mergeHistory && hasHistory {
				keep.mu.Lock()
				old.mu.Lock()
				// Append old history to keep, then sort by timestamp.
				// Use SliceStable so that entries with equal timestamps
				// preserve their original relative order — relevant for
				// IM platforms that timestamp at second precision.
				keep.History = append(keep.History, old.History...)
				sort.SliceStable(keep.History, func(i, j int) bool {
					return keep.History[i].Timestamp.Before(keep.History[j].Timestamp)
				})
				result.MergedHistory += oldHistoryLen
				old.mu.Unlock()
				keep.mu.Unlock()
			}

			// Remove old session
			sm.deleteByIDLocked(old.ID)
			result.RemovedSessions = append(result.RemovedSessions, old.ID)

			slog.Info("session: pruned duplicate",
				"removed_session", old.ID,
				"kept_session", keep.ID,
				"base_chat", baseChat,
				"history_merged", oldHistoryLen,
			)
		}
	}

	// Update activeSession: point each userKey to the kept session
	for userKey, sessionIDs := range sm.userSessions {
		if len(sessionIDs) == 0 || IsLaneKey(userKey) {
			continue
		}
		_, baseChat, _ := ParseSessionKey(userKey)
		if keep, ok := kept[baseChat]; ok {
			sm.activeSession[userKey] = keep.ID
		}
	}

	if len(result.RemovedSessions) > 0 {
		sm.saveLocked()
		slog.Info("session: prune complete",
			"removed", len(result.RemovedSessions),
			"merged_history", result.MergedHistory,
			"chats_affected", result.ChatsAffected,
		)
	}

	return result
}

// PruneEmptySessions removes sessions with no history entries. Returns count of removed.
func (sm *SessionManager) PruneEmptySessions() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	removed := 0
	for _, s := range sm.sessions {
		s.mu.Lock()
		isEmpty := len(s.History) == 0
		s.mu.Unlock()

		if isEmpty {
			sm.deleteByIDLocked(s.ID)
			removed++
		}
	}

	if removed > 0 {
		sm.saveLocked()
		slog.Info("session: pruned empty sessions", "removed", removed)
	}
	return removed
}
