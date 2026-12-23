package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const modelUpdateBodyLimit = 16 << 10

// ModelUpdateRequest is the JSON body for POST /model.
type ModelUpdateRequest struct {
	Project       string  `json:"project,omitempty"`
	SessionKey    string  `json:"session_key,omitempty"`
	Model         *string `json:"model,omitempty"`
	Effort        *string `json:"effort,omitempty"`
	ContextWindow *int    `json:"context_window,omitempty"`
	ModelVersion  int64   `json:"model_version,omitempty"`
}

func (s *APIServer) resolveModelEngine(project string) (*Engine, int, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if project != "" {
		if engine, ok := s.engines[project]; ok {
			return engine, http.StatusOK, ""
		}
		return nil, http.StatusNotFound, fmt.Sprintf("project %q not found", project)
	}
	if len(s.engines) == 1 {
		for _, engine := range s.engines {
			return engine, http.StatusOK, ""
		}
	}
	if len(s.engines) == 0 {
		return nil, http.StatusNotFound, "no engines registered"
	}
	return nil, http.StatusBadRequest, "project is required (multiple projects configured)"
}

// handleModel serves POST /model: updates the runtime model, reasoning effort,
// and/or context window on the target engine (or on one session when
// session_key is provided), persists the selection, and arranges for warm or
// busy sessions to pick up the new configuration on their next turn without
// interrupting an in-flight turn.
func (s *APIServer) handleModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		apiJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req ModelUpdateRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, modelUpdateBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if req.Model == nil && req.Effort == nil && req.ContextWindow == nil {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "model, effort, or context_window is required"})
		return
	}
	if req.ContextWindow != nil && *req.ContextWindow < 0 {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "context_window cannot be negative"})
		return
	}
	if req.ModelVersion < 0 {
		apiJSON(w, http.StatusBadRequest, map[string]string{"error": "model_version cannot be negative"})
		return
	}

	engine, status, msg := s.resolveModelEngine(strings.TrimSpace(req.Project))
	if engine == nil {
		apiJSON(w, status, map[string]string{"error": msg})
		return
	}

	if sessionKey := strings.TrimSpace(req.SessionKey); sessionKey != "" {
		appliedModel, appliedEffort, deferred, err := engine.SetSessionModelConfigVersioned(sessionKey, req.Model, req.Effort, req.ContextWindow, req.ModelVersion)
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, ErrInvalidModelUpdate) {
				code = http.StatusBadRequest
			}
			apiJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		apiJSON(w, http.StatusOK, map[string]any{
			"model":    appliedModel,
			"effort":   appliedEffort,
			"deferred": deferred,
		})
		return
	}

	appliedModel, appliedEffort, err := engine.SetRuntimeModelConfig(req.Model, req.Effort, req.ContextWindow)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrInvalidModelUpdate) {
			code = http.StatusBadRequest
		}
		apiJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	apiJSON(w, http.StatusOK, map[string]string{
		"model":  appliedModel,
		"effort": appliedEffort,
	})
}
