package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OpenCode's v2 server API (2.6.x) keeps the same Basic auth and SSE transport
// as v1 but changes the session routes, event envelopes and several field
// names. The server is probed once per process and the session methods branch
// on the answer; v1 callers keep their original request shapes.

const (
	opencodeProtoUnknown = 0
	opencodeProtoV1      = 1
	opencodeProtoV2      = 2
)

// errV2WaitUnavailable reports that the experimental wait endpoint failed for a
// reason other than "session not found". The prompt itself was accepted and the
// SSE stream will still deliver the turn's idle event, so callers must neither
// end the turn nor report a failure; they simply fall back to stream-driven
// completion.
var errV2WaitUnavailable = errors.New("opencode server: wait endpoint unavailable")

// protocol returns the wire protocol served by this process. Only an explicit
// answer from the server is cached: a transport error or an auth/transient
// failure returns an error so the next call can probe again instead of pinning
// a v2-only process to the v1 transport for its whole lifetime.
func (srv *opencodeServer) protocol(ctx context.Context) (int, error) {
	srv.protoMu.Lock()
	defer srv.protoMu.Unlock()
	if srv.proto != opencodeProtoUnknown {
		return srv.proto, nil
	}

	status, body, err := srv.raw(ctx, http.MethodGet, "/api/session?limit=1", nil)
	if err != nil {
		return opencodeProtoUnknown, fmt.Errorf("opencode server: protocol probe: %w", err)
	}
	if status >= 200 && status < 300 {
		var probe struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(body, &probe) == nil && len(probe.Data) > 0 {
			var list []json.RawMessage
			if json.Unmarshal(probe.Data, &list) == nil {
				srv.proto = opencodeProtoV2
				return srv.proto, nil
			}
		}
		// A 2xx answer with the v1 shape means this server does not serve v2.
		srv.proto = opencodeProtoV1
		return srv.proto, nil
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		srv.proto = opencodeProtoV1
		return srv.proto, nil
	}
	return opencodeProtoUnknown, fmt.Errorf("opencode server: protocol probe: HTTP %d: %s",
		status, truncate(strings.TrimSpace(string(body)), 512))
}

