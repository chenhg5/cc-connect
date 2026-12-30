package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type agyMidTurnInputSender interface {
	SendMidTurn(string, string, []core.ImageAttachment, []core.FileAttachment) error
}

func startAgyACPFixture(t *testing.T) core.AgentSession {
	t.Helper()
	a := &Agent{
		cmd: os.Args[0], cliExtraArgs: []string{"-test.run=^TestAgyACPHelperProcess$", "--"},
		workDir: t.TempDir(), model: "fixture-model", effort: "high", mode: "default", activeIdx: -1,
		configEnv: []string{"CC_AGY_ACP_FIXTURE=1"},
	}
	s, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func nextAgyACPEvent(t *testing.T, s core.AgentSession, kind core.EventType) core.Event {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-s.Events():
			if event.Type == core.EventError {
				t.Fatal(event.Error)
			}
			if event.Type == kind {
				return event
			}
		case <-deadline.C:
			t.Fatalf("waiting for %s", kind)
		}
	}
}

func nextAgyACPEventIncludingError(t *testing.T, s core.AgentSession, kind core.EventType) core.Event {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-s.Events():
			if event.Type == kind {
				return event
			}
		case <-deadline.C:
			t.Fatalf("waiting for %s", kind)
		}
	}
}

func TestAgyACPFactoryAndMidTurnHandover(t *testing.T) {
	s := startAgyACPFixture(t)
	sender, ok := s.(agyMidTurnInputSender)
	if !ok {
		t.Fatal("agy 1.5.13 must use a persistent session supporting MidTurnInputSender")
	}
	if err := sender.SendMidTurn("idle", "", nil, nil); err == nil {
		t.Fatal("idle steering must fall back to the engine queue")
	}
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	if err := sender.SendMidTurn("SECOND8767", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	var answer strings.Builder
	for {
		event := nextAgyACPEventAny(t, s)
		if event.Type == core.EventText {
			answer.WriteString(event.Content)
		}
		if event.Type != core.EventResult {
			continue
		}
		if answer.String() != "SECOND8767" {
			t.Fatalf("premature result or lost steer: answer %q", answer.String())
		}
		if event.InputTokens != 140 || event.CacheReadInputTokens != 240 || event.OutputTokens != 17 {
			t.Fatalf("handover must account for both prompt responses once: %+v", event)
		}
		usage := s.(core.ContextUsageReporter).GetContextUsage()
		if usage == nil || usage.InputTokens != 40 || usage.CachedInputTokens != 40 || usage.UsedTokens != 80 {
			t.Fatalf("ACP reports disjoint uncached/cache buckets: %+v", usage)
		}
		break
	}
	select {
	case event := <-s.Events():
		t.Fatalf("extra event after handover completion: %+v", event)
	case <-time.After(50 * time.Millisecond):
	}
	if err := s.Send("alive", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "ALIVE8767" {
		t.Fatalf("next turn: %q", got)
	}
	nextAgyACPEvent(t, s, core.EventResult)
}

func TestAgyACPMinimumVersionKeepsCorrectSessionWorkingDirectory(t *testing.T) {
	for version, want := range map[string]bool{"1.4.0": false, "1.5.0": false, "1.5.12": false, "1.5.13": true, "1.5.14": true, "1.6.0": true, "2.0.0": true, "unknown": false} {
		t.Run(version, func(t *testing.T) {
			got := supportsAgyACP(context.Background(), os.Args[0], []string{"-test.run=^TestAgyACPHelperProcess$", "--"}, t.TempDir(), []string{"CC_AGY_ACP_FIXTURE=1", "CC_AGY_ACP_VERSION=" + version})
			if got != want {
				t.Fatalf("ACP support for %s = %t, want %t", version, got, want)
			}
		})
	}
}

func TestAgyACPMultipleSupplementsHaveOneResult(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("many", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	sender, ok := s.(agyMidTurnInputSender)
	if !ok {
		t.Fatal("missing mid-turn input capability")
	}
	second := make(chan error, 1)
	go func() { second <- sender.SendMidTurn("second", "", nil, nil) }()
	nextAgyACPEvent(t, s, core.EventToolUse)
	select {
	case event := <-s.Events():
		t.Fatalf("handover ended early: %+v", event)
	case <-time.After(30 * time.Millisecond):
	}
	if err := sender.SendMidTurn("last", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "THIRD8767" {
		t.Fatalf("final answer %q", got)
	}
	result := nextAgyACPEvent(t, s, core.EventResult)
	if result.InputTokens != 240 || result.CacheReadInputTokens != 440 || result.OutputTokens != 27 {
		t.Fatalf("lost or duplicated usage: %+v", result)
	}
}

func TestAgyACPPlainSendSupplementsRunningTurn(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	if err := s.Send("SECOND8767", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "SECOND8767" {
		t.Fatalf("/ps supplement lost: %q", got)
	}
	nextAgyACPEvent(t, s, core.EventResult)
}

func TestAgyACPCancelAfterHandoverKeepsSessionUsable(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("many", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	second := make(chan error, 1)
	go func() { second <- s.Send("second", "", nil, nil) }()
	nextAgyACPEvent(t, s, core.EventToolUse)
	canceller, ok := s.(interface{ CancelTurn() error })
	if !ok {
		t.Fatal("missing cancellation")
	}
	if err := canceller.CancelTurn(); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventResult)
	if err := s.Send("alive", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "ALIVE8767" {
		t.Fatalf("cancelled session unusable: %q", got)
	}
	nextAgyACPEvent(t, s, core.EventResult)
}

func TestAgyACPReversedResponseOrderDoesNotFinishEarly(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("reverse", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	sender, ok := s.(agyMidTurnInputSender)
	if !ok {
		t.Fatal("missing mid-turn input capability")
	}
	if err := sender.SendMidTurn("SECOND8767", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "SECOND8767" {
		t.Fatalf("final answer %q", got)
	}
	result := nextAgyACPEvent(t, s, core.EventResult)
	if result.InputTokens != 140 {
		t.Fatalf("lost superseded response usage: %+v", result)
	}
}

func TestAgyACPEOFReportsFailure(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("eof", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	select {
	case event := <-s.Events():
		if event.Type != core.EventError || event.Error == nil {
			t.Fatalf("unexpected EOF reported as success: %+v", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EOF did not release the running turn")
	}
	nextAgyACPEvent(t, s, core.EventResult)
}

func TestAgyACPCloseUnblocksFullEventBuffer(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("flood", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	native := s.(*agyACPSession)
	deadline := time.Now().Add(5 * time.Second)
	for len(native.events) < cap(native.events) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked behind an undrained event stream")
	}
}

func nextAgyACPEventAny(t *testing.T, s core.AgentSession) core.Event {
	t.Helper()
	select {
	case event := <-s.Events():
		if event.Type == core.EventError {
			t.Fatal(event.Error)
		}
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for ACP event")
		return core.Event{}
	}
}

func TestAgyACPPendingPermissionDeclinesSteerAndStaysAnswerable(t *testing.T) {
	s := startAgyACPFixture(t)
	sender, ok := s.(agyMidTurnInputSender)
	if !ok {
		t.Fatal("missing mid-turn input capability")
	}
	if err := s.Send("permission", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	permission := nextAgyACPEvent(t, s, core.EventPermissionRequest)
	if err := sender.SendMidTurn("SECOND8767", "", nil, nil); err == nil {
		t.Fatal("agy refuses mid-turn input while awaiting permission; return it to the engine queue")
	}
	if err := s.RespondPermission(permission.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventResult)
}

func TestAgyACPRejectedPromptReturnsToQueueWithoutFailingOriginal(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	sender, ok := s.(agyMidTurnInputSender)
	if !ok {
		t.Fatal("missing mid-turn input capability")
	}
	if err := sender.SendMidTurn("refuse", "", nil, nil); err == nil {
		t.Fatal("a definite RPC rejection must be returned to the engine queue")
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "FIRST8767" {
		t.Fatalf("original answer %q", got)
	}
	nextAgyACPEvent(t, s, core.EventResult)
}

func TestAgyACPOptionalStartupCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, mode, model, effort, reply string
		succeeds                         bool
	}{
		{"unsupported defaults", "default", "fixture-model", "high", "unsupported", true},
		{"authorization is fatal", "default", "fixture-model", "high", "authorization", false},
		{"sandbox mode is required", "plan", "", "", "unsupported", false},
		{"transport error is fatal", "default", "fixture-model", "high", "disconnect", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s, err := newAgyACPSession(ctx, os.Args[0], []string{"-test.run=^TestAgyACPHelperProcess$", "--"}, t.TempDir(), tc.model, tc.effort, tc.mode, "", []string{"CC_AGY_ACP_FIXTURE=1", "CC_AGY_OPTION_REPLY=" + tc.reply}, 0, 0)
			if s != nil {
				defer func() { _ = s.Close() }()
			}
			if (err == nil) != tc.succeeds {
				t.Fatalf("unexpected start result: %v", err)
			}
		})
	}
}

func TestAgyACPRejectAfterOriginalResponse(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	if err := s.Send("refuse-late", "", nil, nil); err == nil || !strings.Contains(err.Error(), "input rejected") {
		t.Fatalf("missing definite rejection: %v", err)
	}
	if got := nextAgyACPEvent(t, s, core.EventText).Content; got != "FIRST8767" {
		t.Fatal(got)
	}
	if got := nextAgyACPEvent(t, s, core.EventResult); !got.Done || got.InputTokens != 100 {
		t.Fatalf("original result: %+v", got)
	}
}

func TestAgyACPNumericStringResponse(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("quoted", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := nextAgyACPEvent(t, s, core.EventResult); !got.Done || got.InputTokens != 1 {
		t.Fatalf("response was not correlated: %+v", got)
	}
}

func TestAgyACPStalledSupplementHasBoundedResult(t *testing.T) {
	s := startAgyACPFixture(t)
	if err := s.Send("first", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	nextAgyACPEvent(t, s, core.EventToolUse)
	result := make(chan error, 1)
	go func() { result <- s.Send("stall-late", "", nil, nil) }()
	acp := s.(*agyACPSession)
	deadline := time.Now().Add(2 * time.Second)
	for {
		acp.stateMu.Lock()
		settled := acp.usage.InputTokens == 100
		if settled {
			if remaining := time.Until(acp.turnDeadline); remaining <= 0 || remaining > agyACPSettlementTimeout {
				acp.stateMu.Unlock()
				t.Fatalf("settled predecessor left unbounded turn: %v", remaining)
			}
			acp.armACPTurnTimeout(time.Millisecond)
		}
		acp.stateMu.Unlock()
		if settled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original did not settle")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("unexpected send response: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("send stayed blocked")
	}
	next := func() core.Event {
		t.Helper()
		select {
		case got := <-s.Events():
			return got
		case <-time.After(time.Second):
			t.Fatal("missing terminal sequence")
			return core.Event{}
		}
	}
	if got := next(); got.Type != core.EventText || got.Content != "FIRST8767" {
		t.Fatalf("original text lost: %+v", got)
	}
	if got := next(); got.Type != core.EventError {
		t.Fatalf("missing timeout error: %+v", got)
	}
	if got := next(); got.Type != core.EventResult || !got.Done || got.InputTokens != 100 {
		t.Fatalf("original result lost: %+v", got)
	}
	if s.Alive() {
		t.Fatal("timed-out process could emit into another turn")
	}
	select {
	case got := <-s.Events():
		t.Fatalf("unexpected extra event: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
}

// The helper models agy's measured prompt handover, including an old
// end_turn response followed by continued output on the new prompt.
func TestAgyACPHelperProcess(t *testing.T) {
	if os.Getenv("CC_AGY_ACP_FIXTURE") != "1" {
		return
	}
	if os.Getenv("CC_AGY_ACP_EOF") == "1" {
		os.Exit(0)
	}
	for _, arg := range os.Args {
		if arg == "--version" {
			version := os.Getenv("CC_AGY_ACP_VERSION")
			if version == "" {
				version = "1.5.13"
			}
			fmt.Println(version)
			os.Exit(0)
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	write := func(v any) { _ = encoder.Encode(v) }
	respond := func(id json.RawMessage, result any) {
		write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	update := func(value any) {
		write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "fixture-session", "update": value}})
	}
	end := func(id json.RawMessage, input, cache, output int) {
		respond(id, map[string]any{"stopReason": "end_turn", "usage": map[string]any{"inputTokens": input, "cachedReadTokens": cache, "outputTokens": output}})
	}
	var first, current json.RawMessage
	waitPermission := false
	many, reverse := false, false
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			os.Exit(3)
		}
		switch request.Method {
		case "initialize":
			respond(request.ID, map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity ACP Server", "version": "1.5.13"}})
		case "session/new", "session/resume":
			respond(request.ID, map[string]any{"sessionId": "fixture-session"})
		case "session/set_model", "session/set_config_option", "session/set_mode":
			switch os.Getenv("CC_AGY_OPTION_REPLY") {
			case "unsupported":
				write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32603, "message": "method not supported by this agent"}})
			case "authorization":
				write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32603, "message": "authorization denied"}})
			case "disconnect":
				os.Exit(2)
			default:
				respond(request.ID, map[string]any{})
			}
		case "session/prompt":
			text := request.Params.Prompt[0].Text
			if text == "refuse-late" || text == "stall-late" {
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "FIRST8767"}})
				end(first, 100, 200, 10)
				if text == "refuse-late" {
					write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32603, "message": "input rejected"}})
				}
			} else if text == "quoted" {
				id, _ := json.Marshal(string(request.ID))
				end(id, 1, 2, 3)
			} else if text == "refuse" {
				write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32603, "message": "running prompt is waiting for a question answer"}})
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "FIRST8767"}})
				end(first, 100, 200, 10)
			} else if text == "alive" {
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ALIVE8767"}})
				end(request.ID, 1, 2, 3)
			} else if len(first) == 0 {
				first = request.ID
				many, reverse = text == "many", text == "reverse"
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-1", "name": "run_command", "title": "sleep", "status": "in_progress"})
				if text == "eof" {
					os.Exit(0)
				}
				if text == "flood" {
					for i := 0; i < 200; i++ {
						update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": fmt.Sprint(i), "name": "run_command", "status": "in_progress"})
					}
				}
				if text == "permission" {
					waitPermission = true
					write(map[string]any{"jsonrpc": "2.0", "id": "permission-1", "method": "session/request_permission", "params": map[string]any{"sessionId": "fixture-session", "toolCall": map[string]any{"name": "run_command", "title": "sleep", "rawInput": map[string]any{"CommandLine": "sleep 1"}}, "options": []any{map[string]any{"optionId": "yes", "kind": "allow_once"}, map[string]any{"optionId": "no", "kind": "reject_once"}}}})
				}
			} else {
				current = request.ID
				if !reverse {
					end(first, 100, 200, 10)
				}
				if many && text != "last" {
					first = current
					update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "accepted", "name": "run_command", "status": "in_progress"})
					continue
				}
				if !waitPermission {
					answer := "SECOND8767"
					if many {
						answer = "THIRD8767"
					}
					update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": answer}})
					end(current, 40, 40, 7)
					if reverse {
						end(first, 100, 200, 10)
					}
				}
			}
		case "":
			if string(request.ID) == `"permission-1"` {
				end(first, 100, 200, 10)
			}
		case "session/cancel":
			end(first, 100, 200, 10)
		default:
			write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		}
	}
	os.Exit(0)
}

