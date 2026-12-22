package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestTaskNotificationResultDoesNotEndPendingTurn(t *testing.T) {
	cs := &claudeSession{ctx: context.Background(), events: make(chan core.Event, 4)}
	cs.sessionID.Store("session")
	cs.turnActive.Store(true)

	cs.handleReadLoopLine(`{"type":"result","subtype":"success","session_id":"session","num_turns":1,"result":"background answer","origin":{"kind":"task-notification"}}`)
	if !cs.turnActive.Load() {
		t.Fatal("task-notification result cleared the pending foreground turn")
	}
	notif := <-cs.events
	if notif.Type != core.EventResult || notif.Metadata["unsolicited_result"] != true ||
		!notif.Done || notif.Content != "background answer" {
		t.Fatalf("expected tagged background result, got %#v", notif)
	}

	cs.handleReadLoopLine(`{"type":"result","subtype":"success","session_id":"session","num_turns":1,"result":"foreground answer"}`)
	reply := <-cs.events
	if cs.turnActive.Load() || reply.Metadata["unsolicited_result"] == true ||
		reply.Type != core.EventResult || !reply.Done || reply.Content != "foreground answer" {
		t.Fatalf("expected ordinary terminal result, got %#v", reply)
	}
}

func TestLateClaudeFramesDoNotEndPendingTurn(t *testing.T) {
	stdin := &captureClaudeStdin{}
	cs := &claudeSession{ctx: context.Background(), events: make(chan core.Event, 4), stdin: stdin}
	cs.sessionID.Store("session")
	cs.alive.Store(true)
	if err := cs.Send("foreground prompt", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	var sentUUID string
	for line := range strings.SplitSeq(stdin.String(), "\n") {
		var frame struct {
			Type string `json:"type"`
			UUID string `json:"uuid"`
		}
		if json.Unmarshal([]byte(line), &frame) == nil && frame.Type == "user" {
			sentUUID = frame.UUID
		}
	}
	if sentUUID == "" {
		t.Fatal("user frame has no correlation UUID")
	}

	cs.handleReadLoopLine(`{"type":"assistant","user_message_uuid":"old-turn","message":{"content":[{"type":"text","text":"old draft"}]}}`)
	cs.handleReadLoopLine(`{"type":"result","subtype":"success","user_message_uuid":"old-turn","result":"old answer"}`)
	if !cs.turnActive.Load() {
		t.Fatal("late result cleared the pending foreground turn")
	}
	old := <-cs.events
	if !old.Done || old.Metadata["unsolicited_result"] != true || old.Content != "old answer" {
		t.Fatalf("want separate old answer without its draft; got %#v", old)
	}
	cs.handleReadLoopLine(fmt.Sprintf(`{"type":"assistant","user_message_uuid":%q,"message":{"content":[{"type":"text","text":"new draft"}]}}`, sentUUID))
	cs.handleReadLoopLine(fmt.Sprintf(`{"type":"result","subtype":"success","user_message_uuid":%q,"result":"new answer"}`, sentUUID))
	if text := <-cs.events; text.Type != core.EventText || text.Content != "new draft" {
		t.Fatalf("want foreground text; got %#v", text)
	}
	if result := <-cs.events; !result.Done || result.Content != "new answer" || result.Metadata["unsolicited_result"] == true {
		t.Fatalf("want foreground result; got %#v", result)
	}
}

type captureClaudeStdin struct{ bytes.Buffer }

func (*captureClaudeStdin) Close() error { return nil }
