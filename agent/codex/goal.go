package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type goalContinuationOptions struct {
	Enabled bool
	Prompt  string
	Limit   int
}

func (cs *codexSession) GoalContinuationEnabled() bool { return cs.goalAutoContinue }

func (cs *codexSession) GoalStatus() (string, bool) {
	cs.contextMu.RLock()
	defer cs.contextMu.RUnlock()
	return cs.goalStatus, cs.goalKnown
}

func (cs *codexSession) GoalContinuationPrompt() string { return cs.goalContinuationPrompt }

func (cs *codexSession) GoalContinuationLimit() int { return cs.goalContinuationLimit }

func (cs *codexSession) refreshGoalStatusFromRollout() {
	cs.contextMu.Lock()
	cs.goalStatus, cs.goalKnown = "", false
	cs.contextMu.Unlock()
	sessionID := strings.TrimSpace(cs.CurrentSessionID())
	if sessionID == "" {
		return
	}
	cs.contextMu.RLock()
	cachedPath := cs.sessionFile
	cs.contextMu.RUnlock()
	home, err := resolveCodexHome(cs.extraEnv)
	if err != nil {
		slog.Warn("codex goal: unable to resolve CODEX_HOME; continuation disabled for this turn", "session_id", sessionID, "error", err)
		return
	}
	path := findSessionFileInCodexHome(home, sessionID)
	if path == "" {
		path = cachedPath
	}
	status, known, err := readGoalStatusFromRollout(path)
	if err != nil {
		slog.Warn("codex goal: unable to read rollout; continuation disabled for this turn", "session_id", sessionID, "path", path, "error", err)
		return
	}
	cs.contextMu.Lock()
	cs.goalStatus = status
	cs.goalKnown = known
	cs.contextMu.Unlock()
}