func newUnitAgyACPSession() *agyACPSession {
	base := newAntigravitySessionState(context.Background(), "agy", nil, "/tmp", "gemini-3.8-flash-high", "yolo", "", nil, 0)
	s := &agyACPSession{
		antigravitySession: base,
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		ready:              true,
	}
	s.chatID.Store("unit-session")
	s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
	return s
}

func drainACPEvents(ch <-chan core.Event) []core.Event {
	var out []core.Event
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestAgyACPThoughtChunksCoalesceAndFlushAtBoundaries(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()

	sendUpdate := func(upd map[string]any) {
		raw, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params":  map[string]any{"sessionId": "unit-session", "update": upd},
		})
		if err != nil {
			t.Fatal(err)
		}
		s.dispatchACP(raw)
	}

	s.stateMu.Lock()
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()

	sendUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "Step 1: "}})
	sendUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "read data.txt\n\n\n"}})
	sendUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Reading data.txt"}})
	sendUpdate(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c1", "name": "read_file", "status": "in_progress", "rawInput": map[string]any{"Path": "/tmp/data.txt"}})
	sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c1", "name": "read_file", "status": "completed"})

	sendUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Final answer: "}})
	sendUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "double check constraint\n\n\n"}})
	sendUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "52"}})

	resp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result": map[string]any{
			"stopReason": "end_turn",
			"usage":      map[string]any{"inputTokens": 100, "cachedReadTokens": 50, "outputTokens": 20, "thoughtTokens": 12},
		},
	})
	s.dispatchACP(resp)

	events := drainACPEvents(s.events)
	wantTypes := []core.EventType{
		core.EventThinking,
		core.EventText,
		core.EventToolUse,
		core.EventToolResult,
		core.EventThinking,
		core.EventText,
		core.EventResult,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("event count = %d (%+v), want %d (%v)", len(events), events, len(wantTypes), wantTypes)
	}
	for i, want := range wantTypes {
		if events[i].Type != want {
			t.Fatalf("event[%d].Type = %s, want %s (all: %+v)", i, events[i].Type, want, events)
		}
	}
	if events[0].Content != "Step 1: read data.txt" {
		t.Fatalf("coalesced thinking = %q", events[0].Content)
	}
	if events[1].Content != "Reading data.txt" {
		t.Fatalf("pre-tool text = %q", events[1].Content)
	}
	if events[4].Content != "double check constraint" {
		t.Fatalf("trailing thinking = %q", events[4].Content)
	}
	if events[5].Content != "Final answer: 52" {
		t.Fatalf("final text = %q (must not split across thought)", events[5].Content)
	}
}

