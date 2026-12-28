package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// steerWriter answers every turn/steer request on behalf of the harness. A test
// sets replyTurn to choose which turn the harness reports, or replyError to make
// it refuse the request.
type steerWriter struct {
	s          *appServerSession
	replyTurn  string
	replyError *rpcError
	request    struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
}

func (w *steerWriter) Write(p []byte) (int, error) {
	if err := json.Unmarshal(p, &w.request); err != nil {
		return 0, err
	}
	envelope := rpcResponseEnvelope{ID: w.request.ID}
	if w.replyError != nil {
		envelope.Error = w.replyError
	} else {
		result, err := json.Marshal(map[string]string{"turnId": w.replyTurn})
		if err != nil {
			return 0, err
		}
		envelope.Result = result
	}
	w.s.handleResponse(envelope)
	return len(p), nil
}
func (*steerWriter) Close() error { return nil }

func newBusySteerSession(turn string) *appServerSession {
	s := &appServerSession{ctx: context.Background(), currentTurn: turn, pending: make(map[int64]chan rpcResponseEnvelope)}
	s.alive.Store(true)
	s.threadID.Store("parent")
	return s
}

func TestAppServerSession_SupportsBusySteer(t *testing.T) {
	if !newBusySteerSession("active").SupportsBusySteer() {
		t.Fatal("SupportsBusySteer() = false, want true: app-server has turn/steer")
	}
}

func TestAppServerSession_SendBusySteerJoinsRunningTurn(t *testing.T) {
	s := newBusySteerSession("active")
	w := &steerWriter{s: s, replyTurn: "active"}
	s.stdin = w

	result, err := s.SendBusySteer(context.Background(), "/ps", "msg-1", nil, nil)
	if err != nil {
		t.Fatalf("SendBusySteer() error = %v", err)
	}
	if result.Disposition != core.SteerQueued {
		t.Fatalf("result = %#v, want the input queued into the running turn", result)
	}
	if w.request.Method != "turn/steer" || w.request.Params["threadId"] != "parent" || w.request.Params["expectedTurnId"] != "active" {
		t.Fatalf("request = %#v", w.request)
	}
	if input := w.request.Params["input"].([]any)[0].(map[string]any); input["text"] != "/ps" {
		t.Fatalf("input = %#v", input)
	}
}

func TestAppServerSession_SendBusySteerSavesAttachments(t *testing.T) {
	s := newBusySteerSession("active")
	s.workDir = t.TempDir()
	w := &steerWriter{s: s, replyTurn: "active"}
	s.stdin = w

	files := []core.FileAttachment{{MimeType: "text/plain", FileName: "notes.txt", Data: []byte("hello")}}
	if _, err := s.SendBusySteer(context.Background(), "read this", "msg-files", nil, files); err != nil {
		t.Fatalf("SendBusySteer() error = %v", err)
	}
	input := w.request.Params["input"].([]any)[0].(map[string]any)
	text, _ := input["text"].(string)
	if !strings.Contains(text, "notes.txt") {
		t.Fatalf("steered text = %q, want the saved attachment path referenced", text)
	}
}

func TestAppServerSession_SendBusySteerUsesCustomAttachmentDir(t *testing.T) {
	s := newBusySteerSession("active")
	s.workDir = t.TempDir()
	s.attachmentDir = filepath.Join(t.TempDir(), "steer-attachments")
	w := &steerWriter{s: s, replyTurn: "active"}
	s.stdin = w

	files := []core.FileAttachment{{MimeType: "text/plain", FileName: "notes.txt", Data: []byte("hello")}}
	if _, err := s.SendBusySteer(context.Background(), "read this", "msg-files", nil, files); err != nil {
		t.Fatalf("SendBusySteer() error = %v", err)
	}
	wantPath := filepath.Join(s.attachmentDir, "msg-files", "notes.txt")
	input := w.request.Params["input"].([]any)[0].(map[string]any)
	text, _ := input["text"].(string)
	if !strings.Contains(text, wantPath) {
		t.Fatalf("steered text = %q, want attachment path %q", text, wantPath)
	}
	if _, err := os.Stat(filepath.Join(s.workDir, ".cc-connect")); !os.IsNotExist(err) {
		t.Fatalf("workDir/.cc-connect must not be created when attachment_dir is configured, err=%v", err)
	}
}

