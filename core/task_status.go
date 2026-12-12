package core

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TaskPhase describes execution of one accepted IM message. Delivery is
// tracked separately: completing an agent turn does not prove the reply reached
// the platform.
type TaskPhase string

const (
	TaskReceived        TaskPhase = "received"
	TaskRunning         TaskPhase = "running"
	TaskWaitingApproval TaskPhase = "waiting_approval"
	TaskCompleted       TaskPhase = "completed"
	TaskFailed          TaskPhase = "failed"
	TaskUnknown         TaskPhase = "unknown"
)

type TaskStatus struct {
	SessionKey string    `json:"session_key"`
	MessageID  string    `json:"message_id"`
	Phase      TaskPhase `json:"phase"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TaskStatusStore keeps a bounded, durable snapshot for status queries after
// a platform reconnect. It never stores message text or platform credentials.
type TaskStatusStore struct {
	mu      sync.Mutex
	path    string
	records []TaskStatus
	closed  bool
}

const maxTaskStatusRecords = 200

func taskStatusPath(sessionStorePath string) string {
	if sessionStorePath == "" {
		return ""
	}
	base := filepath.Base(sessionStorePath)
	ext := filepath.Ext(base)
	return filepath.Join(filepath.Dir(sessionStorePath), strings.TrimSuffix(base, ext)+"-task-status.json")
}

func NewTaskStatusStore(path string) *TaskStatusStore {
	s := &TaskStatusStore{path: path}
	if path == "" {
		return s
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	if err != nil {
		slog.Warn("task status: failed to read", "error", err)
		return s
	}
	if err := json.Unmarshal(data, &s.records); err != nil {
		slog.Warn("task status: failed to decode", "error", err)
		s.records = nil
	}
	if len(s.records) > maxTaskStatusRecords {
		s.records = append([]TaskStatus(nil), s.records[len(s.records)-maxTaskStatusRecords:]...)
	}
	// A daemon restart cannot prove that an in-flight agent process finished or
	// that its reply was delivered. Do not present a stale "running" status as
	// live work; a later recovery layer may reconcile this unknown outcome.
	changed := false
	for i := range s.records {
		if s.records[i].Phase != TaskCompleted && s.records[i].Phase != TaskFailed && s.records[i].Phase != TaskUnknown {
			s.records[i].Phase = TaskUnknown
			s.records[i].UpdatedAt = time.Now().UTC()
			changed = true
		}
	}
	if changed {
		s.saveLocked()
	}
	return s
}

func validTaskTransition(from, to TaskPhase) bool {
	switch from {
	case "":
		return to == TaskReceived
	case TaskReceived:
		return to == TaskRunning || to == TaskFailed
	case TaskRunning:
		return to == TaskWaitingApproval || to == TaskCompleted || to == TaskFailed
	case TaskWaitingApproval:
		return to == TaskRunning || to == TaskFailed
	default:
		return false
	}
}

// Transition is idempotent and refuses to reopen a completed or failed task.
// It returns false for an invalid or repeated transition.
func (s *TaskStatusStore) Transition(sessionKey, messageID string, phase TaskPhase) bool {
	if s == nil || sessionKey == "" || messageID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	for i := range s.records {
		r := s.records[i]
		if r.SessionKey != sessionKey || r.MessageID != messageID {
			continue
		}
		if !validTaskTransition(r.Phase, phase) {
			return false
		}
		r.Phase, r.UpdatedAt = phase, time.Now().UTC()
		s.records = append(s.records[:i], s.records[i+1:]...)
		s.records = append(s.records, r)
		s.saveLocked()
		return true
	}
	if phase != TaskReceived {
		return false
	}
	s.records = append(s.records, TaskStatus{SessionKey: sessionKey, MessageID: messageID, Phase: phase, UpdatedAt: time.Now().UTC()})
	if len(s.records) > maxTaskStatusRecords {
		s.records = append([]TaskStatus(nil), s.records[len(s.records)-maxTaskStatusRecords:]...)
	}
	s.saveLocked()
	return true
}

// Close waits for any in-flight snapshot write and prevents writes after
// Engine.Stop, including late agent events racing with test TempDir cleanup.
func (s *TaskStatusStore) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *TaskStatusStore) Get(sessionKey, messageID string) (TaskStatus, bool) {
	if s == nil {
		return TaskStatus{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.records) - 1; i >= 0; i-- {
		if s.records[i].SessionKey == sessionKey && s.records[i].MessageID == messageID {
			return s.records[i], true
		}
	}
	return TaskStatus{}, false
}

func (s *TaskStatusStore) saveLocked() {
	if s.path == "" {
		return
	}
	data, err := json.Marshal(s.records)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(s.path), 0o700)
	}
	if err == nil {
		err = AtomicWriteFile(s.path, data, 0o600)
	}
	if err != nil {
		slog.Warn("task status: failed to persist", "error", err)
	}
}