func TestAgyACPToolCallAndResultExtraction(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()

	s.stateMu.Lock()
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()

	sendUpdate := func(upd map[string]any) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params":  map[string]any{"sessionId": "unit-session", "update": upd},
		})
		s.dispatchACP(raw)
	}

	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "c-read",
		"name":          "read_file",
		"status":        "in_progress",
		"kind":          "read",
		"title":         "File data.txt",
		"rawInput":      map[string]any{"Path": "/workspace/data.txt"},
	})
	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "c-read",
		"name":          "read_file",
		"status":        "in_progress",
		"content":       []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "partial"}}},
	})
	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "c-read",
		"name":          "read_file",
		"status":        "completed",
		"kind":          "read",
		"title":         "File data.txt",
		"rawInput":      map[string]any{"Path": "/workspace/data.txt"},
	})

	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "c-cmd",
		"name":          "run_command",
		"status":        "in_progress",
		"kind":          "execute",
		"title":         "wc -l data.txt",
		"rawInput":      map[string]any{"CommandLine": "wc -l data.txt", "WaitMsBeforeAsync": 5000},
	})
	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "c-cmd",
		"name":          "run_command",
		"status":        "completed",
		"kind":          "execute",
		"title":         "wc -l data.txt",
		"rawInput":      map[string]any{"CommandLine": "wc -l data.txt"},
		"rawOutput":     map[string]any{"output": "3 data.txt\n", "exit_code": 0},
		"content": []any{
			map[string]any{
				"type":    "content",
				"content": map[string]any{"type": "text", "text": "3 data.txt\n"},
			},
		},
	})

	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "c-fail",
		"title":         "Run check",
		"kind":          "execute",
		"status":        "in_progress",
	})
	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "c-fail",
		"title":         "Run check",
		"status":        "failed",
		"rawOutput":     map[string]any{"output": "command failed", "exit_code": 2},
	})

	events := drainACPEvents(s.events)
	if len(events) != 6 {
		t.Fatalf("got %d events (%+v), want 6 (in_progress update must be ignored)", len(events), events)
	}

	if events[0].Type != core.EventToolUse || events[0].ToolName != "read_file" || events[0].ToolInput != "/workspace/data.txt" {
		t.Fatalf("read_file tool_use = %+v", events[0])
	}
	if events[1].Type != core.EventToolResult || events[1].ToolResult != "" || events[1].ToolSuccess == nil || !*events[1].ToolSuccess {
		t.Fatalf("read_file tool_result = %+v", events[1])
	}

	if events[2].Type != core.EventToolUse || events[2].ToolName != "run_command" || events[2].ToolInput != "wc -l data.txt" {
		t.Fatalf("run_command tool_use = %+v", events[2])
	}
	if events[3].Type != core.EventToolResult || strings.Contains(events[3].ToolResult, `"type":"content"`) || events[3].ToolResult != "3 data.txt\n" {
		t.Fatalf("run_command tool_result unexpected: %+v", events[3])
	}
	if events[3].ToolExitCode == nil || *events[3].ToolExitCode != 0 || events[3].ToolSuccess == nil || !*events[3].ToolSuccess {
		t.Fatalf("run_command exit/success = %+v", events[3])
	}

	if events[4].ToolName != "Run check" || events[4].ToolInput != "" || events[4].ToolInput == "null" {
		t.Fatalf("no-input tool_use = %+v", events[4])
	}
	if events[5].ToolResult != "command failed" || events[5].ToolExitCode == nil || *events[5].ToolExitCode != 2 || events[5].ToolSuccess == nil || *events[5].ToolSuccess {
		t.Fatalf("failed tool_result = %+v", events[5])
	}

	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "c-grep",
		"name":          "grep_search",
		"status":        "in_progress",
		"rawInput":      map[string]any{"SearchPath": "/repo", "Query": "needle"},
	})
	sendUpdate(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "c-str-in",
		"name":          "custom_tool",
		"status":        "in_progress",
		"rawInput":      "raw string input",
	})
	more := drainACPEvents(s.events)
	if len(more) != 2 || more[0].ToolInput != "needle @ /repo" || more[1].ToolInput != "raw string input" {
		t.Fatalf("grep/rawInput batch = %+v", more)
	}
}

func TestAgyACPToolCompletionWithNonObjectRawOutput(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  string
		want string
	}{
		{"string", `"3 lines"`, "3 lines"},
		{"array", `["line one", "line two"]`, ""},
		{"number", "3", ""},
		{"boolean", "true", ""},
		{"null", "null", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newUnitAgyACPSession()
			defer s.cancel()
			s.prompts["1"] = &agyACPPrompt{}
			s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"tool_call","toolCallId":"c-read","name":"read_file","status":"in_progress"}}}`))
			s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"tool_call_update","toolCallId":"c-read","name":"read_file","status":"completed","rawOutput":` + tt.raw + `}}}`))
			events := drainACPEvents(s.events)
			if len(events) != 2 || events[0].Type != core.EventToolUse {
				t.Fatalf("want tool start and completion, got %+v", events)
			}
			got := events[1]
			if got.Type != core.EventToolResult || got.ToolResult != tt.want || got.ToolSuccess == nil || !*got.ToolSuccess || got.ToolExitCode != nil {
				t.Fatalf("unexpected completion: %+v", got)
			}
		})
	}
}

func TestAgyACPUsageUpdateWhileIdle(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = time.Hour
	send := func(sessionID, update string) {
		s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + sessionID + `","update":` + update + `}}`))
	}
	const usage = `{"sessionUpdate":"usage_update","used":1200.0,"size":2097152.0}`
	s.ready = false
	send("unit-session", usage)
	s.ready = true
	send("different-session", usage)
	if got := s.GetContextUsage(); got != nil {
		t.Fatalf("accepted usage before ready or for another session: %+v", got)
	}
	send("unit-session", usage)
	if got := s.GetContextUsage(); got == nil || got.UsedTokens != 1200 || got.ContextWindow != 2097152 {
		t.Fatalf("missing idle context usage: %+v", got)
	}
	if events := drainACPEvents(s.events); len(events) != 0 {
		t.Fatalf("idle usage produced events: %+v", events)
	}
	s.stateMu.Lock()
	idleActive, idleTimer := s.idleActive, s.idleTimer
	s.stateMu.Unlock()
	if idleActive || idleTimer != nil {
		t.Fatalf("idle usage started a wakeup: active=%t timer=%v", idleActive, idleTimer)
	}
	send("unit-session", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"idle text"}}`)
	send("unit-session", `{"sessionUpdate":"tool_call","toolCallId":"read","name":"read_file"}`)
	events := drainACPEvents(s.events)
	if len(events) != 2 || events[0].Type != core.EventText || events[0].Content != "idle text" || events[1].Type != core.EventToolUse {
		t.Fatalf("idle wakeup must forward response events while usage stays internal: %+v", events)
	}
}

func TestAgyACPIdleWakeupOnlyForwardsResponseEventsAfterReady(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = time.Hour
	send := func(kind, content string) {
		update := map[string]any{"sessionUpdate": kind}
		if content != "" {
			update["content"] = map[string]any{"type": "text", "text": content}
		}
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "unit-session", "update": update},
		})
		s.dispatchACP(raw)
	}

	s.stateMu.Lock()
	s.ready = false
	s.stateMu.Unlock()
	send("agent_thought_chunk", "replayed thought")
	send("agent_message_chunk", "replayed text")
	if events := drainACPEvents(s.events); len(events) != 0 || s.thought.Len() != 0 || s.text.Len() != 0 {
		t.Fatalf("history replay escaped before ready: events=%+v thought=%q text=%q", events, s.thought.String(), s.text.String())
	}

	s.stateMu.Lock()
	s.ready = true
	s.stateMu.Unlock()
	s.idleFlushDelay = 20 * time.Millisecond
	send("agent_thought_chunk", "background thought")
	send("agent_message_chunk", "background text")
	plan, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "unit-session", "update": map[string]any{
			"sessionUpdate": "plan", "entries": []any{map[string]any{"content": "background plan", "status": "in_progress"}},
		}},
	})
	s.dispatchACP(plan)
	events := []core.Event{nextAgyACPEvent(t, s, core.EventThinking)}
	if events[0].Content != "background thought" {
		t.Fatalf("idle thought not forwarded: %+v", events[0])
	}
	for {
		event := nextAgyACPEventAny(t, s)
		events = append(events, event)
		if event.Type == core.EventResult {
			break
		}
	}
	if len(events) != 4 || events[1].Type != core.EventText || events[1].Content != "background text" || events[2].Type != core.EventThinking || events[2].Content != "[in_progress] background plan" || events[3].Type != core.EventResult {
		t.Fatalf("idle text did not settle with a result: %+v", events)
	}
}

func TestAgyACPIdleDebounceCoalescesAndResets(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = 150 * time.Millisecond
	send := func(kind, text string) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "unit-session", "update": map[string]any{
				"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text},
			}},
		})
		s.dispatchACP(raw)
	}

	send("agent_thought_chunk", "checking ")
	time.Sleep(60 * time.Millisecond)
	send("agent_thought_chunk", "state")
	send("agent_message_chunk", "settled")
	var events []core.Event
	select {
	case event := <-s.events:
		events = append(events, event)
		if event.Type == core.EventResult {
			t.Fatalf("debounce result fired before the reset delay: %+v", event)
		}
	case <-time.After(30 * time.Millisecond):
	}

	deadline := time.After(time.Second)
	for {
		select {
		case event := <-s.events:
			events = append(events, event)
			if event.Type == core.EventResult {
				goto complete
			}
		case <-deadline:
			t.Fatalf("idle debounce did not settle: %+v", events)
		}
	}
complete:
	if len(events) != 3 || events[0].Type != core.EventThinking || events[0].Content != "checking state" || events[1].Type != core.EventText || events[1].Content != "settled" {
		t.Fatalf("idle buffers were not coalesced: %+v", events)
	}
	result := events[2]
	if !result.Done || result.Metadata["agy_usage_incomplete"] != true {
		t.Fatalf("synthetic idle result = %+v", result)
	}
}

func TestAgyACPIdleDebounceWaitsForPendingToolCalls(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = 20 * time.Millisecond
	send := func(update map[string]any) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "unit-session", "update": update},
		})
		s.dispatchACP(raw)
	}

	send(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "bg-tool", "name": "run_command", "status": "in_progress"})
	send(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "working"}})
	time.Sleep(50 * time.Millisecond)
	select {
	case event := <-s.events:
		if event.Type == core.EventResult {
			t.Fatalf("idle result fired with a pending background tool: %+v", event)
		}
	default:
	}

	send(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "bg-tool", "status": "completed"})
	send(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "done"}})
	deadline := time.After(time.Second)
	for {
		select {
		case event := <-s.events:
			if event.Type == core.EventResult {
				if !event.Done {
					t.Fatalf("idle result not done: %+v", event)
				}
				return
			}
		case <-deadline:
			t.Fatal("idle result did not fire after the tool completed")
		}
	}
}

func TestAgyACPIdleDebounceWaitsForAnonymousToolCalls(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = 15 * time.Millisecond
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"tool_call","name":"anonymous"}}}`))
	time.Sleep(35 * time.Millisecond)
	select {
	case event := <-s.events:
		if event.Type == core.EventResult {
			t.Fatalf("idle result fired with an anonymous pending tool: %+v", event)
		}
	default:
	}
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"tool_call_update","status":"failed"}}}`))
	select {
	case event := <-s.events:
		for event.Type != core.EventResult {
			select {
			case event = <-s.events:
			case <-time.After(time.Second):
				t.Fatal("anonymous tool completion did not settle")
			}
		}
	case <-time.After(time.Second):
		t.Fatal("anonymous tool completion did not settle")
	}
}

func TestAgyACPIgnoredIdleUpdatesDoNotStartWakeup(t *testing.T) {
	updates := map[string]map[string]any{
		"empty thought": {
			"sessionUpdate": "agent_thought_chunk",
			"content":       map[string]any{"type": "text", "text": ""},
		},
		"blank thought": {
			"sessionUpdate": "agent_thought_chunk",
			"content":       map[string]any{"type": "text", "text": "  \n\t"},
		},
		"empty message": {
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": ""},
		},
		"empty plan": {
			"sessionUpdate": "plan",
			"entries":       []any{map[string]any{"content": "  ", "status": "in_progress"}},
		},
		"lagging tool update": {
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "previous-turn",
			"status":        "in_progress",
		},
	}
	for name, update := range updates {
		t.Run(name, func(t *testing.T) {
			s := newUnitAgyACPSession()
			defer s.cancel()
			s.idleFlushDelay = 15 * time.Millisecond
			raw, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{"sessionId": "unit-session", "update": update},
			})
			if err != nil {
				t.Fatal(err)
			}

			s.dispatchACP(raw)
			time.Sleep(50 * time.Millisecond)
			for _, event := range drainACPEvents(s.events) {
				if event.Type == core.EventResult {
					t.Fatalf("ignored update started an idle wakeup: %+v", event)
				}
			}
			s.stateMu.Lock()
			active, timer := s.idleActive, s.idleTimer
			s.stateMu.Unlock()
			if active || timer != nil {
				t.Fatalf("ignored update left idle state active=%t timer=%v", active, timer)
			}
		})
	}
}

func TestAgyACPIdlePermissionUsesTurnTimeoutUntilResponded(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.stdin = agyACPTestWriteCloser{io.Discard}
	s.idleFlushDelay = 15 * time.Millisecond
	s.timeout = 200 * time.Millisecond
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","id":"permission-idle","method":"session/request_permission","params":{"sessionId":"unit-session","toolCall":{"name":"run_command","rawInput":{"CommandLine":"sleep 1"}},"options":[{"optionId":"yes","kind":"allow_once"}]}}`))

	permission := nextAgyACPEvent(t, s, core.EventPermissionRequest)
	if permission.RequestID != `"permission-idle"` {
		t.Fatalf("unexpected permission request: %+v", permission)
	}
	time.Sleep(60 * time.Millisecond)
	for _, event := range drainACPEvents(s.events) {
		if event.Type == core.EventResult {
			t.Fatalf("idle permission used the short debounce: %+v", event)
		}
	}

	if err := s.RespondPermission(permission.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	result := nextAgyACPEvent(t, s, core.EventResult)
	if !result.Done {
		t.Fatalf("permission settlement was not done: %+v", result)
	}
}

