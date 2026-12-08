package codex

import (
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

const workspaceLookupTimeout = 2 * time.Second

type appServerDynamicToolCallParams struct {
	ThreadID  string          `json:"threadId"`
	TurnID    string          `json:"turnId"`
	CallID    string          `json:"callId"`
	Namespace *string         `json:"namespace"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *appServerSession) workspaceDependenciesEnabled() bool {
	return s.workspaceDependencies.Enabled && appServerListenURL(s.url) == ""
}

func (s *appServerSession) handleDynamicToolCall(rawID, paramsRaw json.RawMessage) {
	s.handleDynamicToolCallWithGen(rawID, paramsRaw, 0)
}

func (s *appServerSession) handleDynamicToolCallWithGen(rawID, paramsRaw json.RawMessage, procGen uint64) {
	if !s.workspaceDependenciesEnabled() {
		s.rejectDynamicToolCallWithGen(rawID, procGen)
		return
	}

	var params appServerDynamicToolCallParams
	if err := json.Unmarshal(paramsRaw, &params); err != nil || !isWorkspaceDependenciesTool(params.Namespace, params.Tool) {
		s.rejectDynamicToolCallWithGen(rawID, procGen)
		return
	}

	var args map[string]json.RawMessage
	if json.Unmarshal(params.Arguments, &args) != nil || args == nil || len(args) != 0 ||
		strings.TrimSpace(params.CallID) == "" || !s.isWorkspaceDependenciesTurn(params) {
		s.rejectDynamicToolCallWithGen(rawID, procGen)
		return
	}
	s.startWorkspaceLookupWithGen(rawID, params, loadWorkspaceDependencies, workspaceLookupTimeout, procGen)
}

func (s *appServerSession) isWorkspaceDependenciesTurn(params appServerDynamicToolCallParams) bool {
	if !s.alive.Load() || strings.TrimSpace(params.ThreadID) == "" || params.ThreadID != s.CurrentSessionID() ||
		strings.TrimSpace(params.TurnID) == "" {
		return false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return params.TurnID == s.currentTurn
}

func (s *appServerSession) rejectDynamicToolCall(rawID json.RawMessage) {
	s.rejectDynamicToolCallWithGen(rawID, 0)
}

func (s *appServerSession) rejectDynamicToolCallWithGen(rawID json.RawMessage, procGen uint64) {
	_ = s.writeServerResponse(procGen, dynamicToolResult(rawID, false, "tool not available on this client"))
}

func (s *appServerSession) startWorkspaceLookup(rawID json.RawMessage, params appServerDynamicToolCallParams, load func(string) (string, error), timeout time.Duration) {
	s.startWorkspaceLookupWithGen(rawID, params, load, timeout, 0)
}

func (s *appServerSession) startWorkspaceLookupWithGen(rawID json.RawMessage, params appServerDynamicToolCallParams, load func(string) (string, error), timeout time.Duration, procGen uint64) {
	if !s.workspaceLookupBusy.CompareAndSwap(false, true) {
		_ = s.writeServerResponse(procGen, dynamicToolResult(rawID, false, "workspace dependency lookup already in progress"))
		return
	}

	// Filesystem calls can outlive the deadline. Keep the worker slot occupied
	// until the I/O returns so further calls cannot accumulate blocked workers.
	type lookupResult struct {
		text string
		err  error
	}
	result := make(chan lookupResult, 1)
	replyDone := make(chan struct{})
	go func() {
		text, err := load(s.workspaceDependencies.RuntimeRoot)
		result <- lookupResult{text, err}
		<-replyDone
		s.workspaceLookupBusy.Store(false)
	}()

	timer := time.NewTimer(timeout)
	go func() {
		defer close(replyDone)
		defer timer.Stop()

		var response map[string]any
		select {
		case lookup := <-result:
			switch {
			case !s.isWorkspaceDependenciesTurn(params):
				response = dynamicToolResult(rawID, false, "workspace dependency lookup belongs to an inactive turn")
			case lookup.err != nil:
				slog.Debug("codex app-server: workspace dependency runtime validation failed", "error", lookup.err)
				response = dynamicToolResult(rawID, false, "workspace dependency runtime unavailable or invalid")
			default:
				response = dynamicToolResult(rawID, true, lookup.text)
			}
		case <-timer.C:
			response = dynamicToolResult(rawID, false, "workspace dependency lookup timed out")
		case <-s.contextDone():
			return
		}
		select {
		case <-s.contextDone():
			return
		default:
		}
		if err := s.writeServerResponseWithTimeout(procGen, "item/tool/call", response, timeout); err != nil {
			slog.Debug("codex app-server: workspace dependency response failed", "error", err)
		}
	}()
}

func dynamicToolResult(rawID json.RawMessage, success bool, text string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0", "id": rawID,
		"result": map[string]any{
			"success":      success,
			"contentItems": []map[string]any{{"type": "inputText", "text": text}},
		},
	}
}
