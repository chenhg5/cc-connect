package codex

import (
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAppServerCompactionKeepsThreadForNextTurn(t *testing.T) {
	s, stdin := newSendTestSession(t, "")
	reply, outcome, err := beginTestCompaction(t, s, stdin, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Method != "thread/compact/start" || len(reply.Params) != 1 || reply.Params["threadId"] != s.CurrentSessionID() {
		t.Fatalf("unexpected compaction request: %+v", reply)
	}
	if err := s.Send("follow-up", "", nil, nil); err == nil {
		t.Fatal("a prompt was accepted before compaction finished")
	}
	if err := s.CancelTurn(); !errors.Is(err, core.ErrContextCompactionUnknown) {
		t.Fatalf("cancel must require confirmed process teardown: %v", err)
	}
	s.handleNotification("turn/started", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"compact-turn"}}`))
	s.handleNotification("item/completed", json.RawMessage(`{"threadId":"other-thread","turnId":"compact-turn","item":{"type":"contextCompaction"}}`))
	s.handleNotification("item/completed", json.RawMessage(`{"threadId":"thread-1","turnId":"other-turn","item":{"type":"contextCompaction"}}`))
	s.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"other-turn","status":"completed"}}`))
	s.handleNotification("turn/completed", json.RawMessage(`{"threadId":"other-thread","turn":{"id":"compact-turn","status":"completed"}}`))
	select {
	case err := <-outcome:
		t.Fatalf("unrelated terminal completed compaction: %v", err)
	default:
	}
	s.handleNotification("item/completed", json.RawMessage(`{"threadId":"thread-1","turnId":"compact-turn","item":{"type":"contextCompaction"}}`))
	s.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"compact-turn","status":"completed"}}`))
	waitCompactionOutcome(t, outcome, nil)

	stdin.mu.Lock()
	stdin.buf.Reset()
	stdin.mu.Unlock()
	next, err := sendAndRespond(t, s, stdin, "follow-up", map[string]any{"turn": map[string]string{"id": "next-turn"}})
	if err != nil || next.Method != "turn/start" || next.Params["threadId"] != reply.Params["threadId"] {
		t.Fatalf("follow-up did not start on the compacted thread: request=%+v, error=%v", next, err)
	}
}

func TestAppServerCompactionTerminalBeforeAck(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     string
		completion string
		want       error
	}{
		{"success", "completed", "thread-1", nil},
		{"failure", "failed", "thread-1", core.ErrContextCompactionFailed},
		{"interrupted", "interrupted", "thread-1", core.ErrContextCompactionFailed},
		{"foreign item", "completed", "other-thread", core.ErrContextCompactionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stdin := newSendTestSession(t, "")
			_, outcome, err := beginTestCompaction(t, s, stdin, func(req clientRequestProbe) *rpcError {
				s.handleNotification("turn/started", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"compact-turn"}}`))
				item, _ := json.Marshal(map[string]any{"threadId": tc.completion, "turnId": "compact-turn", "item": map[string]string{"type": "contextCompaction"}})
				s.handleNotification("item/completed", item)
				terminal, _ := json.Marshal(map[string]any{"threadId": "thread-1", "turn": map[string]string{"id": "compact-turn", "status": tc.status}})
				s.handleNotification("turn/completed", terminal)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			waitCompactionOutcome(t, outcome, tc.want)
		})
	}
}

func TestAppServerCompactionReportsUnsupportedAndTransportLoss(t *testing.T) {
	t.Run("method unavailable", func(t *testing.T) {
		s, stdin := newSendTestSession(t, "")
		_, _, err := beginTestCompaction(t, s, stdin, func(clientRequestProbe) *rpcError {
			return &rpcError{Code: -32601, Message: "method unavailable"}
		})
		if !errors.Is(err, core.ErrContextCompactionUnsupported) || !s.Alive() {
			t.Fatalf("unsupported result = %v, alive = %v", err, s.Alive())
		}
	})
	t.Run("EOF after ACK", func(t *testing.T) {
		s, stdin := newSendTestSession(t, "")
		_, outcome, err := beginTestCompaction(t, s, stdin, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.finishTransport(io.EOF)
		waitCompactionOutcome(t, outcome, core.ErrContextCompactionUnknown)
	})
	t.Run("EOF before ACK", func(t *testing.T) {
		s, stdin := newSendTestSession(t, "")
		_, _, err := beginTestCompaction(t, s, stdin, func(clientRequestProbe) *rpcError {
			s.finishTransport(io.EOF)
			return nil
		})
		if !errors.Is(err, core.ErrContextCompactionUnknown) || s.Alive() {
			t.Fatalf("EOF result = %v, alive = %v", err, s.Alive())
		}
	})
}

func TestAppServerCompactionRejectsActiveTurn(t *testing.T) {
	s, stdin := newSendTestSession(t, "running-turn")
	_, err := s.StartContextCompaction(s.CurrentSessionID())
	if !errors.Is(err, core.ErrContextCompactionBusy) || stdin.String() != "" {
		t.Fatalf("active thread received a request: %v, %q", err, stdin.String())
	}
}

func beginTestCompaction(t *testing.T, s *appServerSession, stdin *lockedWriteCloser, beforeAck func(clientRequestProbe) *rpcError) (clientRequestProbe, <-chan error, error) {
	t.Helper()
	type startResult struct {
		outcome <-chan error
		err     error
	}
	started := make(chan startResult, 1)
	go func() {
		outcome, err := s.StartContextCompaction(s.CurrentSessionID())
		started <- startResult{outcome, err}
	}()
	req := waitForClientRequest(t, stdin)
	ack := rpcResponseEnvelope{ID: req.ID, Result: json.RawMessage(`{}`)}
	if beforeAck != nil {
		ack.Error = beforeAck(req)
	}
	s.handleResponse(ack)
	select {
	case result := <-started:
		return req, result.outcome, result.err
	case <-time.After(time.Second):
		t.Fatal("start did not return after RPC response")
		return req, nil, nil
	}
}

func waitCompactionOutcome(t *testing.T, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("compaction outcome = %v, want %v", err, want)
		}
	case <-time.After(time.Second):
		t.Fatal("no terminal compaction outcome")
	}
}