func TestAgyACPIdleToolCompletionDoesNotUnderflow(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = time.Hour
	send := func(update string) {
		s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":` + update + `}}`))
	}

	send(`{"sessionUpdate":"tool_call","toolCallId":"known","name":"run_command"}`)
	send(`{"sessionUpdate":"tool_call_update","toolCallId":"known","status":"completed"}`)
	send(`{"sessionUpdate":"tool_call_update","toolCallId":"known","status":"completed"}`)
	send(`{"sessionUpdate":"tool_call_update","toolCallId":"unknown","status":"failed"}`)
	send(`{"sessionUpdate":"tool_call_update","status":"failed"}`)

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if len(s.idleTools) != 0 || s.idleAnonymousTools != 0 {
		t.Fatalf("tool completion corrupted idle tracking: tools=%v anonymous=%d", s.idleTools, s.idleAnonymousTools)
	}
}

type agyACPTestWriteCloser struct{ io.Writer }

func (agyACPTestWriteCloser) Close() error { return nil }

type agyACPRecordingWriteCloser struct{ bytes.Buffer }

func (*agyACPRecordingWriteCloser) Close() error { return nil }

func agyACPRecordedMessages(t *testing.T, recorder *agyACPRecordingWriteCloser) []map[string]any {
	t.Helper()
	var messages []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(recorder.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var message map[string]any
		if err := json.Unmarshal([]byte(line), &message); err != nil {
			t.Fatalf("recorded ACP request is not JSON: %v (%q)", err, line)
		}
		messages = append(messages, message)
	}
	return messages
}

func TestAgyACPSendDoesNotMixIdleWakeupIntoForeground(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.stdin = agyACPTestWriteCloser{Writer: io.Discard}
	s.idleFlushDelay = 60 * time.Millisecond
	sendUpdate := func(kind, text string) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "unit-session", "update": map[string]any{
				"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text},
			}},
		})
		s.dispatchACP(raw)
	}

	sendUpdate("agent_thought_chunk", "background thought")
	sendUpdate("agent_message_chunk", "background text")
	background := drainACPEvents(s.events)
	if len(background) != 2 || background[0].Type != core.EventThinking || background[0].Content != "background thought" || background[1].Type != core.EventText || background[1].Content != "background text" {
		t.Fatalf("background reader must own idle output before the foreground claim: %+v", background)
	}
	if err := s.Send("foreground", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-s.events:
		t.Fatalf("idle debounce crossed into the foreground turn: %+v", event)
	case <-time.After(100 * time.Millisecond):
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.idleTimer != nil || s.idleActive || len(s.idleTools) != 0 || s.idleAnonymousTools != 0 {
		t.Fatalf("idle state survived foreground claim: timer=%v active=%v tools=%v anonymous=%d", s.idleTimer, s.idleActive, s.idleTools, s.idleAnonymousTools)
	}
}

func TestAgyACPSendDropsUnreadIdleDebounceResult(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	recorder := &agyACPRecordingWriteCloser{}
	s.stdin = recorder
	s.idleFlushDelay = 15 * time.Millisecond
	sendUpdate := func(kind, text string) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "unit-session", "update": map[string]any{
				"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text},
			}},
		})
		s.dispatchACP(raw)
	}

	sendUpdate("agent_thought_chunk", "background thought")
	sendUpdate("agent_message_chunk", "background text")

	// Deliberately never drain s.events: without an Engine reader, the idle
	// debounce settles into the shared channel and stays there.
	deadline := time.Now().Add(time.Second)
	for {
		s.stateMu.Lock()
		active, timer := s.idleActive, s.idleTimer
		s.stateMu.Unlock()
		if !active && timer == nil && len(s.events) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unread idle wakeup did not settle: queued=%d", len(s.events))
		}
		time.Sleep(time.Millisecond)
	}

	if err := s.Send("foreground", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	var promptID any
	for _, message := range agyACPRecordedMessages(t, recorder) {
		if message["method"] == "session/prompt" {
			promptID = message["id"]
		}
	}
	if promptID == nil {
		t.Fatal("foreground Send did not write a session/prompt request")
	}
	if stale := drainACPEvents(s.events); len(stale) != 0 {
		t.Fatalf("idle debounce result left on shared channel for the foreground turn: %+v", stale)
	}
	s.stateMu.Lock()
	if s.idleTimer != nil || s.idleActive || len(s.idleTools) != 0 || s.idleAnonymousTools != 0 {
		s.stateMu.Unlock()
		t.Fatalf("idle state survived foreground claim: timer=%v active=%v tools=%v anonymous=%d", s.idleTimer, s.idleActive, s.idleTools, s.idleAnonymousTools)
	}
	s.stateMu.Unlock()

	sendUpdate("agent_message_chunk", "foreground text")
	resp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": promptID,
		"result": map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(resp)
	events := drainACPEvents(s.events)
	if len(events) != 2 || events[0].Type != core.EventText || events[0].Content != "foreground text" || events[1].Type != core.EventResult || !events[1].Done {
		t.Fatalf("foreground turn after idle claim = %+v", events)
	}
}

