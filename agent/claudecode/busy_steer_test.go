package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Record sequences below were captured from Claude Code 2.1.354.
func TestSteeredStates(t *testing.T) {
	base := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	op := func(sec float64, operation, content string) string {
		ts := base.Add(time.Duration(sec * float64(time.Second))).Format("2006-01-02T15:04:05.000Z")
		if content != "" {
			content = fmt.Sprintf(`,"content":%q`, content)
		}
		return fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q%s}`+"\n", operation, ts, content)
	}
	first := op(0, "enqueue", "hello") + op(0, "dequeue", "")
	since, result := base.Add(3*time.Second), base.Add(10*time.Second)
	two := []*steeredInput{{text: "b"}, {text: "c"}}
	image := []*steeredInput{{text: "b", attachments: true}}
	for _, tc := range []struct {
		name string
		log  string
		sent []*steeredInput
		want []steeredState
	}{
		{"read by the turn", first + op(3, "enqueue", "b") + op(4, "enqueue", "c") + op(8, "remove", "b") + op(8, "remove", "c"), two, []steeredState{steeredRead, steeredRead}},
		{"opens the next turn", first + op(3, "enqueue", "b") + op(4, "enqueue", "c") + op(10, "dequeue", "") + op(10, "dequeue", ""), two, []steeredState{steeredStarted, steeredStarted}},
		{"one read, one late", first + op(3, "enqueue", "b") + op(5, "remove", "b") + op(9, "enqueue", "c") + op(10, "dequeue", ""), two, []steeredState{steeredRead, steeredStarted}},
		{"not settled yet", first + op(3, "enqueue", "b") + op(4, "enqueue", "c"), two, []steeredState{steeredQueued, steeredQueued}},
		{"merged into the first prompt while booting", op(3.5, "enqueue", "hello") + op(3.5, "enqueue", "b") + op(3.5, "enqueue", "c") + op(3.6, "dequeue", "") + op(3.6, "dequeue", "") + op(3.6, "dequeue", ""), two, []steeredState{steeredRead, steeredRead}},
		{"image opens the next turn", first + op(3, "enqueue", "") + op(10, "dequeue", ""), image, []steeredState{steeredStarted}},
		{"image read by the turn", first + op(3, "enqueue", "") + op(5, "remove", "b\n\n(Images also saved locally: x)"), image, []steeredState{steeredRead}},
		{"task notification is not ours", first + op(3, "enqueue", "b") + op(5, "remove", "b") + op(9, "enqueue", "<task-notification>") + op(10, "dequeue", ""), two[:1], []steeredState{steeredRead}},
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(tc.log), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := steeredStates(path, 0, since, result, tc.sent); !slices.Equal(got, tc.want) {
			t.Errorf("%s: states=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// steerHarness is a session whose stdin is a fake CLI: it records what is
// written and lets the test append the CLI's queue records.
type steerHarness struct {
	t    *testing.T
	cs   *claudeSession
	path string
	in   chan map[string]any
}

type steerStdin struct{ in chan map[string]any }

func (w steerStdin) Write(b []byte) (int, error) {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return 0, err
	}
	w.in <- m
	return len(b), nil
}
func (steerStdin) Close() error { return nil }

func newSteerHarness(t *testing.T) *steerHarness {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &steerHarness{t: t, path: filepath.Join(t.TempDir(), "s.jsonl"), in: make(chan map[string]any, 16)}
	h.cs = &claudeSession{
		workDir: t.TempDir(), ctx: ctx, cancel: cancel, stdin: steerStdin{h.in},
		events: make(chan core.Event, 16), done: make(chan struct{}), transcriptOverride: h.path,
	}
	h.cs.alive.Store(true)
	h.cs.turnActive.Store(true)
	return h
}

func (h *steerHarness) record(operation, content string) {
	h.t.Helper()
	rec := map[string]any{"type": "queue-operation", "operation": operation, "timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z")}
	if content != "" {
		rec["content"] = content
	}
	b, _ := json.Marshal(rec)
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(b, '\n')); err != nil {
		h.t.Fatal(err)
	}
}

// next returns the next message or interrupt written to the CLI.
func (h *steerHarness) next() map[string]any {
	h.t.Helper()
	for {
		select {
		case m := <-h.in:
			if req, _ := m["request"].(map[string]any); m["type"] == "user" || req["subtype"] == "interrupt" {
				return m
			}
		case <-time.After(5 * time.Second):
			h.t.Fatal("nothing written to the CLI")
		}
	}
}

func (h *steerHarness) steer(text string) {
	h.t.Helper()
	done := make(chan error, 1)
	var res core.SteerResult
	go func() {
		var err error
		res, err = h.cs.SendBusySteer(context.Background(), text, "m", nil, nil)
		done <- err
	}()
	h.next()
	h.record("enqueue", text)
	if err := <-done; err != nil || res.Disposition != core.SteerQueued {
		h.t.Fatalf("SendBusySteer = %+v, %v", res, err)
	}
}

func (h *steerHarness) result(text string) {
	h.cs.handleResult(map[string]any{"type": "result", "subtype": "success", "result": text})
}

func (h *steerHarness) wantOnlyResult(content string) {
	h.t.Helper()
	select {
	case evt := <-h.cs.events:
		if evt.Type != core.EventResult || evt.Content != content || !evt.Done {
			h.t.Fatalf("event = %+v, want result %q", evt, content)
		}
	default:
		h.t.Fatal("no terminal event")
	}
	if len(h.cs.events) != 0 {
		h.t.Fatalf("%d extra events", len(h.cs.events))
	}
}

func TestSendBusySteer_ReadByRunningTurn(t *testing.T) {
	h := newSteerHarness(t)
	h.steer("also check b")
	h.record("remove", "also check b")
	h.result("a and b")
	h.wantOnlyResult("a and b")
	if h.cs.turnActive.Load() {
		t.Fatal("turn still active")
	}
}

func TestSendBusySteer_LateMessageContinuesTheTurn(t *testing.T) {
	h := newSteerHarness(t)
	h.steer("also check b")
	time.Sleep(2 * time.Millisecond)
	go func() {
		time.Sleep(100 * time.Millisecond) // the CLI dequeues after its result
		h.record("dequeue", "")
	}()
	h.result("a is fine")
	if n := len(h.cs.events); n != 0 || !h.cs.turnActive.Load() {
		t.Fatalf("first result ended the turn: events=%d active=%v", n, h.cs.turnActive.Load())
	}
	h.result("b too")
	h.wantOnlyResult("a is fine\n\nb too")
}

func TestSendBusySteer_StopAlsoCoversTheLateMessage(t *testing.T) {
	h := newSteerHarness(t)
	h.steer("also check b")
	stopped := make(chan error, 1)
	go func() { stopped <- h.cs.CancelTurn() }()
	h.next()
	h.record("dequeue", "")
	interrupted := map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true}
	h.cs.handleResult(interrupted)
	h.next() // second interrupt, for the turn the CLI opened with the message
	select {
	case err := <-stopped:
		t.Fatalf("stop reported before the follow-up turn ended: %v", err)
	default:
	}
	h.cs.handleResult(interrupted)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	h.wantOnlyResult("")
}

func TestSendBusySteer_RejectedBeforeWriting(t *testing.T) {
	for name, tc := range map[string]struct {
		text  string
		setup func(*steerHarness)
	}{
		"idle":          {"x", func(h *steerHarness) { h.cs.turnActive.Store(false) }},
		"dead":          {"x", func(h *steerHarness) { h.cs.alive.Store(false) }},
		"slash command": {"/compact", func(*steerHarness) {}},
		"no transcript": {"x", func(h *steerHarness) { h.cs.transcriptOverride = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSteerHarness(t)
			tc.setup(h)
			_, err := h.cs.SendBusySteer(context.Background(), tc.text, "m", nil, nil)
			var rejected *core.SteerNotAcceptedError
			if !errors.As(err, &rejected) {
				t.Fatalf("err = %v, want SteerNotAcceptedError", err)
			}
			if len(h.in) != 0 {
				t.Fatal("a rejected message was written to the CLI")
			}
		})
	}
}
