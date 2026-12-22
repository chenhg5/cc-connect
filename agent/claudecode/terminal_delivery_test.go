package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"

	"github.com/chenhg5/cc-connect/core"
)

type terminalFrameWriter struct {
	bytes.Buffer
	fail bool
}

func (w *terminalFrameWriter) Write(p []byte) (int, error) {
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.Buffer.Write(p)
}

func (*terminalFrameWriter) Close() error { return nil }

func sentTerminalPromptUUID(t *testing.T, writer *terminalFrameWriter) string {
	t.Helper()
	decoder := json.NewDecoder(writer)
	for decoder.More() {
		var frame struct {
			Type string
			UUID string
		}
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type == "user" {
			return frame.UUID
		}
	}
	t.Fatal("no user frame was written")
	return ""
}

func TestClaudeTerminalDeliveryAttribution(t *testing.T) {
	cs := newSDKResultSession(t)
	writer := &terminalFrameWriter{}
	cs.stdin = writer

	if err := cs.Send("untracked prompt", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if owner := sentTerminalPromptUUID(t, writer); owner != "" {
		t.Fatalf("normal send unexpectedly included a UUID: %q", owner)
	}
	writer.Reset()
	if err := cs.SendWithTerminalDelivery("earlier prompt", "", nil, nil, func() {
		t.Error("earlier prompt was recorded after the next prompt started")
	}); err != nil {
		t.Fatal(err)
	}
	earlier := sentTerminalPromptUUID(t, writer)
	writer.Reset()
	var reports int
	if err := cs.SendWithTerminalDelivery("current prompt", "", nil, nil, func() { reports++ }); err != nil {
		t.Fatal(err)
	}
	current := sentTerminalPromptUUID(t, writer)
	if earlier == "" || current == "" || earlier == current {
		t.Fatal("tracked user frames did not receive distinct correlation UUIDs")
	}

	results := []struct {
		name    string
		extra   string
		subtype string
	}{
		{name: "unattributed", subtype: "success"},
		{name: "different owner", subtype: "success", extra: fmt.Sprintf(`,"user_message_uuid":%q`, earlier)},
		{name: "background notification", subtype: "success", extra: fmt.Sprintf(`,"user_message_uuid":%q,"origin":{"kind":"task-notification"}`, current)},
		{name: "subagent result", subtype: "success", extra: fmt.Sprintf(`,"user_message_uuid":%q,"parent_tool_use_id":"synthetic-tool"`, current)},
		{name: "compaction", subtype: "compact", extra: fmt.Sprintf(`,"user_message_uuid":%q`, current)},
	}
	for _, result := range results {
		line := fmt.Sprintf(`{"type":"result","subtype":%q,"is_error":false,"result":"synthetic reply"%s}`, result.subtype, result.extra)
		cs.handleReadLoopLine(line)
		<-cs.Events()
		if reports != 0 {
			t.Fatalf("%s reported terminal delivery", result.name)
		}
	}

	line := fmt.Sprintf(`{"type":"result","subtype":"success","is_error":false,"result":"current reply","user_message_uuid":%q}`, current)
	for range 2 {
		cs.handleReadLoopLine(line)
		evt := <-cs.Events()
		if evt.Type != core.EventResult || !evt.Done || evt.Content != "current reply" {
			t.Fatalf("terminal event changed: %+v", evt)
		}
	}
	if reports != 1 {
		t.Fatalf("terminal delivery reports = %d, want 1", reports)
	}
}

func TestClaudeTerminalDeliveryWaitsForHandoff(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "received"
		if canceled {
			name = "canceled"
		}
		t.Run(name, func(t *testing.T) {
			base := newSDKResultSession(t)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cs := &claudeSession{ctx: ctx, cancel: cancel, workDir: base.workDir, events: make(chan core.Event)}
				cs.alive.Store(true)
				writer := &terminalFrameWriter{}
				cs.stdin = writer
				delivered := make(chan struct{})
				if err := cs.SendWithTerminalDelivery("a prompt", "", nil, nil, func() { close(delivered) }); err != nil {
					t.Fatal(err)
				}
				owner := sentTerminalPromptUUID(t, writer)
				line := fmt.Sprintf(`{"type":"result","subtype":"success","is_error":false,"result":"a reply","user_message_uuid":%q}`, owner)
				go cs.handleReadLoopLine(line)
				synctest.Wait()
				select {
				case <-delivered:
					t.Fatal("delivery reported with no receiver")
				default:
				}
				if canceled {
					cs.cancel()
					synctest.Wait()
					select {
					case <-delivered:
						t.Fatal("delivery reported after canceled handoff")
					default:
					}
					return
				}
				if event := <-cs.Events(); !event.Done {
					t.Fatal("receiver did not get the terminal event")
				}
				synctest.Wait()
				select {
				case <-delivered:
				default:
					t.Fatal("completed handoff was not reported")
				}
			})
		})
	}
}

func TestClaudeTerminalDeliveryFailedWriteDoesNotTrack(t *testing.T) {
	cs := newSDKResultSession(t)
	cs.stdin = &terminalFrameWriter{fail: true}
	err := cs.SendWithTerminalDelivery("a prompt", "", nil, nil, func() {
		t.Error("failed write reported terminal delivery")
	})
	if !errors.Is(err, io.ErrClosedPipe) || cs.terminalDelivery.Load() != nil {
		t.Fatalf("failed write left terminal delivery tracking: %v", err)
	}
}

func TestClaudeTerminalDeliveryErrorEndsTracking(t *testing.T) {
	cs := newSDKResultSession(t)
	writer := &terminalFrameWriter{}
	cs.stdin = writer
	if err := cs.SendWithTerminalDelivery("a prompt", "", nil, nil, func() {
		t.Error("failed terminal result reported delivery")
	}); err != nil {
		t.Fatal(err)
	}
	owner := sentTerminalPromptUUID(t, writer)
	cs.handleReadLoopLine(fmt.Sprintf(`{"type":"result","subtype":"success","is_error":true,"user_message_uuid":%q}`, owner))
	if event := <-cs.Events(); event.Type != core.EventError || cs.terminalDelivery.Load() != nil {
		t.Fatalf("failed result did not end terminal delivery tracking: %+v", event)
	}
}