func TestAgyACPSendDropsUnreadIdleText(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.stdin = agyACPTestWriteCloser{Writer: io.Discard}
	s.idleFlushDelay = time.Hour
	sendUpdate := func(kind, text string) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "unit-session", "update": map[string]any{
				"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text},
			}},
		})
		s.dispatchACP(raw)
	}

	sendUpdate("agent_thought_chunk", "background thought")
	sendUpdate("agent_message_chunk", "background text")
	if queued := len(s.events); queued != 2 {
		t.Fatalf("idle text was not left unread on the shared channel: queued=%d", queued)
	}

	if err := s.Send("foreground", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if stale := drainACPEvents(s.events); len(stale) != 0 {
		t.Fatalf("unread idle text left on shared channel for the foreground turn: %+v", stale)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.idleTimer != nil || s.idleActive || s.thought.Len() != 0 || s.text.Len() != 0 {
		t.Fatalf("unread idle text survived foreground claim: timer=%v active=%v thought=%q text=%q", s.idleTimer, s.idleActive, s.thought.String(), s.text.String())
	}
}

func TestAgyACPSendCancelsUnreadIdlePermission(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	recorder := &agyACPRecordingWriteCloser{}
	s.stdin = recorder
	s.idleFlushDelay = 15 * time.Millisecond
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","id":"permission-idle","method":"session/request_permission","params":{"sessionId":"unit-session","toolCall":{"name":"run_command","rawInput":{"CommandLine":"sleep 1"}},"options":[{"optionId":"yes","kind":"allow_once"}]}}`))
	if queued := len(s.events); queued != 1 {
		t.Fatalf("idle permission was not left unread on the shared channel: queued=%d", queued)
	}

	if err := s.Send("foreground", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if stale := drainACPEvents(s.events); len(stale) != 0 {
		t.Fatalf("unread idle permission left on shared channel for the foreground turn: %+v", stale)
	}
	s.stateMu.Lock()
	remaining := len(s.permissions)
	s.stateMu.Unlock()
	if remaining != 0 {
		t.Fatalf("foreground claim left %d stale permissions pending", remaining)
	}
	cancelled := false
	for _, message := range agyACPRecordedMessages(t, recorder) {
		if message["id"] != "permission-idle" {
			continue
		}
		result, _ := message["result"].(map[string]any)
		outcome, _ := result["outcome"].(map[string]any)
		if outcome["outcome"] == "cancelled" {
			cancelled = true
		}
	}
	if !cancelled {
		t.Fatalf("foreground claim did not cancel the unread idle permission: %+v", agyACPRecordedMessages(t, recorder))
	}
}

func TestAgyACPSendMidTurnRejectionPreservesIdleWakeup(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.stdin = agyACPTestWriteCloser{Writer: io.Discard}
	s.idleFlushDelay = time.Hour
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"background"}}}}`))
	drainACPEvents(s.events)

	if err := s.SendMidTurn("foreground", "", nil, nil); err == nil {
		t.Fatal("idle steering must be rejected")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if !s.idleActive || s.idleTimer == nil || s.text.Len() != 0 {
		t.Fatalf("rejected steering disturbed idle wakeup: active=%t timer=%v text=%q", s.idleActive, s.idleTimer, s.text.String())
	}
}

func TestAgyACPIdlePendingToolTimesOut(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.timeout = 40 * time.Millisecond
	s.idleFlushDelay = 10 * time.Millisecond
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"tool_call","toolCallId":"stuck","name":"run_command","status":"in_progress"}}}`))

	event := nextAgyACPEventIncludingError(t, s, core.EventError)
	if event.Error == nil || !strings.Contains(event.Error.Error(), "timed out waiting for tool completion") {
		t.Fatalf("unexpected idle tool timeout: %+v", event)
	}
	result := nextAgyACPEvent(t, s, core.EventResult)
	if !result.Done || result.Metadata["agy_usage_incomplete"] != true {
		t.Fatalf("idle tool timeout did not settle: %+v", result)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.Alive() || s.idleActive || s.idleTimer != nil || len(s.idleTools) != 0 || s.idleAnonymousTools != 0 {
		t.Fatalf("idle tool timeout left live state: alive=%t active=%t timer=%v tools=%v anonymous=%d", s.Alive(), s.idleActive, s.idleTimer, s.idleTools, s.idleAnonymousTools)
	}
}

func TestAgyACPEOFEndsIdleWakeup(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()
	s.idleFlushDelay = time.Hour
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"before eof"}}}}`))

	cmd := exec.Command(os.Args[0], "-test.run=^TestAgyACPHelperProcess$", "--")
	cmd.Env = append(os.Environ(), "CC_AGY_ACP_FIXTURE=1", "CC_AGY_ACP_EOF=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.wg.Add(1)
	go s.readACP(cmd, stdout)

	event := nextAgyACPEventIncludingError(t, s, core.EventError)
	if event.Error == nil || !strings.Contains(event.Error.Error(), "stream closed during idle wakeup") {
		t.Fatalf("unexpected idle EOF error: %+v", event)
	}
	nextAgyACPEvent(t, s, core.EventResult)
	s.wg.Wait()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.idleActive || s.idleTimer != nil || s.thought.Len() != 0 || s.text.Len() != 0 {
		t.Fatalf("idle wakeup survived EOF: active=%t timer=%v thought=%q text=%q", s.idleActive, s.idleTimer, s.thought.String(), s.text.String())
	}
}

func TestAgyACPCloseStopsIdleWakeup(t *testing.T) {
	s := newUnitAgyACPSession()
	s.stdin = agyACPTestWriteCloser{Writer: io.Discard}
	s.idleFlushDelay = 40 * time.Millisecond
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"before close"}}}}`))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.idleTimer != nil || s.idleActive || s.thought.Len() != 0 || s.text.Len() != 0 {
		t.Fatalf("idle wakeup survived Close: timer=%v active=%v thought=%q text=%q", s.idleTimer, s.idleActive, s.thought.String(), s.text.String())
	}
}

