package codex

import (
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const appServerCompactRequestTimeout = 10 * time.Second

// App Server acknowledges the request without a turn ID. Track the next turn
// on this idle thread and require its compaction item and terminal status.
type appServerCompaction struct {
	threadID string
	turnID   string
	itemDone bool
	outcome  chan error
}

func (a *Agent) SupportsNativeContextCompaction() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.backend == "app_server"
}

func (s *appServerSession) StartContextCompaction(threadID string) (<-chan error, error) {
	if threadID == "" || threadID != s.CurrentSessionID() {
		return nil, core.ErrContextCompactionFailed
	}
	if s.GoalActive() {
		return nil, core.ErrContextCompactionBusy
	}

	s.stateMu.Lock()
	if !s.alive.Load() {
		s.stateMu.Unlock()
		return nil, core.ErrContextCompactionFailed
	}
	if s.currentTurn != "" || s.turnStarting || s.compaction != nil {
		s.stateMu.Unlock()
		return nil, core.ErrContextCompactionBusy
	}
	op := &appServerCompaction{threadID: threadID, outcome: make(chan error, 1)}
	s.compaction = op
	s.stateMu.Unlock()

	var response struct{}
	err := s.requestWithTimeout("thread/compact/start", map[string]string{"threadId": threadID}, &response, appServerCompactRequestTimeout)
	if err == nil {
		return op.outcome, nil
	}

	var rpcErr *rpcError
	s.stateMu.Lock()
	// A server rejection before a turn starts is definitive. Transport
	// teardown also rejects pending requests, with a synthetic zero code.
	if errors.As(err, &rpcErr) && rpcErr.Code != 0 && s.compaction == op && op.turnID == "" {
		s.compaction = nil
		s.stateMu.Unlock()
		if rpcErr.Code == -32601 {
			return nil, core.ErrContextCompactionUnsupported
		}
		slog.Debug("codex app-server rejected compaction", "rpc_code", rpcErr.Code)
		return nil, core.ErrContextCompactionFailed
	}
	s.stateMu.Unlock()

	// A lost ACK cannot prove whether Codex started. Retire the process
	// before the bridge can resume this thread or send another turn.
	s.abortTransport()
	return nil, core.ErrContextCompactionUnknown
}

// handleContextCompactionNotification owns the turn lifecycle while a manual
// compaction is reserved. Only this operation's terminal is sent to its caller.
func (s *appServerSession) handleContextCompactionNotification(method string, raw json.RawMessage) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	op := s.compaction
	if op == nil {
		return false
	}

	switch method {
	case "turn/started", "turn/completed":
		var n turnNotification
		if json.Unmarshal(raw, &n) != nil || n.ThreadID != op.threadID || n.Turn.ID == "" {
			return true
		}
		if method == "turn/started" {
			if op.turnID == "" {
				op.turnID = n.Turn.ID
				s.currentTurn = n.Turn.ID
				s.storeContextUsage(nil)
			}
		} else if n.Turn.ID == op.turnID {
			switch {
			case n.Turn.Error != nil || n.Turn.Status == "failed" || n.Turn.Status == "interrupted":
				s.finishContextCompaction(core.ErrContextCompactionFailed)
			case n.Turn.Status == "completed" && op.itemDone:
				s.finishContextCompaction(nil)
			default:
				s.finishContextCompaction(core.ErrContextCompactionUnknown)
			}
		}
	case "item/completed":
		var n itemNotification
		if json.Unmarshal(raw, &n) == nil && n.ThreadID == op.threadID &&
			op.turnID != "" && n.TurnID == op.turnID && n.Item["type"] == "contextCompaction" {
			op.itemDone = true
		}
	case "thread/tokenUsage/updated":
		var n appServerThreadTokenUsageNotification
		if json.Unmarshal(raw, &n) == nil && n.ThreadID == op.threadID && op.turnID != "" && n.TurnID == op.turnID {
			s.storeContextUsage(mapAppServerTokenUsage(n))
		}
	case "item/started", "item/agentMessage/delta", "error":
		// Compacting has no user-visible model output. The scoped turn
		// terminal, or transport teardown, determines the outcome.
	default:
		return false
	}
	return true
}

// finishContextCompaction is called with stateMu held. The single buffered
// outcome can precede the RPC response without blocking the protocol reader.
func (s *appServerSession) finishContextCompaction(err error) {
	op := s.compaction
	s.compaction = nil
	s.currentTurn = ""
	s.pendingMsgs = s.pendingMsgs[:0]
	s.turnRevision++
	op.outcome <- err
}
