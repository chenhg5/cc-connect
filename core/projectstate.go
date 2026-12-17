package core

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

type projectStateData struct {
	WorkDirOverride            string            `json:"work_dir_override,omitempty"`
	WorkspaceDirOverrides      map[string]string `json:"workspace_dir_overrides,omitempty"`
	WorkspaceModelOverrides    map[string]string `json:"workspace_model_overrides,omitempty"`
	WorkspaceModelProviders    map[string]string `json:"workspace_model_providers,omitempty"`
	WorkspaceProviderOverrides map[string]string `json:"workspace_provider_overrides,omitempty"`
}

// ProjectStateStore persists lightweight runtime state for one project.
type ProjectStateStore struct {
	mu        sync.RWMutex
	storePath string
	state     projectStateData
}

func NewProjectStateStore(path string) *ProjectStateStore {
	ps := &ProjectStateStore{storePath: path}
	if path != "" {
		ps.load()
	}
	return ps
}

func (ps *ProjectStateStore) WorkDirOverride() string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.state.WorkDirOverride
}

func (ps *ProjectStateStore) SetWorkDirOverride(dir string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.state.WorkDirOverride = dir
}

func (ps *ProjectStateStore) WorkspaceDirOverride(workspace string) string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.state.WorkspaceDirOverrides == nil {
		return ""
	}
	return ps.state.WorkspaceDirOverrides[workspace]
}

func (ps *ProjectStateStore) SetWorkspaceDirOverride(workspace, dir string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.state.WorkspaceDirOverrides == nil {
		ps.state.WorkspaceDirOverrides = make(map[string]string)
	}
	ps.state.WorkspaceDirOverrides[workspace] = dir
}

func (ps *ProjectStateStore) ClearWorkspaceDirOverride(workspace string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.state.WorkspaceDirOverrides == nil {
		return
	}
	delete(ps.state.WorkspaceDirOverrides, workspace)
	if len(ps.state.WorkspaceDirOverrides) == 0 {
		ps.state.WorkspaceDirOverrides = nil
	}
}

func (ps *ProjectStateStore) WorkspaceModelOverride(workspace string) string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.state.WorkspaceModelOverrides == nil {
		return ""
	}
	return ps.state.WorkspaceModelOverrides[workspace]
}

func (ps *ProjectStateStore) SetWorkspaceModelOverride(workspace, model string) {
	if model == "" {
		ps.ClearWorkspaceModelOverride(workspace)
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.state.WorkspaceModelOverrides == nil {
		ps.state.WorkspaceModelOverrides = make(map[string]string)
	}
	ps.state.WorkspaceModelOverrides[workspace] = model
}

func (ps *ProjectStateStore) ClearWorkspaceModelOverride(workspace string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	delete(ps.state.WorkspaceModelProviders, workspace)
	if len(ps.state.WorkspaceModelProviders) == 0 {
		ps.state.WorkspaceModelProviders = nil
	}
	if ps.state.WorkspaceModelOverrides == nil {
		return
	}
	delete(ps.state.WorkspaceModelOverrides, workspace)
	if len(ps.state.WorkspaceModelOverrides) == 0 {
		ps.state.WorkspaceModelOverrides = nil
	}
}

// WorkspaceModelProvider reports which provider a workspace's model was chosen for.
// It is empty for models stored before the provider was recorded — including every
// entry written by an earlier version — so callers that need to know whether a model
// belongs to the active provider have to fall back to the provider's own model list.
func (ps *ProjectStateStore) WorkspaceModelProvider(workspace string) string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.state.WorkspaceModelProviders == nil {
		return ""
	}
	return ps.state.WorkspaceModelProviders[workspace]
}

func (ps *ProjectStateStore) SetWorkspaceModelProvider(workspace, provider string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if provider == "" {
		delete(ps.state.WorkspaceModelProviders, workspace)
		if len(ps.state.WorkspaceModelProviders) == 0 {
			ps.state.WorkspaceModelProviders = nil
		}
		return
	}
	if ps.state.WorkspaceModelProviders == nil {
		ps.state.WorkspaceModelProviders = make(map[string]string)
	}
	ps.state.WorkspaceModelProviders[workspace] = provider
}

func (ps *ProjectStateStore) ClearWorkDirOverride() {
	ps.SetWorkDirOverride("")
}

func (ps *ProjectStateStore) Save() {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	ps.saveLocked()
}

func (ps *ProjectStateStore) saveLocked() {
	if ps.storePath == "" {
		return
	}

	data, err := json.MarshalIndent(ps.state, "", "  ")
	if err != nil {
		slog.Error("project_state: failed to marshal", "error", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(ps.storePath), 0o755); err != nil {
		slog.Error("project_state: failed to create dir", "path", ps.storePath, "error", err)
		return
	}
	if err := AtomicWriteFile(ps.storePath, data, 0o644); err != nil {
		slog.Error("project_state: failed to write", "path", ps.storePath, "error", err)
	}
}

func (ps *ProjectStateStore) load() {
	data, err := os.ReadFile(ps.storePath)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("project_state: failed to read", "path", ps.storePath, "error", err)
		}
		return
	}

	var state projectStateData
	if err := json.Unmarshal(data, &state); err != nil {
		slog.Error("project_state: failed to unmarshal", "path", ps.storePath, "error", err)
		return
	}
	ps.state = state
}

// WorkspaceProviderOverride returns the provider chosen for a workspace (the
// workspace-level counterpart of the session's active provider). A workspace
// chat's /providergoto records its choice here, so every chat bound to that workspace
// follows it — the same granularity the native /model command uses for models.
func (ps *ProjectStateStore) WorkspaceProviderOverride(workspace string) string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.state.WorkspaceProviderOverrides == nil {
		return ""
	}
	return ps.state.WorkspaceProviderOverrides[workspace]
}

func (ps *ProjectStateStore) SetWorkspaceProviderOverride(workspace, provider string) {
	if provider == "" {
		ps.ClearWorkspaceProviderOverride(workspace)
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.state.WorkspaceProviderOverrides == nil {
		ps.state.WorkspaceProviderOverrides = make(map[string]string)
	}
	ps.state.WorkspaceProviderOverrides[workspace] = provider
}

func (ps *ProjectStateStore) ClearWorkspaceProviderOverride(workspace string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.state.WorkspaceProviderOverrides == nil {
		return
	}
	delete(ps.state.WorkspaceProviderOverrides, workspace)
	if len(ps.state.WorkspaceProviderOverrides) == 0 {
		ps.state.WorkspaceProviderOverrides = nil
	}
}