func TestAgyACPContextCancelStopsIdleWakeup(t *testing.T) {
	s := newUnitAgyACPSession()
	s.idleFlushDelay = time.Hour
	s.dispatchACP([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"unit-session","update":{"sessionUpdate":"tool_call","toolCallId":"pending","name":"run_command"}}}`))
	s.cancel()

	deadline := time.Now().Add(time.Second)
	for {
		s.stateMu.Lock()
		active, timer, tools := s.idleActive, s.idleTimer, len(s.idleTools)
		s.stateMu.Unlock()
		if !active && timer == nil && tools == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle wakeup survived context cancellation: active=%t timer=%v tools=%d", active, timer, tools)
		}
		time.Sleep(time.Millisecond)
	}
	for _, event := range drainACPEvents(s.events) {
		if event.Type == core.EventResult {
			t.Fatalf("context cancellation emitted an idle result: %+v", event)
		}
	}
}

func TestAgyACPUsageUpdateAndPlan(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()

	s.stateMu.Lock()
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()

	sendUpdate := func(upd map[string]any) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params":  map[string]any{"sessionId": "unit-session", "update": upd},
		})
		s.dispatchACP(raw)
	}

	sendUpdate(map[string]any{"sessionUpdate": "usage_update", "used": 16786.0, "size": 1048576.0})
	usage := s.GetContextUsage()
	if usage == nil || usage.UsedTokens != 16786 || usage.ContextWindow != 1048576 || usage.InputTokens != 0 {
		t.Fatalf("usage after usage_update = %+v", usage)
	}
	sendUpdate(map[string]any{"sessionUpdate": "usage_update", "used": 0, "size": 1048576})
	usage = s.GetContextUsage()
	if usage == nil || usage.UsedTokens != 16786 {
		t.Fatalf("usage overwritten by zero usage_update = %+v", usage)
	}

	replyRaw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result": map[string]any{
			"stopReason": "end_turn",
			"usage":      map[string]any{"inputTokens": 100, "cachedReadTokens": 900, "outputTokens": 50, "thoughtTokens": 12},
		},
	})
	s.dispatchACP(replyRaw)
	_ = drainACPEvents(s.events)
	sendUpdate(map[string]any{"sessionUpdate": "usage_update", "used": 1200, "size": 2097152})
	usage = s.GetContextUsage()
	if usage == nil || usage.UsedTokens != 1200 || usage.ContextWindow != 2097152 ||
		usage.InputTokens != 100 || usage.CachedInputTokens != 900 || usage.OutputTokens != 50 || usage.ReasoningOutputTokens != 12 ||
		usage.TotalTokens != 1200 {
		t.Fatalf("late usage_update clobbered reply breakdown: %+v", usage)
	}

	// Plan updates are still scoped to a prompt turn.
	s.stateMu.Lock()
	s.prompts["2"] = &agyACPPrompt{}
	s.stateMu.Unlock()
	sendUpdate(map[string]any{
		"sessionUpdate": "plan",
		"entries": []any{
			map[string]any{"content": "Read file", "status": "completed"},
			map[string]any{"content": "Count lines", "status": "in_progress"},
		},
	})
	events := drainACPEvents(s.events)
	if len(events) != 1 || events[0].Type != core.EventThinking || events[0].Content != "[completed] Read file\n[in_progress] Count lines" {
		t.Fatalf("plan events = %+v", events)
	}
}

type acpCategoryCardPlatform struct {
	sent     chan string
	payloads chan core.ProgressCardPayload
}

func (p *acpCategoryCardPlatform) Name() string                    { return "test" }
func (p *acpCategoryCardPlatform) Start(core.MessageHandler) error { return nil }
func (p *acpCategoryCardPlatform) Stop() error                     { return nil }
func (p *acpCategoryCardPlatform) Reply(ctx context.Context, replyCtx any, text string) error {
	return p.Send(ctx, replyCtx, text)
}
func (p *acpCategoryCardPlatform) Send(_ context.Context, _ any, text string) error {
	p.sent <- text
	return nil
}
func (p *acpCategoryCardPlatform) ProgressStyle() string             { return "card" }
func (p *acpCategoryCardPlatform) SupportsProgressCardPayload() bool { return true }
func (p *acpCategoryCardPlatform) SendPreviewStart(_ context.Context, _ any, content string) (any, error) {
	if payload, ok := core.ParseProgressCardPayload(content); ok {
		p.payloads <- *payload
	}
	return "card-handle", nil
}
func (p *acpCategoryCardPlatform) UpdateMessage(_ context.Context, _ any, content string) error {
	if payload, ok := core.ParseProgressCardPayload(content); ok {
		p.payloads <- *payload
	}
	return nil
}

func TestAgyACPEndToEndEngineCategories(t *testing.T) {
	if os.Getenv("CC_AGY_ACP_CAT_HELPER") == "1" {
		for _, arg := range os.Args {
			if arg == "--version" {
				fmt.Println("1.5.16")
				os.Exit(0)
			}
		}
		encoder := json.NewEncoder(os.Stdout)
		write := func(v any) { _ = encoder.Encode(v) }
		update := func(value any) {
			write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "cat-session", "update": value}})
		}
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				os.Exit(3)
			}
			switch req.Method {
			case "initialize":
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": 1}})
			case "session/new":
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"sessionId": "cat-session"}})
			case "session/set_model", "session/set_config_option", "session/set_mode":
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case "session/prompt":
				update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "Plan step 1"}})
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Checking lines now"}})
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "name": "run_command", "status": "in_progress", "rawInput": map[string]any{"CommandLine": "wc -l data.txt"}})
				update(map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    "t1",
					"name":          "run_command",
					"status":        "completed",
					"rawOutput":     map[string]any{"output": "3 data.txt\n", "exit_code": 0},
					"content":       []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "3 data.txt"}}},
				})
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "All done: 3 lines"}})
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 50, "cachedReadTokens": 10, "outputTokens": 15, "thoughtTokens": 5}}})
			}
		}
		os.Exit(0)
	}

	a := &Agent{
		cmd:          os.Args[0],
		cliExtraArgs: []string{"-test.run=^TestAgyACPEndToEndEngineCategories$", "--"},
		workDir:      t.TempDir(),
		model:        "gemini-3.8-flash-high",
		effort:       "high",
		mode:         "yolo",
		activeIdx:    -1,
		configEnv:    []string{"CC_AGY_ACP_CAT_HELPER=1"},
	}
	p := &acpCategoryCardPlatform{sent: make(chan string, 16), payloads: make(chan core.ProgressCardPayload, 16)}
	e := core.NewEngine("acp-cat", a, []core.Platform{p}, "", core.LangEnglish)
	e.SetDisplayConfig(core.DisplayCfg{
		Mode:             "full",
		CardMode:         "legacy",
		ThinkingMessages: true,
		ToolMessages:     true,
	})
	e.SetStreamPreviewCfg(core.StreamPreviewCfg{Enabled: false})
	t.Cleanup(func() { _ = e.Stop() })

	e.ReceiveMessage(p, &core.Message{SessionKey: "test:cat:user", Platform: "test", UserID: "user", Content: "check", ReplyCtx: "ctx"})

	var sent []string
	deadline := time.After(5 * time.Second)
	for len(sent) < 2 {
		select {
		case msg := <-p.sent:
			sent = append(sent, msg)
		case <-deadline:
			t.Fatalf("timed out waiting for sent messages, got %v", sent)
		}
	}

	var latest core.ProgressCardPayload
	for {
		select {
		case pl := <-p.payloads:
			latest = pl
		case <-time.After(100 * time.Millisecond):
			goto checkPayload
		}
	}
checkPayload:
	if latest.State != core.ProgressCardStateCompleted {
		t.Fatalf("card state = %q, want completed", latest.State)
	}
	var hasThinking, hasToolUse, hasToolResult bool
	for _, item := range latest.Items {
		switch item.Kind {
		case core.ProgressEntryThinking:
			if strings.Contains(item.Text, "Plan step 1") {
				hasThinking = true
			}
		case core.ProgressEntryToolUse:
			if item.Tool == "run_command" && item.Text == "wc -l data.txt" {
				hasToolUse = true
			}
		case core.ProgressEntryToolResult:
			if item.Tool == "run_command" && item.Text == "3 data.txt" && item.ExitCode != nil && *item.ExitCode == 0 && item.Success != nil && *item.Success && !strings.Contains(item.Text, `"type"`) {
				hasToolResult = true
			}
		}
	}
	if !hasThinking {
		t.Fatalf("progress card missing thinking item: %+v", latest.Items)
	}
	if !hasToolUse {
		t.Fatalf("progress card missing clean tool use input: %+v", latest.Items)
	}
	if !hasToolResult {
		t.Fatalf("progress card missing clean tool result: %+v", latest.Items)
	}
	if sent[0] != "Checking lines now" || !strings.Contains(sent[1], "All done: 3 lines") || strings.Contains(sent[1], "Checking lines now") {
		t.Fatalf("sent messages = %+v", sent)
	}
}

func TestAgyACPTurnErrorClassifiesQuotaExhaustion(t *testing.T) {
	const secret = "synthetic-acp-detail"
	s := &agyACPSession{
		antigravitySession: &antigravitySession{
			ctx:    context.Background(),
			events: make(chan core.Event, 4),
		},
		turnError: fmt.Errorf("RESOURCE_EXHAUSTED: Gemini quota exceeded (%s)", secret),
	}
	s.finishACPTurn()
	ev := <-s.events
	if ev.Type != core.EventError || ev.Metadata["quota_exhausted"] != true || ev.Error.Error() != "quota exhausted" || strings.Contains(ev.Error.Error(), secret) {
		t.Fatalf("expected sanitized quota_exhausted metadata event, got %+v", ev)
	}
}

func setupUnitACPPromptPipe(t *testing.T) (*agyACPSession, <-chan json.RawMessage) {
	t.Helper()
	pr, pw := io.Pipe()
	promptIDs := make(chan json.RawMessage, 16)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil || req.Method != "session/prompt" {
				continue
			}
			promptIDs <- append(json.RawMessage(nil), req.ID...)
		}
	}()

	s := newUnitAgyACPSession()
	s.stdin = pw
	t.Cleanup(func() {
		s.cancel()
		_ = pw.Close()
		_ = pr.Close()
		<-scanDone
	})
	return s, promptIDs
}

func waitACPPromptID(t *testing.T, ch <-chan json.RawMessage, label string) json.RawMessage {
	t.Helper()
	select {
	case id := <-ch:
		return id
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s prompt ID", label)
		return nil
	}
}

func mustMarshalACP(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return raw
}

func TestAgyACPSoleMidTurnHandoverConfirmsOnTurnActivityAndRestoresTimeout(t *testing.T) {
	cases := []struct {
		name    string
		payload func(sessionID string) map[string]any
	}{
		{
			name: "agent_thought_chunk",
			payload: func(sessionID string) map[string]any {
				return map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_thought_chunk",
							"content":       map[string]any{"type": "text", "text": "thinking on supplement"},
						},
					},
				}
			},
		},
		{
			name: "agent_message_chunk",
			payload: func(sessionID string) map[string]any {
				return map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "continuing after handover"},
						},
					},
				}
			},
		},
		{
			name: "tool_call",
			payload: func(sessionID string) map[string]any {
				return map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "tc-handover-1",
							"name":          "run_command",
							"status":        "in_progress",
						},
					},
				}
			},
		},
		{
			name: "plan",
			payload: func(sessionID string) map[string]any {
				return map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "plan",
							"entries": []map[string]any{
								{"content": "Verify fix", "status": "in_progress"},
							},
						},
					},
				}
			},
		},
		{
			name: "permission_request",
			payload: func(sessionID string) map[string]any {
				return map[string]any{
					"jsonrpc": "2.0",
					"id":      "perm-confirm-1",
					"method":  "session/request_permission",
					"params": map[string]any{
						"sessionId": sessionID,
						"toolCall": map[string]any{
							"name":  "run_command",
							"title": "confirm handover permission",
						},
						"options": []map[string]any{
							{"optionId": "yes", "kind": "allow_once"},
							{"optionId": "no", "kind": "reject_once"},
						},
					},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, promptIDs := setupUnitACPPromptPipe(t)
			if err := s.Send("primary", "", nil, nil); err != nil {
				t.Fatalf("Send primary: %v", err)
			}
			p0ID := waitACPPromptID(t, promptIDs, "p0")

			p1Err := make(chan error, 1)
			go func() {
				p1Err <- s.SendMidTurn("supplement-1", "", nil, nil)
			}()
			p1ID := waitACPPromptID(t, promptIDs, "p1")

			// Predecessor end_turn makes p1 sole pending prompt under 45s settlement deadline,
			// but must not resolve handover before p1 emits turn activity.
			s.dispatchACP(mustMarshalACP(t, map[string]any{
				"jsonrpc": "2.0",
				"id":      p0ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			}))
			select {
			case err := <-p1Err:
				t.Fatalf("p1 handover resolved prematurely on predecessor end_turn: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			s.stateMu.Lock()
			settledRemaining := time.Until(s.turnDeadline)
			s.stateMu.Unlock()
			if settledRemaining <= 0 || settledRemaining > agyACPSettlementTimeout {
				t.Fatalf("expected 45s settlement deadline before p1 activity, got %v", settledRemaining)
			}

			s.dispatchACP(mustMarshalACP(t, tc.payload(s.CurrentSessionID())))
			select {
			case err := <-p1Err:
				if err != nil {
					t.Fatalf("p1 handover failed on %s: %v", tc.name, err)
				}
			case <-time.After(1 * time.Second):
				t.Fatalf("p1 handover did not confirm on %s activity before terminal RPC reply", tc.name)
			}
			s.stateMu.Lock()
			restoredRemaining := time.Until(s.turnDeadline)
			s.stateMu.Unlock()
			if restoredRemaining <= agyACPSettlementTimeout {
				t.Fatalf("expected normal turn timeout restored above %v after %s confirmation, got %v", agyACPSettlementTimeout, tc.name, restoredRemaining)
			}
			if tc.name == "permission_request" {
				if err := s.RespondPermission(`"perm-confirm-1"`, core.PermissionResult{Behavior: "allow"}); err != nil {
					t.Fatalf("RespondPermission: %v", err)
				}
			}

			// Chained follow-up while p1 stays open must proceed and confirm on p2 activity.
			p2Err := make(chan error, 1)
			go func() {
				p2Err <- s.SendMidTurn("supplement-2", "", nil, nil)
			}()
			p2ID := waitACPPromptID(t, promptIDs, "p2")
			s.dispatchACP(mustMarshalACP(t, map[string]any{
				"jsonrpc": "2.0",
				"id":      p1ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			}))
			s.dispatchACP(mustMarshalACP(t, map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-handover-2",
						"name":          "run_command",
						"status":        "in_progress",
					},
				},
			}))
			select {
			case err := <-p2Err:
				if err != nil {
					t.Fatalf("p2 handover failed: %v", err)
				}
			case <-time.After(1 * time.Second):
				t.Fatal("p2 handover did not confirm on p2 tool_call")
			}

			s.dispatchACP(mustMarshalACP(t, map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "CHAIN_OK"},
					},
				},
			}))
			s.dispatchACP(mustMarshalACP(t, map[string]any{
				"jsonrpc": "2.0",
				"id":      p2ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			}))

			events := drainACPEvents(s.Events())
			resultCount := 0
			for _, ev := range events {
				if ev.Type == core.EventResult {
					resultCount++
				}
			}
			if resultCount != 1 {
				t.Fatalf("EventResult count = %d, want 1", resultCount)
			}
		})
	}
}

func TestAgyACPSoleMidTurnHandoverIgnoresNonTurnUpdatesAndCancelTurn(t *testing.T) {
	t.Run("non_turn_updates_do_not_confirm_and_delayed_reject_still_returns_error", func(t *testing.T) {
		s, promptIDs := setupUnitACPPromptPipe(t)
		if err := s.Send("primary", "", nil, nil); err != nil {
			t.Fatalf("Send primary: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")

		p1Err := make(chan error, 1)
		go func() {
			p1Err <- s.SendMidTurn("supplement-1", "", nil, nil)
		}()
		p1ID := waitACPPromptID(t, promptIDs, "p1")

		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      p0ID,
			"result":  map[string]any{"stopReason": "end_turn"},
		}))

		nonConfirmPayloads := []map[string]any{
			{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "usage_update",
						"used":          50,
						"size":          1000,
					},
				},
			},
			{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "tc-old",
						"status":        "completed",
					},
				},
			},
			{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": ""},
					},
				},
			},
			{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": ""},
					},
				},
			},
			{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": s.CurrentSessionID(),
					"update": map[string]any{
						"sessionUpdate": "plan",
						"entries":       []map[string]any{},
					},
				},
			},
			{
				"jsonrpc": "2.0",
				"id":      "perm-foreign",
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "other-session",
					"toolCall":  map[string]any{"name": "run_command"},
					"options":   []map[string]any{{"optionId": "yes", "kind": "allow_once"}},
				},
			},
		}
		for _, payload := range nonConfirmPayloads {
			s.dispatchACP(mustMarshalACP(t, payload))
		}
		select {
		case err := <-p1Err:
			t.Fatalf("p1 handover unexpectedly confirmed on non-turn updates: %v", err)
		case <-time.After(30 * time.Millisecond):
		}

		s.stateMu.Lock()
		remaining := time.Until(s.turnDeadline)
		s.stateMu.Unlock()
		if remaining <= 0 || remaining > agyACPSettlementTimeout {
			t.Fatalf("non-turn updates extended settlement deadline: %v", remaining)
		}

		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      p1ID,
			"error":   map[string]any{"code": -32603, "message": "input rejected"},
		}))
		select {
		case err := <-p1Err:
			if err == nil || !strings.Contains(err.Error(), "input rejected") {
				t.Fatalf("p1 handover error = %v, want input rejected", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("delayed input rejected error did not resolve p1 handover")
		}
	})

	t.Run("cancel_turn_blocks_late_activity_and_keeps_settlement_timeout", func(t *testing.T) {
		s, promptIDs := setupUnitACPPromptPipe(t)
		if err := s.Send("primary", "", nil, nil); err != nil {
			t.Fatalf("Send primary: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")

		p1Err := make(chan error, 1)
		go func() {
			p1Err <- s.SendMidTurn("supplement-1", "", nil, nil)
		}()
		p1ID := waitACPPromptID(t, promptIDs, "p1")

		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      p0ID,
			"result":  map[string]any{"stopReason": "end_turn"},
		}))

		if err := s.CancelTurn(); err != nil {
			t.Fatalf("CancelTurn: %v", err)
		}
		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": s.CurrentSessionID(),
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "tc-after-cancel",
					"name":          "run_command",
					"status":        "in_progress",
				},
			},
		}))
		select {
		case err := <-p1Err:
			t.Fatalf("p1 handover unexpectedly confirmed after CancelTurn: %v", err)
		case <-time.After(30 * time.Millisecond):
		}
		s.stateMu.Lock()
		remaining := time.Until(s.turnDeadline)
		s.stateMu.Unlock()
		if remaining <= 0 || remaining > agyACPSettlementTimeout {
			t.Fatalf("CancelTurn settlement deadline unexpectedly extended to %v", remaining)
		}

		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      p1ID,
			"result":  map[string]any{"stopReason": "cancelled"},
		}))
		select {
		case err := <-p1Err:
			if err != nil {
				t.Fatalf("p1 cancelled reply error = %v, want nil", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("p1 handover did not settle on cancelled reply")
		}
	})

	t.Run("post_confirm_rpc_error_surfaces_as_turn_error", func(t *testing.T) {
		s, promptIDs := setupUnitACPPromptPipe(t)
		if err := s.Send("primary", "", nil, nil); err != nil {
			t.Fatalf("Send primary: %v", err)
		}
		p0ID := waitACPPromptID(t, promptIDs, "p0")

		p1Err := make(chan error, 1)
		go func() {
			p1Err <- s.SendMidTurn("supplement-1", "", nil, nil)
		}()
		p1ID := waitACPPromptID(t, promptIDs, "p1")

		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      p0ID,
			"result":  map[string]any{"stopReason": "end_turn"},
		}))
		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": s.CurrentSessionID(),
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "tc-confirmed",
					"name":          "run_command",
					"status":        "in_progress",
				},
			},
		}))
		select {
		case err := <-p1Err:
			if err != nil {
				t.Fatalf("p1 handover failed on tool_call: %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("p1 handover did not confirm on tool_call")
		}

		s.dispatchACP(mustMarshalACP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      p1ID,
			"error":   map[string]any{"code": 404, "message": "model exploded"},
		}))

		var errCount, resultCount int
		for _, ev := range drainACPEvents(s.Events()) {
			if ev.Type == core.EventError && ev.Error != nil && strings.Contains(ev.Error.Error(), "model exploded") {
				errCount++
			}
			if ev.Type == core.EventResult {
				resultCount++
			}
		}
		if errCount != 1 || resultCount != 1 {
			t.Fatalf("got errCount=%d resultCount=%d, want 1 and 1", errCount, resultCount)
		}
	})
}

func TestAgyACPModelCatalogHelperProcess(t *testing.T) {
	mode := os.Getenv("CC_AGY_CATALOG_MODE")
	if mode == "" {
		return
	}
	for _, arg := range os.Args {
		if arg == "--version" {
			fmt.Println("1.6.6")
			os.Exit(0)
		}
	}
	countFile := os.Getenv("CC_AGY_CATALOG_COUNT_FILE")
	bump := func() int {
		if countFile == "" {
			return 1
		}
		f, err := os.OpenFile(countFile, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
		if err != nil {
			os.Exit(2)
		}
		_, _ = f.WriteString("x")
		_ = f.Close()
		b, _ := os.ReadFile(countFile)
		return len(b)
	}
	pidFile := os.Getenv("CC_AGY_CATALOG_PID_FILE")
	recordPID := func() {
		if pidFile == "" {
			return
		}
		f, err := os.OpenFile(pidFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
		}
	}
	geminiDir := strings.TrimSpace(os.Getenv("AGY_GEMINI_DIR"))
	createEmptyBrain := func(sid string) {
		if geminiDir == "" || sid == "" {
			return
		}
		_ = os.MkdirAll(filepath.Join(geminiDir, "antigravity-cli", "brain", sid, "scratch"), 0o755)
	}
	populatedModelsResult := func(sid string) map[string]any {
		return map[string]any{
			"sessionId": sid,
			"models": map[string]any{
				"availableModels": []map[string]any{
					{"modelId": "gemini-pro-orchestrator-neon", "name": "Orchestrator (Neon)"},
					{"modelId": "gemini-4-neon-high", "name": "Gemini Neon (High)"},
				},
			},
			"_meta": map[string]any{
				"antigravity": map[string]any{
					"tier": map[string]any{"id": "ultra-tier", "name": "Google AI Ultra"},
				},
			},
		}
	}

	advertiseTier := mode != "legacy_empty_once_then_ok"
	var attemptNum int
	enc := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				ModelID   string `json:"modelId"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			os.Exit(3)
		}
		switch req.Method {
		case "initialize":
			caps := map[string]any{
				"sessionCapabilities": map[string]any{"close": map[string]any{}},
			}
			if advertiseTier {
				caps["_meta"] = map[string]any{
					"antigravity": map[string]any{"tier": true},
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion":   1,
					"agentCapabilities": caps,
					"agentInfo":         map[string]any{"name": "Catalog Fixture", "version": "1.6.6"},
				},
			})
		case "session/new", "session/resume":
			attemptNum = bump()
			recordPID()
			sid := req.Params.SessionID
			if sid == "" {
				sid = fmt.Sprintf("cat-%d-%d", os.Getpid(), attemptNum)
			}
			switch mode {
			case "catalog_empty_once_then_ok", "legacy_empty_once_then_ok", "standby_empty_catalog_then_ok":
				if attemptNum == 1 {
					if req.Method == "session/new" {
						createEmptyBrain(sid)
					}
					_ = enc.Encode(map[string]any{
						"jsonrpc": "2.0", "id": req.ID,
						"result": map[string]any{"sessionId": sid},
					})
					continue
				}
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": populatedModelsResult(sid),
				})
			case "catalog_always_empty":
				if req.Method == "session/new" {
					createEmptyBrain(sid)
				}
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"sessionId": sid},
				})
			case "real_unknown_model":
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"sessionId": sid,
						"models": map[string]any{
							"availableModels": []map[string]any{
								{"modelId": "gemini-4-hydrogen-high", "name": "Gemini Hydrogen (High)"},
							},
						},
						"_meta": map[string]any{
							"antigravity": map[string]any{
								"tier": map[string]any{"id": "free-tier", "name": "Free"},
							},
						},
					},
				})
			}
		case "session/set_model":
			if mode == "real_unknown_model" || (mode == "legacy_empty_once_then_ok" && attemptNum == 1) || (mode == "catalog_always_empty") {
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{
						"code":    -32602,
						"message": "Unknown model ID: " + req.Params.ModelID,
					},
				})
				continue
			}
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case "session/set_config_option", "session/set_mode", "session/close":
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		}
	}
}