// raw performs an HTTP request and returns the status and complete body. It is
// used by the v2 client so non-2xx responses can be inspected (for example a
// 404 "Session not found") instead of being reduced to a generic error.
func (srv *opencodeServer) raw(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("opencode server: encode %s %s: %w", method, path, err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, srv.baseURL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("opencode server: build %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(opencodeServerUser, srv.password)

	resp, err := opencodeHTTPClient.Do(req)
	if err != nil {
		if tail := srv.diagnostics(); tail != "" {
			return 0, nil, fmt.Errorf("opencode server: %s %s: %w (server log: %s)", method, path, err, tail)
		}
		return 0, nil, fmt.Errorf("opencode server: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("opencode server: read %s %s: %w", method, path, err)
	}
	return resp.StatusCode, data, nil
}

// rawJSON is raw plus a 2xx check and optional JSON decoding.
func (srv *opencodeServer) rawJSON(ctx context.Context, method, path string, body, out any) error {
	status, data, err := srv.raw(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("opencode server: %s %s: HTTP %d: %s",
			method, path, status, truncate(strings.TrimSpace(string(data)), 2048))
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("opencode server: decode %s %s: %w", method, path, err)
	}
	return nil
}

func (srv *opencodeServer) createSessionV2(ctx context.Context, directory, agentName, mode string) (string, error) {
	body := map[string]any{}
	if agentName != "" {
		body["agent"] = agentName
	}
	if directory != "" {
		body["location"] = map[string]any{"directory": directory}
	}
	if mode == "yolo" {
		body["permissions"] = yoloPermissionRulesetV2()
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := srv.rawJSON(ctx, http.MethodPost, "/api/session", body, &created); err != nil {
		return "", err
	}
	if created.Data.ID == "" {
		return "", errors.New("opencode server: create session returned no id")
	}
	return created.Data.ID, nil
}

// parseV2ModelRef converts cc-connect's "provider/model[#variant]" spelling
// into v2's Model.Ref shape ({id, providerID, variant}). A bare model name
// cannot be expressed through the API and is left to the session default.
func parseV2ModelRef(model, reasoningEffort string) map[string]any {
	raw := strings.TrimSpace(model)
	if raw == "" {
		return nil
	}
	variant := strings.TrimSpace(reasoningEffort)
	if idx := strings.LastIndex(raw, "#"); idx > 0 && idx < len(raw)-1 {
		variant = strings.TrimSpace(raw[idx+1:])
		raw = raw[:idx]
	}
	parsed := parseProviderScopedModel(raw)
	if parsed == nil {
		return nil
	}
	ref := map[string]any{
		"id":         parsed["modelID"],
		"providerID": parsed["providerID"],
	}
	if variant != "" {
		ref["variant"] = variant
	}
	return ref
}

func v2ModelRefFromMap(model map[string]any, reasoningEffort string) map[string]any {
	if model == nil {
		return nil
	}
	providerID, _ := model["providerID"].(string)
	modelID, _ := model["modelID"].(string)
	if modelID == "" {
		modelID, _ = model["id"].(string)
	}
	if providerID == "" || modelID == "" {
		return nil
	}
	ref := map[string]any{"id": modelID, "providerID": providerID}
	variant := strings.TrimSpace(reasoningEffort)
	if variant == "" {
		variant, _ = model["variant"].(string)
	}
	if variant != "" {
		ref["variant"] = variant
	}
	return ref
}

func (srv *opencodeServer) switchAgentV2(ctx context.Context, sessionID, agent string) error {
	return srv.rawJSON(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/agent",
		map[string]any{"agent": agent}, nil)
}

func (srv *opencodeServer) switchModelV2(ctx context.Context, sessionID string, ref map[string]any) error {
	return srv.rawJSON(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/model",
		map[string]any{"model": ref}, nil)
}

// sendMessageV2 switches agent/model, posts the prompt and waits for the turn
// to become idle. The wait is what keeps the prompt request alive for the turn's
// duration, matching v1's blocking message POST (and therefore /ps and
// turn lifecycle handling).
func (srv *opencodeServer) sendMessageV2(ctx context.Context, sessionID string, parts []map[string]any, agentName, model, reasoningEffort string) error {
	if agent := strings.TrimSpace(agentName); agent != "" {
		if err := srv.switchAgentV2(ctx, sessionID, agent); err != nil {
			return err
		}
	}
	if ref := parseV2ModelRef(model, reasoningEffort); ref != nil {
		if err := srv.switchModelV2(ctx, sessionID, ref); err != nil {
			return err
		}
	}

	body := map[string]any{}
	var texts []string
	var files []map[string]any
	for _, part := range parts {
		typ, _ := part["type"].(string)
		if typ == "file" {
			rawURL, _ := part["url"].(string)
			if rawURL == "" {
				rawURL, _ = part["uri"].(string)
			}
			if rawURL == "" {
				continue
			}
			file := map[string]any{"uri": rawURL}
			if name, _ := part["filename"].(string); name != "" {
				file["name"] = name
			} else if name, _ := part["name"].(string); name != "" {
				file["name"] = name
			}
			files = append(files, file)
			continue
		}
		if text, _ := part["text"].(string); text != "" {
			texts = append(texts, text)
		}
	}
	body["text"] = strings.Join(texts, "\n")
	if len(files) > 0 {
		body["files"] = files
	}
	if err := srv.rawJSON(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/prompt", body, nil); err != nil {
		return err
	}
	return srv.waitSessionV2(ctx, sessionID)
}

// waitSessionV2 blocks until the session's current work is idle. A server that
// accepted the prompt but does not support this endpoint (or is momentarily
// unavailable) is tolerated: the SSE stream still reports idle and ends the
// turn, so failing here would report an error for a turn that is actually
// running.
func (srv *opencodeServer) waitSessionV2(ctx context.Context, sessionID string) error {
	status, body, err := srv.raw(ctx, http.MethodPost,
		"/api/experimental/session/"+url.PathEscape(sessionID)+"/wait", nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// The prompt was accepted already; a transport hiccup on the wait call
		// says nothing about the turn that is running on the stream.
		return fmt.Errorf("%w: %v", errV2WaitUnavailable, err)
	}
	if status >= 200 && status < 300 {
		return nil
	}
	waitErr := fmt.Errorf("opencode server: POST wait: HTTP %d: %s", status, truncate(strings.TrimSpace(string(body)), 512))
	if isSessionMissing(waitErr) {
		return waitErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	slog.Debug("opencode server session: wait endpoint unavailable; relying on idle events",
		"session", sessionID, "status", status, "error", waitErr)
	return fmt.Errorf("%w: HTTP %d: %s", errV2WaitUnavailable, status,
		truncate(strings.TrimSpace(string(body)), 512))
}

func (srv *opencodeServer) summarizeSessionV2(ctx context.Context, sessionID string, model map[string]any, reasoningEffort string) error {
	if ref := v2ModelRefFromMap(model, reasoningEffort); ref != nil {
		if err := srv.switchModelV2(ctx, sessionID, ref); err != nil {
			return err
		}
	}
	if err := srv.rawJSON(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/compact", map[string]any{}, nil); err != nil {
		return err
	}
	return srv.waitSessionV2(ctx, sessionID)
}

func (srv *opencodeServer) abortSessionV2(ctx context.Context, sessionID string) error {
	return srv.rawJSON(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
}

func (srv *opencodeServer) updateSessionPermissionsV2(ctx context.Context, sessionID string, ruleset []map[string]any) error {
	return srv.rawJSON(ctx, http.MethodPatch,
		"/api/session/"+url.PathEscape(sessionID),
		map[string]any{"permissions": ruleset}, nil)
}

func (srv *opencodeServer) replyPermissionV2(ctx context.Context, sessionID, requestID, reply string) error {
	return srv.rawJSON(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/permission/"+url.PathEscape(requestID)+"/reply",
		map[string]any{"decision": reply}, nil)
}

func (srv *opencodeServer) eventsV2(ctx context.Context) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.baseURL+"/api/event", nil)
	if err != nil {
		return nil, fmt.Errorf("opencode server: build v2 event request: %w", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.SetBasicAuth(opencodeServerUser, srv.password)

	resp, err := opencodeHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opencode server: open v2 event stream: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("opencode server: v2 event stream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp.Body, nil
}

func yoloPermissionRulesetV2() []map[string]any {
	rules := []map[string]any{
		{"action": "question", "resource": "*", "effect": "deny"},
		{"action": "plan_enter", "resource": "*", "effect": "deny"},
		{"action": "plan_exit", "resource": "*", "effect": "deny"},
	}
	for _, kind := range []string{
		"read", "edit", "glob", "grep", "list", "bash", "task",
		"external_directory", "todowrite", "webfetch", "websearch",
		"lsp", "doom_loop", "skill",
	} {
		rules = append(rules, map[string]any{"action": kind, "resource": "*", "effect": "allow"})
	}
	return rules
}

func (srv *opencodeServer) fetchMessagesV2(ctx context.Context, sessionID string, query url.Values) ([]map[string]any, string, error) {
	path := "/api/session/" + url.PathEscape(sessionID) + "/message"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out struct {
		Data   []map[string]any `json:"data"`
		Cursor struct {
			Next *string `json:"next"`
		} `json:"cursor"`
	}
	if err := srv.rawJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, "", err
	}
	next := ""
	if out.Cursor.Next != nil {
		next = *out.Cursor.Next
	}
	return out.Data, next, nil
}

// listMessagesV2 returns a chronological tail (limit > 0) or the whole
// conversation (limit == 0) converted to v1 message shapes.
func (srv *opencodeServer) listMessagesV2(ctx context.Context, sessionID string, limit int) ([]map[string]any, error) {
	var raw []map[string]any
	if limit > 0 {
		query := url.Values{}
		query.Set("limit", strconv.Itoa(limit))
		query.Set("order", "desc")
		page, _, err := srv.fetchMessagesV2(ctx, sessionID, query)
		if err != nil {
			return nil, err
		}
		raw = page
		// The descending limit request returns already-chronological pages only
		// after reversal; a whole-conversation read paginates in the server's
		// default ascending order.
		for i, j := 0, len(raw)-1; i < j; i, j = i+1, j-1 {
			raw[i], raw[j] = raw[j], raw[i]
		}
	} else {
		// Cursor pagination cannot be combined with an explicit order, so read
		// the conversation in the default (chronological) order.
		query := url.Values{}
		for {
			page, next, err := srv.fetchMessagesV2(ctx, sessionID, query)
			if err != nil {
				return nil, err
			}
			raw = append(raw, page...)
			if next == "" {
				break
			}
			query = url.Values{}
			query.Set("cursor", next)
		}
	}
	out := make([]map[string]any, 0, len(raw))
	for _, msg := range raw {
		if converted := convertV2Message(msg, sessionID); converted != nil {
			out = append(out, converted)
		}
	}
	return out, nil
}

func convertV2Message(msg map[string]any, sessionID string) map[string]any {
	if msg == nil {
		return nil
	}
	id := v2String(msg, "id")
	typ := v2String(msg, "type")
	switch typ {
	case "user":
		info := map[string]any{"id": id, "sessionID": sessionID, "role": "user"}
		if created := v2MessageCreated(msg); created > 0 {
			info["time"] = map[string]any{"created": created}
		}
		parts := []map[string]any{}
		if text := v2String(msg, "text"); text != "" {
			parts = append(parts, map[string]any{
				"id": id + ":0", "messageID": id, "sessionID": sessionID,
				"type": "text", "text": text,
			})
		}
		return map[string]any{"info": info, "parts": parts}
	case "assistant":
		info := map[string]any{"id": id, "sessionID": sessionID, "role": "assistant"}
		if model, _ := msg["model"].(map[string]any); model != nil {
			if providerID := v2String(model, "providerID"); providerID != "" {
				info["providerID"] = providerID
			}
			modelID := v2String(model, "id")
			if modelID == "" {
				modelID = v2String(model, "modelID")
			}
			if modelID != "" {
				info["modelID"] = modelID
			}
		}
		if created := v2MessageCreated(msg); created > 0 {
			info["time"] = map[string]any{"created": created}
		}
		parts := []map[string]any{{
			"id": id + ":step-start", "messageID": id, "sessionID": sessionID,
			"type": "step-start",
		}}
		content, _ := msg["content"].([]any)
		textOrdinal, reasoningOrdinal := 0, 0
		for i, rawPart := range content {
			part, _ := rawPart.(map[string]any)
			if part == nil {
				continue
			}
			switch v2String(part, "type") {
			case "text":
				ordinal := textOrdinal
				textOrdinal++
				text := v2String(part, "text")
				if text == "" {
					continue
				}
				parts = append(parts, map[string]any{
					"id":        fmt.Sprintf("%s:text:%d", id, ordinal),
					"messageID": id, "sessionID": sessionID,
					"type": "text", "text": text,
				})
			case "reasoning":
				ordinal := reasoningOrdinal
				reasoningOrdinal++
				text := v2String(part, "text")
				if text == "" {
					continue
				}
				parts = append(parts, map[string]any{
					"id":        fmt.Sprintf("%s:reasoning:%d", id, ordinal),
					"messageID": id, "sessionID": sessionID,
					"type": "reasoning", "text": text,
				})
			case "tool":
				callID := v2String(part, "id")
				if callID == "" {
					callID = fmt.Sprintf("%s:tool:%d", id, i)
				}
				name := v2String(part, "name")
				if name == "" {
					name = "tool"
				}
				state, _ := part["state"].(map[string]any)
				parts = append(parts, map[string]any{
					"id":        callID,
					"callID":    callID,
					"messageID": id, "sessionID": sessionID,
					"type": "tool", "tool": name,
					"state": convertV2ToolState(state),
				})
			}
		}
		if finish := v2String(msg, "finish"); finish != "" {
			finishPart := map[string]any{
				"id":        id + ":finish",
				"messageID": id, "sessionID": sessionID,
				"type": "step-finish", "reason": finish,
			}
			if tokens := v2StepTokens(msg["tokens"]); tokens != nil {
				finishPart["tokens"] = tokens
			}
			if cost, ok := msg["cost"]; ok && cost != nil {
				finishPart["cost"] = cost
			}
			parts = append(parts, finishPart)
		}
		return map[string]any{"info": info, "parts": parts}
	default:
		// idle and compaction entries carry no reply content.
		return nil
	}
}

func convertV2ToolState(state map[string]any) map[string]any {
	status := v2String(state, "status")
	input := state["input"]
	if input == nil {
		input = map[string]any{}
	}
	base := map[string]any{"status": status, "input": input}
	switch status {
	case "streaming":
		// dispatchToolPart treats running with a string input as a pending tool
		// call (extractToolInput streams partial JSON).
		base["status"] = "running"
		return base
	case "running":
		base["status"] = "running"
		if metadata, ok := state["metadata"]; ok && metadata != nil {
			base["metadata"] = metadata
		}
		return base
	case "completed":
		base["status"] = "completed"
		base["output"] = v2ToolContentText(state["content"])
		if metadata, ok := state["metadata"]; ok && metadata != nil {
			base["metadata"] = metadata
		}
		return base
	case "error":
		base["status"] = "error"
		base["error"] = v2StructuredErrorMessage(state["error"])
		return base
	default:
		return base
	}
}

func v2ToolContentText(raw any) string {
	items, ok := raw.([]any)
	if !ok {
		if s, ok := raw.(string); ok {
			return s
		}
		return ""
	}
	var pieces []string
	for _, item := range items {
		part, _ := item.(map[string]any)
		if part == nil {
			continue
		}
		switch v2String(part, "type") {
		case "text":
			if text := v2String(part, "text"); text != "" {
				pieces = append(pieces, text)
			}
		case "file":
			name := v2String(part, "name")
			if name == "" {
				name = v2String(part, "uri")
			}
			if name != "" {
				pieces = append(pieces, name)
			}
		}
	}
	return strings.Join(pieces, "\n")
}

func v2StructuredErrorMessage(raw any) string {
	switch v := raw.(type) {
	case map[string]any:
		if msg := v2String(v, "message"); msg != "" {
			return msg
		}
		if typ := v2String(v, "type"); typ != "" {
			return typ
		}
		if inner, _ := v["error"].(map[string]any); inner != nil {
			return v2StructuredErrorMessage(inner)
		}
	case string:
		return v
	}
	return ""
}

func v2String(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func v2Int(raw any) int {
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}

func normalizeV2Millis(v float64) float64 {
	if v > 0 && v < 1e11 {
		return v * 1000
	}
	return v
}

func v2MessageCreated(msg map[string]any) float64 {
	tm, _ := msg["time"].(map[string]any)
	if tm == nil {
		return 0
	}
	created, _ := tm["created"].(float64)
	return normalizeV2Millis(created)
}

func v2Number(raw any) float64 {
	switch v := raw.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}

// v2StepTokens converts v2's TokenUsage.Info into the v1 token map consumed by
// parseStepTokens, including the total v2 does not carry.
func v2StepTokens(raw any) map[string]any {
	tokens, _ := raw.(map[string]any)
	if tokens == nil {
		return nil
	}
	input := v2Number(tokens["input"])
	output := v2Number(tokens["output"])
	reasoning := v2Number(tokens["reasoning"])
	cacheRead, cacheWrite := 0.0, 0.0
	if cache, _ := tokens["cache"].(map[string]any); cache != nil {
		cacheRead = v2Number(cache["read"])
		cacheWrite = v2Number(cache["write"])
	}
	total := input + output + reasoning + cacheRead + cacheWrite
	return map[string]any{
		"input": input, "output": output, "reasoning": reasoning, "total": total,
		"cache": map[string]any{"read": cacheRead, "write": cacheWrite},
	}
}

type v2EventEnvelope struct {
	ID       string         `json:"id"`
	Created  float64        `json:"created"`
	Location map[string]any `json:"location"`
	Type     string         `json:"type"`
	Data     map[string]any `json:"data"`
}

func (s *serverSession) dispatchV1Event(eventType string, props map[string]any) {
	payload, err := json.Marshal(map[string]any{"type": eventType, "properties": props})
	if err != nil {
		return
	}
	s.handleServerEvent(payload)
}

func (s *serverSession) handleV2Event(payload []byte) {
	var evt v2EventEnvelope
	if err := json.Unmarshal(payload, &evt); err != nil {
		slog.Debug("opencode server session: non-JSON v2 event", "payload", truncate(string(payload), 200))
		return
	}
	data := evt.Data
	if data == nil {
		data = map[string]any{}
	}

	switch evt.Type {
	case "server.connected", "server.heartbeat", "":
		return
	case "form.created":
		s.handleV2FormCreated(evt)
		return
	case "form.replied", "form.cancelled":
		return
	case "permission.replied":
		s.forgetPermission(v2String(data, "requestID"))
		return
	case "session.created":
		s.handleV2SessionCreated(data)
		return
	}

	sid := v2String(data, "sessionID")
	if sid == "" {
		return
	}
	if !s.matchesSession(sid) {
		if s.isChildSession(sid) {
			s.lastSessionEvent.Store(time.Now().UnixNano())
		}
		return
	}

	switch evt.Type {
	case "session.status":
		status, _ := data["status"].(map[string]any)
		if kind := v2String(status, "type"); kind != "" {
			s.dispatchV1Event("session.status", map[string]any{
				"sessionID": sid,
				"status":    map[string]any{"type": kind},
			})
		}
	case "session.idle", "session.execution.succeeded":
		s.dispatchV1Event("session.idle", map[string]any{"sessionID": sid})
	case "session.execution.failed":
		s.reportV2Error(sid, data)
	case "session.execution.interrupted":
		if s.abortedTurn.Load() {
			return
		}
		s.reportV2Error(sid, map[string]any{"error": map[string]any{
			"type":    "interrupted",
			"message": "session execution interrupted",
		}})
	case "session.execution.started":
		// A new execution starts a new error-reporting window. Nothing else is
		// dispatched; the following step.started carries the message.
		s.v2ErrorReported.Store(false)
	case "session.step.started":
		s.handleV2StepStarted(evt, data)
	case "session.step.ended":
		s.handleV2StepEnded(data)
	case "session.step.failed":
		// The canonical terminal failure is session.execution.failed. Reporting
		// this step-level event as well would end the turn early and duplicate
		// the error.
	case "session.text.ended", "session.reasoning.ended":
		s.handleV2TextEnded(evt.Type, data)
	case "session.text.started", "session.text.delta",
		"session.reasoning.started", "session.reasoning.delta":
		// Deltas only preview partial text; the engine consumes completed parts.
	case "session.tool.input.started":
		s.rememberV2Tool(sid, v2String(data, "id"), v2String(data, "name"), nil)
	case "session.tool.input.ended":
		s.rememberV2Tool(sid, v2String(data, "id"), "", v2String(data, "text"))
	case "session.tool.called":
		s.handleV2ToolCalled(sid, data)
	case "session.tool.success":
		s.handleV2ToolSuccess(sid, data)
	case "session.tool.failed":
		s.handleV2ToolFailed(sid, data)
	case "permission.asked":
		requestID := v2String(data, "id")
		if requestID == "" {
			return
		}
		s.rememberPermission(requestID, sid)
		s.dispatchV1Event("permission.asked", map[string]any{
			"sessionID":  sid,
			"id":         requestID,
			"permission": v2String(data, "action"),
			"patterns":   stringList(data["resources"]),
		})
	case "session.compaction.failed":
		// Manual compaction reports failure here and may be followed by
		// execution.failed; report it, with reportV2Error deduplicating both.
		s.reportV2Error(sid, data)
	case "session.compaction.started", "session.compaction.delta", "session.compaction.ended",
		"session.tool.input.delta", "session.tool.running", "session.tool.progress",
		"session.tool.durable", "session.tool.output.delta", "session.retry":
		// Internal progress only; never surface compaction text as a reply.
	default:
		// Unknown/newer events are ignored so the idle path can still finalize.
	}
}

// reportV2Error reports at most one v2 failure per turn. A failed step or
// compaction is often followed by session.execution.failed for the same cause.
func (s *serverSession) reportV2Error(sid string, data map[string]any) {
	if !s.v2ErrorReported.CompareAndSwap(false, true) {
		slog.Debug("opencode server session: duplicate v2 failure ignored", "session", sid)
		return
	}
	s.dispatchV1Event("session.error", map[string]any{
		"sessionID": sid,
		"error":     v2ErrorMap(data["error"]),
	})
}

func trueBool(raw any) bool {
	b, _ := raw.(bool)
	return b
}

// v2ErrorMap converts a StructuredError to the map shape extractErrorMessage
// understands, keeping the v1 {"error":{...}} contract.
func v2ErrorMap(raw any) map[string]any {
	switch v := raw.(type) {
	case map[string]any:
		out := map[string]any{"message": v2StructuredErrorMessage(v)}
		if name := v2String(v, "type"); name != "" {
			out["name"] = name
		}
		if data, ok := v["data"].(map[string]any); ok {
			out["data"] = data
		}
		return out
	case string:
		return map[string]any{"message": v}
	}
	return map[string]any{"message": "session execution failed"}
}

func (s *serverSession) handleV2SessionCreated(data map[string]any) {
	info := map[string]any{"id": v2String(data, "sessionID")}
	for _, key := range []string{"parentID", "title", "agent", "model", "metadata", "permissions"} {
		if value, ok := data[key]; ok && value != nil {
			info[key] = value
		}
	}
	s.dispatchV1Event("session.created", map[string]any{"info": info})
}

func (s *serverSession) handleV2StepStarted(evt v2EventEnvelope, data map[string]any) {
	sid := v2String(data, "sessionID")
	msgID := v2String(data, "assistantMessageID")
	if msgID == "" {
		return
	}
	info := map[string]any{
		"id": msgID, "sessionID": sid, "role": "assistant",
	}
	if agent := v2String(data, "agent"); agent != "" {
		info["agent"] = agent
	}
	if model, _ := data["model"].(map[string]any); model != nil {
		if providerID := v2String(model, "providerID"); providerID != "" {
			info["providerID"] = providerID
		}
		modelID := v2String(model, "id")
		if modelID == "" {
			modelID = v2String(model, "modelID")
		}
		if modelID != "" {
			info["modelID"] = modelID
		}
	}
	created := normalizeV2Millis(evt.Created)
	if created == 0 {
		created = normalizeV2Millis(v2Number(data["started"]))
	}
	if created > 0 {
		info["time"] = map[string]any{"created": created}
	}
	s.dispatchV1Event("message.updated", map[string]any{"sessionID": sid, "info": info})

	part := map[string]any{
		"id":        msgID + ":step-start",
		"messageID": msgID, "sessionID": sid, "type": "step-start",
	}
	s.dispatchV1Event("message.part.updated", map[string]any{"sessionID": sid, "part": part})
}

func (s *serverSession) handleV2StepEnded(data map[string]any) {
	sid := v2String(data, "sessionID")
	msgID := v2String(data, "assistantMessageID")
	if msgID == "" {
		return
	}
	part := map[string]any{
		"id":        msgID + ":finish",
		"messageID": msgID, "sessionID": sid,
		"type": "step-finish",
	}
	if reason := v2String(data, "finish"); reason != "" {
		part["reason"] = reason
	}
	if tokens := v2StepTokens(data["tokens"]); tokens != nil {
		part["tokens"] = tokens
	}
	if cost, ok := data["cost"]; ok && cost != nil {
		part["cost"] = cost
	}
	s.dispatchV1Event("message.part.updated", map[string]any{"sessionID": sid, "part": part})
}

func (s *serverSession) handleV2TextEnded(eventType string, data map[string]any) {
	sid := v2String(data, "sessionID")
	msgID := v2String(data, "assistantMessageID")
	text := v2String(data, "text")
	if msgID == "" || text == "" {
		return
	}
	partType := "text"
	if eventType == "session.reasoning.ended" {
		partType = "reasoning"
	}
	partID := fmt.Sprintf("%s:%s:%d", msgID, partType, v2Int(data["ordinal"]))
	part := map[string]any{
		"id": partID, "messageID": msgID, "sessionID": sid,
		"type": partType, "text": text,
	}
	s.dispatchV1Event("message.part.updated", map[string]any{"sessionID": sid, "part": part})
}

func (s *serverSession) handleV2ToolCalled(sid string, data map[string]any) {
	callID := v2String(data, "id")
	if callID == "" {
		return
	}
	state := s.rememberV2Tool(sid, callID, "", data["input"])
	if state.name == "" {
		state.name = "tool"
	}
	input := state.input
	if input == nil {
		input = map[string]any{}
	}
	s.dispatchV2ToolPart(sid, v2String(data, "assistantMessageID"), callID, state.name, map[string]any{
		"status": "running", "input": input,
	})
}

func (s *serverSession) handleV2ToolSuccess(sid string, data map[string]any) {
	callID := v2String(data, "id")
	if callID == "" {
		return
	}
	state := s.takeV2Tool(sid, callID)
	name, input := "tool", any(map[string]any{})
	if state != nil {
		if state.name != "" {
			name = state.name
		}
		if state.input != nil {
			input = state.input
		}
	}
	s.dispatchV2ToolPart(sid, v2String(data, "assistantMessageID"), callID, name, map[string]any{
		"status": "completed", "input": input, "output": v2ToolContentText(data["content"]),
	})
}

func (s *serverSession) handleV2ToolFailed(sid string, data map[string]any) {
	callID := v2String(data, "id")
	if callID == "" {
		return
	}
	state := s.takeV2Tool(sid, callID)
	name, input := "tool", any(map[string]any{})
	if state != nil {
		if state.name != "" {
			name = state.name
		}
		if state.input != nil {
			input = state.input
		}
	}
	errMsg := v2StructuredErrorMessage(data["error"])
	if errMsg == "" {
		errMsg = "tool failed"
	}
	s.dispatchV2ToolPart(sid, v2String(data, "assistantMessageID"), callID, name, map[string]any{
		"status": "error", "input": input, "error": errMsg,
	})
}

func (s *serverSession) dispatchV2ToolPart(sid, assistantMessageID, callID, name string, state map[string]any) {
	part := map[string]any{
		"id": callID, "callID": callID,
		"messageID": assistantMessageID, "sessionID": sid,
		"type": "tool", "tool": name, "state": state,
	}
	s.dispatchV1Event("message.part.updated", map[string]any{"sessionID": sid, "part": part})
}

type v2ToolState struct {
	name  string
	input any
}

func v2ToolKey(sessionID, callID string) string {
	return sessionID + "\x00" + callID
}

func (s *serverSession) rememberV2Tool(sessionID, callID, name string, input any) *v2ToolState {
	if callID == "" {
		return &v2ToolState{}
	}
	s.v2Mu.Lock()
	defer s.v2Mu.Unlock()
	if s.v2Tools == nil {
		s.v2Tools = map[string]*v2ToolState{}
	}
	key := v2ToolKey(sessionID, callID)
	state := s.v2Tools[key]
	if state == nil {
		state = &v2ToolState{}
		s.v2Tools[key] = state
	}
	if name != "" {
		state.name = name
	}
	if input != nil {
		state.input = input
	}
	return state
}

func (s *serverSession) takeV2Tool(sessionID, callID string) *v2ToolState {
	s.v2Mu.Lock()
	defer s.v2Mu.Unlock()
	key := v2ToolKey(sessionID, callID)
	state := s.v2Tools[key]
	delete(s.v2Tools, key)
	return state
}

const questionCancelledFeedback = "This non-interactive run cannot ask the user questions, so the question was cancelled. Continue without an answer; make reasonable assumptions and state them."

func (s *serverSession) handleV2FormCreated(evt v2EventEnvelope) {
	form, _ := evt.Data["form"].(map[string]any)
	if form == nil {
		return
	}
	sid := v2String(form, "sessionID")
	formID := v2String(form, "id")
	if sid == "" || formID == "" {
		return
	}
	if sid == "global" {
		slog.Warn("opencode server session: ignoring global form", "form", formID, "title", v2String(form, "title"))
		return
	}
	if !s.matchesSession(sid) && !s.isChildSession(sid) {
		return
	}
	srv := s.liveServer()
	if srv == nil {
		return
	}
	metadata, _ := form["metadata"].(map[string]any)
	question := v2String(metadata, "kind") == "question"
	path := "/api/session/" + url.PathEscape(sid) + "/form/" + url.PathEscape(formID)
	if question {
		query := url.Values{}
		query.Set("message", questionCancelledFeedback)
		path += "?" + query.Encode()
	}
	ctx, cancel := context.WithTimeout(s.inner.ctx, 10*time.Second)
	defer cancel()
	status, body, err := srv.raw(ctx, http.MethodDelete, path, nil)
	if err != nil {
		slog.Warn("opencode server session: cancel form failed",
			"session", sid, "form", formID, "error", err)
		s.failV2FormTurn(srv, sid, "Failed to cancel a request for input this run cannot answer: "+err.Error())
		return
	}
	if status < 200 || status >= 300 {
		if status == http.StatusNotFound || status == http.StatusConflict {
			// Already settled forms are fine: the answer/failure is on its way.
			// A non-question form is still a failure for this non-interactive run.
			if !question {
				s.cancelUnsupportedV2Form(sid, formID, v2String(form, "title"))
			}
			return
		}
		slog.Warn("opencode server session: cancel form rejected",
			"session", sid, "form", formID, "status", status, "body", truncate(strings.TrimSpace(string(body)), 200))
		s.failV2FormTurn(srv, sid, fmt.Sprintf("Failed to cancel a request for input this run cannot answer (HTTP %d): %s",
			status, strings.TrimSpace(string(body))))
		return
	}
	if !question {
		s.cancelUnsupportedV2Form(sid, formID, v2String(form, "title"))
	}
}

// cancelUnsupportedV2Form marks a non-question input request as fatal for this
// run. The form is cancelled so the server does not wait for an answer; the
// execution then fails on its own and the error is already reported.
func (s *serverSession) cancelUnsupportedV2Form(sid, formID, title string) {
	msg := "Cancelled a request for input this run cannot answer: " + title
	slog.Warn("opencode server session: cancelled non-question form", "session", sid, "form", formID)
	s.reportV2TurnError(sid, msg)
}

// failV2FormTurn reports that a form could not be cancelled and interrupts the
// execution, which would otherwise wait forever for an answer.
func (s *serverSession) failV2FormTurn(srv *opencodeServer, sid, msg string) {
	s.reportV2TurnError(sid, msg)
	s.abortedTurn.Store(true)
	s.inner.expectingContinue.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.abortSessionV2(ctx, sid); err != nil {
		slog.Warn("opencode server session: abort after form cancellation failure failed", "session", sid, "error", err)
	}
}

func (s *serverSession) reportV2TurnError(sid, msg string) {
	if !s.v2ErrorReported.CompareAndSwap(false, true) {
		slog.Debug("opencode server session: duplicate v2 failure ignored", "session", sid)
		return
	}
	s.emitError(errors.New(msg))
}

func (s *serverSession) rememberPermission(requestID, sessionID string) {
	if requestID == "" || sessionID == "" {
		return
	}
	s.permMu.Lock()
	if s.permSessions == nil {
		s.permSessions = map[string]string{}
	}
	s.permSessions[requestID] = sessionID
	s.permMu.Unlock()
}

func (s *serverSession) forgetPermission(requestID string) {
	if requestID == "" {
		return
	}
	s.permMu.Lock()
	delete(s.permSessions, requestID)
	s.permMu.Unlock()
}

func (s *serverSession) permissionSession(requestID string) string {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	return s.permSessions[requestID]
}

func (s *serverSession) replyPermissionOn(srv *opencodeServer, requestID, reply string) error {
	if srv == nil {
		return errNoLiveServer
	}
	var err error
	proto, protoErr := srv.protocol(s.inner.ctx)
	if protoErr != nil {
		return protoErr
	}
	if proto == opencodeProtoV2 {
		sid := s.permissionSession(requestID)
		if sid == "" {
			sid = s.CurrentSessionID()
		}
		err = srv.replyPermissionV2(s.inner.ctx, sid, requestID, reply)
	} else {
		err = srv.replyPermission(s.inner.ctx, requestID, reply)
	}
	if err == nil {
		s.forgetPermission(requestID)
	}
	return err
}