func readGoalStatusFromRollout(path string) (string, bool, error) {
	if strings.TrimSpace(path) == "" {
		return "", false, fmt.Errorf("goal rollout path is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	var status string
	var known bool
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var entry struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil {
			continue
		}
		candidate, candidateKnown, cleared := parseGoalStatusRecord(entry.Type, entry.Payload)
		if cleared {
			status, known = "", false
		} else if candidateKnown {
			status, known = candidate, true
		}
	}
	if err := scanner.Err(); err != nil {
		return "", false, err
	}
	return status, known, nil
}

func parseGoalStatusRecord(recordType string, payload json.RawMessage) (status string, known, cleared bool) {
	var record struct {
		Type   string          `json:"type"`
		Goal   json.RawMessage `json:"goal"`
		Status string          `json:"status"`
		Output json.RawMessage `json:"output"`
	}
	if json.Unmarshal(payload, &record) != nil {
		return "", false, false
	}
	kind := record.Type
	if recordType == "thread/goal/updated" || recordType == "thread/goal/cleared" {
		kind = recordType
	}
	if recordType == "event_msg" || recordType == "notification" || recordType == "event" || recordType == "server_notification" || recordType == kind {
		switch kind {
		case "thread_goal_cleared", "threadGoalCleared", "thread/goal/cleared":
			return "", false, true
		case "thread_goal_updated", "threadGoalUpdated", "thread/goal/updated":
			if len(record.Goal) > 0 {
				return parseGoalSnapshot(record.Goal)
			}
			if record.Status != "" {
				return record.Status, true, false
			}
			return "", false, true // An unreadable update invalidates older active state.
		}
	}
	// Only tool outputs can contain serialized Goal snapshots. Never inspect
	// ordinary messages, tool inputs, or arbitrary nested objects for status.
	if recordType != "response_item" || (kind != "custom_tool_call_output" && kind != "function_call_output") {
		return "", false, false
	}
	var output string
	if json.Unmarshal(record.Output, &output) == nil {
		return parseGoalToolText(output)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(record.Output, &blocks) != nil {
		return "", false, false
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		if blocks[i].Type == "input_text" || blocks[i].Type == "text" {
			if s, k, c := parseGoalToolText(blocks[i].Text); k || c {
				return s, k, c
			}
		}
	}
	return "", false, false
}

func parseGoalToolText(text string) (string, bool, bool) {
	var snapshot struct {
		Goal json.RawMessage `json:"goal"`
	}
	if json.Unmarshal([]byte(text), &snapshot) != nil || len(snapshot.Goal) == 0 {
		return "", false, false
	}
	return parseGoalSnapshot(snapshot.Goal)
}

func parseGoalSnapshot(raw json.RawMessage) (string, bool, bool) {
	var goal struct {
		Status string `json:"status"`
	}
	if string(raw) == "null" || json.Unmarshal(raw, &goal) != nil || goal.Status == "" {
		return "", false, true
	}
	// Preserve unknown status values: they replace any older active snapshot
	// and will fail the engine's exact active check.
	return goal.Status, true, false
}

func (a *Agent) SupportsGoals() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.backend == "app_server"
}

func cloneGoal(g *core.Goal) *core.Goal {
	if g == nil {
		return nil
	}
	x := *g
	if g.TokenBudget != nil {
		n := *g.TokenBudget
		x.TokenBudget = &n
	}
	return &x
}

func (s *appServerSession) GoalActive() bool {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return s.goal != nil && s.goal.Status == "active"
}

// appServerGoalRequestTimeout bounds user-initiated native Goal RPCs.
const appServerGoalRequestTimeout = 10 * time.Second

// appServerGoalProbeTimeout bounds the startup Goal probe on resumed threads.
// The probe runs on the session start path, so an app-server that never
// answers thread/goal/get must not delay startup beyond this. It is a var so
// tests can shorten it.
var appServerGoalProbeTimeout = 1500 * time.Millisecond

func (s *appServerSession) goalRequest(method string, params map[string]any) (*core.Goal, error) {
	return s.goalRequestWithTimeout(method, params, appServerGoalRequestTimeout)
}

func (s *appServerSession) goalRequestWithTimeout(method string, params map[string]any, timeout time.Duration) (*core.Goal, error) {
	threadID := s.CurrentSessionID()
	if threadID == "" {
		return nil, fmt.Errorf("native goal requires a thread")
	}
	params["threadId"] = threadID
	s.runtimeMu.RLock()
	revision := s.goalRevision
	s.runtimeMu.RUnlock()
	var response struct {
		Goal    *core.Goal `json:"goal"`
		Cleared *bool      `json:"cleared"`
	}
	if err := s.requestWithTimeout(method, params, &response, timeout); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if method == "thread/goal/clear" && response.Cleared == nil {
		return nil, fmt.Errorf("%s returned no clear result", method)
	}
	if response.Goal != nil && response.Goal.ThreadID != threadID {
		return nil, fmt.Errorf("%s returned a goal for another thread", method)
	}
	if method == "thread/goal/set" && response.Goal == nil {
		return nil, fmt.Errorf("%s returned no goal", method)
	}
	s.runtimeMu.Lock()
	if s.goalRevision == revision {
		s.goal = cloneGoal(response.Goal)
	}
	s.runtimeMu.Unlock()
	return response.Goal, nil
}

func (s *appServerSession) GetGoal() (*core.Goal, error) {
	return s.goalRequest("thread/goal/get", map[string]any{})
}

// probeGoal loads the native Goal of a resumed thread so GoalActive reflects
// it before the first turn (idle cleanup and restart recovery depend on it).
// A fresh thread cannot have a Goal, so it is not probed. Failure is never
// fatal: an app-server without the goal RPCs (method-not-found), or one that
// does not answer within appServerGoalProbeTimeout, leaves the session
// running with no cached Goal; /goal reports the error when actually used.
func (s *appServerSession) probeGoal(resumeID string) {
	if resumeID == "" || resumeID == core.ContinueSession {
		return
	}
	if _, err := s.goalRequestWithTimeout("thread/goal/get", map[string]any{}, appServerGoalProbeTimeout); err != nil {
		slog.Debug("codex native goals unavailable", "error", err)
	}
}

func (s *appServerSession) SetGoal(u core.GoalUpdate) (*core.Goal, error) {
	params := map[string]any{"origin": "user"}
	if u.Objective != nil {
		params["objective"] = *u.Objective
	}
	if u.Status != "" {
		params["status"] = u.Status
	}
	if u.TokenBudget != nil {
		params["tokenBudget"] = *u.TokenBudget
	} else if u.ClearTokenBudget {
		params["tokenBudget"] = nil
	}
	g, err := s.goalRequest("thread/goal/set", params)
	if err == nil && u.Status == "paused" {
		err = s.interruptGoalTurn()
	}
	return g, err
}

func (s *appServerSession) ClearGoal() error {
	s.runtimeMu.RLock()
	hadGoal := s.goal != nil
	s.runtimeMu.RUnlock()
	if _, err := s.goalRequest("thread/goal/clear", map[string]any{"origin": "user"}); err != nil {
		return err
	}
	if !hadGoal {
		return nil
	}
	return s.interruptGoalTurn()
}

// CancelTurn pauses a native goal before interrupting: a later resume must not
// silently restart work that the user explicitly stopped.
func (s *appServerSession) CancelTurn() error {
	s.stateMu.Lock()
	compacting := s.compaction != nil
	s.stateMu.Unlock()
	if compacting {
		// The start ACK contains no turn ID, and an interrupt ACK does
		// not prove the compaction is finished. Let the engine close and
		// reap the process before the next turn resumes the thread.
		return core.ErrContextCompactionUnknown
	}
	if s.GoalActive() {
		_, err := s.SetGoal(core.GoalUpdate{Status: "paused"})
		return err
	}
	return s.interruptGoalTurn()
}

func (s *appServerSession) interruptGoalTurn() error {
	s.stateMu.Lock()
	turnID := s.currentTurn
	s.stateMu.Unlock()
	if turnID == "" {
		return nil
	}
	var response struct{}
	return s.requestWithTimeout("turn/interrupt", map[string]any{"threadId": s.CurrentSessionID(), "turnId": turnID}, &response, 10*time.Second)
}

func (s *appServerSession) handleGoalNotification(method string, raw json.RawMessage) {
	var n struct {
		ThreadID string     `json:"threadId"`
		Goal     *core.Goal `json:"goal"`
	}
	if json.Unmarshal(raw, &n) != nil || n.ThreadID == "" || n.ThreadID != s.CurrentSessionID() {
		return
	}
	if method == "thread/goal/cleared" {
		n.Goal = nil
	} else if n.Goal == nil {
		return
	}
	if n.Goal != nil && (n.Goal.ThreadID != n.ThreadID || strings.TrimSpace(n.Goal.Status) == "") {
		return
	}
	s.runtimeMu.Lock()
	old := s.goal
	changed := old == nil != (n.Goal == nil)
	if old != nil && n.Goal != nil {
		changed = old.Status != n.Goal.Status || old.Objective != n.Goal.Objective || (old.TokenBudget == nil) != (n.Goal.TokenBudget == nil)
		if old.TokenBudget != nil && n.Goal.TokenBudget != nil {
			changed = changed || *old.TokenBudget != *n.Goal.TokenBudget
		}
	}
	s.goal = cloneGoal(n.Goal)
	s.goalRevision++
	s.runtimeMu.Unlock()
	if changed {
		s.emit(core.Event{Type: core.EventGoal, Goal: cloneGoal(n.Goal), SessionID: n.ThreadID})
	}
}