func readDistinctPIDs(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestAgyACPColdStartRetriesOnEmptyModelCatalog(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	gemDir := filepath.Join(dir, "gemini")
	countFile := filepath.Join(dir, "count")
	pidFile := filepath.Join(dir, "pids")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=catalog_empty_once_then_ok",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
		"CC_AGY_CATALOG_PID_FILE=" + pidFile,
		"AGY_GEMINI_DIR=" + gemDir,
	}
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "", extraEnv, 0, 0, nil,
	)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	defer func() { _ = s.Close() }()

	pids := readDistinctPIDs(t, pidFile)
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("expected 2 distinct PIDs across retry, got %v", pids)
	}
	if entries, err := os.ReadDir(filepath.Join(gemDir, "antigravity-cli", "brain")); err == nil && len(entries) != 0 {
		t.Fatalf("expected empty brain dir from failed attempt 1 to be cleaned up, got %v", entries)
	}
}

func TestAgyACPResumeRetriesOnEmptyModelCatalog(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	gemDir := filepath.Join(dir, "gemini")
	keepFile := filepath.Join(gemDir, "antigravity-cli", "brain", "existing-sid", "note.md")
	if err := os.MkdirAll(filepath.Dir(keepFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	countFile := filepath.Join(dir, "count")
	pidFile := filepath.Join(dir, "pids")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=catalog_empty_once_then_ok",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
		"CC_AGY_CATALOG_PID_FILE=" + pidFile,
		"AGY_GEMINI_DIR=" + gemDir,
	}
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "existing-sid", extraEnv, 0, 0, nil,
	)
	if err != nil {
		t.Fatalf("expected resume retry to succeed, got %v", err)
	}
	defer func() { _ = s.Close() }()

	pids := readDistinctPIDs(t, pidFile)
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("expected 2 distinct PIDs across resume retry, got %v", pids)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("resume must not delete existing brain dir: %v", err)
	}
}

