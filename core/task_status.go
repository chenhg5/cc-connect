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

// TaskDelivery is the result of the final user-facing platform send, not the
// agent's execution result. Unknown includes an API response that may have
// reached the chat and an interrupted send after daemon restart.
type TaskDelivery string

const (
	TaskReceived          TaskPhase    = "received"
	TaskRunning           TaskPhase    = "running"
	TaskWaitingApproval   TaskPhase    = "waiting_approval"
	TaskCompleted         TaskPhase    = "completed"
	TaskFailed            TaskPhase    = "failed"
	TaskUnknown           TaskPhase    = "unknown"
	DeliveryPending       TaskDelivery = "pending"
	DeliveryDelivered     TaskDelivery = "delivered"
	DeliveryFailed        TaskDelivery = "failed"
	DeliveryUnknown       TaskDelivery = "unknown"
	DeliveryNotApplicable TaskDelivery = "not_applicable"
)

type TaskStatus struct {
	SessionKey string       `json:"session_key"`
	MessageID  string       `json:"message_id"`
	ActorID    string       `json:"actor_id,omitempty"`
	Phase      TaskPhase    `json:"phase"`
	Delivery   TaskDelivery `json:"delivery,omitempty"`
	UpdatedAt  time.Time    `json:"updated_at"`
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
		if s.records[i].Delivery == DeliveryPending || s.records[i].Delivery == "" {
			s.records[i].Delivery = DeliveryUnknown
			changed = true
		}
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
	return s.transition(sessionKey, messageID, "", phase)
}

// TransitionForActor binds a newly received task to its authenticated sender.
// Later internal phase transitions preserve that binding.
func (s *TaskStatusStore) TransitionForActor(sessionKey, messageID, actorID string, phase TaskPhase) bool {
	return s.transition(sessionKey, messageID, actorID, phase)
}

func (s *TaskStatusStore) transition(sessionKey, messageID, actorID string, phase TaskPhase) bool {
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
	s.records = append(s.records, TaskStatus{SessionKey: sessionKey, MessageID: messageID, ActorID: actorID, Phase: phase, Delivery: DeliveryPending, UpdatedAt: time.Now().UTC()})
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

// LatestForActor returns only records owned by the current caller. Legacy
// records without an actor are omitted because shared chats cannot prove who
// owns them.
func (s *TaskStatusStore) LatestForActor(sessionKey, actorID string) (TaskStatus, bool) {
	if s == nil || sessionKey == "" || actorID == "" {
		return TaskStatus{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.records) - 1; i >= 0; i-- {
		r := s.records[i]
		if r.SessionKey == sessionKey && r.ActorID == actorID {
			return r, true
		}
	}
	return TaskStatus{}, false
}

func (e *Engine) latestTaskStatusLine(sessionKey, actorID string) string {
	status, ok := e.taskStatuses.LatestForActor(sessionKey, actorID)
	if !ok {
		return ""
	}
	phaseKey := MsgTaskUnknown
	switch status.Phase {
	case TaskReceived:
		phaseKey = MsgTaskReceived
	case TaskRunning:
		phaseKey = MsgTaskRunning
	case TaskWaitingApproval:
		phaseKey = MsgTaskWaitingApproval
	case TaskCompleted:
		phaseKey = MsgTaskCompleted
	case TaskFailed:
		phaseKey = MsgTaskFailed
	}
	deliveryKey := MsgDeliveryUnknown
	switch status.Delivery {
	case DeliveryPending:
		deliveryKey = MsgDeliveryPending
	case DeliveryDelivered:
		deliveryKey = MsgDeliveryDelivered
	case DeliveryFailed:
		deliveryKey = MsgDeliveryFailed
	case DeliveryNotApplicable:
		deliveryKey = MsgDeliveryNotApplicable
	}
	return e.i18n.Tf(MsgStatusTaskOutcome, status.MessageID, e.i18n.T(phaseKey), e.i18n.T(deliveryKey))
}

// MarkDelivery records an API outcome once, independently from task phase.
// A failed disk write leaves the in-memory record pending so /status cannot
// claim a durable delivery receipt that restart would forget.
func (s *TaskStatusStore) MarkDelivery(sessionKey, messageID string, delivery TaskDelivery) error {
	if s == nil || sessionKey == "" || messageID == "" {
		return nil
	}
	switch delivery {
	case DeliveryDelivered, DeliveryFailed, DeliveryUnknown, DeliveryNotApplicable:
	default:
		return errors.New("invalid task delivery outcome")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("task status store closed")
	}
	for i := range s.records {
		r := &s.records[i]
		if r.SessionKey != sessionKey || r.MessageID != messageID {
			continue
		}
		if r.Delivery != DeliveryPending && r.Delivery != "" {
			return nil
		}
		old := *r
		r.Delivery = delivery
		r.UpdatedAt = time.Now().UTC()
		if err := s.persistLocked(); err != nil {
			*r = old
			return err
		}
		return nil
	}
	return errors.New("task not found for delivery outcome")
}

func (s *TaskStatusStore) saveLocked() {
	if err := s.persistLocked(); err != nil {
		slog.Warn("task status: failed to persist", "error", err)
	}
}

func (s *TaskStatusStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.Marshal(s.records)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(s.path), 0o700)
	}
	if err == nil {
		err = AtomicWriteFile(s.path, data, 0o600)
	}
	return err
}