func TestAppServerSession_SendBusySteerMismatchedTurnIsUnconfirmed(t *testing.T) {
	s := newBusySteerSession("active")
	s.stdin = &steerWriter{s: s, replyTurn: "next"}

	result, err := s.SendBusySteer(context.Background(), "/ps", "msg-2", nil, nil)
	if err == nil {
		t.Fatal("SendBusySteer() error = nil, want an error: the acknowledgement covers another turn")
	}
	var notAccepted *core.SteerNotAcceptedError
	if errors.As(err, &notAccepted) {
		t.Fatalf("error = %v, want an unconfirmed delivery rather than a replayable rejection", err)
	}
	if result.Disposition != core.SteerUnconfirmed {
		t.Fatalf("result = %#v, want unconfirmed", result)
	}
}

func TestAppServerSession_SendBusySteerWithoutTurnAllowsQueueFallback(t *testing.T) {
	s := newBusySteerSession("")
	s.stdin = &steerWriter{s: s, replyTurn: "active"}

	_, err := s.SendBusySteer(context.Background(), "/ps", "msg-3", nil, nil)
	var notAccepted *core.SteerNotAcceptedError
	if !errors.As(err, &notAccepted) {
		t.Fatalf("SendBusySteer() error = %v, want SteerNotAcceptedError so the engine queues it", err)
	}
}

func TestAppServerSession_SendBusySteerCancelledContextIsNotAccepted(t *testing.T) {
	s := newBusySteerSession("active")
	s.stdin = &steerWriter{s: s, replyTurn: "active"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := s.SendBusySteer(ctx, "/ps", "msg-4", nil, nil)
	var notAccepted *core.SteerNotAcceptedError
	if !errors.As(err, &notAccepted) {
		t.Fatalf("SendBusySteer() error = %v, want SteerNotAcceptedError", err)
	}
}

func TestAppServerSession_SendBusySteerClosedSessionIsNotAccepted(t *testing.T) {
	s := newBusySteerSession("active")
	s.alive.Store(false)
	s.stdin = &steerWriter{s: s, replyTurn: "active"}

	_, err := s.SendBusySteer(context.Background(), "/ps", "msg-5", nil, nil)
	var notAccepted *core.SteerNotAcceptedError
	if !errors.As(err, &notAccepted) {
		t.Fatalf("SendBusySteer() error = %v, want SteerNotAcceptedError", err)
	}
}

// A JSON-RPC error means the harness read the request and refused it, so the
// input never joined the turn and the engine may queue it. A stale turn id is
// also cleared on the way out, so the queued fallback starts a fresh turn
// instead of failing on the same id again.
func TestAppServerSession_SendBusySteerHarnessRefusalAllowsQueueFallback(t *testing.T) {
	s := newBusySteerSession("active")
	s.stdin = &steerWriter{s: s, replyError: &rpcError{Code: -32602, Message: "no active turn for expectedTurnId"}}

	_, err := s.SendBusySteer(context.Background(), "/ps", "msg-6", nil, nil)
	var notAccepted *core.SteerNotAcceptedError
	if !errors.As(err, &notAccepted) {
		t.Fatalf("SendBusySteer() error = %v, want SteerNotAcceptedError so the engine queues it", err)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.currentTurn != "" {
		t.Fatalf("currentTurn = %q, want the stale turn cleared", s.currentTurn)
	}
}

// rejectPending answers in-flight requests with a codeless rpcError when the
// session goes away. That says nothing about whether the write landed first, so
// it must not be reported as a definite rejection.
func TestAppServerSession_SendBusySteerSessionTeardownIsUnconfirmed(t *testing.T) {
	s := newBusySteerSession("active")
	s.stdin = &steerWriter{s: s, replyError: &rpcError{Message: "codex app-server exited"}}

	result, err := s.SendBusySteer(context.Background(), "/ps", "msg-7", nil, nil)
	if err == nil {
		t.Fatal("SendBusySteer() error = nil, want an error")
	}
	var notAccepted *core.SteerNotAcceptedError
	if errors.As(err, &notAccepted) {
		t.Fatalf("error = %v, want an unconfirmed delivery: the input may already have been written", err)
	}
	if result.Disposition != core.SteerUnconfirmed {
		t.Fatalf("result = %#v, want unconfirmed", result)
	}
}

func TestCodexSession_SpawnsProcessPerTurn(t *testing.T) {
	if !(&codexSession{}).SpawnsProcessPerTurn() {
		t.Fatal("SpawnsProcessPerTurn() = false: exec mode starts one codex process per turn")
	}
}