func TestAgyACPRetriesOnLegacyEmptyCatalogUnknownModelID(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	pidFile := filepath.Join(dir, "pids")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=legacy_empty_once_then_ok",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
		"CC_AGY_CATALOG_PID_FILE=" + pidFile,
	}
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "", extraEnv, 0, 0, nil,
	)
	if err != nil {
		t.Fatalf("expected legacy empty-catalog retry to succeed, got %v", err)
	}
	defer func() { _ = s.Close() }()

	pids := readDistinctPIDs(t, pidFile)
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("expected 2 distinct PIDs, got %v", pids)
	}
}

func TestAgyACPModelCatalogUnavailableAfterExhaustedRetries(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=catalog_always_empty",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
	}
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "", extraEnv, 0, 0, nil,
	)
	if s != nil {
		_ = s.Close()
	}
	if !errors.Is(err, errAgyACPModelCatalogUnavailable) {
		t.Fatalf("expected errAgyACPModelCatalogUnavailable, got %v", err)
	}
	rawCount, readErr := os.ReadFile(countFile)
	if readErr != nil {
		t.Fatalf("read count file: %v", readErr)
	}
	if got := len(strings.TrimSpace(string(rawCount))); got != 1+agyACPModelCatalogRetries {
		t.Fatalf("expected %d attempts, got %d", 1+agyACPModelCatalogRetries, got)
	}
}

func TestAgyACPRealUnknownModelWithNonEmptyCatalogDoesNotRetry(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=real_unknown_model",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
	}
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "", extraEnv, 0, 0, nil,
	)
	if s != nil {
		_ = s.Close()
	}
	if err == nil {
		t.Fatal("expected error for unknown model not in non-empty catalog")
	}
	if errors.Is(err, errAgyACPModelCatalogUnavailable) {
		t.Fatalf("non-empty catalog unknown model must not be classified as catalog unavailable: %v", err)
	}
	for _, want := range []string{"available_models=1", "tier=Free"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error missing %q: %v", want, err)
		}
	}
	rawCount, readErr := os.ReadFile(countFile)
	if readErr != nil {
		t.Fatalf("read count file: %v", readErr)
	}
	if got := len(strings.TrimSpace(string(rawCount))); got != 1 {
		t.Fatalf("expected exactly 1 attempt (no retry), got %d", got)
	}
}

func TestAgyACPModelCatalogRetryRespectsContextCancel(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 5 * time.Second
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=catalog_always_empty",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	s, err := newAgyACPSessionWithStandby(
		ctx,
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "", extraEnv, 0, 0, nil,
	)
	if s != nil {
		_ = s.Close()
	}
	if err == nil {
		t.Fatal("expected context cancel error during retry backoff")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context error, got %v", err)
	}
	rawCount, readErr := os.ReadFile(countFile)
	if readErr != nil {
		t.Fatalf("read count file: %v", readErr)
	}
	if got := len(strings.TrimSpace(string(rawCount))); got != 1 {
		t.Fatalf("canceled context must not start attempt 2, got %d", got)
	}
}

func TestAgyACPStandbyClaimEmptyCatalogFallsBackToColdStart(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	pidFile := filepath.Join(dir, "pids")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=standby_empty_catalog_then_ok",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
		"CC_AGY_CATALOG_PID_FILE=" + pidFile,
	}
	args := buildAgyACPArgs([]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"}, "default")
	spec := buildAgyACPStandbySpec(os.Args[0], args, dir, extraEnv)
	pool := newAgyACPStandbyPool(time.Minute)
	t.Cleanup(pool.close)

	slot, err := newAgyACPStandbySlot(spec, nil)
	if err != nil {
		t.Fatalf("new standby slot: %v", err)
	}
	slot.mu.Lock()
	slot.state = standbySlotReady
	slot.warmLines = nil
	slot.mu.Unlock()
	slot.supportsAntigravityTier = true
	pool.mu.Lock()
	pool.slot = slot
	pool.mu.Unlock()

	standbyPID := slot.pid()
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "gemini-pro-orchestrator-neon", "", "default", "", extraEnv, 0, 0, pool,
	)
	if err != nil {
		t.Fatalf("expected fallback to cold start after poisoned standby, got %v", err)
	}
	defer func() { _ = s.Close() }()
	if s.cmd == nil || s.cmd.Process == nil || s.cmd.Process.Pid == standbyPID {
		t.Fatalf("expected fresh fallback PID != poisoned standby PID %d", standbyPID)
	}
}

func TestAgyACPSessionNewEmptyCatalogWithoutExplicitModelRetries(t *testing.T) {
	origDelay := agyACPModelCatalogRetryDelay
	agyACPModelCatalogRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyACPModelCatalogRetryDelay = origDelay })

	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	extraEnv := []string{
		"CC_AGY_CATALOG_MODE=catalog_empty_once_then_ok",
		"CC_AGY_CATALOG_COUNT_FILE=" + countFile,
	}
	s, err := newAgyACPSessionWithStandby(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPModelCatalogHelperProcess$", "--"},
		dir, "", "", "default", "", extraEnv, 0, 0, nil,
	)
	if err != nil {
		t.Fatalf("expected empty catalog retry with empty model to succeed, got %v", err)
	}
	defer func() { _ = s.Close() }()
	rawCount, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read count file: %v", err)
	}
	if got := len(strings.TrimSpace(string(rawCount))); got != 2 {
		t.Fatalf("expected 2 attempts when model is empty and tier=true, got %d", got)
	}
}
